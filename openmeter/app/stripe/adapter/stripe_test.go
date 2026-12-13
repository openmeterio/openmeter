package appstripeadapter

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/app"
	appstripe "github.com/openmeterio/openmeter/openmeter/app/stripe"
	stripeclient "github.com/openmeterio/openmeter/openmeter/app/stripe/client"
	"github.com/openmeterio/openmeter/openmeter/secret"
	secretentity "github.com/openmeterio/openmeter/openmeter/secret/entity"
)

func TestDeleteStripeAppDataSoftDeletesAndSanitizesSecrets(t *testing.T) {
	// Given an active Stripe subtype containing provider metadata and both secret references.
	// When the subtype is deleted.
	// Then the row and its metadata remain while its credentials become inaccessible.
	env := newStripeCustomerTestEnv(t)
	appID := env.createStripeApp(t, ulid.Make().String())

	before, err := env.db.AppStripe.Get(t.Context(), appID.ID)
	require.NoError(t, err)
	require.NotNil(t, before.APIKey)
	require.NotNil(t, before.WebhookSecret)
	require.Equal(t, 1, before.WebhookSchemaVersion)

	err = env.adapter.DeleteStripeAppData(t.Context(), appstripe.DeleteStripeAppDataInput{AppID: appID})
	require.NoError(t, err)

	after, err := env.db.AppStripe.Get(t.Context(), appID.ID)
	require.NoError(t, err)
	require.NotNil(t, after.DeletedAt)
	require.Nil(t, after.APIKey)
	require.Nil(t, after.WebhookSecret)
	require.Equal(t, before.StripeAccountID, after.StripeAccountID)
	require.Equal(t, before.StripeLivemode, after.StripeLivemode)
	require.Equal(t, before.MaskedAPIKey, after.MaskedAPIKey)
	require.Equal(t, before.StripeWebhookID, after.StripeWebhookID)

	_, err = env.adapter.GetStripeAppData(t.Context(), appstripe.GetStripeAppDataInput{AppID: appID})
	require.ErrorIs(t, err, app.ErrAppDeleted)

	deletedData, err := env.adapter.GetStripeAppData(t.Context(), appstripe.GetStripeAppDataInput{
		AppID:          appID,
		IncludeDeleted: true,
	})
	require.NoError(t, err)
	require.Equal(t, before.StripeAccountID, deletedData.StripeAccountID)
	require.Equal(t, before.StripeLivemode, deletedData.Livemode)
	require.Equal(t, before.MaskedAPIKey, deletedData.MaskedAPIKey)
	require.Equal(t, before.StripeWebhookID, deletedData.StripeWebhookID)
	require.Equal(t, before.WebhookSchemaVersion, deletedData.WebhookSchemaVersion)
	require.Empty(t, deletedData.APIKey.ID)
	require.Empty(t, deletedData.WebhookSecret.ID)

	_, err = env.adapter.GetWebhookSecret(t.Context(), appstripe.GetWebhookSecretInput{AppID: appID.ID})
	require.True(t, app.IsAppNotFoundError(err))
}

func TestStripeAppSecretLifecycleConstraint(t *testing.T) {
	// Given an active Stripe subtype with both required secret references.
	// When only part of the credential lifecycle transition is persisted.
	// Then the database rejects the inconsistent state.
	env := newStripeCustomerTestEnv(t)
	appID := env.createStripeApp(t, ulid.Make().String())

	t.Run("active row cannot lose only the API key", func(t *testing.T) {
		_, err := env.db.AppStripe.UpdateOneID(appID.ID).
			ClearAPIKey().
			Save(t.Context())
		require.Error(t, err)
	})

	t.Run("row cannot be marked deleted while retaining secrets", func(t *testing.T) {
		_, err := env.db.AppStripe.UpdateOneID(appID.ID).
			SetDeletedAt(time.Now()).
			Save(t.Context())
		require.Error(t, err)
	})
}

