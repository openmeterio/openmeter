package eventhandler

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"cirello.io/pglock"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	oteltracenoop "go.opentelemetry.io/otel/trace/noop"

	meteradapter "github.com/openmeterio/openmeter/openmeter/meter/mockadapter"
	"github.com/openmeterio/openmeter/openmeter/notification"
	notificationadapter "github.com/openmeterio/openmeter/openmeter/notification/adapter"
	notificationservice "github.com/openmeterio/openmeter/openmeter/notification/service"
	"github.com/openmeterio/openmeter/openmeter/notification/webhook"
	webhooknoop "github.com/openmeterio/openmeter/openmeter/notification/webhook/noop"
	productcatalogadapter "github.com/openmeterio/openmeter/openmeter/productcatalog/adapter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/featureresolver"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/models"
)

// fakeWebhookHandler supplies provider observations and records Channel updates
// so the reconciler can be driven with provider responses without a live Svix server.
type fakeWebhookHandler struct {
	*webhooknoop.Handler

	listWebhooksFn      func(ctx context.Context, params webhook.ListWebhooksInput) ([]webhook.Webhook, error)
	getMessageFn        func(ctx context.Context, params webhook.GetMessageInput) (*webhook.Message, error)
	updateWebhookInputs []webhook.UpdateWebhookInput
	updateWebhookErr    error
}

func (h *fakeWebhookHandler) ListWebhooks(ctx context.Context, params webhook.ListWebhooksInput) ([]webhook.Webhook, error) {
	return h.listWebhooksFn(ctx, params)
}

func (h *fakeWebhookHandler) GetMessage(ctx context.Context, params webhook.GetMessageInput) (*webhook.Message, error) {
	return h.getMessageFn(ctx, params)
}

func (h *fakeWebhookHandler) CreateWebhook(_ context.Context, input webhook.CreateWebhookInput) (*webhook.Webhook, error) {
	return &webhook.Webhook{ID: *input.ID, Secret: *input.Secret}, nil
}

func (h *fakeWebhookHandler) UpdateWebhookChannels(_ context.Context, _ webhook.UpdateWebhookChannelsInput) (*webhook.Webhook, error) {
	return &webhook.Webhook{}, nil
}

func (h *fakeWebhookHandler) UpdateWebhook(_ context.Context, input webhook.UpdateWebhookInput) (*webhook.Webhook, error) {
	h.updateWebhookInputs = append(h.updateWebhookInputs, input)

	if h.updateWebhookErr != nil {
		return nil, h.updateWebhookErr
	}

	return &webhook.Webhook{}, nil
}

// newTestHandler wires a Handler backed by the V1 service, a Postgres repository, and the given
// fake webhook provider responses. It calls t.Skip via testutils.InitPostgresDB when
// POSTGRES_HOST is unset.
func newTestHandler(t *testing.T, fake *fakeWebhookHandler) (*Handler, notification.Service) {
	t.Helper()

	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	t.Cleanup(func() { testDB.Close(t) })

	logger := slog.New(slog.DiscardHandler)

	repo, err := notificationadapter.New(notificationadapter.Config{
		Client: testDB.EntDriver.Client(),
		Logger: logger,
	})
	require.NoError(t, err)

	// The lock client is never exercised: tests call reconcileWebhookEvent directly,
	// bypassing the leader lock used by Reconcile/Start.
	lockClient, err := pglock.UnsafeNew(testDB.PGDriver.DB())
	require.NoError(t, err)

	fake.Handler = webhooknoop.New(logger)

	meterService, err := meteradapter.New(nil)
	require.NoError(t, err)

	require.NoError(t, meterService.SetDBClient(testDB.EntDriver.Client()))

	featureRepo := productcatalogadapter.NewPostgresFeatureRepo(testDB.EntDriver.Client(), logger)
	featureConnector := feature.NewFeatureConnector(featureRepo, meterService, eventbus.NewMock(t))
	featureResolver, err := featureresolver.New(featureConnector)
	require.NoError(t, err)

	service, err := notificationservice.New(notificationservice.Config{
		Adapter:          repo,
		Webhook:          fake,
		FeatureConnector: featureConnector,
		FeatureResolver:  featureResolver,
		Logger:           logger,
	})
	require.NoError(t, err)

	h, err := New(Config{
		Service:    service,
		Webhook:    fake,
		Logger:     logger,
		Tracer:     oteltracenoop.NewTracerProvider().Tracer("test"),
		LockClient: lockClient,
	})
	require.NoError(t, err)

	return h, service
}

