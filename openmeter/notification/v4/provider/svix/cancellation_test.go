package svix

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	notificationprovider "github.com/openmeterio/openmeter/openmeter/notification/v4/provider"
	"github.com/openmeterio/openmeter/openmeter/notification/v4/provider/svix/testutils"
	webhooksecret "github.com/openmeterio/openmeter/openmeter/notification/webhook/secret"
	"github.com/openmeterio/openmeter/pkg/models"
)

func testOperationCancellation(t *testing.T, provider notificationprovider.WebhookProvider) {
	t.Helper()

	// Given valid inputs and the same Svix client as the rest of the suite.
	secret, err := webhooksecret.NewSigningSecretWithDefaultSize()
	require.NoError(t, err)

	namespace := notificationprovider.Namespace{
		ID:   ulid.Make().String(),
		Name: "Cancellation test",
	}

	channel := notificationprovider.CreateChannelInput[v4.WebhookConfig]{
		Namespace: namespace.ID,
		ChannelID: ulid.Make().String(),
		Name:      "Cancellation test",
		Config: v4.WebhookConfig{
			URL:           "https://example.com/webhook",
			SigningSecret: secret,
		},
	}

	event := notificationprovider.Event{
		NamespacedID: models.NamespacedID{
			Namespace: namespace.ID,
			ID:        ulid.Make().String(),
		},
		EventType: v4.EventType{
			Name:    "test.created",
			Version: 1,
		},
		CreatedAt: time.Now().UTC(),
		Payload:   json.RawMessage("{}"),
	}

	type test struct {
		name string
		run  func(context.Context) (any, error)
	}

	cases := []test{
		{
			name: "GetNamespace",
			run: func(ctx context.Context) (any, error) {
				return provider.GetNamespace(ctx, notificationprovider.GetNamespaceInput{ID: namespace.ID})
			},
		},
		{
			name: "CreateNamespace",
			run: func(ctx context.Context) (any, error) {
				return provider.CreateNamespace(ctx, notificationprovider.CreateNamespaceInput{Namespace: namespace})
			},
		},
		{
			name: "UpdateNamespace",
			run: func(ctx context.Context) (any, error) {
				return provider.UpdateNamespace(ctx, notificationprovider.UpdateNamespaceInput{
					ID:   namespace.ID,
					Name: &namespace.Name,
				})
			},
		},
		{
			name: "DeleteNamespace",
			run: func(ctx context.Context) (any, error) {
				return nil, provider.DeleteNamespace(ctx, notificationprovider.DeleteNamespaceInput{ID: namespace.ID})
			},
		},
		{
			name: "GetChannel",
			run: func(ctx context.Context) (any, error) {
				return provider.GetChannel(ctx, notificationprovider.GetChannelInput{
					Namespace: namespace.ID,
					ChannelID: channel.ChannelID,
				})
			},
		},
		{
			name: "CreateChannel",
			run: func(ctx context.Context) (any, error) {
				return provider.CreateChannel(ctx, channel)
			},
		},
		{
			name: "UpdateChannel",
			run: func(ctx context.Context) (any, error) {
				return provider.UpdateChannel(ctx, ToUpdateChannelInput(channel))
			},
		},
		{
			name: "DeleteChannel",
			run: func(ctx context.Context) (any, error) {
				return nil, provider.DeleteChannel(ctx, notificationprovider.DeleteChannelInput{
					Namespace: namespace.ID,
					ChannelID: channel.ChannelID,
				})
			},
		},
		{
			name: "SendEvent",
			run: func(ctx context.Context) (any, error) {
				return provider.SendEvent(ctx, notificationprovider.SendEventInput{
					Event: event,
					Destinations: []notificationprovider.EventDestination{
						{ChannelID: channel.ChannelID},
					},
				})
			},
		},
		{
			name: "GetEvent",
			run: func(ctx context.Context) (any, error) {
				return provider.GetEvent(ctx, notificationprovider.GetEventInput{
					Event: event,
					Destinations: []notificationprovider.GetEventDestination{
						{
							ChannelID:          channel.ChannelID,
							DispatchGeneration: 1,
						},
					},
				})
			},
		},
		{
			name: "ResendEvent",
			run: func(ctx context.Context) (any, error) {
				return provider.ResendEvent(ctx, notificationprovider.ResendEventInput{
					Event: event,
					Destinations: []notificationprovider.GetEventDestination{
						{
							ChannelID:          channel.ChannelID,
							DispatchGeneration: 2,
						},
					},
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// When the caller's context is already canceled or expired.
			canceled, cancel := context.WithCancel(t.Context())
			cancel()

			expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			defer stop()

			for _, ctx := range []context.Context{canceled, expired} {
				t.Run(ctx.Err().Error(), func(t *testing.T) {
					result, err := tc.run(ctx)

					// Then the original cause survives without a provider failure or success.
					require.Nil(t, result)
					require.ErrorIs(t, err, ctx.Err())
					require.NotErrorAs(t, err, new(*notificationprovider.ProviderError))
					require.ErrorContains(t, err, "svix.application.uid="+namespace.ID)

					if strings.HasSuffix(tc.name, "Event") {
						require.ErrorContains(t, err, "svix.message.event_id="+event.ID)
					}

					if strings.HasSuffix(tc.name, "Channel") {
						require.ErrorContains(t, err, "svix.endpoint.uid="+channel.ChannelID)
					}
				})
			}
		})
	}
}

// A destination span ends synchronously after the real Svix operation. Cancel
// there so the next destination sees cancellation without racing a timer.
type cancelOnDestinationEnd struct {
	tracetest.SpanRecorder

	cancel context.CancelFunc
}

func (p *cancelOnDestinationEnd) OnEnd(span sdktrace.ReadOnlySpan) {
	switch span.Name() {
	case "notification.provider.svix.get_event_destination", "notification.provider.svix.resend_event_destination":
		p.cancel()
	}
}

func cancelAfterDestination(t *testing.T, env *testutils.TestEnv) (context.Context, notificationprovider.WebhookProvider) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	tracing := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(&cancelOnDestinationEnd{cancel: cancel}),
	)
	t.Cleanup(func() {
		require.NoError(t, tracing.Shutdown(context.WithoutCancel(ctx)))
	})

	provider, err := New(Config{
		Client: env.Client,
		Logger: env.Logger,
		Tracer: tracing.Tracer("svix-provider-test"),
	})
	require.NoError(t, err)

	return ctx, provider
}
