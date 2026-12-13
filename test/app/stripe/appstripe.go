package appstripe

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/stripe/stripe-go/v80"

	apiv1models "github.com/openmeterio/openmeter/api/models"
	"github.com/openmeterio/openmeter/openmeter/app"
	appstripe "github.com/openmeterio/openmeter/openmeter/app/stripe"
	stripeclient "github.com/openmeterio/openmeter/openmeter/app/stripe/client"
	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/customer"
	customerapp "github.com/openmeterio/openmeter/openmeter/customer/app"
	secretentity "github.com/openmeterio/openmeter/openmeter/secret/entity"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
)

var TestStripeAPIKey = "test_stripe_api_key"

type AppHandlerTestSuite struct {
	Env TestEnv

	namespace string
}

// setupNamespace can be used to set up an independent namespace for testing, it contains a single
// feature and rule with a channel. For more complex scenarios, additional setup might be required.
func (s *AppHandlerTestSuite) setupNamespace(t *testing.T) {
	t.Helper()

	s.namespace = ulid.Make().String()
}

// TestCreate tests to create a new stripe app
func (s *AppHandlerTestSuite) TestCreate(ctx context.Context, t *testing.T) {
	stripeAccountID := getStripeAccountId()

	s.setupNamespace(t)

	s.Env.StripeClient().
		On("GetAccount").
		Return(stripeclient.StripeAccount{
			StripeAccountID: stripeAccountID,
		}, nil)

	s.Env.StripeClient().
		On("SetupWebhook", mock.Anything).
		Return(stripeclient.StripeWebhookEndpoint{
			EndpointID: "we_123",
			Secret:     "whsec_123",
		}, nil)

	// TODO: do not share env between tests
	defer s.Env.StripeClient().Restore()

	// Create a stripe app
	createApp, err := s.Env.App().InstallApp(ctx, app.InstallAppV3Input{
		MarketplaceListingID: app.MarketplaceListingID{
			Type: app.AppTypeStripe,
		},
		Namespace: s.namespace,
		APIKey:    lo.ToPtr(TestStripeAPIKey),
	})

	require.NoError(t, err, "Create stripe app must not return error")
	require.NotNil(t, createApp.App, "Create stripe app must return app")

	stripeApp, ok := createApp.App.(appstripe.App)
	require.True(t, ok, "Create stripe app must return a stripe app")
	require.Equal(t, appstripe.LatestWebhookSchemaVersion, stripeApp.WebhookSchemaVersion)
	require.Equal(t, secretentity.InitialSecretGeneration, stripeApp.APIKey.Generation, "a new app's API key must start at the initial generation")
	require.Equal(t, secretentity.InitialSecretGeneration, stripeApp.WebhookSecret.Generation)

	// Create with same Stripe account ID should return conflict
	_, err = s.Env.App().InstallApp(ctx, app.InstallAppV3Input{
		MarketplaceListingID: app.MarketplaceListingID{
			Type: app.AppTypeStripe,
		},
		Namespace: s.namespace,
		APIKey:    lo.ToPtr(TestStripeAPIKey),
	})

	require.True(t, models.IsGenericConflictError(err), "Create stripe app must return conflict error with same Stripe account ID")
}

// TestGet tests getting a stripe app
func (s *AppHandlerTestSuite) TestGet(ctx context.Context, t *testing.T) {
	s.setupNamespace(t)

	// Create a stripe app first
	createApp, err := s.Env.Fixture().setupApp(ctx, s.namespace)
	require.NoError(t, err, "setup fixture must not return error")

	require.NoError(t, err, "Create stripe app must not return error")
	require.NotNil(t, createApp, "Create stripe app must return app")

	// Get the app
	getApp, err := s.Env.App().GetApp(ctx, createApp.GetID())

	require.NoError(t, err, "Get stripe app must not return error")
	require.Equal(t, createApp.GetID(), getApp.GetID(), "apps must be equal")

	// Get should return 404
	appIdNotFound := app.AppID{
		Namespace: s.namespace,
		ID:        "not_found",
	}

	_, err = s.Env.App().GetApp(ctx, appIdNotFound)

	require.True(t, app.IsAppNotFoundError(err), "Get stripe app must return app not found error")
}

// TestUpdate tests updating an app
func (s *AppHandlerTestSuite) TestUpdate(ctx context.Context, t *testing.T) {
	s.setupNamespace(t)

	// Create an app first
	testApp, err := s.Env.Fixture().setupApp(ctx, s.namespace)
	require.NoError(t, err, "setup fixture must not return error")

	// Update the app
	updateApp, err := s.Env.App().UpdateApp(ctx, app.UpdateAppInput{
		AppID:       testApp.GetID(),
		Name:        "Updated Stripe App 1",
		Description: lo.ToPtr("Updated description 1"),
		Default:     true,
		Metadata:    &map[string]string{"key": "value"},
	})

	require.NoError(t, err, "Update app must not return error")
	require.NotNil(t, updateApp, "Update app must return app")

	// Set non-required field to nil
	updateApp, err = s.Env.App().UpdateApp(ctx, app.UpdateAppInput{
		AppID:   testApp.GetID(),
		Name:    "Updated Stripe App 2",
		Default: false,
	})

	require.NoError(t, err, "Update app must not return error")
	require.NotNil(t, updateApp, "Update app must return app")

	// Updated fields
	require.Equal(t, "Updated Stripe App 2", updateApp.GetAppBase().Name, "Name must be updated")

	// Remains the same
	require.Nil(t, nil, updateApp.GetAppBase().Description, "Description must be updated")
	require.Empty(t, updateApp.GetAppBase().Metadata, "Metadata must be updated")
}