// createWebhookChannel creates a webhook channel in the given disabled state and with the given annotations.
func createWebhookChannel(t *testing.T, ctx context.Context, service notification.Service, namespace string, disabled bool, annotations models.Annotations) *notification.Channel {
	t.Helper()

	channel, err := service.CreateChannel(ctx, notification.CreateChannelInput{
		NamespacedModel: models.NamespacedModel{Namespace: namespace},
		Type:            notification.ChannelTypeWebhook,
		Name:            "test channel",
		Disabled:        disabled,
		Config: notification.ChannelConfig{
			ChannelConfigMeta: notification.ChannelConfigMeta{Type: notification.ChannelTypeWebhook},
			WebHook: notification.WebHookChannelConfig{
				URL: "https://example.com/webhook",
			},
		},
		Annotations: annotations,
	})
	require.NoError(t, err)

	return channel
}

// createWebhookEventSending creates a rule bound to the given channel and a balance threshold
// event on it, then moves the resulting delivery status for the channel into SENDING state.
// It returns the event (re-fetched so Rule.Channels is populated) and the SENDING delivery status.
func createWebhookEventSending(t *testing.T, ctx context.Context, service notification.Service, namespace string, channelID string) (*notification.Event, notification.EventDeliveryStatus) {
	t.Helper()

	rule, err := service.CreateRule(ctx, notification.CreateRuleInput{
		NamespacedModel: models.NamespacedModel{Namespace: namespace},
		Type:            notification.EventTypeBalanceThreshold,
		Name:            "test rule",
		Config: notification.RuleConfig{
			RuleConfigMeta: notification.RuleConfigMeta{Type: notification.EventTypeBalanceThreshold},
			BalanceThreshold: &notification.BalanceThresholdRuleConfig{
				Thresholds: []notification.BalanceThreshold{
					{Type: notification.BalanceThresholdTypeNumber, Value: 100},
				},
			},
		},
		Channels: []string{channelID},
	})
	require.NoError(t, err)

	event, err := service.CreateEvent(ctx, notification.CreateEventInput{
		NamespacedModel: models.NamespacedModel{Namespace: namespace},
		Type:            notification.EventTypeBalanceThreshold,
		RuleID:          rule.ID,
		Payload: notification.EventPayload{
			EventPayloadMeta: notification.EventPayloadMeta{Type: notification.EventTypeBalanceThreshold},
			BalanceThreshold: &notification.BalanceThresholdPayload{},
		},
	})
	require.NoError(t, err)
	require.Len(t, event.DeliveryStatus, 1)

	status := event.DeliveryStatus[0]

	_, err = service.UpdateEventDeliveryStatus(ctx, notification.UpdateEventDeliveryStatusInput{
		NamespacedID: status.NamespacedID,
		State:        notification.EventDeliveryStatusStateSending,
		Annotations:  status.Annotations,
		Attempts:     status.Attempts,
	})
	require.NoError(t, err)

	// Re-fetch: CreateEvent's response does not eager load Rule.Channels the same way GetEvent does,
	// and reconcileWebhookEvent relies on event.Rule.Channels to know the channel type.
	refetched, err := service.GetEvent(ctx, notification.GetEventInput{
		Namespace: namespace,
		ID:        event.ID,
		Expand:    &notification.EventExpand{DeliveryStatus: true},
	})
	require.NoError(t, err)

	refetchedStatus, err := service.GetEventDeliveryStatus(ctx, notification.GetEventDeliveryStatusInput{
		NamespacedID: models.NamespacedID{Namespace: namespace, ID: status.ID},
	})
	require.NoError(t, err)

	return refetched, *refetchedStatus
}