func TestUpdateAPIKeySerializesOverlappingRotations(t *testing.T) {
	// Given a Stripe app on a secret store that keeps the secret ID on update,
	// and a first rotation paused inside its secret store write.
	// When a second rotation of the same app starts.
	// Then it waits for the first to commit before writing the store, so the row's masked key
	// and generation describe the key the store ends up holding.
	env := newStripeCustomerTestEnv(t)
	appID := env.createStripeApp(t, ulid.Make().String())

	before, err := env.db.AppStripe.Get(t.Context(), appID.ID)
	require.NoError(t, err)

	store := &inPlaceSecretStore{entered: make(chan string), release: make(chan struct{})}
	env.adapter.secretService = store
	env.adapter.appService = appStatusStub{Service: env.adapter.appService}
	env.stripeClient.getAccount = func(context.Context) (stripeclient.StripeAccount, error) {
		return stripeclient.StripeAccount{StripeAccountID: before.StripeAccountID}, nil
	}

	rotate := func(apiKey string, maskedAPIKey string) <-chan error {
		done := make(chan error, 1)

		go func() {
			done <- env.adapter.UpdateAPIKey(t.Context(), appstripe.UpdateAPIKeyAdapterInput{
				UpdateAPIKeyInput: appstripe.UpdateAPIKeyInput{AppID: appID, APIKey: apiKey},
				MaskedAPIKey:      maskedAPIKey,
			})
		}()

		return done
	}

	firstDone := rotate("sk_test_first", "masked-first")
	require.Equal(t, "sk_test_first", receiveWithin(t, store.entered))

	secondDone := rotate("sk_test_second", "masked-second")

	// The second rotation is parked on the row lock held by the first one.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var waiting int

		err := env.sqlDB.QueryRowContext(t.Context(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%"app_stripes"%FOR UPDATE%'
		`).Scan(&waiting)
		assert.NoError(c, err)
		assert.Equal(c, 1, waiting)
	}, 10*time.Second, 20*time.Millisecond)

	select {
	case apiKey := <-store.entered:
		require.FailNow(t, "second rotation reached the secret store before the first committed", apiKey)
	default:
	}

	store.release <- struct{}{}
	require.NoError(t, receiveWithin(t, firstDone))

	require.Equal(t, "sk_test_second", receiveWithin(t, store.entered))
	store.release <- struct{}{}
	require.NoError(t, receiveWithin(t, secondDone))

	after, err := env.db.AppStripe.Get(t.Context(), appID.ID)
	require.NoError(t, err)
	require.Equal(t, "sk_test_second", store.value)
	require.Equal(t, "masked-second", after.MaskedAPIKey)
	require.Equal(t, before.APIKeyGeneration+2, after.APIKeyGeneration)
	require.Equal(t, before.APIKey, after.APIKey)
}

// inPlaceSecretStore keeps the secret ID on update, like a store that overwrites the secret in
// place. Each update announces its value on entered and then waits for release before writing.
type inPlaceSecretStore struct {
	secret.Service

	entered chan string
	release chan struct{}

	mu    sync.Mutex
	value string
}

func (s *inPlaceSecretStore) UpdateAppSecret(ctx context.Context, input secretentity.UpdateAppSecretInput) (secretentity.SecretID, error) {
	s.entered <- input.Value
	<-s.release

	s.mu.Lock()
	defer s.mu.Unlock()

	s.value = input.Value

	return input.SecretID, nil
}

// appStatusStub accepts the status update that ends a rotation. The real app service reloads the
// app through its marketplace listing, which this adapter-level env does not register.
type appStatusStub struct {
	app.Service
}

func (appStatusStub) UpdateAppStatus(context.Context, app.UpdateAppStatusInput) error {
	return nil
}

// receiveWithin fails the test instead of hanging when a rotation never gets to the expected step.
func receiveWithin[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case value := <-ch:
		return value
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for the rotation")

		var zero T

		return zero
	}
}