func (s *AppHandlerTestSuite) TestUpdateAPIKeyThroughAppUpdate(t *testing.T) {
	// Given an installed Stripe app and a valid replacement key for the same account.
	ctx := t.Context()
	s.setupNamespace(t)

	installedApp, err := s.Env.Fixture().setupApp(ctx, s.namespace)
	require.NoError(t, err)

	stripeAppData, err := s.Env.AppStripe().GetStripeAppData(ctx, appstripe.GetStripeAppDataInput{
		AppID: installedApp.GetID(),
	})
	require.NoError(t, err)

	s.Env.StripeAppClient().
		On("GetAccount").
		Return(stripeclient.StripeAccount{StripeAccountID: stripeAppData.StripeAccountID}, nil).
		Once()
	defer s.Env.StripeAppClient().Restore()
	defer s.Env.StripeAppClient().AssertExpectations(t)

	// When rotating through the app update, the outer transaction already holds the app row lock.
	updateCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	newAPIKey := "sk_live_regression_rotated_key"
	_, err = s.Env.App().UpdateApp(updateCtx, app.UpdateAppInput{
		AppID: installedApp.GetID(),
		Name:  installedApp.GetAppBase().Name,
		AppConfigUpdate: appstripe.Configuration{
			SecretAPIKey: lo.ToPtr(newAPIKey),
		},
	})

	// Then the status update must share that transaction so the new key can commit.
	require.NoError(t, err, "rotating the Stripe key through UpdateApp must not wait on its own app row lock")

	updatedApp, err := s.Env.App().GetApp(ctx, installedApp.GetID())
	require.NoError(t, err)
	require.Equal(t, app.AppStatusReady, updatedApp.GetStatus())

	updatedStripeAppData, err := s.Env.AppStripe().GetStripeAppData(ctx, appstripe.GetStripeAppDataInput{
		AppID: installedApp.GetID(),
	})
	require.NoError(t, err)

	// And the plaintext store hands out a new secret ID, which is saved with the next generation.
	require.NotEqual(t, stripeAppData.APIKey.ID, updatedStripeAppData.APIKey.ID)
	require.Equal(t, stripeAppData.APIKey.Generation+1, updatedStripeAppData.APIKey.Generation)
	require.Equal(t, "sk_live_***key", updatedStripeAppData.MaskedAPIKey)

	updatedSecret, err := s.Env.Secret().GetAppSecret(ctx, updatedStripeAppData.APIKey)
	require.NoError(t, err)
	require.Equal(t, newAPIKey, updatedSecret.Value)
	require.Equal(t, updatedStripeAppData.APIKey, updatedSecret.SecretID)
}

// TestUninstall tests uninstalling a stripe app
func (s *AppHandlerTestSuite) TestUninstall(ctx context.Context, t *testing.T) {
	// Given an active Stripe app with provider metadata and credentials.
	// When the app is uninstalled.
	// Then it remains resolvable as a deleted Stripe app without usable credentials.
	s.setupNamespace(t)

	// Create a stripe app first
	createApp, err := s.Env.Fixture().setupApp(ctx, s.namespace)
	require.NoError(t, err, "setup fixture must not return error")

	require.NoError(t, err, "Create stripe app must not return error")
	require.NotNil(t, createApp, "Create stripe app must return app")
	createdStripeApp, ok := createApp.(appstripe.App)
	require.True(t, ok)
	s.Env.Secret().EnableMock()
	defer s.Env.Secret().DisableMock()
	s.Env.Secret().
		On("GetAppSecret", createdStripeApp.APIKey).
		Return(secretentity.Secret{
			SecretID: createdStripeApp.APIKey,
			Value:    createdStripeApp.APIKey.ID,
		}, nil).
		Once()
	s.Env.Secret().On("DeleteAppSecret", createdStripeApp.APIKey).Return(nil).Once()
	s.Env.Secret().On("DeleteAppSecret", createdStripeApp.WebhookSecret).Return(nil).Once()

	// Mocks
	s.Env.StripeAppClient().
		On("DeleteWebhook", stripeclient.DeleteWebhookInput{
			AppID:           createApp.GetID(),
			StripeWebhookID: "we_123",
		}).
		Return(nil)

	// Uninstall the app
	err = s.Env.App().UninstallApp(ctx, createApp.GetID())

	require.NoError(t, err, "Uninstall stripe app must not return error")

	deleted, err := s.Env.App().GetApp(ctx, createApp.GetID())
	require.NoError(t, err)
	deletedStripeApp, ok := deleted.(appstripe.App)
	require.True(t, ok)
	require.NotNil(t, deleted.GetAppBase().DeletedAt)
	require.Equal(t, createdStripeApp.StripeAccountID, deletedStripeApp.StripeAccountID)
	require.Equal(t, createdStripeApp.Livemode, deletedStripeApp.Livemode)
	require.Equal(t, createdStripeApp.MaskedAPIKey, deletedStripeApp.MaskedAPIKey)
	require.Equal(t, createdStripeApp.StripeWebhookID, deletedStripeApp.StripeWebhookID)
	require.Empty(t, deletedStripeApp.APIKey.ID)
	require.Empty(t, deletedStripeApp.WebhookSecret.ID)
	require.ErrorIs(t, deleted.ValidateCapabilities(app.CapabilityTypeInvoiceCustomers), app.ErrAppDeleted)
	require.ErrorAs(t, s.Env.AppStripe().UpdateWebhookSchemaVersion(ctx, appstripe.UpdateWebhookSchemaVersionInput{
		AppID:                createApp.GetID(),
		WebhookSchemaVersion: appstripe.LatestWebhookSchemaVersion,
	}), new(*app.AppNotFoundError), "schema version must not be written to a deleted app")
	s.Env.Secret().AssertExpectations(t)
}