func TestReconcileWebhookEventValidatesDeliveryStatus(t *testing.T) {
	tests := []struct {
		name    string
		state   notification.EventDeliveryStatusState
		wantErr bool
	}{
		{
			name:  "valid provider state is persisted",
			state: notification.EventDeliveryStatusStateSending,
		},
		{
			name:    "invalid provider state leaves the delivery unchanged",
			state:   notification.EventDeliveryStatusState("unknown"),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// given a sending delivery and a provider observation with new annotations
			fake := &fakeWebhookHandler{}
			h, service := newTestHandler(t, fake)
			ctx := t.Context()
			namespace := ulid.Make().String()
			channel := createWebhookChannel(t, ctx, service, namespace, false, nil)
			event, status := createWebhookEventSending(t, ctx, service, namespace, channel.ID)

			fake.listWebhooksFn = func(context.Context, webhook.ListWebhooksInput) ([]webhook.Webhook, error) {
				return []webhook.Webhook{{ID: channel.ID, Channels: []string{event.Rule.ID}}}, nil
			}
			fake.getMessageFn = func(context.Context, webhook.GetMessageInput) (*webhook.Message, error) {
				return &webhook.Message{
					Timestamp:   status.UpdatedAt.Add(-time.Minute),
					Annotations: models.Annotations{"provider": "observed"},
					DeliveryStatuses: new([]webhook.MessageDeliveryStatus{
						{ChannelID: channel.ID, State: tt.state},
					}),
				}, nil
			}

			// when reconciliation attempts to persist the provider state
			err := h.reconcileWebhookEvent(ctx, event)

			// then the service validates the state before any delivery changes are written
			if tt.wantErr {
				require.ErrorContains(t, err, "invalid event delivery status state")
			} else {
				require.NoError(t, err)
			}

			stored, err := service.GetEventDeliveryStatus(ctx, notification.GetEventDeliveryStatusInput{NamespacedID: status.NamespacedID})
			require.NoError(t, err)

			if tt.wantErr {
				require.Equal(t, status, *stored)
			} else {
				require.Equal(t, tt.state, stored.State)
				require.Equal(t, "observed", stored.Annotations["provider"])
			}
		})
	}
}

