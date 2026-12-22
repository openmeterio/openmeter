package notification

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNotification(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	namespace := NewTestNamespace(t)

	env, err := NewTestEnv(t, namespace)
	require.NoError(t, err, "NotificationTestEnv() failed")
	t.Cleanup(func() {
		if env != nil {
			if err := env.Close(); err != nil {
				t.Errorf("failed to close environment: %v", err)
			}
		}
	})

	require.NotNil(t, env.Notification())
	require.NotNil(t, env.NotificationRepo())
	require.NotNil(t, env.Feature())

	// Test suite for testing integration with webhook provider (Svix)
	t.Run("Webhook", func(t *testing.T) {
		testSuite := WebhookTestSuite{
			Env: env,
		}

		testSuite.Setup(ctx, t)

		t.Run("CreateWebhook", func(t *testing.T) {
			testSuite.TestCreateWebhook(ctx, t)
		})

		t.Run("UpdateWebhook", func(t *testing.T) {
			testSuite.TestUpdateWebhook(ctx, t)
		})

		t.Run("DeleteWebhook", func(t *testing.T) {
			testSuite.TestDeleteWebhook(ctx, t)
		})

		t.Run("GetWebhook", func(t *testing.T) {
			testSuite.TestGetWebhook(ctx, t)
		})

		t.Run("ListWebhook", func(t *testing.T) {
			testSuite.TestListWebhook(ctx, t)
		})
	})

	// Test suite covering notification channels
	t.Run("Channel", func(t *testing.T) {
		testSuite := ChannelTestSuite{
			Env: env,
		}

		t.Run("Create", func(t *testing.T) {
			testSuite.TestCreate(ctx, t)
		})

		t.Run("List", func(t *testing.T) {
			testSuite.TestList(ctx, t)
		})

		t.Run("Update", func(t *testing.T) {
			testSuite.TestUpdate(ctx, t)
		})

		t.Run("Delete", func(t *testing.T) {
			testSuite.TestDelete(ctx, t)
		})

		t.Run("Get", func(t *testing.T) {
			testSuite.TestGet(ctx, t)
		})
	})

	// Test suite covering notification rules
	t.Run("Rule", func(t *testing.T) {
		testSuite := RuleTestSuite{
			Env: env,
		}

		testSuite.Setup(ctx, t)

		t.Run("UpdateKeepsAnnotations", func(t *testing.T) {
			testSuite.TestUpdateKeepsAnnotations(ctx, t)
		})

		t.Run("Create", func(t *testing.T) {
			testSuite.TestCreate(ctx, t)
		})

		t.Run("List", func(t *testing.T) {
			testSuite.TestList(ctx, t)
		})

		t.Run("Update", func(t *testing.T) {
			testSuite.TestUpdate(ctx, t)
		})

		t.Run("Delete", func(t *testing.T) {
			testSuite.TestDelete(ctx, t)
		})

		t.Run("Get", func(t *testing.T) {
			testSuite.TestGet(ctx, t)
		})

		t.Run("CreateView", func(t *testing.T) {
			testSuite.TestCreateView(ctx, t)
		})
	})

	// Test suite covering notification events
	t.Run("Event", func(t *testing.T) {
		testSuite := EventTestSuite{
			Env: env,
		}

		testSuite.Setup(ctx, t)

		t.Run("CreateEvent", func(t *testing.T) {
			testSuite.TestCreateEvent(ctx, t)
		})

		t.Run("GetEvent", func(t *testing.T) {
			testSuite.TestGetEvent(ctx, t)
		})

		t.Run("ListEvents", func(t *testing.T) {
			testSuite.TestListEvents(ctx, t)
		})

		t.Run("TestListDeliveryStatus", func(t *testing.T) {
			testSuite.TestListDeliveryStatus(ctx, t)
		})

		t.Run("TestUpdateDeliveryStatus", func(t *testing.T) {
			testSuite.TestUpdateDeliveryStatus(ctx, t)
		})
	})

	// Test suite covering how the legacy event payloads read through the v3 API
	t.Run("LegacyEventV3", func(t *testing.T) {
		testSuite := LegacyEventV3TestSuite{
			Env: env,
		}

		testSuite.Setup(ctx, t)

		t.Run("TestBalanceThresholdAndReset", func(t *testing.T) {
			testSuite.TestBalanceThresholdAndReset(ctx, t)
		})

		t.Run("TestInvoiceCreated", func(t *testing.T) {
			testSuite.TestInvoiceCreated(ctx, t)
		})
	})

	// Test suite for repo methods
	t.Run("Repository", func(t *testing.T) {
		testSuite := RepositoryTestSuite{
			Env: env,
		}

		testSuite.Setup(ctx, t)

		t.Run("TestFilterEventByFeature", func(t *testing.T) {
			testSuite.TestFilterEventByFeature(t)
		})

		t.Run("TestFilterEventBySubject", func(t *testing.T) {
			testSuite.TestFilterEventBySubject(t)
		})
	})

	// Test suite covering the consumer that listens to events (balance)
	t.Run("Consumer", func(t *testing.T) {
		testSuite := BalanceNotificaiontHandlerTestSuite{
			Env: env,
		}

		t.Run("TestGrantingFlow", func(t *testing.T) {
			testSuite.TestGrantingFlow(ctx, t)
		})

		t.Run("TestFeatureFiltering", func(t *testing.T) {
			testSuite.TestFeatureFiltering(ctx, t)
		})

		t.Run("TestBalanceWorkerFilter", func(t *testing.T) {
			testSuite.TestBalanceWorkerFilter(ctx, t)
		})

		resetSuite := EntitlementResetHandlerTestSuite{
			BalanceNotificaiontHandlerTestSuite: BalanceNotificaiontHandlerTestSuite{Env: env},
		}

		t.Run("TestEntitlementResetDeduplication", func(t *testing.T) {
			resetSuite.TestDeduplication(ctx, t)
		})

		t.Run("TestIndependentSnapshotHandling", func(t *testing.T) {
			resetSuite.TestIndependentSnapshotHandling(t)
		})
	})
}