// TestUninstallInUse verifies that billing usage prevents provider cleanup.
func (s *AppHandlerTestSuite) TestUninstallInUse(ctx context.Context, t *testing.T) {
	s.setupNamespace(t)

	// Given an installed Stripe app referenced by a billing profile.
	testApp, err := s.Env.Fixture().setupApp(ctx, s.namespace)
	require.NoError(t, err, "setup fixture must not return error")

	_, err = s.Env.Billing().CreateProfile(ctx, stripeBillingProfileInput(t, s.namespace, testApp.GetID()))
	require.NoError(t, err, "create billing profile must not return error")

	// Isolate provider-cleanup calls made by this test from the shared test environment.
	s.Env.StripeAppClient().Restore()
	s.Env.StripeAppClient().Calls = nil

	// When uninstalling through the app service, billing vetoes the operation.
	err = s.Env.App().UninstallApp(ctx, testApp.GetID())
	require.True(t, models.IsGenericConflictError(err), "uninstalling an app in use must return conflict error")

	// Then no provider resource is removed and the app remains installed.
	s.Env.StripeAppClient().AssertNotCalled(t, "DeleteWebhook", mock.Anything)
	installedApp, err := s.Env.App().GetApp(ctx, testApp.GetID())
	require.NoError(t, err, "get after rejected uninstall must not return error")
	require.Equal(t, testApp.GetID(), installedApp.GetID())
}

// TestCustomerData tests stripe app behavior when adding customer data
func (s *AppHandlerTestSuite) TestCustomerData(ctx context.Context, t *testing.T) {
	s.setupNamespace(t)

	testApp, customer, customerData, err := s.Env.Fixture().setupAppWithCustomer(ctx, s.namespace)
	require.NoError(t, err, "setup fixture must not return error")

	// Get customer data
	getCustomerData, err := testApp.GetCustomerData(ctx, app.GetAppInstanceCustomerDataInput{
		CustomerID: customer.GetID(),
	})

	require.NoError(t, err, "Get customer data must not return error")
	require.Equal(t, appstripe.CustomerData{
		StripeCustomerID: customerData.StripeCustomerID,
	}, getCustomerData, "Customer data must match")

	// List customer data should return the customer data
	listCustomerData, err := s.Env.App().ListCustomerData(ctx, app.ListCustomerInput{
		Page: pagination.Page{
			PageSize:   10,
			PageNumber: 1,
		},
		CustomerID: customer.GetID(),
	})

	require.NoError(t, err, "List customer data must not return error")
	require.Equal(t, 1, len(listCustomerData.Items), "List customer data must return one item")
	require.Equal(t, testApp.GetID(), listCustomerData.Items[0].App.GetID(), "App ID must match")

	// Update customer data
	newStripeCustomerID := "cus_456"
	newStripePaymentMethodID := "pm_456"

	s.Env.StripeAppClient().
		On("GetCustomer", newStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: newStripeCustomerID,
		}, nil)

	s.Env.StripeAppClient().
		On("GetPaymentMethod", newStripePaymentMethodID).
		Return(stripeclient.StripePaymentMethod{
			ID:               newStripePaymentMethodID,
			StripeCustomerID: &newStripeCustomerID,
			Name:             "ACME Inc.",
			Email:            "acme@example.com",
		}, nil)

	defer s.Env.StripeAppClient().Restore()

	err = testApp.UpsertCustomerData(ctx, app.UpsertAppInstanceCustomerDataInput{
		CustomerID: customer.GetID(),
		Data: appstripe.CustomerData{
			StripeCustomerID:             newStripeCustomerID,
			StripeDefaultPaymentMethodID: &newStripePaymentMethodID,
		},
	})

	require.NoError(t, err, "Update customer data must not return error")

	// Get customer data
	getCustomerData, err = testApp.GetCustomerData(ctx, app.GetAppInstanceCustomerDataInput{
		CustomerID: customer.GetID(),
	})

	require.NoError(t, err, "Get customer data must not return error")
	require.Equal(t, appstripe.CustomerData{
		StripeCustomerID:             newStripeCustomerID,
		StripeDefaultPaymentMethodID: &newStripePaymentMethodID,
	}, getCustomerData, "Customer data must match")

	// Update customer data with non existing stripe customer should return error
	nonExistingStripeCustomerID := "cus_789"

	s.Env.StripeAppClient().
		On("GetCustomer", nonExistingStripeCustomerID).
		Return(stripeclient.StripeCustomer{}, stripeclient.NewStripeCustomerNotFoundError(nonExistingStripeCustomerID))

	defer s.Env.StripeAppClient().Restore()

	err = testApp.UpsertCustomerData(ctx, app.UpsertAppInstanceCustomerDataInput{
		CustomerID: customer.GetID(),
		Data: appstripe.CustomerData{
			StripeCustomerID: nonExistingStripeCustomerID,
		},
	})

	require.True(t, app.IsAppCustomerPreConditionError(err), "Update customer data must return app customer pre condition error")

	// Updated customer data with non existing payment method should return error
	nonExistingStripePaymentMethodID := "pm_789"

	s.Env.StripeAppClient().Restore()

	s.Env.StripeAppClient().
		On("GetCustomer", newStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: newStripeCustomerID,
		}, nil)

	s.Env.StripeAppClient().
		On("GetPaymentMethod", nonExistingStripePaymentMethodID).
		Return(stripeclient.StripePaymentMethod{}, stripeclient.NewStripePaymentMethodNotFoundError(nonExistingStripePaymentMethodID))

	defer s.Env.StripeAppClient().Restore()

	err = testApp.UpsertCustomerData(ctx, app.UpsertAppInstanceCustomerDataInput{
		CustomerID: customer.GetID(),
		Data: appstripe.CustomerData{
			StripeCustomerID:             newStripeCustomerID,
			StripeDefaultPaymentMethodID: &nonExistingStripePaymentMethodID,
		},
	})

	require.True(t, app.IsAppProviderPreConditionError(err), "Update customer data must return app provider pre condition error")

	// Updated customer data with payment method that does not belong to the customer should return errors
	s.Env.StripeAppClient().Restore()

	s.Env.StripeAppClient().
		On("GetCustomer", newStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: newStripeCustomerID,
		}, nil)

	s.Env.StripeAppClient().
		On("GetPaymentMethod", newStripePaymentMethodID).
		Return(stripeclient.StripePaymentMethod{
			ID:               newStripePaymentMethodID,
			StripeCustomerID: lo.ToPtr("cus_different"),
			Name:             "ACME Inc.",
		}, nil)

	defer s.Env.StripeAppClient().Restore()

	err = testApp.UpsertCustomerData(ctx, app.UpsertAppInstanceCustomerDataInput{
		CustomerID: customer.GetID(),
		Data: appstripe.CustomerData{
			StripeCustomerID:             newStripeCustomerID,
			StripeDefaultPaymentMethodID: &newStripePaymentMethodID,
		},
	})

	require.True(t, app.IsAppProviderPreConditionError(err), "Update customer data must return app provider pre condition error")

	// Updated customer data must match
	getCustomerData, err = testApp.GetCustomerData(ctx, app.GetAppInstanceCustomerDataInput{
		CustomerID: customer.GetID(),
	})

	require.NoError(t, err, "Get customer data must not return error")
	require.Equal(t, appstripe.CustomerData{
		StripeCustomerID:             "cus_456",
		StripeDefaultPaymentMethodID: &newStripePaymentMethodID,
	}, getCustomerData, "Customer data must match")

	// Delete customer data
	err = testApp.DeleteCustomerData(ctx, app.DeleteAppInstanceCustomerDataInput{
		CustomerID: customer.GetID(),
	})

	require.NoError(t, err, "Delete customer data must not return error")

	// List customer data should return no customer data
	listCustomerData, err = s.Env.App().ListCustomerData(ctx, app.ListCustomerInput{
		Page: pagination.Page{
			PageSize:   10,
			PageNumber: 1,
		},
		CustomerID: customer.GetID(),
	})

	require.NoError(t, err, "List customer data must not return error")
	require.Equal(t, 0, len(listCustomerData.Items), "List customer data must return no item")

	// Get customer data should return 404
	_, err = testApp.GetCustomerData(ctx, app.GetAppInstanceCustomerDataInput{
		CustomerID: customer.GetID(),
	})

	require.True(t, app.IsAppCustomerPreConditionError(err), "Get customer data must return app customer pre condition error")

	// Restore customer data
	s.Env.StripeAppClient().
		On("GetCustomer", customerData.StripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: customerData.StripeCustomerID,
		}, nil)

	defer s.Env.StripeAppClient().Restore()

	err = testApp.UpsertCustomerData(ctx, app.UpsertAppInstanceCustomerDataInput{
		CustomerID: customer.GetID(),
		Data: appstripe.CustomerData{
			StripeCustomerID: customerData.StripeCustomerID,
		},
	})

	require.NoError(t, err, "Restore customer data must not return error")

	// List customer data should return the restores customer data
	listCustomerData, err = s.Env.App().ListCustomerData(ctx, app.ListCustomerInput{
		Page: pagination.Page{
			PageSize:   10,
			PageNumber: 1,
		},
		CustomerID: customer.GetID(),
	})

	require.NoError(t, err, "List customer data must not return error")
	require.Equal(t, 1, len(listCustomerData.Items), "List customer data must return one item")
	require.Equal(t, testApp.GetID(), listCustomerData.Items[0].App.GetID(), "App ID must match")
}