func TestReconcileWebhookEventDisablesChannel(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	clock.FreezeTime(now)
	defer clock.UnFreeze()

	tests := []struct {
		name        string
		providerErr error
	}{
		{
			name: "service synchronizes the disabled Channel with the provider",
		},
		{
			name:        "provider failure rolls back the Channel but still fails the delivery",
			providerErr: errors.New("provider update failed"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// given an enabled Channel whose endpoint has been disabled by the provider
			fake := &fakeWebhookHandler{updateWebhookErr: tt.providerErr}
			h, service := newTestHandler(t, fake)
			ctx := t.Context()
			namespace := ulid.Make().String()
			channel := createWebhookChannel(t, ctx, service, namespace, false, nil)
			event, status := createWebhookEventSending(t, ctx, service, namespace, channel.ID)

			channel, err := service.GetChannel(ctx, notification.GetChannelInput(channel.NamespacedID))
			require.NoError(t, err)

			fake.listWebhooksFn = func(context.Context, webhook.ListWebhooksInput) ([]webhook.Webhook, error) {
				return []webhook.Webhook{
					{ID: channel.ID, Disabled: true, Channels: []string{event.Rule.ID}},
				}, nil
			}
			fake.getMessageFn = func(context.Context, webhook.GetMessageInput) (*webhook.Message, error) {
				return &webhook.Message{Timestamp: now.Add(-time.Minute)}, nil
			}

			// when reconciliation uses the service to disable the Channel
			err = h.reconcileWebhookEvent(ctx, event)

			// then provider synchronization errors propagate without blocking delivery finalization
			require.ErrorIs(t, err, tt.providerErr)

			require.Len(t, fake.updateWebhookInputs, 1)
			update := fake.updateWebhookInputs[0]
			require.Equal(t, namespace, update.Namespace)
			require.Equal(t, channel.ID, update.ID)
			require.True(t, update.Disabled)
			require.Equal(t, channel.Config.WebHook.URL, update.URL)
			require.Equal(t, []string{event.Rule.ID}, update.Channels)

			updatedStatus, err := service.GetEventDeliveryStatus(ctx, notification.GetEventDeliveryStatusInput{
				NamespacedID: status.NamespacedID,
			})
			require.NoError(t, err)

			require.Equal(t, notification.EventDeliveryStatusStateFailed, updatedStatus.State)
			require.Equal(t, ErrSystemChannelDisabled.Error(), updatedStatus.Reason)

			updatedChannel, err := service.GetChannel(ctx, notification.GetChannelInput(channel.NamespacedID))
			require.NoError(t, err)

			if tt.providerErr != nil {
				require.Equal(t, channel, updatedChannel)
			} else {
				require.True(t, updatedChannel.Disabled)
				require.Equal(t, now.Format(time.RFC3339), updatedChannel.Annotations[notification.AnnotationChannelProviderDisabledTimestamp])
			}
		})
	}
}

func TestDisableChannelForProvider(t *testing.T) {
	namespace := ulid.Make().String()

	now := time.Now().UTC().Truncate(time.Second)
	clock.FreezeTime(now)
	defer clock.UnFreeze()

	fake := &fakeWebhookHandler{}
	h, service := newTestHandler(t, fake)

	ctx := t.Context()

	t.Run("existing annotations survive the merge", func(t *testing.T) {
		// given: an enabled channel with a pre-existing annotation
		channel := createWebhookChannel(t, ctx, service, namespace, false, models.Annotations{"foo": "bar"})

		// when: the provider-side disable is mirrored back
		err := h.disableChannelForProvider(ctx, channel.NamespacedID)
		require.NoError(t, err)

		// then: the channel is disabled, the pre-existing annotation is preserved, and the
		// provider-disabled timestamp annotation is added
		updatedChannel, err := service.GetChannel(ctx, notification.GetChannelInput{Namespace: namespace, ID: channel.ID})
		require.NoError(t, err)
		require.True(t, updatedChannel.Disabled)
		require.Equal(t, "bar", updatedChannel.Annotations["foo"])
		require.Equal(t, now.Format(time.RFC3339), updatedChannel.Annotations[notification.AnnotationChannelProviderDisabledTimestamp])
	})

	t.Run("already disabled channel is left untouched", func(t *testing.T) {
		// given: a channel that is already disabled
		channel := createWebhookChannel(t, ctx, service, namespace, true, models.Annotations{"foo": "bar"})

		updatesBefore := len(fake.updateWebhookInputs)

		// when: the provider-side disable is mirrored back again
		err := h.disableChannelForProvider(ctx, channel.NamespacedID)
		require.NoError(t, err)

		// then: the write is skipped, so the annotations are unchanged
		updatedChannel, err := service.GetChannel(ctx, notification.GetChannelInput{Namespace: namespace, ID: channel.ID})
		require.NoError(t, err)
		require.Equal(t, "bar", updatedChannel.Annotations["foo"])
		require.NotContains(t, updatedChannel.Annotations, notification.AnnotationChannelProviderDisabledTimestamp)
		require.Len(t, fake.updateWebhookInputs, updatesBefore)
	})
}