func stripeBillingProfileInput(t *testing.T, namespace string, appID app.AppID) billing.CreateProfileInput {
	t.Helper()

	return billing.CreateProfileInput{
		Namespace: namespace,
		Default:   true,
		Name:      "Awesome Default Profile",
		Metadata: map[string]string{
			"key": "value",
		},
		WorkflowConfig: billing.WorkflowConfig{
			Collection: billing.CollectionConfig{
				Alignment: billing.AlignmentKindSubscription,
				Interval:  datetime.MustParseDuration(t, "PT30M"),
			},
			Invoicing: billing.InvoicingConfig{
				AutoAdvance:                  true,
				DraftPeriod:                  datetime.MustParseDuration(t, "PT1H"),
				DueAfter:                     datetime.MustParseDuration(t, "PT24H"),
				SubscriptionEndProrationMode: billing.SubscriptionEndProrationModeBillActualPeriod,
			},
			Payment: billing.PaymentConfig{
				CollectionMethod: billing.CollectionMethodChargeAutomatically,
			},
			Tax: billing.WorkflowTaxConfig{
				Enabled:  true,
				Enforced: false,
			},
		},
		Supplier: billing.SupplierContact{
			Name: "Awesome Supplier",
			Address: models.Address{
				Country:     lo.ToPtr(models.CountryCode("US")),
				PostalCode:  lo.ToPtr("12345"),
				City:        lo.ToPtr("City"),
				State:       lo.ToPtr("State"),
				Line1:       lo.ToPtr("Line 1"),
				Line2:       lo.ToPtr("Line 2"),
				PhoneNumber: lo.ToPtr("1234567890"),
			},
		},
		Apps: billing.CreateProfileAppsInput{
			Invoicing: appID,
			Payment:   appID,
			Tax:       appID,
		},
	}
}

// TestCustomerValidate tests stripe app behavior when validating a customer
func (s *AppHandlerTestSuite) TestCustomerValidate(ctx context.Context, t *testing.T) {
	// Create test app
	testApp, testCustomer, _, err := s.Env.Fixture().setupAppWithCustomer(ctx, s.namespace)
	require.NoError(t, err, "setup fixture must not return error")

	// Create default billing profile
	billingProfile, err := s.Env.Billing().CreateProfile(ctx, stripeBillingProfileInput(t, s.namespace, testApp.GetID()))
	require.NoError(t, err, "Create billing profile must not return error")

	// Create customer without stripe data
	customerWithoutStripeDataKey := "test-customer-without-stripe"
	customerWithoutStripeData, err := s.Env.Customer().CreateCustomer(ctx, customer.CreateCustomerInput{
		Namespace: s.namespace,
		CustomerMutate: customer.CustomerMutate{
			Name: "Test Customer Without Stripe",
			Key:  &customerWithoutStripeDataKey,
		},
	})

	require.NoError(t, err, "Create customer must not return error")
	require.NotNil(t, customerWithoutStripeData, "Create customer must return customer")

	// Get App
	getApp, err := s.Env.App().GetApp(ctx, testApp.GetID())

	require.NoError(t, err, "Get app must not return error")

	// App should implement Customer App
	customerApp, err := customerapp.AsCustomerApp(getApp)

	require.NoError(t, err, "Get app must not return error")

	// Mocks
	s.Env.StripeAppClient().
		On("GetCustomer", defaultStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID:    "pm_123",
				Name:  "ACME Inc.",
				Email: "acme@test.com",
				BillingAddress: &models.Address{
					City:       lo.ToPtr("San Francisco"),
					PostalCode: lo.ToPtr("94103"),
					State:      lo.ToPtr("CA"),
					Country:    lo.ToPtr(models.CountryCode("US")),
					Line1:      lo.ToPtr("123 Market St"),
				},
			},
		}, nil)

	// TODO: do not share env between tests
	defer s.Env.StripeAppClient().Restore()

	// App should validate the customer
	err = customerApp.ValidateCustomer(ctx, testCustomer, []app.CapabilityType{
		app.CapabilityTypeCalculateTax,
		app.CapabilityTypeInvoiceCustomers,
		app.CapabilityTypeCollectPayments,
	})
	require.NoError(t, err, "Validate customer must not return error")

	// Validate a configured payment method that no longer exists in Stripe
	customerWithMissingPaymentMethod, err := s.Env.Fixture().setupCustomer(ctx, s.namespace)
	require.NoError(t, err, "setup customer must not return error")

	stripeCustomerWithMissingPaymentMethodID := "cus_missing_pm"
	missingPaymentMethodID := "pm_missing"
	s.Env.StripeAppClient().Restore()
	s.Env.StripeAppClient().
		On("GetCustomer", stripeCustomerWithMissingPaymentMethodID).
		Once().
		Return(stripeclient.StripeCustomer{StripeCustomerID: stripeCustomerWithMissingPaymentMethodID}, nil)
	s.Env.StripeAppClient().
		On("GetPaymentMethod", missingPaymentMethodID).
		Once().
		Return(stripeclient.StripePaymentMethod{
			ID:               missingPaymentMethodID,
			StripeCustomerID: lo.ToPtr(stripeCustomerWithMissingPaymentMethodID),
		}, nil)

	err = testApp.UpsertCustomerData(ctx, app.UpsertAppInstanceCustomerDataInput{
		CustomerID: customerWithMissingPaymentMethod.GetID(),
		Data: appstripe.CustomerData{
			StripeCustomerID:             stripeCustomerWithMissingPaymentMethodID,
			StripeDefaultPaymentMethodID: lo.ToPtr(missingPaymentMethodID),
		},
	})
	require.NoError(t, err, "Upsert customer data must not return error")

	var missingPaymentMethodErr error = stripeclient.NewStripePaymentMethodNotFoundError(missingPaymentMethodID)
	s.Env.StripeAppClient().Restore()
	s.Env.StripeAppClient().
		On("GetCustomer", stripeCustomerWithMissingPaymentMethodID).
		Once().
		Return(stripeclient.StripeCustomer{StripeCustomerID: stripeCustomerWithMissingPaymentMethodID}, nil)
	s.Env.StripeAppClient().
		On("GetPaymentMethod", missingPaymentMethodID).
		Once().
		Return(
			stripeclient.StripePaymentMethod{},
			fmt.Errorf("getting payment method: %w", missingPaymentMethodErr),
		)

	err = customerApp.ValidateCustomer(ctx, customerWithMissingPaymentMethod, []app.CapabilityType{app.CapabilityTypeCollectPayments})
	require.True(t, app.IsAppCustomerPreConditionError(err))
	require.ErrorContains(t, err, "default payment method pm_missing not found")

	// Validate the customer with an invalid capability
	err = customerApp.ValidateCustomer(ctx, testCustomer, []app.CapabilityType{app.CapabilityTypeReportEvents})
	require.ErrorContains(t, err, "capability reportEvents is not supported", "Validate customer must return error")

	// Validate the customer without stripe data
	err = customerApp.ValidateCustomer(ctx, customerWithoutStripeData, []app.CapabilityType{app.CapabilityTypeCalculateTax})
	require.ErrorContains(t, err, "customer has no data", "Validate customer must return error")

	// Validate the customer without payment method should return error with auto collect payments

	// Return a Stripe customer without payment method
	s.Env.StripeAppClient().Restore()
	s.Env.StripeAppClient().
		On("GetCustomer", defaultStripeCustomerID).
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			Email:            lo.ToPtr("test@example.com"),
			// No payment method
		}, nil)

	err = customerApp.ValidateCustomer(ctx, testCustomer, []app.CapabilityType{app.CapabilityTypeCollectPayments})
	require.ErrorContains(t, err, "stripe customer must have a default payment method", "Validate customer must return error")

	// Validate the customer without payment method should not return error with send invoice collection method

	// Update billing profile to collection method send invoice
	baseProfile := billingProfile.BaseProfile
	baseProfile.WorkflowConfig.Payment.CollectionMethod = billing.CollectionMethodSendInvoice
	baseProfile.AppReferences = nil // cannot be updated

	_, err = s.Env.Billing().UpdateProfile(ctx, billing.UpdateProfileInput(baseProfile))
	require.NoError(t, err, "Update profile must not return error")

	err = customerApp.ValidateCustomer(ctx, testCustomer, []app.CapabilityType{app.CapabilityTypeCollectPayments})
	require.NoError(t, err, "Validate customer must not return error")

	// Validate the customer without email should return error with send invoice collection method
	s.Env.StripeAppClient().Restore()
	s.Env.StripeAppClient().
		On("GetCustomer", defaultStripeCustomerID).
		Once().
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			// No email
			// No payment method
		}, nil)

	err = customerApp.ValidateCustomer(ctx, testCustomer, []app.CapabilityType{app.CapabilityTypeCollectPayments})
	require.ErrorContains(t, err, "stripe customer missing email", "Validate customer must return error")

	// Validate tax
	baseProfile = billingProfile.BaseProfile
	baseProfile.WorkflowConfig.Payment.CollectionMethod = billing.CollectionMethodChargeAutomatically
	baseProfile.WorkflowConfig.Tax.Enabled = true
	baseProfile.WorkflowConfig.Tax.Enforced = true
	baseProfile.AppReferences = nil // cannot be updated

	_, err = s.Env.Billing().UpdateProfile(ctx, billing.UpdateProfileInput(baseProfile))
	require.NoError(t, err, "Update profile must not return error")

	// Should not return error with automatic tax supported
	s.Env.StripeAppClient().Restore()
	s.Env.StripeAppClient().
		On("GetCustomer", defaultStripeCustomerID).
		Once().
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			Email:            lo.ToPtr("test@example.com"),
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID:    "pm_123",
				Name:  "ACME Inc.",
				Email: "acme@test.com",
				BillingAddress: &models.Address{
					City:       lo.ToPtr("San Francisco"),
					PostalCode: lo.ToPtr("94103"),
					State:      lo.ToPtr("CA"),
					Country:    lo.ToPtr(models.CountryCode("US")),
					Line1:      lo.ToPtr("123 Market St"),
				},
			},
			Tax: &stripeclient.StripeCustomerTax{
				AutomaticTax: stripeclient.StripeCustomerAutomaticTaxSupported,
			},
		}, nil)

	err = customerApp.ValidateCustomer(ctx, testCustomer, []app.CapabilityType{app.CapabilityTypeCollectPayments, app.CapabilityTypeCalculateTax})
	require.NoError(t, err, "Validate customer must not return error")

	// Should return error with automatic tax not supported
	s.Env.StripeAppClient().Restore()
	s.Env.StripeAppClient().
		On("GetCustomer", defaultStripeCustomerID).
		Once().
		Return(stripeclient.StripeCustomer{
			StripeCustomerID: defaultStripeCustomerID,
			Email:            lo.ToPtr("test@example.com"),
			DefaultPaymentMethod: &stripeclient.StripePaymentMethod{
				ID:    "pm_123",
				Name:  "ACME Inc.",
				Email: "acme@test.com",
				BillingAddress: &models.Address{
					City:       lo.ToPtr("San Francisco"),
					PostalCode: lo.ToPtr("94103"),
					State:      lo.ToPtr("CA"),
					Country:    lo.ToPtr(models.CountryCode("US")),
					Line1:      lo.ToPtr("123 Market St"),
				},
			},
			Tax: &stripeclient.StripeCustomerTax{
				AutomaticTax: stripeclient.StripeCustomerAutomaticTaxUnrecognizedLocation,
			},
		}, nil)

	err = customerApp.ValidateCustomer(ctx, testCustomer, []app.CapabilityType{app.CapabilityTypeCollectPayments, app.CapabilityTypeCalculateTax})
	require.ErrorContains(t, err, "stripe tax: the customer cus_123 location couldn't be determined for stripe app", "Validate customer must return error")
}

// TestCreateCheckoutSession tests stripe app behavior when creating a new checkout session
func (s *AppHandlerTestSuite) TestCreateCheckoutSession(ctx context.Context, t *testing.T) {
	testApp, testCustomer, _, err := s.Env.Fixture().setupAppWithCustomer(ctx, s.namespace)
	require.NoError(t, err, "setup fixture must not return error")

	// Create checkout session
	appID := testApp.GetID()
	customerID := testCustomer.GetID()

	// Mocks
	s.Env.StripeAppClient().
		On("CreateCheckoutSession", stripeclient.CreateCheckoutSessionInput{
			AppID:            appID,
			CustomerID:       customerID,
			StripeCustomerID: defaultStripeCustomerID,
			Options:          apiv1models.CreateStripeCheckoutSessionRequestOptions{},
		}).
		Return(stripeclient.StripeCheckoutSession{
			SessionID:     "cs_123",
			SetupIntentID: "seti_123",
			Mode:          stripe.CheckoutSessionModeSetup,
			URL:           lo.ToPtr("https://checkout.stripe.com/cs_123/test"),
		}, nil)

	// TODO: do not share env between tests
	defer s.Env.StripeAppClient().Restore()

	checkoutSession, err := s.Env.AppStripe().CreateCheckoutSession(ctx, appstripe.CreateCheckoutSessionInput{
		Namespace:  s.namespace,
		AppID:      appID,
		CustomerID: &customerID,
		Options:    apiv1models.CreateStripeCheckoutSessionRequestOptions{},
	})

	require.NoError(t, err, "Create checkout session must not return error")

	require.Equal(t, appstripe.CreateCheckoutSessionOutput{
		AppID:            appID,
		CustomerID:       testCustomer.GetID(),
		StripeCustomerID: defaultStripeCustomerID,
		StripeCheckoutSession: stripeclient.StripeCheckoutSession{
			SessionID:     "cs_123",
			SetupIntentID: "seti_123",
			Mode:          stripe.CheckoutSessionModeSetup,
			URL:           lo.ToPtr("https://checkout.stripe.com/cs_123/test"),
		},
	}, checkoutSession, "Create checkout session must match")

	// Test app 404 error
	appIdNotFound := app.AppID{
		Namespace: s.namespace,
		ID:        "not_found",
	}

	_, err = s.Env.AppStripe().CreateCheckoutSession(ctx, appstripe.CreateCheckoutSessionInput{
		Namespace:  s.namespace,
		AppID:      appIdNotFound,
		CustomerID: &customerID,
		Options:    apiv1models.CreateStripeCheckoutSessionRequestOptions{},
	})

	require.True(t, app.IsAppNotFoundError(err), "Create checkout session must return app not found error")

	// Test customer 404 error
	customerIdNotFound := customer.CustomerID{
		Namespace: s.namespace,
		ID:        "not_found",
	}

	_, err = s.Env.AppStripe().CreateCheckoutSession(ctx, appstripe.CreateCheckoutSessionInput{
		Namespace:  s.namespace,
		AppID:      appID,
		CustomerID: &customerIdNotFound,
		Options:    apiv1models.CreateStripeCheckoutSessionRequestOptions{},
	})

	require.True(t, models.IsGenericNotFoundError(err), "Create checkout session must return customer not found error")

	// Test if we pass down customer currency if set
	s.Env.StripeAppClient().Restore()

	s.Env.StripeAppClient().
		On("CreateCheckoutSession", stripeclient.CreateCheckoutSessionInput{
			AppID:            appID,
			CustomerID:       customerID,
			StripeCustomerID: defaultStripeCustomerID,
			Options: apiv1models.CreateStripeCheckoutSessionRequestOptions{
				Currency: lo.ToPtr("usd"),
			},
		}).
		Return(stripeclient.StripeCheckoutSession{
			SessionID:     "cs_123",
			SetupIntentID: "seti_123",
			Mode:          stripe.CheckoutSessionModeSetup,
			URL:           lo.ToPtr("https://checkout.stripe.com/cs_123/test"),
		}, nil)

	// TODO: do not share env between tests
	defer s.Env.StripeAppClient().Restore()

	_, err = s.Env.Customer().UpdateCustomer(ctx, customer.UpdateCustomerInput{
		CustomerID: testCustomer.GetID(),
		CustomerMutate: customer.CustomerMutate{
			Name:             testCustomer.Name,
			Key:              testCustomer.Key,
			UsageAttribution: testCustomer.UsageAttribution,
			Currency:         lo.ToPtr(currencyx.Code("USD")),
		},
	})
	require.NoError(t, err, "Update customer must not return error")

	_, err = s.Env.AppStripe().CreateCheckoutSession(ctx, appstripe.CreateCheckoutSessionInput{
		Namespace:  s.namespace,
		AppID:      appID,
		CustomerID: &customerID,
	})
	require.NoError(t, err, "Create checkout session must not return error")
}

// TestCreatePortalSession tests stripe app behavior when creating a new checkout session
func (s *AppHandlerTestSuite) TestCreatePortalSession(ctx context.Context, t *testing.T) {
	testApp, testCustomer, _, err := s.Env.Fixture().setupAppWithCustomer(ctx, s.namespace)
	require.NoError(t, err, "setup fixture must not return error")

	// Create portal session
	appID := testApp.GetID()
	customerID := testCustomer.GetID()
	createdAt := time.Now()

	// Mocks
	s.Env.StripeAppClient().
		On("CreatePortalSession", stripeclient.CreatePortalSessionInput{
			StripeCustomerID: defaultStripeCustomerID,
			ReturnURL:        lo.ToPtr("https://openmeter.io"),
		}).
		Return(stripeclient.PortalSession{
			ID:               "ps_123",
			StripeCustomerID: defaultStripeCustomerID,
			Livemode:         true,
			Locale:           "en",
			ReturnURL:        "https://openmeter.io",
			URL:              "https://portal.stripe.com/ps_123",
			CreatedAt:        createdAt,
		}, nil)

	// TODO: do not share env between tests
	defer s.Env.StripeAppClient().Restore()

	portalSession, err := s.Env.AppStripe().CreatePortalSession(ctx, appstripe.CreateStripePortalSessionInput{
		AppID:      appID,
		CustomerID: customerID,
		ReturnURL:  lo.ToPtr("https://openmeter.io"),
	})

	require.NoError(t, err, "Create portal session must not return error")

	require.Equal(t, appstripe.StripePortalSession{
		ID:               "ps_123",
		StripeCustomerID: defaultStripeCustomerID,
		Livemode:         true,
		Locale:           "en",
		ReturnURL:        "https://openmeter.io",
		URL:              "https://portal.stripe.com/ps_123",
		CreatedAt:        createdAt,
	}, portalSession, "Create portal session must match")

	// Test app 404 error
	appIdNotFound := app.AppID{
		Namespace: s.namespace,
		ID:        "not_found",
	}

	_, err = s.Env.AppStripe().CreatePortalSession(ctx, appstripe.CreateStripePortalSessionInput{
		AppID:      appIdNotFound,
		CustomerID: customerID,
	})

	require.True(t, app.IsAppNotFoundError(err), "Create portal session must return app not found error")
}

func (s *AppHandlerTestSuite) TestGetWebhookSecret(ctx context.Context, t *testing.T) {
	s.setupNamespace(t)

	// Given a Stripe app whose webhook secret is stored through the regular secret service.
	testApp, err := s.Env.Fixture().setupApp(ctx, s.namespace)
	require.NoError(t, err, "setup fixture must not return error")

	secretID := secretentity.NewSecretID(testApp.GetID(), "whsec_123", appstripe.WebhookSecretKey, secretentity.InitialSecretGeneration)
	expected := secretentity.Secret{
		SecretID: secretID,
		Value:    "whsec_cached",
	}

	s.Env.WebhookSecret().EnableMock()
	defer s.Env.WebhookSecret().DisableMock()

	s.Env.WebhookSecret().
		On("GetAppSecret", secretID).
		Return(expected, nil).
		Once()

	// When the webhook signing secret is resolved.
	actual, err := s.Env.AppStripe().GetWebhookSecret(ctx, appstripe.GetWebhookSecretInput{
		AppID: testApp.GetID().ID,
	})

	// Then the dedicated webhook secret service supplies it instead of the regular service.
	require.NoError(t, err)
	require.Equal(t, expected, actual)
	s.Env.WebhookSecret().AssertExpectations(t)
	s.Env.Secret().AssertNotCalled(t, "GetAppSecret", secretID)
}

// TestUpdateAPIKey tests stripe app behavior when updating the API key
func (s *AppHandlerTestSuite) TestUpdateAPIKey(ctx context.Context, t *testing.T) {
	testApp, err := s.Env.Fixture().setupApp(ctx, s.namespace)
	require.NoError(t, err, "setup fixture must not return error")

	// Get stripe app
	stripeApp, err := s.Env.AppStripe().GetStripeAppData(ctx, appstripe.GetStripeAppDataInput{AppID: testApp.GetID()})
	require.NoError(t, err, "Get stripe app data must not return error")

	newAPIKey := "sk_test_abcde"

	// Should not allow to update test mode app with livemode key
	err = s.Env.AppStripe().UpdateAPIKey(ctx, appstripe.UpdateAPIKeyInput{
		AppID:  testApp.GetID(),
		APIKey: newAPIKey,
	})

	require.Error(t, err, "Update API key must return error")
	require.Equal(t, err.Error(), "validation error: new stripe api key is in test mode but the app is in live mode")

	// Mock the secret service
	s.Env.Secret().EnableMock()
	defer s.Env.Secret().DisableMock()

	newAPIKey = "sk_live_abcde"

	s.Env.StripeAppClient().
		On("GetAccount").
		Return(stripeclient.StripeAccount{
			StripeAccountID: stripeApp.StripeAccountID,
		}, nil)

	s.Env.Secret().
		On("GetAppSecret", secretentity.GetAppSecretInput{
			AppID: testApp.GetID(),
			Key:   appstripe.APIKeySecretKey,
		}).
		Return(stripeApp.APIKey, nil)

	s.Env.Secret().
		On("UpdateAppSecret", secretentity.UpdateAppSecretInput{
			AppID:    testApp.GetID(),
			SecretID: stripeApp.APIKey,
			Key:      appstripe.APIKeySecretKey,
			Value:    newAPIKey,
		}).
		Return(nil)

	// Update app status to unauthorized so we can check
	// if it is updated to ready after updating the API key.
	err = s.Env.App().UpdateAppStatus(ctx, app.UpdateAppStatusInput{
		ID:     testApp.GetID(),
		Status: app.AppStatusUnauthorized,
	})
	require.NoError(t, err, "Update app status must not return error")

	// Should allow to update test mode app with test mode key
	err = s.Env.AppStripe().UpdateAPIKey(ctx, appstripe.UpdateAPIKeyInput{
		AppID:  testApp.GetID(),
		APIKey: newAPIKey,
	})
	require.NoError(t, err, "Update API key must not return error")

	// Get stripe app
	testApp, err = s.Env.App().GetApp(ctx, testApp.GetID())

	require.NoError(t, err, "Get app must not return error")
	require.Equal(t, testApp.GetStatus(), app.AppStatusReady, "App status must be ready")

	// The mocked store keeps the secret ID, like a store that overwrites the secret in place.
	// The generation is then the only part of the reference that tells the key was rotated.
	updatedStripeApp, err := s.Env.AppStripe().GetStripeAppData(ctx, appstripe.GetStripeAppDataInput{AppID: testApp.GetID()})
	require.NoError(t, err, "Get stripe app data must not return error")
	require.Equal(t, stripeApp.APIKey.ID, updatedStripeApp.APIKey.ID)
	require.Equal(t, secretentity.InitialSecretGeneration, stripeApp.APIKey.Generation)
	require.Equal(t, secretentity.InitialSecretGeneration+1, updatedStripeApp.APIKey.Generation)
	require.Equal(t, "sk_live_***cde", updatedStripeApp.MaskedAPIKey, "masked API key must follow the rotation even when the secret ID is unchanged")
	require.Equal(t, updatedStripeApp.APIKey.Generation, updatedStripeApp.WebhookSecret.Generation, "webhook secret shares the API key generation")
}

// TestExecuteAction tests the reconcile_webhook_events action lifecycle on a stripe app
func (s *AppHandlerTestSuite) TestExecuteAction(ctx context.Context, t *testing.T) {
	testApp, err := s.Env.Fixture().setupApp(ctx, s.namespace)
	require.NoError(t, err, "setup fixture must not return error")

	defer s.Env.StripeAppClient().Restore()

	reconcile := app.ExecuteAppActionInput{
		AppID: testApp.GetID(),
		Type:  appstripe.AppActionTypeReconcileWebhookEvents,
	}

	// given a freshly installed app on the latest schema version
	// when the reconcile action is executed
	// then it is rejected without touching Stripe
	_, err = s.Env.App().ExecuteAppAction(ctx, reconcile)
	require.ErrorAs(t, err, new(*app.AppActionUnsupportedError))
	s.Env.StripeAppClient().AssertNotCalled(t, "UpdateWebhook", mock.Anything)

	// given an app registered with an older webhook event set
	err = s.Env.AppStripe().UpdateWebhookSchemaVersion(ctx, appstripe.UpdateWebhookSchemaVersionInput{
		AppID:                testApp.GetID(),
		WebhookSchemaVersion: 1,
	})
	require.NoError(t, err, "Update webhook schema version must not return error")

	testApp, err = s.Env.App().GetApp(ctx, testApp.GetID())
	require.NoError(t, err, "Get app must not return error")
	require.Equal(t, []app.AppAction{{
		Type:        appstripe.AppActionTypeReconcileWebhookEvents,
		Description: "The Stripe webhook endpoint is registered with an outdated event set. Reconcile the webhook to receive all supported events.",
	}}, testApp.Actions())

	stripeApp, err := s.Env.AppStripe().GetStripeAppData(ctx, appstripe.GetStripeAppDataInput{AppID: testApp.GetID()})
	require.NoError(t, err, "Get stripe app data must not return error")

	s.Env.StripeAppClient().
		On("UpdateWebhook", stripeclient.UpdateWebhookInput{
			AppID:           testApp.GetID(),
			StripeWebhookID: stripeApp.StripeWebhookID,
			EnabledEvents:   stripeclient.WebhookEnabledEvents,
		}).
		Return(nil)

	// when the reconcile action is executed
	// then the endpoint is re-registered and the action is no longer reported
	testApp, err = s.Env.App().ExecuteAppAction(ctx, reconcile)
	require.NoError(t, err, "Execute app action must not return error")
	require.Empty(t, testApp.Actions())

	stripeApp, err = s.Env.AppStripe().GetStripeAppData(ctx, appstripe.GetStripeAppDataInput{AppID: testApp.GetID()})
	require.NoError(t, err, "Get stripe app data must not return error")
	require.Equal(t, appstripe.LatestWebhookSchemaVersion, stripeApp.WebhookSchemaVersion)

	s.Env.StripeAppClient().AssertExpectations(t)
}
