package service_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"

	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	entitlementnotification "github.com/openmeterio/openmeter/openmeter/entitlement/notification"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	notificationadapter "github.com/openmeterio/openmeter/openmeter/notification/v4/adapter"
	"github.com/openmeterio/openmeter/openmeter/notification/v4/definitions"
	notificationservice "github.com/openmeterio/openmeter/openmeter/notification/v4/service"
	webhooksecret "github.com/openmeterio/openmeter/openmeter/notification/webhook/secret"
	productcatalogadapter "github.com/openmeterio/openmeter/openmeter/productcatalog/adapter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/featureresolver"
	"github.com/openmeterio/openmeter/openmeter/session"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/framework/lockr"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
)

type recordedResourceEvent struct {
	Namespace string
	ChannelID string
	RuleID    string
	EventID   string
	Type      string
	Event     marshaler.Event
}

// recordingPublisher exercises the real event marshaler without requiring Kafka.
type recordingPublisher struct {
	eventbus.Publisher
	mu          sync.Mutex
	events      []recordedResourceEvent
	ruleEvents  []recordedResourceEvent
	eventEvents []recordedResourceEvent
	failure     error
	observe     func(recordedResourceEvent) error
}

func (p *recordingPublisher) Publish(ctx context.Context, event marshaler.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := event.Validate(); err != nil {
		return err
	}

	if _, err := p.Marshaler().Marshal(event); err != nil {
		return err
	}

	recorded := recordedResourceEvent{Event: event}
	var channel *v4.WebhookChannel
	var rule *v4.Rule
	switch event := event.(type) {
	case v4.EventResendEvent:
		recorded.Namespace, recorded.EventID = event.Event.Namespace, event.Event.ID
		recorded.Type = "resend_requested"
		p.mu.Lock()
		defer p.mu.Unlock()
		p.eventEvents = append(p.eventEvents, recorded)

		return p.failure
	case v4.EventCreateEvent:
		recorded.Namespace, recorded.EventID = event.Event.Namespace, event.Event.ID
		recorded.Type = "created"
		p.mu.Lock()
		defer p.mu.Unlock()
		p.eventEvents = append(p.eventEvents, recorded)

		return p.failure
	case v4.ChannelCreateEvent:
		channel = event.Channel
		recorded.Type = "created"
	case v4.ChannelUpdateEvent:
		channel = event.Channel
		recorded.Type = "updated"
	case v4.ChannelDeleteEvent:
		channel = event.Channel
		recorded.Type = "deleted"
	case v4.RuleCreateEvent:
		rule = event.Rule
		recorded.Type = "created"
	case v4.RuleUpdateEvent:
		rule = event.Rule
		recorded.Type = "updated"
	case v4.RuleDeleteEvent:
		rule = event.Rule
		recorded.Type = "deleted"
	default:
		return errors.New("unexpected event type")
	}

	if rule != nil {
		recorded.Namespace, recorded.RuleID = rule.Namespace, rule.ID
		p.mu.Lock()
		defer p.mu.Unlock()
		p.ruleEvents = append(p.ruleEvents, recorded)

		return p.failure
	}

	recorded.Namespace, recorded.ChannelID = channel.Namespace, channel.ID
	channelEvent := recorded

	p.mu.Lock()
	p.events = append(p.events, channelEvent)
	failure, observe := p.failure, p.observe
	p.mu.Unlock()

	if observe != nil {
		if err := observe(channelEvent); err != nil {
			return err
		}
	}

	return failure
}

func (p *recordingPublisher) snapshot() []recordedResourceEvent {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]recordedResourceEvent(nil), p.events...)
}

func TestChannelService(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	client := testDB.EntDriver.Client()
	t.Cleanup(func() {
		require.NoError(t, client.Close())

		testDB.Close(t)
	})

	logger := testutils.NewDiscardLogger(t)
	recorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, tracerProvider.Shutdown(context.WithoutCancel(t.Context()))) })
	adapter, err := notificationadapter.New(notificationadapter.Config{Client: client, Logger: logger, Tracer: tracerProvider.Tracer("adapter")})
	require.NoError(t, err)

	locker, err := lockr.NewLocker(&lockr.LockerConfig{Logger: logger})
	require.NoError(t, err)

	publisher := &recordingPublisher{Publisher: eventbus.NewMock(t)}
	service, err := notificationservice.New(notificationservice.Config{
		EventRegistry: &testEventRegistry{}, Adapter: adapter, Locker: locker, Publisher: publisher, Logger: logger, Tracer: tracerProvider.Tracer("service"),
	})
	require.NoError(t, err)

	input := v4.CreateChannelInput{
		Namespace: ulid.Make().String(), Type: v4.ChannelTypeWebhook, Name: "webhook", Metadata: models.Metadata{"owner": "billing"},
		EventTypeFilter: v4.EventTypeFilter{"v1.invoice.created", "v1.invoice.updated"},
		Config:          &v4.WebhookConfig{URL: "https://example.com/hooks", CustomHeaders: map[string]string{"X-Test": "original"}},
	}

	t.Run("Lifecycle", func(t *testing.T) {
		// Given a caller-owned config without a secret, when created, then a stable secret is persisted before the wakeup.
		start := len(publisher.snapshot())
		var observed *v4.WebhookChannel
		publisher.observe = func(event recordedResourceEvent) error {
			// Use an independent read to prove the row is committed when publication begins.
			channel, err := adapter.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: models.NamespacedID{Namespace: event.Namespace, ID: event.ChannelID}})
			if err != nil {
				return err
			}

			observed = channel.(*v4.WebhookChannel)

			return nil
		}

		defer func() { publisher.observe = nil }()

		result, err := service.CreateChannel(t.Context(), input)
		require.NoError(t, err)

		channel := result.(*v4.WebhookChannel)
		require.NoError(t, webhooksecret.ValidateSigningSecret(channel.Config.SigningSecret))
		require.Empty(t, input.Config.(*v4.WebhookConfig).SigningSecret)
		require.Equal(t, channel, observed)
		require.Len(t, publisher.snapshot(), start+1)
		require.Equal(t, channel.ID, publisher.snapshot()[start].ChannelID)
		require.Equal(t, "created", publisher.snapshot()[start].Type)

		t.Run("Get", func(t *testing.T) {
			// When read, then desired state and generated secret remain stable without another wakeup.
			before := len(publisher.snapshot())
			actual, err := service.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: channel.NamespacedID})
			require.NoError(t, err)
			require.Equal(t, channel, actual)
			require.Len(t, publisher.snapshot(), before)
		})

		t.Run("PartialUpdate", func(t *testing.T) {
			// Given opaque provider state, when only the URL changes, then all omitted attributes survive.
			data := map[string]string{"svix.endpoint_id": "endpoint"}
			require.NoError(t, client.NotificationChannel.UpdateOneID(channel.ID).SetProviderData(data).Exec(t.Context()))

			patch := &v4.WebhookConfigUpdate{URL: new("https://example.com/updated")}
			result, err := service.UpdateChannel(t.Context(), v4.UpdateChannelInput{NamespacedID: channel.NamespacedID, Config: patch})
			require.NoError(t, err)

			actual := result.(*v4.WebhookChannel)
			require.Equal(t, *patch.URL, actual.Config.URL)
			require.Equal(t, channel.Config.SigningSecret, actual.Config.SigningSecret)
			require.Equal(t, channel.Config.CustomHeaders, actual.Config.CustomHeaders)
			require.Equal(t, channel.Metadata, actual.Metadata)
			require.Equal(t, channel.EventTypeFilter, actual.EventTypeFilter)
			require.Equal(t, data, actual.ProviderData)
			require.Nil(t, patch.SigningSecret)
			require.Equal(t, actual, observed)
			require.Equal(t, "updated", publisher.snapshot()[len(publisher.snapshot())-1].Type)

			t.Run("ReplaceAndClear", func(t *testing.T) {
				// When collections and a new secret are supplied, then replacement and explicit clearing are preserved.
				secret, err := webhooksecret.NewSigningSecretWithDefaultSize()
				require.NoError(t, err)

				headers := map[string]string{"X-New": "replacement"}
				result, err := service.UpdateChannel(t.Context(), v4.UpdateChannelInput{
					NamespacedID: channel.NamespacedID, Disabled: new(true), Metadata: &models.Metadata{}, EventTypeFilter: &v4.EventTypeFilter{},
					Config: v4.WebhookConfigUpdate{SigningSecret: &secret, CustomHeaders: &headers},
				})
				require.NoError(t, err)

				actual := result.(*v4.WebhookChannel)
				require.True(t, actual.Disabled)
				require.Empty(t, actual.Metadata)
				require.Empty(t, actual.EventTypeFilter)
				require.Equal(t, secret, actual.Config.SigningSecret)
				require.Equal(t, headers, actual.Config.CustomHeaders)

				result, err = service.UpdateChannel(t.Context(), v4.UpdateChannelInput{
					NamespacedID: channel.NamespacedID, Disabled: new(false), Config: &v4.WebhookConfigUpdate{CustomHeaders: new(map[string]string)},
				})
				require.NoError(t, err)

				actual = result.(*v4.WebhookChannel)
				require.False(t, actual.Disabled)
				require.Empty(t, actual.Config.CustomHeaders)
				require.Equal(t, secret, actual.Config.SigningSecret)
				require.Equal(t, map[string]string{"X-New": "replacement"}, headers)
			})
		})

		t.Run("RejectInvalidUpdate", func(t *testing.T) {
			// Given a valid Channel, invalid changes must neither change it nor publish a wakeup.
			before, err := service.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: channel.NamespacedID})
			require.NoError(t, err)

			count := len(publisher.snapshot())
			cases := map[string]v4.UpdateChannelInput{
				"Empty":    {NamespacedID: channel.NamespacedID},
				"URL":      {NamespacedID: channel.NamespacedID, Config: v4.WebhookConfigUpdate{URL: new("")}},
				"Secret":   {NamespacedID: channel.NamespacedID, Config: v4.WebhookConfigUpdate{SigningSecret: new("")}},
				"TypedNil": {NamespacedID: channel.NamespacedID, Config: (*v4.WebhookConfigUpdate)(nil)},
			}

			for name, update := range cases {
				t.Run(name, func(t *testing.T) {
					result, err := service.UpdateChannel(t.Context(), update)
					require.Nil(t, result)
					require.ErrorAs(t, err, new(*models.GenericValidationError))
				})
			}

			after, err := service.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: channel.NamespacedID})
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.Len(t, publisher.snapshot(), count)
		})

		t.Run("NamespaceIsolation", func(t *testing.T) {
			// Given an existing ID under another namespace, every operation treats it as absent.
			id := models.NamespacedID{Namespace: ulid.Make().String(), ID: channel.ID}
			cases := map[string]func() error{
				"Get": func() error {
					_, err := service.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: id})
					return err
				},
				"Update": func() error {
					_, err := service.UpdateChannel(t.Context(), v4.UpdateChannelInput{NamespacedID: id, Name: new("foreign")})
					return err
				},
				"Delete": func() error { return service.DeleteChannel(t.Context(), v4.DeleteChannelInput{NamespacedID: id}) },
			}

			for name, call := range cases {
				t.Run(name, func(t *testing.T) { require.ErrorAs(t, call(), new(*models.GenericNotFoundError)) })
			}
		})

		t.Run("Delete", func(t *testing.T) {
			// When deleted, then the Channel remains readable and updates fail with a distinct error.
			require.NoError(t, service.DeleteChannel(t.Context(), v4.DeleteChannelInput{NamespacedID: channel.NamespacedID}))

			result, err := service.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: channel.NamespacedID})
			require.NoError(t, err)

			deleted := result.(*v4.WebhookChannel)
			require.NotNil(t, deleted.DeletedAt)

			count := len(publisher.snapshot())
			result, err = service.UpdateChannel(t.Context(), v4.UpdateChannelInput{NamespacedID: channel.NamespacedID, Name: new("rejected")})
			require.Nil(t, result)
			require.ErrorAs(t, err, new(*v4.ChannelDeletedError))
			require.ErrorAs(t, err, new(*models.GenericPreConditionFailedError))
			require.Len(t, publisher.snapshot(), count)

			require.NoError(t, service.DeleteChannel(t.Context(), v4.DeleteChannelInput{NamespacedID: channel.NamespacedID}))

			result, err = service.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: channel.NamespacedID})
			require.NoError(t, err)
			require.Equal(t, deleted.DeletedAt, result.(*v4.WebhookChannel).DeletedAt)
			require.Equal(t, "deleted", publisher.snapshot()[len(publisher.snapshot())-1].Type)
			require.Len(t, publisher.snapshot(), count+1)
		})
	})

	t.Run("SuppliedSecret", func(t *testing.T) {
		// Given an explicit secret, when created, then the service preserves it exactly.
		secret, err := webhooksecret.NewSigningSecretWithDefaultSize()
		require.NoError(t, err)

		input := input
		input.Config = v4.WebhookConfig{URL: "https://example.com/explicit", SigningSecret: secret}
		result, err := service.CreateChannel(t.Context(), input)
		require.NoError(t, err)
		require.Equal(t, secret, result.(*v4.WebhookChannel).Config.SigningSecret)
	})

	t.Run("OuterCommit", func(t *testing.T) {
		// Given an outer transaction, nested mutations must not publish until it commits.
		start := len(publisher.snapshot())
		var id models.NamespacedID
		err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			result, err := service.CreateChannel(ctx, input)
			if err != nil {
				return err
			}

			id = result.(*v4.WebhookChannel).NamespacedID
			_, err = service.UpdateChannel(ctx, v4.UpdateChannelInput{NamespacedID: id, Name: new("nested")})
			if err != nil {
				return err
			}

			require.Len(t, publisher.snapshot(), start)

			_, err = adapter.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: id})
			require.ErrorAs(t, err, new(*models.GenericNotFoundError))

			return nil
		})
		require.NoError(t, err)
		require.Len(t, publisher.snapshot(), start+2)

		actual, err := service.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: id})
		require.NoError(t, err)
		require.Equal(t, "nested", actual.(*v4.WebhookChannel).Name)
	})

	t.Run("ChildCancellationBeforeCommit", func(t *testing.T) {
		// Given successful nested changes, ending their context must not lose committed wakeups.
		before := len(publisher.snapshot())
		err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()

			channel, err := service.CreateChannel(ctx, input)
			if err != nil {
				return err
			}

			id := channel.(*v4.WebhookChannel).NamespacedID
			if _, err := service.UpdateChannel(ctx, v4.UpdateChannelInput{NamespacedID: id, Name: new("changed")}); err != nil {
				return err
			}

			return service.DeleteChannel(ctx, v4.DeleteChannelInput{NamespacedID: id})
		})
		require.NoError(t, err)
		require.Len(t, publisher.snapshot(), before+3)
	})

	t.Run("OuterRollback", func(t *testing.T) {
		// When the caller aborts after successful nested create/update/delete, all writes and wakeups disappear.
		abort := errors.New("abort caller")
		start := len(publisher.snapshot())
		var id models.NamespacedID
		err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel() // The caller commits after this child scope has ended.

			created, err := service.CreateChannel(ctx, input)
			if err != nil {
				return err
			}

			id = created.(*v4.WebhookChannel).NamespacedID
			if _, err := service.UpdateChannel(ctx, v4.UpdateChannelInput{NamespacedID: id, Name: new("rollback")}); err != nil {
				return err
			}

			if err := service.DeleteChannel(ctx, v4.DeleteChannelInput{NamespacedID: id}); err != nil {
				return err
			}

			return abort
		})
		require.ErrorIs(t, err, abort)
		require.Len(t, publisher.snapshot(), start)

		_, err = service.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: id})
		require.ErrorAs(t, err, new(*models.GenericNotFoundError))
	})

	t.Run("SavepointRollback", func(t *testing.T) {
		// Given a recoverable nested failure, only its mutations and wakeups are discarded.
		start := len(publisher.snapshot())
		abort := errors.New("abort nested scope")
		var id models.NamespacedID

		err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			created, err := service.CreateChannel(ctx, input)
			if err != nil {
				return err
			}

			id = created.(*v4.WebhookChannel).NamespacedID
			err = transaction.RunWithNoValue(ctx, adapter, func(ctx context.Context) error {
				if _, err := service.UpdateChannel(ctx, v4.UpdateChannelInput{NamespacedID: id, Name: new("discarded")}); err != nil {
					return err
				}

				return abort
			})
			require.ErrorIs(t, err, abort)
			require.Len(t, publisher.snapshot(), start)

			return nil
		})
		require.NoError(t, err)
		require.Len(t, publisher.snapshot(), start+1)

		actual, err := service.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: id})
		require.NoError(t, err)
		require.Equal(t, input.Name, actual.(*v4.WebhookChannel).Name)
	})

	t.Run("PublicationFailure", func(t *testing.T) {
		// Given an unavailable bus, a committed Channel is still returned successfully for later polling recovery.
		publisher.failure = errors.New("bus unavailable")
		defer func() { publisher.failure = nil }()

		result, err := service.CreateChannel(t.Context(), input)
		require.NoError(t, err)

		channel := result.(*v4.WebhookChannel)
		stored, err := service.GetChannel(t.Context(), v4.GetChannelInput{NamespacedID: channel.NamespacedID})
		require.NoError(t, err)
		require.Equal(t, channel, stored)
	})

	t.Run("ConcurrentUpdates", func(t *testing.T) {
		// Given an uncommitted URL update, a competing config update cannot read or validate stale state.
		result, err := service.CreateChannel(t.Context(), input)
		require.NoError(t, err)

		channel := result.(*v4.WebhookChannel)
		err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			_, err := service.UpdateChannel(ctx, v4.UpdateChannelInput{NamespacedID: channel.NamespacedID, Config: v4.WebhookConfigUpdate{URL: new("https://example.com/locked")}})
			if err != nil {
				return err
			}

			competing, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			_, err = service.UpdateChannel(competing, v4.UpdateChannelInput{NamespacedID: channel.NamespacedID, Config: v4.WebhookConfigUpdate{CustomHeaders: &map[string]string{"X-New": "value"}}})
			require.Error(t, err)
			require.ErrorIs(t, competing.Err(), context.DeadlineExceeded)
			require.ErrorContains(t, err, "failed to lock channel")

			return nil
		})
		require.NoError(t, err)

		result, err = service.UpdateChannel(t.Context(), v4.UpdateChannelInput{NamespacedID: channel.NamespacedID, Config: v4.WebhookConfigUpdate{CustomHeaders: &map[string]string{"X-New": "value"}}})
		require.NoError(t, err)

		actual := result.(*v4.WebhookChannel)
		require.Equal(t, "https://example.com/locked", actual.Config.URL)
		require.Equal(t, map[string]string{"X-New": "value"}, actual.Config.CustomHeaders)
		require.Equal(t, channel.Config.SigningSecret, actual.Config.SigningSecret)
	})

	t.Run("List", func(t *testing.T) {
		// Given 101 Channels in an isolated namespace, omission gets the service default and explicit limits remain intact.
		input := input
		input.Namespace = ulid.Make().String()

		var first *v4.WebhookChannel

		for range 101 {
			created, err := adapter.CreateChannel(t.Context(), input)
			require.NoError(t, err)

			if first == nil {
				first = created.(*v4.WebhookChannel)
			}
		}

		require.NoError(t, service.DeleteChannel(t.Context(), v4.DeleteChannelInput{NamespacedID: first.NamespacedID}))

		query := v4.ListChannelsInput{ListInput: v4.ListInput{Namespace: input.Namespace}}
		page, err := service.ListChannels(t.Context(), query)
		require.NoError(t, err)
		require.Len(t, page.Items, 100)
		require.Nil(t, query.Limit)

		query.Cursor = page.NextCursor
		page, err = service.ListChannels(t.Context(), query)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)

		page, err = service.ListChannels(t.Context(), v4.ListChannelsInput{
			ListInput: v4.ListInput{Namespace: input.Namespace, Limit: new(200)}, Deleted: &filter.FilterBoolean{Eq: new(false)}, Type: &filter.FilterString{Eq: new("webhook")}, Disabled: &filter.FilterBoolean{Eq: new(false)},
		})
		require.NoError(t, err)
		require.Len(t, page.Items, 100)

		page, err = service.ListChannels(t.Context(), v4.ListChannelsInput{ListInput: v4.ListInput{Namespace: input.Namespace}, Deleted: &filter.FilterBoolean{Eq: new(true)}})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, first.ID, page.Items[0].(*v4.WebhookChannel).ID)
	})

	t.Run("TracingAndCancellation", func(t *testing.T) {
		// Given a caller span, all service operations produce child spans and preserve cancellation causes.
		ctx, parent := tracerProvider.Tracer("caller").Start(t.Context(), "channel lifecycle")
		defer parent.End()

		start := len(recorder.Ended())
		created, err := service.CreateChannel(ctx, input)
		require.NoError(t, err)

		id := created.(*v4.WebhookChannel).NamespacedID
		_, err = service.GetChannel(ctx, v4.GetChannelInput{NamespacedID: id})
		require.NoError(t, err)

		_, err = service.ListChannels(ctx, v4.ListChannelsInput{ListInput: v4.ListInput{Namespace: id.Namespace}})
		require.NoError(t, err)

		_, err = service.UpdateChannel(ctx, v4.UpdateChannelInput{NamespacedID: id, Name: new("traced")})
		require.NoError(t, err)

		require.NoError(t, service.DeleteChannel(ctx, v4.DeleteChannelInput{NamespacedID: id}))

		names := make(map[string]bool)
		for _, span := range recorder.Ended()[start:] {
			if span.InstrumentationScope().Name != "service" {
				continue
			}

			require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
			require.NotEqual(t, codes.Error, span.Status().Code)

			names[span.Name()] = true
		}

		require.Len(t, names, 5)

		canceled, cancel := context.WithCancel(t.Context())
		cancel()

		count := len(publisher.snapshot())
		calls := map[string]func() error{
			"Create": func() error { _, err := service.CreateChannel(canceled, input); return err },
			"Get":    func() error { _, err := service.GetChannel(canceled, v4.GetChannelInput{NamespacedID: id}); return err },
			"List": func() error {
				_, err := service.ListChannels(canceled, v4.ListChannelsInput{ListInput: v4.ListInput{Namespace: id.Namespace}})
				return err
			},
			"Update": func() error {
				_, err := service.UpdateChannel(canceled, v4.UpdateChannelInput{NamespacedID: id, Name: new("canceled")})
				return err
			},
			"Delete": func() error { return service.DeleteChannel(canceled, v4.DeleteChannelInput{NamespacedID: id}) },
		}

		for name, call := range calls {
			t.Run(name, func(t *testing.T) { require.ErrorIs(t, call(), context.Canceled) })
		}

		require.Len(t, publisher.snapshot(), count)
	})
}

func TestChannelServiceValidation(t *testing.T) {
	// Given a validated constructor, invalid operation inputs fail before the unusable adapter can run.
	logger := testutils.NewDiscardLogger(t)
	locker, err := lockr.NewLocker(&lockr.LockerConfig{Logger: logger})
	require.NoError(t, err)

	config := notificationservice.Config{
		EventRegistry: &testEventRegistry{}, Adapter: &unusableAdapter{}, Locker: locker, Publisher: eventbus.NewMock(t), Logger: logger, Tracer: noop.NewTracerProvider().Tracer("test"),
	}

	t.Run("Constructor", func(t *testing.T) {
		cases := map[string]func(*notificationservice.Config){
			"EventRegistry":     func(c *notificationservice.Config) { c.EventRegistry = nil },
			"TypedNilRegistry":  func(c *notificationservice.Config) { c.EventRegistry = (*testEventRegistry)(nil) },
			"Adapter":           func(c *notificationservice.Config) { c.Adapter = nil },
			"TypedNilAdapter":   func(c *notificationservice.Config) { c.Adapter = (*unusableAdapter)(nil) },
			"Locker":            func(c *notificationservice.Config) { c.Locker = nil },
			"Publisher":         func(c *notificationservice.Config) { c.Publisher = nil },
			"TypedNilPublisher": func(c *notificationservice.Config) { c.Publisher = (*recordingPublisher)(nil) },
			"Logger":            func(c *notificationservice.Config) { c.Logger = nil },
			"Tracer":            func(c *notificationservice.Config) { c.Tracer = nil },
		}

		for name, change := range cases {
			t.Run(name, func(t *testing.T) {
				invalid := config
				change(&invalid)
				service, err := notificationservice.New(invalid)
				require.Nil(t, service)
				require.ErrorAs(t, err, new(*models.GenericValidationError))
			})
		}
	})

	service, err := notificationservice.New(config)
	require.NoError(t, err)

	cases := map[string]func() error{
		"CreateChannelWildcard": func() error {
			_, err := service.CreateChannel(t.Context(), v4.CreateChannelInput{Namespace: "ns", Name: "webhook", Type: v4.ChannelTypeWebhook, Config: v4.WebhookConfig{URL: "https://example.com"}, EventTypeFilter: v4.EventTypeFilter{"v1.invoice.*"}})
			return err
		},
		"UpdateChannelWildcard": func() error {
			_, err := service.UpdateChannel(t.Context(), v4.UpdateChannelInput{NamespacedID: models.NamespacedID{Namespace: "ns", ID: "channel"}, EventTypeFilter: new(v4.EventTypeFilter{"v1.*"})})
			return err
		},
		"ListRulesPattern": func() error {
			_, err := service.ListRules(t.Context(), v4.ListRulesInput{ListInput: v4.ListInput{Namespace: "ns"}, EventType: &filter.FilterString{Like: new("v1.%")}})
			return err
		},
		"ListEventsNestedPattern": func() error {
			_, err := service.ListEvents(t.Context(), v4.ListEventsInput{ListInput: v4.ListInput{Namespace: "ns"}, EventType: &filter.FilterString{Or: &[]filter.FilterString{{Like: new("v1.%")}}}})
			return err
		},
		"Create":     func() error { _, err := service.CreateChannel(t.Context(), v4.CreateChannelInput{}); return err },
		"Get":        func() error { _, err := service.GetChannel(t.Context(), v4.GetChannelInput{}); return err },
		"List":       func() error { _, err := service.ListChannels(t.Context(), v4.ListChannelsInput{}); return err },
		"Update":     func() error { _, err := service.UpdateChannel(t.Context(), v4.UpdateChannelInput{}); return err },
		"Delete":     func() error { return service.DeleteChannel(t.Context(), v4.DeleteChannelInput{}) },
		"CreateRule": func() error { _, err := service.CreateRule(t.Context(), v4.CreateRuleInput{}); return err },
		"UpdateRule": func() error { _, err := service.UpdateRule(t.Context(), v4.UpdateRuleInput{}); return err },
		"GetRule":    func() error { _, err := service.GetRule(t.Context(), v4.GetRuleInput{}); return err },
		"ListRules":  func() error { _, err := service.ListRules(t.Context(), v4.ListRulesInput{}); return err },
		"DeleteRule": func() error { return service.DeleteRule(t.Context(), v4.DeleteRuleInput{}) },
		"GetEvent":   func() error { _, err := service.GetEvent(t.Context(), v4.GetEventInput{}); return err },
		"ListEvents": func() error { _, err := service.ListEvents(t.Context(), v4.ListEventsInput{}); return err },
		"GetDelivery": func() error {
			_, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{})
			return err
		},
		"ListDeliveries": func() error {
			_, err := service.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{})
			return err
		},
	}

	for name, call := range cases {
		t.Run(name, func(t *testing.T) { require.ErrorAs(t, call(), new(*models.GenericValidationError)) })
	}
}

type unusableAdapter struct{ v4.Adapter }

// testEventRegistry makes unexpected lookups fail instead of silently allowing configuration.
type testEventRegistry struct {
	v4.EventRegistryService
	lookup        func(v4.EventType) (v4.RuleConfigValidatorFunc, error)
	payloadLookup func(v4.EventType) (v4.PayloadValidatorFunc, error)
	schemaLookup  func(v4.EventType) (v4.RuleConfigValidatorFunc, error)
}

func (r *testEventRegistry) RuleConfigValidator(eventType v4.EventType) (v4.RuleConfigValidatorFunc, error) {
	if r.lookup == nil {
		return nil, errors.New("unexpected rule validator lookup")
	}

	return r.lookup(eventType)
}

// ruleRevisionAdapter simulates an adapter contract violation after a real write.
type ruleRevisionAdapter struct{ v4.Adapter }

func (a ruleRevisionAdapter) CreateRule(ctx context.Context, input v4.CreateRuleInput) (*v4.Rule, error) {
	rule, err := a.Adapter.CreateRule(ctx, input)
	if err == nil {
		rule.Revision = 99
	}

	return rule, err
}

func (a ruleRevisionAdapter) UpdateRule(ctx context.Context, input v4.UpdateRuleInput) (*v4.Rule, error) {
	rule, err := a.Adapter.UpdateRule(ctx, input)
	if err == nil {
		rule.Revision = 99
	}

	return rule, err
}

func TestRuleService(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	client := testDB.EntDriver.Client()
	t.Cleanup(func() {
		require.NoError(t, client.Close())

		testDB.Close(t)
	})

	logger := testutils.NewDiscardLogger(t)
	recorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, tracerProvider.Shutdown(context.WithoutCancel(t.Context()))) })

	adapter, err := notificationadapter.New(notificationadapter.Config{
		Client: client,
		Logger: logger,
		Tracer: tracerProvider.Tracer("adapter"),
	})
	require.NoError(t, err)

	locker, err := lockr.NewLocker(&lockr.LockerConfig{Logger: logger})
	require.NoError(t, err)

	input := v4.CreateRuleInput{
		Namespace: ulid.Make().String(),
		Name:      "Low balance",
		EventType: v4.EventType{Name: "entitlement.balance_threshold.triggered", Version: 1},
		Config:    json.RawMessage(`{"threshold":10}`),
		Metadata:  models.Metadata{"owner": "billing"},
	}

	var (
		validations   int
		validationErr error
	)

	registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{
		Logger: logger,
		Definitions: []v4.EventTypeDefinition{
			{
				EventType:         input.EventType,
				PayloadJSONSchema: json.RawMessage(`{"type":"object"}`),
				Rule: &v4.RuleConfigDefinition{
					JSONSchema: json.RawMessage(`{"type":"object","properties":{"threshold":{"type":"number"}},"required":["threshold"]}`),
				},
			},
		},
		RuleConfigValidators: []v4.RuleConfigValidatorBinding{{
			EventType: input.EventType,
			Validate: func(ctx context.Context, namespace string, configuration json.RawMessage) error {
				validations++
				require.Equal(t, input.Namespace, namespace)
				require.NoError(t, ctx.Err())

				_, err := transaction.GetDriverFromContext(ctx)
				require.NoError(t, err)

				if validationErr != nil {
					return validationErr
				}

				// Even a callback that mutates its argument must not change persisted input.
				configuration[0] = 'x'

				return nil
			},
		}},
	})
	require.NoError(t, err)

	publisher := &recordingPublisher{Publisher: eventbus.NewMock(t)}

	config := notificationservice.Config{
		Adapter:       adapter,
		EventRegistry: registry,
		Locker:        locker,
		Publisher:     publisher,
		Logger:        logger,
		Tracer:        tracerProvider.Tracer("service"),
	}

	service, err := notificationservice.New(config)
	require.NoError(t, err)

	t.Run("Lifecycle", func(t *testing.T) {
		// Given valid configuration, creation persists revision one without evaluating or publishing an Event.
		rule, err := service.CreateRule(t.Context(), input)
		require.NoError(t, err)
		require.Equal(t, 1, rule.Revision)
		require.JSONEq(t, string(input.Config), string(rule.Config))
		require.Empty(t, publisher.snapshot())

		t.Run("Update", func(t *testing.T) {
			// When configuration is replaced, the Event type and omitted metadata stay unchanged.
			configuration := json.RawMessage(`{"threshold":20}`)
			updated, err := service.UpdateRule(t.Context(), v4.UpdateRuleInput{
				NamespacedID: rule.NamespacedID,
				Name:         new("Critical balance"),
				Config:       &configuration,
			})
			require.NoError(t, err)
			require.Equal(t, 2, updated.Revision)
			require.Equal(t, rule.EventType, updated.EventType)
			require.Equal(t, rule.Metadata, updated.Metadata)
			require.JSONEq(t, `{"threshold":20}`, string(updated.Config))
			require.JSONEq(t, `{"threshold":20}`, string(configuration))

			rule = updated
		})

		t.Run("DisableAndEnable", func(t *testing.T) {
			// Given failing domain validation, disabling and metadata changes remain available; enabling revalidates.
			validationErr = models.NewGenericValidationError(errors.New("feature unavailable"))
			defer func() { validationErr = nil }()
			before := validations
			updated, err := service.UpdateRule(t.Context(), v4.UpdateRuleInput{
				NamespacedID: rule.NamespacedID,
				Disabled:     new(true),
				Metadata:     &models.Metadata{},
			})
			require.NoError(t, err)
			require.Equal(t, before, validations)
			require.True(t, updated.Disabled)
			require.Empty(t, updated.Metadata)

			rule = updated
			result, err := service.UpdateRule(t.Context(), v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Disabled: new(false)})
			require.Nil(t, result)
			require.ErrorIs(t, err, validationErr)
			require.Equal(t, before+1, validations)

			stored, err := service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: rule.NamespacedID})
			require.NoError(t, err)
			require.Equal(t, rule, stored)

			validationErr = nil
			rule, err = service.UpdateRule(t.Context(), v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Disabled: new(false)})
			require.NoError(t, err)
			require.False(t, rule.Disabled)
			require.Equal(t, updated.Revision+1, rule.Revision)
		})

		t.Run("Delete", func(t *testing.T) {
			// When deleted, reads preserve history and repeated deletion preserves both timestamp and revision.
			before := validations
			require.NoError(t, service.DeleteRule(t.Context(), v4.DeleteRuleInput{NamespacedID: rule.NamespacedID}))

			deleted, err := service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: rule.NamespacedID})
			require.NoError(t, err)
			require.NotNil(t, deleted.DeletedAt)
			require.Equal(t, rule.Revision, deleted.Revision)
			require.Equal(t, rule.Config, deleted.Config)

			result, err := service.UpdateRule(t.Context(), v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Name: new("rejected")})
			require.Nil(t, result)
			require.ErrorAs(t, err, new(*v4.RuleDeletedError))

			require.NoError(t, service.DeleteRule(t.Context(), v4.DeleteRuleInput{NamespacedID: rule.NamespacedID}))

			again, err := service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: rule.NamespacedID})
			require.NoError(t, err)
			require.Equal(t, deleted, again)
			require.Equal(t, before, validations)
		})
	})

	t.Run("ValidationFailures", func(t *testing.T) {
		// Given syntactically valid input, registry and domain validation failures must leave no writes.
		cases := map[string]struct {
			change  func(*v4.CreateRuleInput)
			failure error
		}{
			"UnsupportedType":   {change: func(i *v4.CreateRuleInput) { i.EventType.Name = "invoice.created" }},
			"Schema":            {change: func(i *v4.CreateRuleInput) { i.Config = json.RawMessage(`{}`) }},
			"DisabledSchema":    {change: func(i *v4.CreateRuleInput) { i.Config = json.RawMessage(`{}`); i.Disabled = true }},
			"Domain":            {failure: models.NewGenericValidationError(errors.New("feature missing"))},
			"CanceledValidator": {failure: context.Canceled},
		}

		for name, test := range cases {
			t.Run(name, func(t *testing.T) {
				before, err := adapter.ListRules(t.Context(), v4.ListRulesInput{ListInput: v4.ListInput{Namespace: input.Namespace}})
				require.NoError(t, err)

				candidate := input
				if test.change != nil {
					test.change(&candidate)
				}

				validationErr = test.failure
				defer func() { validationErr = nil }()
				result, err := service.CreateRule(t.Context(), candidate)
				require.Nil(t, result)
				require.Error(t, err)

				if test.failure != nil {
					require.ErrorIs(t, err, test.failure)
				}

				after, err := adapter.ListRules(t.Context(), v4.ListRulesInput{ListInput: v4.ListInput{Namespace: input.Namespace}})
				require.NoError(t, err)
				require.Equal(t, before, after)
			})
		}

		t.Run("MissingValidator", func(t *testing.T) {
			invalid := config
			invalid.EventRegistry = &testEventRegistry{lookup: func(v4.EventType) (v4.RuleConfigValidatorFunc, error) { return nil, nil }}
			service, err := notificationservice.New(invalid)
			require.NoError(t, err)

			result, err := service.CreateRule(t.Context(), input)
			require.Nil(t, result)
			require.ErrorContains(t, err, "missing validator")
		})
	})

	t.Run("RevisionMismatchRollback", func(t *testing.T) {
		// Given an adapter returning a wrong revision after writing, the service rolls that write back.
		rule, err := service.CreateRule(t.Context(), input)
		require.NoError(t, err)

		rule, err = service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: rule.NamespacedID})
		require.NoError(t, err)

		invalid := config
		invalid.Adapter = ruleRevisionAdapter{Adapter: adapter}
		broken, err := notificationservice.New(invalid)
		require.NoError(t, err)

		before, err := adapter.ListRules(t.Context(), v4.ListRulesInput{ListInput: v4.ListInput{Namespace: input.Namespace}})
		require.NoError(t, err)

		result, err := broken.CreateRule(t.Context(), input)
		require.Nil(t, result)
		require.ErrorContains(t, err, "initial revision")

		after, err := adapter.ListRules(t.Context(), v4.ListRulesInput{ListInput: v4.ListInput{Namespace: input.Namespace}})
		require.NoError(t, err)
		require.Equal(t, before, after)

		result, err = broken.UpdateRule(t.Context(), v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Name: new("must roll back")})
		require.Nil(t, result)
		require.ErrorContains(t, err, "revision")

		stored, err := service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: rule.NamespacedID})
		require.NoError(t, err)
		require.Equal(t, rule, stored)
	})

	t.Run("OuterRollback", func(t *testing.T) {
		// Given nested service mutations, aborting the caller transaction discards all of them.
		abort := errors.New("abort caller")
		var id models.NamespacedID
		err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			rule, err := service.CreateRule(ctx, input)
			if err != nil {
				return err
			}

			id = rule.NamespacedID
			if _, err := service.UpdateRule(ctx, v4.UpdateRuleInput{NamespacedID: id, Name: new("nested")}); err != nil {
				return err
			}

			if err := service.DeleteRule(ctx, v4.DeleteRuleInput{NamespacedID: id}); err != nil {
				return err
			}

			return abort
		})
		require.ErrorIs(t, err, abort)

		_, err = service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: id})
		require.ErrorAs(t, err, new(*models.GenericNotFoundError))
	})

	t.Run("Locking", func(t *testing.T) {
		// Given an uncommitted change, a competing update cannot read a stale revision.
		rule, err := service.CreateRule(t.Context(), input)
		require.NoError(t, err)

		err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			if _, err := service.UpdateRule(ctx, v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Name: new("locked")}); err != nil {
				return err
			}

			competing, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			_, err := service.UpdateRule(competing, v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Disabled: new(true)})
			require.Error(t, err)
			require.ErrorIs(t, competing.Err(), context.DeadlineExceeded)
			require.ErrorContains(t, err, "failed to lock rule")

			return nil
		})
		require.NoError(t, err)

		updated, err := service.UpdateRule(t.Context(), v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Disabled: new(true)})
		require.NoError(t, err)
		require.Equal(t, "locked", updated.Name)
		require.Equal(t, 3, updated.Revision)
	})

	t.Run("FailedUpdate", func(t *testing.T) {
		// Given a persisted Rule, schema failure leaves both its configuration and revision unchanged.
		rule, err := service.CreateRule(t.Context(), input)
		require.NoError(t, err)

		rule, err = service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: rule.NamespacedID})
		require.NoError(t, err)

		configuration := json.RawMessage(`{}`)
		result, err := service.UpdateRule(t.Context(), v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Config: &configuration})
		require.Nil(t, result)
		require.ErrorAs(t, err, new(*models.GenericValidationError))

		stored, err := service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: rule.NamespacedID})
		require.NoError(t, err)
		require.Equal(t, rule, stored)
	})

	t.Run("NamespaceIsolation", func(t *testing.T) {
		// Given an existing ID in another namespace, every resource operation treats it as absent.
		rule, err := service.CreateRule(t.Context(), input)
		require.NoError(t, err)

		id := models.NamespacedID{Namespace: ulid.Make().String(), ID: rule.ID}
		calls := map[string]func() error{
			"Get": func() error { _, err := service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: id}); return err },
			"Update": func() error {
				_, err := service.UpdateRule(t.Context(), v4.UpdateRuleInput{NamespacedID: id, Name: new("foreign")})
				return err
			},
			"Delete": func() error { return service.DeleteRule(t.Context(), v4.DeleteRuleInput{NamespacedID: id}) },
		}

		for name, call := range calls {
			t.Run(name, func(t *testing.T) { require.ErrorAs(t, call(), new(*models.GenericNotFoundError)) })
		}
	})

	t.Run("TracingAndCancellation", func(t *testing.T) {
		// Given a caller span, service operations preserve its trace and canceled contexts do not mutate state.
		ctx, parent := tracerProvider.Tracer("caller").Start(t.Context(), "rule lifecycle")
		defer parent.End()
		start := len(recorder.Ended())
		rule, err := service.CreateRule(ctx, input)
		require.NoError(t, err)

		calls := map[string]func(context.Context) error{
			"get_rule": func(ctx context.Context) error {
				_, err := service.GetRule(ctx, v4.GetRuleInput{NamespacedID: rule.NamespacedID})
				return err
			},
			"update_rule": func(ctx context.Context) error {
				_, err := service.UpdateRule(ctx, v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Name: new("traced")})
				return err
			},
			"list_rules": func(ctx context.Context) error {
				_, err := service.ListRules(ctx, v4.ListRulesInput{ListInput: v4.ListInput{Namespace: input.Namespace}})
				return err
			},
		}

		for _, call := range calls {
			require.NoError(t, call(ctx))
		}

		require.NoError(t, service.DeleteRule(ctx, v4.DeleteRuleInput{NamespacedID: rule.NamespacedID}))

		names := make(map[string]bool)
		for _, span := range recorder.Ended()[start:] {
			if span.InstrumentationScope().Name != "service" {
				continue
			}

			require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())

			names[span.Name()] = true
		}

		require.Equal(t, map[string]bool{
			"notification.service.create_rule": true,
			"notification.service.get_rule":    true,
			"notification.service.list_rules":  true,
			"notification.service.update_rule": true,
			"notification.service.delete_rule": true,
		}, names)

		calls["create_rule"] = func(ctx context.Context) error { _, err := service.CreateRule(ctx, input); return err }
		calls["delete_rule"] = func(ctx context.Context) error {
			return service.DeleteRule(ctx, v4.DeleteRuleInput{NamespacedID: rule.NamespacedID})
		}

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		for name, call := range calls {
			t.Run(name, func(t *testing.T) { require.ErrorIs(t, call(canceled), context.Canceled) })
		}
	})

	t.Run("ChangeEvents", func(t *testing.T) {
		// Given an outer transaction, all three notifications wait for its commit.
		start := len(publisher.ruleSnapshot())
		var id models.NamespacedID
		err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel() // The caller commits after this child scope has ended.

			rule, err := service.CreateRule(ctx, input)
			if err != nil {
				return err
			}

			id = rule.NamespacedID
			if _, err := service.UpdateRule(ctx, v4.UpdateRuleInput{NamespacedID: id, Name: new("changed")}); err != nil {
				return err
			}

			if err := service.DeleteRule(ctx, v4.DeleteRuleInput{NamespacedID: id}); err != nil {
				return err
			}

			require.Len(t, publisher.ruleSnapshot(), start)

			return nil
		})
		require.NoError(t, err)
		published := publisher.ruleSnapshot()[start:]
		require.Len(t, published, 3)
		for i, change := range []string{"created", "updated", "deleted"} {
			require.Equal(t, id.Namespace, published[i].Namespace)
			require.Equal(t, id.ID, published[i].RuleID)
			require.Equal(t, change, published[i].Type)
		}

		require.Equal(t, input.Name, published[0].Event.(v4.RuleCreateEvent).Rule.Name)
		require.Equal(t, "changed", published[1].Event.(v4.RuleUpdateEvent).Rule.Name)
		require.NotNil(t, published[2].Event.(v4.RuleDeleteEvent).Rule.DeletedAt)

		// When the caller rolls back, none of its successful nested mutations publish.
		start = len(publisher.ruleSnapshot())
		abort := errors.New("abort changes")
		err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			rule, err := service.CreateRule(ctx, input)
			if err != nil {
				return err
			}

			if _, err := service.UpdateRule(ctx, v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Name: new("rollback")}); err != nil {
				return err
			}

			if err := service.DeleteRule(ctx, v4.DeleteRuleInput{NamespacedID: rule.NamespacedID}); err != nil {
				return err
			}

			return abort
		})
		require.ErrorIs(t, err, abort)
		require.Len(t, publisher.ruleSnapshot(), start)

		// Publication failure cannot undo committed state.
		publisher.failure = errors.New("bus unavailable")
		defer func() { publisher.failure = nil }()
		rule, err := service.CreateRule(t.Context(), input)
		require.NoError(t, err)

		stored, err := service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: rule.NamespacedID})
		require.NoError(t, err)
		require.Equal(t, rule.ID, stored.ID)
	})

	t.Run("List", func(t *testing.T) {
		// Given active and deleted Rules, filters are preserved and no registry lookup is needed.
		_, err := service.CreateRule(t.Context(), input)
		require.NoError(t, err)

		deletedRule, err := service.CreateRule(t.Context(), input)
		require.NoError(t, err)

		require.NoError(t, service.DeleteRule(t.Context(), v4.DeleteRuleInput{NamespacedID: deletedRule.NamespacedID}))

		before := validations
		for _, deleted := range []bool{false, true} {
			query := v4.ListRulesInput{
				ListInput: v4.ListInput{Namespace: input.Namespace, Limit: new(1)},
				EventType: &filter.FilterString{Eq: new(input.EventType.String())},
				Deleted:   &filter.FilterBoolean{Eq: new(deleted)},
			}

			page, err := service.ListRules(t.Context(), query)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, deleted, page.Items[0].DeletedAt != nil)
		}

		require.Equal(t, before, validations)
		require.Empty(t, publisher.snapshot())
	})
}

func (p *recordingPublisher) ruleSnapshot() []recordedResourceEvent {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]recordedResourceEvent(nil), p.ruleEvents...)
}

func TestResourceEvents(t *testing.T) {
	now := time.Now().UTC()
	ctx := context.WithValue(t.Context(), session.AuthenticationSessionKey, &session.AuthenticationSession{UserID: "user"})
	for _, resource := range []string{"channel", "rule"} {
		for _, operation := range []string{"created", "updated", "deleted"} {
			t.Run(resource+"/"+operation, func(t *testing.T) {
				managed := models.ManagedModel{CreatedAt: now.Add(-time.Hour), UpdatedAt: now, DeletedAt: new(now.Add(time.Minute))}
				rule := &v4.Rule{NamespacedID: models.NamespacedID{Namespace: "ns", ID: "rule"}, ManagedModel: managed, Config: json.RawMessage(`{"threshold":1}`), Annotations: models.Annotations{"nested": map[string]any{"value": "original"}}}
				channel := &v4.WebhookChannel{NamespacedID: models.NamespacedID{Namespace: "ns", ID: "channel"}, ManagedModel: managed, Config: v4.WebhookConfig{URL: "https://example.com", SigningSecret: "secret-value", CustomHeaders: map[string]string{"Authorization": "header-secret"}}, EventTypeFilter: v4.EventTypeFilter{"v1.invoice.created"}, Annotations: models.Annotations{"nested": map[string]any{"value": "original"}}}
				var event marshaler.Event
				var err error
				switch resource + "/" + operation {
				case "rule/created":
					event, err = v4.NewRuleCreateEvent(ctx, rule)
				case "rule/updated":
					event, err = v4.NewRuleUpdateEvent(ctx, rule)
				case "rule/deleted":
					event, err = v4.NewRuleDeleteEvent(ctx, rule)
				case "channel/created":
					event, err = v4.NewChannelCreateEvent(ctx, channel)
				case "channel/updated":
					event, err = v4.NewChannelUpdateEvent(ctx, channel)
				case "channel/deleted":
					event, err = v4.NewChannelDeleteEvent(ctx, channel)
				}

				require.NoError(t, err)
				require.NoError(t, event.Validate())

				payload, err := json.Marshal(event)
				require.NoError(t, err)
				require.Contains(t, string(payload), `"userId":"user"`)
				require.NotContains(t, string(payload), "secret-value")
				require.NotContains(t, string(payload), "header-secret")
				require.Equal(t, "io.openmeter.notification.v1."+resource+"."+operation, event.EventName())

				var decoded marshaler.Event
				switch event.(type) {
				case v4.ChannelCreateEvent:
					decoded = &v4.ChannelCreateEvent{}
				case v4.ChannelUpdateEvent:
					decoded = &v4.ChannelUpdateEvent{}
				case v4.ChannelDeleteEvent:
					decoded = &v4.ChannelDeleteEvent{}
				case v4.RuleCreateEvent:
					decoded = &v4.RuleCreateEvent{}
				case v4.RuleUpdateEvent:
					decoded = &v4.RuleUpdateEvent{}
				case v4.RuleDeleteEvent:
					decoded = &v4.RuleDeleteEvent{}
				}

				bus := marshaler.New(nil)
				message, err := bus.Marshal(event)
				require.NoError(t, err)

				require.NoError(t, bus.Unmarshal(message, decoded))
				require.NoError(t, decoded.Validate())

				decodedPayload, err := json.Marshal(decoded)
				require.NoError(t, err)
				require.JSONEq(t, string(payload), string(decodedPayload))

				meta := event.EventMetadata()
				require.NotEmpty(t, meta.ID)
				require.Equal(t, meta.Source, meta.Subject)
				require.True(t, strings.Contains(meta.Source, resource))

				expected := managed.CreatedAt
				if operation == "updated" {
					expected = managed.UpdatedAt
				}

				if operation == "deleted" {
					expected = *managed.DeletedAt
				}

				require.Equal(t, expected, meta.Time)

				rule.Config[0] = 'x'
				rule.Annotations["nested"].(map[string]any)["value"] = "mutated"
				channel.Annotations["nested"].(map[string]any)["value"] = "mutated"
				channel.EventTypeFilter[0] = "v2.invoice.created"
				channel.Config.URL = "https://changed.example.com"
				*managed.DeletedAt = now.Add(2 * time.Hour)
				session.GetActiveSession(ctx).UserID = "changed-user"
				after, err := json.Marshal(event)
				require.NoError(t, err)
				require.JSONEq(t, string(payload), string(after))

				session.GetActiveSession(ctx).UserID = "user"
			})
		}
	}

	t.Run("InvalidResources", func(t *testing.T) {
		cases := map[string]marshaler.Event{
			"nil rule":            v4.RuleCreateEvent{},
			"nil channel":         v4.ChannelCreateEvent{},
			"typed nil channel":   v4.ChannelUpdateEvent{Channel: (*v4.WebhookChannel)(nil)},
			"nil deleted rule":    v4.RuleDeleteEvent{},
			"nil deleted channel": v4.ChannelDeleteEvent{},
			"undeleted rule":      v4.RuleDeleteEvent{Rule: &v4.Rule{NamespacedID: models.NamespacedID{Namespace: "ns", ID: "rule"}}},
			"undeleted channel":   v4.ChannelDeleteEvent{Channel: &v4.WebhookChannel{NamespacedID: models.NamespacedID{Namespace: "ns", ID: "channel"}}},
		}

		for name, event := range cases {
			t.Run(name, func(t *testing.T) { require.Error(t, event.Validate()) })
		}
	})
}

func TestEventReadService(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	client := testDB.EntDriver.Client()
	t.Cleanup(func() {
		require.NoError(t, client.Close())

		testDB.Close(t)
	})
	logger := testutils.NewDiscardLogger(t)
	recorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, tracerProvider.Shutdown(context.WithoutCancel(t.Context()))) })
	adapter, err := notificationadapter.New(notificationadapter.Config{Client: client, Logger: logger, Tracer: tracerProvider.Tracer("adapter")})
	require.NoError(t, err)

	locker, err := lockr.NewLocker(&lockr.LockerConfig{Logger: logger})
	require.NoError(t, err)

	publisher := &recordingPublisher{Publisher: eventbus.NewMock(t)}
	service, err := notificationservice.New(notificationservice.Config{Adapter: adapter, EventRegistry: &testEventRegistry{}, Locker: locker, Publisher: publisher, Logger: logger, Tracer: tracerProvider.Tracer("service")})
	require.NoError(t, err)

	// Given persisted Events and deliveries, reads must work without registered schemas or live Channels.
	namespace := ulid.Make().String()
	channel, err := adapter.CreateChannel(t.Context(), v4.CreateChannelInput{Namespace: namespace, Type: v4.ChannelTypeWebhook, Name: "webhook", Config: v4.WebhookConfig{URL: "https://example.com"}})
	require.NoError(t, err)

	channelID := channel.(*v4.WebhookChannel).ID
	var first *v4.Event
	err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
		for i := range 101 {
			eventType := v4.EventType{Name: "invoice.created", Version: 1}
			state := v4.EventDeliveryStatusStatePending
			if i == 100 {
				eventType.Name = "invoice.updated"
				state = v4.EventDeliveryStatusStateFailed
			}

			event, err := adapter.CreateEvent(ctx, v4.CreateEventInput{Namespace: namespace, EventType: eventType, Payload: json.RawMessage(`{"invoice":"example"}`)})
			if err != nil {
				return err
			}

			if first == nil {
				first = event
			}

			if err := adapter.CreateEventDeliveryStatuses(ctx, v4.CreateEventDeliveryStatusesInput{Namespace: namespace, EventID: event.ID, ChannelIDs: []string{channelID}, State: state, DispatchGeneration: 1}); err != nil {
				return err
			}
		}

		return adapter.DeleteChannel(ctx, v4.DeleteChannelInput{NamespacedID: models.NamespacedID{Namespace: namespace, ID: channelID}})
	})
	require.NoError(t, err)

	t.Run("Get", func(t *testing.T) {
		// When read after Channel deletion, then payload and historical delivery remain accessible.
		event, err := service.GetEvent(t.Context(), v4.GetEventInput{NamespacedID: first.NamespacedID})
		require.NoError(t, err)
		require.Equal(t, first.ID, event.ID)
		require.Equal(t, first.EventType, event.EventType)
		require.JSONEq(t, string(first.Payload), string(event.Payload))

		status, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: namespace, EventID: first.ID, ChannelID: channelID})
		require.NoError(t, err)
		require.Equal(t, v4.EventDeliveryStatusStatePending, status.State)
		require.Equal(t, 1, status.DispatchGeneration)
	})

	t.Run("PaginationAndFilters", func(t *testing.T) {
		// When the limit is omitted, then both lists default to 100 without changing caller input.
		eventsInput := v4.ListEventsInput{ListInput: v4.ListInput{Namespace: namespace}}
		events, err := service.ListEvents(t.Context(), eventsInput)
		require.NoError(t, err)
		require.Len(t, events.Items, 100)
		require.NotNil(t, events.NextCursor)
		require.Nil(t, eventsInput.Limit)

		eventsInput.Cursor = events.NextCursor
		nextEvents, err := service.ListEvents(t.Context(), eventsInput)
		require.NoError(t, err)
		require.Len(t, nextEvents.Items, 1)

		statusesInput := v4.ListEventDeliveryStatusesInput{ListInput: v4.ListInput{Namespace: namespace}}
		statuses, err := service.ListEventDeliveryStatuses(t.Context(), statusesInput)
		require.NoError(t, err)
		require.Len(t, statuses.Items, 100)
		require.NotNil(t, statuses.NextCursor)
		require.Nil(t, statusesInput.Limit)

		statusesInput.Cursor = statuses.NextCursor
		nextStatuses, err := service.ListEventDeliveryStatuses(t.Context(), statusesInput)
		require.NoError(t, err)
		require.Len(t, nextStatuses.Items, 1)

		filtered, err := service.ListEvents(t.Context(), v4.ListEventsInput{ListInput: v4.ListInput{Namespace: namespace, Limit: new(200)}, EventType: &filter.FilterString{Eq: new("v1.invoice.created")}})
		require.NoError(t, err)
		require.Len(t, filtered.Items, 100)

		filteredStatuses, err := service.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{ListInput: v4.ListInput{Namespace: namespace, Limit: new(200)}, State: &filter.FilterString{Eq: new("failed")}})
		require.NoError(t, err)
		require.Len(t, filteredStatuses.Items, 1)
		require.Equal(t, channelID, filteredStatuses.Items[0].ChannelID)
	})

	t.Run("MissingAndForeignResources", func(t *testing.T) {
		// Given a wrong namespace or a missing identity, point reads return not found and lists return empty.
		for name, ns := range map[string]string{"foreign": ulid.Make().String(), "missing": namespace} {
			t.Run(name, func(t *testing.T) {
				id := first.ID
				if name == "missing" {
					id = ulid.Make().String()
				}

				event, err := service.GetEvent(t.Context(), v4.GetEventInput{NamespacedID: models.NamespacedID{Namespace: ns, ID: id}})
				require.Nil(t, event)
				require.ErrorAs(t, err, new(*models.GenericNotFoundError))

				status, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: ns, EventID: id, ChannelID: channelID})
				require.Nil(t, status)
				require.ErrorAs(t, err, new(*models.GenericNotFoundError))
			})
		}

		events, err := service.ListEvents(t.Context(), v4.ListEventsInput{ListInput: v4.ListInput{Namespace: "unknown"}})
		require.NoError(t, err)
		require.Empty(t, events.Items)

		statuses, err := service.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{ListInput: v4.ListInput{Namespace: "unknown"}})
		require.NoError(t, err)
		require.Empty(t, statuses.Items)
	})

	t.Run("TracingAndCancellation", func(t *testing.T) {
		// Given caller context, each read produces a child span and preserves cancellation errors.
		calls := map[string]func(context.Context) error{
			"get_event": func(ctx context.Context) error {
				_, err := service.GetEvent(ctx, v4.GetEventInput{NamespacedID: first.NamespacedID})
				return err
			},
			"list_events": func(ctx context.Context) error {
				_, err := service.ListEvents(ctx, v4.ListEventsInput{ListInput: v4.ListInput{Namespace: namespace}})
				return err
			},
			"get_event_delivery_status": func(ctx context.Context) error {
				_, err := service.GetEventDeliveryStatus(ctx, v4.GetEventDeliveryStatusInput{Namespace: namespace, EventID: first.ID, ChannelID: channelID})
				return err
			},
			"list_event_delivery_statuses": func(ctx context.Context) error {
				_, err := service.ListEventDeliveryStatuses(ctx, v4.ListEventDeliveryStatusesInput{ListInput: v4.ListInput{Namespace: namespace}})
				return err
			},
		}

		for name, call := range calls {
			t.Run(name, func(t *testing.T) {
				ctx, parent := tracerProvider.Tracer("caller").Start(t.Context(), name)
				defer parent.End()
				start := len(recorder.Ended())
				require.NoError(t, call(ctx))

				var serviceSpans int
				for _, span := range recorder.Ended()[start:] {
					if span.InstrumentationScope().Name != "service" {
						continue
					}

					serviceSpans++
					require.Equal(t, "notification.service."+name, span.Name())
					require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
				}

				require.Equal(t, 1, serviceSpans)

				canceled, cancel := context.WithCancel(t.Context())
				cancel()
				require.ErrorIs(t, call(canceled), context.Canceled)
			})
		}
	})

	require.Empty(t, publisher.snapshot())
	require.Empty(t, publisher.ruleSnapshot())
}

func (r *testEventRegistry) PayloadValidator(eventType v4.EventType) (v4.PayloadValidatorFunc, error) {
	if r.payloadLookup == nil {
		return nil, errors.New("unexpected payload validator lookup")
	}

	return r.payloadLookup(eventType)
}

func (r *testEventRegistry) RuleConfigSchemaValidator(eventType v4.EventType) (v4.RuleConfigValidatorFunc, error) {
	if r.schemaLookup == nil {
		return nil, errors.New("unexpected schema validator lookup")
	}

	return r.schemaLookup(eventType)
}

func (p *recordingPublisher) eventSnapshot() []recordedResourceEvent {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]recordedResourceEvent(nil), p.eventEvents...)
}

// failingDeliveryAdapter writes real deliveries before failing to verify aggregate rollback.
type failingDeliveryAdapter struct{ v4.Adapter }

func (a failingDeliveryAdapter) CreateEventDeliveryStatuses(ctx context.Context, input v4.CreateEventDeliveryStatusesInput) error {
	if err := a.Adapter.CreateEventDeliveryStatuses(ctx, input); err != nil {
		return err
	}

	return errors.New("delivery write failure")
}

// racingEventAdapter makes two resends discover the same delivery state.
type racingEventAdapter struct {
	v4.Adapter
	mu      sync.Mutex
	lookups int
	ready   chan struct{}
}

func (a *racingEventAdapter) ListEventDeliveryStatuses(ctx context.Context, input v4.ListEventDeliveryStatusesInput) (*v4.ListEventDeliveryStatusesResult, error) {
	statuses, err := a.Adapter.ListEventDeliveryStatuses(ctx, input)
	if err != nil {
		return nil, err
	}

	if err := a.waitForBothLookups(ctx); err != nil {
		return nil, err
	}

	return statuses, nil
}

// waitForBothLookups forces concurrent requests to discover the same stored state.
func (a *racingEventAdapter) waitForBothLookups(ctx context.Context) error {
	a.mu.Lock()
	a.lookups++
	count := a.lookups
	if count == 2 {
		close(a.ready)
	}

	a.mu.Unlock()

	if count <= 2 {
		select {
		case <-a.ready:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}

func TestCreateEventService(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	client := testDB.EntDriver.Client()
	t.Cleanup(func() {
		require.NoError(t, client.Close())

		testDB.Close(t)
	})

	logger := testutils.NewDiscardLogger(t)
	adapter, err := notificationadapter.New(notificationadapter.Config{Client: client, Logger: logger, Tracer: noop.NewTracerProvider().Tracer("adapter")})
	require.NoError(t, err)

	locker, err := lockr.NewLocker(&lockr.LockerConfig{Logger: logger})
	require.NoError(t, err)

	eventType := v4.EventType{Name: "invoice.created", Version: 1}
	registry := &testEventRegistry{
		payloadLookup: func(typ v4.EventType) (v4.PayloadValidatorFunc, error) {
			if typ != eventType {
				return nil, errors.New("unknown event type")
			}

			return func(_ context.Context, _ string, payload json.RawMessage) error {
				if bytes.Contains(payload, []byte(`"invalid"`)) {
					return errors.New("payload schema mismatch")
				}

				// A registry callback must not be able to mutate persisted producer content.
				payload[0] = '!'

				return nil
			}, nil
		},
		schemaLookup: func(typ v4.EventType) (v4.RuleConfigValidatorFunc, error) {
			if typ != eventType {
				return nil, errors.New("unknown rule schema")
			}

			return func(_ context.Context, _ string, config json.RawMessage) error {
				if bytes.Contains(config, []byte(`"invalid"`)) {
					return errors.New("rule schema mismatch")
				}

				config[0] = '!'

				return nil
			}, nil
		},
	}
	publisher := &recordingPublisher{Publisher: eventbus.NewMock(t)}
	config := notificationservice.Config{Adapter: adapter, EventRegistry: registry, Locker: locker, Publisher: publisher, Logger: logger, Tracer: noop.NewTracerProvider().Tracer("service")}
	service, err := notificationservice.New(config)
	require.NoError(t, err)

	t.Run("Routing", func(t *testing.T) {
		// Given mixed Channel filters, when an Event is created, then only eligible destinations are captured.
		namespace := ulid.Make().String()
		var expectedIDs []string
		cases := []struct {
			name     string
			filter   v4.EventTypeFilter
			disabled bool
			deleted  bool
			matches  bool
		}{
			{name: "exact", filter: v4.EventTypeFilter{"v1.invoice.created"}, matches: true},
			{name: "resolved set", filter: v4.EventTypeFilter{"v1.invoice.created", "v1.invoice.updated"}, matches: true},
			{name: "multiple resolved subsystems", filter: v4.EventTypeFilter{"v1.invoice.created", "v1.subscription.started"}, matches: true},
			{name: "nil filter"},
			{name: "empty filter", filter: v4.EventTypeFilter{}},
			{name: "other operation", filter: v4.EventTypeFilter{"v1.invoice.updated"}},
			{name: "other version", filter: v4.EventTypeFilter{"v2.invoice.created"}},
			{name: "disabled", filter: v4.EventTypeFilter{"v1.invoice.created"}, disabled: true},
			{name: "deleted", filter: v4.EventTypeFilter{"v1.invoice.created"}, deleted: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				channel, err := service.CreateChannel(t.Context(), v4.CreateChannelInput{Namespace: namespace, Name: tc.name, Type: v4.ChannelTypeWebhook, Disabled: tc.disabled, EventTypeFilter: tc.filter, Config: v4.WebhookConfig{URL: "https://example.com"}})
				require.NoError(t, err)

				webhook := channel.(*v4.WebhookChannel)
				if tc.deleted {
					require.NoError(t, service.DeleteChannel(t.Context(), v4.DeleteChannelInput{NamespacedID: webhook.NamespacedID}))
				}

				if tc.matches {
					expectedIDs = append(expectedIDs, webhook.ID)
				}
			})
		}

		input := v4.CreateEventInput{Namespace: namespace, EventType: eventType, Payload: json.RawMessage(`{"invoice":"one"}`)}
		event, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)
		require.JSONEq(t, string(input.Payload), string(event.Payload))

		deliveries, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{ListInput: v4.ListInput{Namespace: namespace}, EventID: &filter.FilterULID{FilterString: filter.FilterString{Eq: new(event.ID)}}})
		require.NoError(t, err)
		require.Len(t, deliveries.Items, len(expectedIDs))

		var actualIDs []string
		for _, status := range deliveries.Items {
			actualIDs = append(actualIDs, status.ChannelID)
			require.Equal(t, v4.EventDeliveryStatusStatePending, status.State)
			require.EqualValues(t, 1, status.DispatchGeneration)
		}

		require.ElementsMatch(t, expectedIDs, actualIDs)

		// When routing changes, a new Event uses current Channels without changing earlier destinations.
		_, err = service.CreateChannel(t.Context(), v4.CreateChannelInput{Namespace: namespace, Name: "late", Type: v4.ChannelTypeWebhook, EventTypeFilter: v4.EventTypeFilter{"v1.invoice.created"}, Config: v4.WebhookConfig{URL: "https://example.com"}})
		require.NoError(t, err)

		again, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)
		require.NotEqual(t, event.ID, again.ID)

		unchanged, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{ListInput: v4.ListInput{Namespace: namespace}, EventID: &filter.FilterULID{FilterString: filter.FilterString{Eq: new(event.ID)}}})
		require.NoError(t, err)
		require.Equal(t, deliveries, unchanged)

		latest, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{
			ListInput: v4.ListInput{Namespace: namespace},
			EventID:   &filter.FilterULID{FilterString: filter.FilterString{Eq: new(again.ID)}},
		})
		require.NoError(t, err)
		require.Len(t, latest.Items, len(expectedIDs)+1)
	})

	t.Run("ClearAndRestoreFilter", func(t *testing.T) {
		// Given a subscribed Channel and an Event whose destinations are already captured.
		namespace := ulid.Make().String()
		selected := v4.EventTypeFilter{eventType.String()}
		channel, err := service.CreateChannel(t.Context(), v4.CreateChannelInput{
			Namespace: namespace, Name: "subscription", Type: v4.ChannelTypeWebhook,
			EventTypeFilter: selected, Config: v4.WebhookConfig{URL: "https://example.com"},
		})
		require.NoError(t, err)

		input := v4.CreateEventInput{Namespace: namespace, EventType: eventType, Payload: json.RawMessage(`{}`)}
		original, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)

		originalDeliveries, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{
			ListInput: v4.ListInput{Namespace: namespace},
			EventID:   &filter.FilterULID{FilterString: filter.FilterString{Eq: new(original.ID)}},
		})
		require.NoError(t, err)
		require.Len(t, originalDeliveries.Items, 1)

		cases := []struct {
			name       string
			initial    v4.EventTypeFilter
			filter     v4.EventTypeFilter
			deliveries int
		}{
			{name: "NilFilter", initial: selected},
			{name: "EmptyFilter", initial: selected, filter: v4.EventTypeFilter{}},
			{name: "Restored", filter: selected, deliveries: 1},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// Establish the starting filter independently of earlier cases.
				_, err := service.UpdateChannel(t.Context(), v4.UpdateChannelInput{
					NamespacedID: channel.(*v4.WebhookChannel).NamespacedID, EventTypeFilter: &tc.initial,
				})
				require.NoError(t, err)

				// When the filter is replaced, routing for the next Event uses that exact set.
				updated, err := service.UpdateChannel(t.Context(), v4.UpdateChannelInput{
					NamespacedID: channel.(*v4.WebhookChannel).NamespacedID, EventTypeFilter: &tc.filter,
				})
				require.NoError(t, err)
				require.False(t, updated.(*v4.WebhookChannel).Disabled)

				event, err := service.CreateEvent(t.Context(), input)
				require.NoError(t, err)

				// Then even an Event without destinations is persisted and readable.
				stored, err := service.GetEvent(t.Context(), v4.GetEventInput{NamespacedID: event.NamespacedID})
				require.NoError(t, err)
				require.Equal(t, event.ID, stored.ID)

				deliveries, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{
					ListInput: v4.ListInput{Namespace: namespace},
					EventID:   &filter.FilterULID{FilterString: filter.FilterString{Eq: new(event.ID)}},
				})
				require.NoError(t, err)
				require.Len(t, deliveries.Items, tc.deliveries)

				unchanged, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{
					ListInput: v4.ListInput{Namespace: namespace},
					EventID:   &filter.FilterULID{FilterString: filter.FilterString{Eq: new(original.ID)}},
				})
				require.NoError(t, err)
				require.Equal(t, originalDeliveries, unchanged)
			})
		}
	})

	t.Run("MoreThanOnePage", func(t *testing.T) {
		// Given more than the service page size, when routing, then no destination is truncated.
		namespace := ulid.Make().String()
		for i := range 101 {
			_, err := service.CreateChannel(t.Context(), v4.CreateChannelInput{Namespace: namespace, Name: fmt.Sprintf("channel-%d", i), Type: v4.ChannelTypeWebhook, EventTypeFilter: v4.EventTypeFilter{"v1.invoice.created"}, Config: v4.WebhookConfig{URL: "https://example.com"}})
			require.NoError(t, err)
		}

		event, err := service.CreateEvent(t.Context(), v4.CreateEventInput{Namespace: namespace, EventType: eventType, Payload: json.RawMessage(`{}`)})
		require.NoError(t, err)

		deliveries, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{ListInput: v4.ListInput{Namespace: namespace}, EventID: &filter.FilterULID{FilterString: filter.FilterString{Eq: new(event.ID)}}})
		require.NoError(t, err)
		require.Len(t, deliveries.Items, 101)
	})

	t.Run("NoDestinations", func(t *testing.T) {
		// Given no Channels, each call must persist a separate Event.
		input := v4.CreateEventInput{Namespace: ulid.Make().String(), EventType: eventType, Payload: json.RawMessage(`{}`)}
		first, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)

		second, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)
		require.NotEqual(t, first.ID, second.ID)

		deliveries, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{ListInput: v4.ListInput{Namespace: input.Namespace}})
		require.NoError(t, err)
		require.Empty(t, deliveries.Items)
	})

	t.Run("RepeatedCreatesPreserveEarlierDeliveries", func(t *testing.T) {
		// Given an Event already delivered to an eligible Channel.
		input := v4.CreateEventInput{Namespace: ulid.Make().String(), EventType: eventType, Payload: json.RawMessage(`{}`)}
		channel, err := service.CreateChannel(t.Context(), v4.CreateChannelInput{
			Namespace: input.Namespace, Name: "destination", Type: v4.ChannelTypeWebhook, EventTypeFilter: v4.EventTypeFilter{"v1.invoice.created"}, Config: v4.WebhookConfig{URL: "https://example.com"},
		})
		require.NoError(t, err)

		first, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)

		identity := v4.GetEventDeliveryStatusInput{Namespace: input.Namespace, EventID: first.ID, ChannelID: channel.(*v4.WebhookChannel).ID}
		initial, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
		require.NoError(t, err)

		_, err = transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
			return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
				NamespacedID: initial.NamespacedID, State: new(v4.EventDeliveryStatusStateSuccess),
			})
		})
		require.NoError(t, err)

		// When the producer calls CreateEvent again, then the new Event has its own pending delivery.
		second, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)
		require.NotEqual(t, first.ID, second.ID)

		previous, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
		require.NoError(t, err)
		require.Equal(t, v4.EventDeliveryStatusStateSuccess, previous.State)

		identity.EventID = second.ID
		next, err := adapter.GetEventDeliveryStatus(t.Context(), identity)
		require.NoError(t, err)
		require.Equal(t, v4.EventDeliveryStatusStatePending, next.State)
		require.Equal(t, 1, next.DispatchGeneration)
		require.NotEqual(t, previous.ID, next.ID)
	})

	t.Run("AnnotationPrecision", func(t *testing.T) {
		// Given large JSON numbers, when persisted and read, then no float64 rounding occurs.
		input := v4.CreateEventInput{
			Namespace: ulid.Make().String(), EventType: eventType, Payload: json.RawMessage(`{"number":9007199254740993}`),
			Annotations: models.Annotations{"number": json.Number("9007199254740993")},
		}
		created, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)

		actual, err := service.GetEvent(t.Context(), v4.GetEventInput{NamespacedID: created.NamespacedID})
		require.NoError(t, err)
		require.Equal(t, input.Annotations, actual.Annotations)

		var payload map[string]json.Number
		require.NoError(t, json.Unmarshal(actual.Payload, &payload))
		require.Equal(t, json.Number("9007199254740993"), payload["number"])
	})

	t.Run("RuleSnapshot", func(t *testing.T) {
		// Given a captured configuration without a live Rule, only schema validation runs.
		input := v4.CreateEventInput{Namespace: ulid.Make().String(), EventType: eventType, Payload: json.RawMessage(`{}`), RuleSnapshot: &v4.RuleSnapshot{Name: "Historical rule", EventType: eventType, Revision: 7, Configuration: json.RawMessage(`{"threshold":10}`)}}
		event, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)
		require.EqualValues(t, 7, event.RuleSnapshot.Revision)
		require.JSONEq(t, string(input.RuleSnapshot.Configuration), string(event.RuleSnapshot.Configuration))

		input.RuleSnapshot.Revision++
		next, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)
		require.NotEqual(t, event.ID, next.ID)
		require.Equal(t, input.RuleSnapshot.Revision, next.RuleSnapshot.Revision)
	})

	t.Run("Validation", func(t *testing.T) {
		// Given malformed or unsupported content, creation must fail before any Event is stored.
		cases := []struct {
			name   string
			change func(*v4.CreateEventInput)
		}{
			{name: "unknown type", change: func(i *v4.CreateEventInput) { i.EventType.Name = "unknown.created" }},
			{name: "invalid JSON", change: func(i *v4.CreateEventInput) { i.Payload = json.RawMessage(`{`) }},
			{name: "payload schema", change: func(i *v4.CreateEventInput) { i.Payload = json.RawMessage(`{"invalid":true}`) }},
			{name: "snapshot schema", change: func(i *v4.CreateEventInput) {
				i.RuleSnapshot = &v4.RuleSnapshot{Name: "rule", EventType: eventType, Revision: 1, Configuration: json.RawMessage(`{"invalid":true}`)}
			}},
			{name: "reserved annotation", change: func(i *v4.CreateEventInput) { i.Annotations = models.Annotations{"notification.test": true} }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				input := v4.CreateEventInput{Namespace: ulid.Make().String(), EventType: eventType, Payload: json.RawMessage(`{}`)}
				tc.change(&input)
				_, err := service.CreateEvent(t.Context(), input)
				require.Error(t, err)

				events, err := adapter.ListEvents(t.Context(), v4.ListEventsInput{ListInput: v4.ListInput{Namespace: input.Namespace}})
				require.NoError(t, err)
				require.Empty(t, events.Items)
			})
		}
	})

	t.Run("Rollback", func(t *testing.T) {
		// Given a failure after delivery insertion, all aggregate writes and wakeups must roll back.
		input := v4.CreateEventInput{Namespace: ulid.Make().String(), EventType: eventType, Payload: json.RawMessage(`{}`)}
		_, err := service.CreateChannel(t.Context(), v4.CreateChannelInput{Namespace: input.Namespace, Name: "channel", Type: v4.ChannelTypeWebhook, EventTypeFilter: v4.EventTypeFilter{"v1.invoice.created"}, Config: v4.WebhookConfig{URL: "https://example.com"}})
		require.NoError(t, err)

		failingConfig := config
		failingConfig.Adapter = failingDeliveryAdapter{Adapter: adapter}
		failing, err := notificationservice.New(failingConfig)
		require.NoError(t, err)

		before := len(publisher.eventSnapshot())
		_, err = failing.CreateEvent(t.Context(), input)
		require.ErrorContains(t, err, "delivery write failure")
		require.Len(t, publisher.eventSnapshot(), before)

		events, err := adapter.ListEvents(t.Context(), v4.ListEventsInput{ListInput: v4.ListInput{Namespace: input.Namespace}})
		require.NoError(t, err)
		require.Empty(t, events.Items)

		deliveries, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{ListInput: v4.ListInput{Namespace: input.Namespace}})
		require.NoError(t, err)
		require.Empty(t, deliveries.Items)

		// The service can create the Event after the failed transaction rolled back.
		_, err = service.CreateEvent(t.Context(), input)
		require.NoError(t, err)
	})

	t.Run("OuterTransaction", func(t *testing.T) {
		// Given an outer transaction, publication waits for commit and rollback discards the aggregate.
		input := v4.CreateEventInput{Namespace: ulid.Make().String(), EventType: eventType, Payload: json.RawMessage(`{}`)}
		before := len(publisher.eventSnapshot())
		rollback := errors.New("rollback")
		err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			_, err := service.CreateEvent(ctx, input)
			require.NoError(t, err)
			require.Len(t, publisher.eventSnapshot(), before)

			return rollback
		})
		require.ErrorIs(t, err, rollback)
		require.Len(t, publisher.eventSnapshot(), before)

		events, err := adapter.ListEvents(t.Context(), v4.ListEventsInput{ListInput: v4.ListInput{Namespace: input.Namespace}})
		require.NoError(t, err)
		require.Empty(t, events.Items)

		var created *v4.Event
		err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			var err error
			ctx, cancel := context.WithCancel(ctx)
			defer cancel() // Publication must survive child cancellation before outer commit.

			created, err = service.CreateEvent(ctx, input)
			require.NoError(t, err)
			require.Len(t, publisher.eventSnapshot(), before)

			return nil
		})
		require.NoError(t, err)
		require.Len(t, publisher.eventSnapshot(), before+1)

		notification := publisher.eventSnapshot()[before].Event.(v4.EventCreateEvent)
		require.Equal(t, created.ID, notification.Event.ID)

		created.Payload[0] = '!'
		require.JSONEq(t, `{}`, string(notification.Event.Payload))
	})

	t.Run("PublishFailureDoesNotRollBack", func(t *testing.T) {
		// Given a failed wakeup, committed Events remain stored; another create is a new Event.
		input := v4.CreateEventInput{Namespace: ulid.Make().String(), EventType: eventType, Payload: json.RawMessage(`{}`)}
		before := len(publisher.eventSnapshot())
		publisher.failure = errors.New("publisher unavailable")
		defer func() { publisher.failure = nil }()

		event, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)

		stored, err := service.GetEvent(t.Context(), v4.GetEventInput{NamespacedID: event.NamespacedID})
		require.NoError(t, err)
		require.Equal(t, event.ID, stored.ID)

		publisher.failure = nil
		again, err := service.CreateEvent(t.Context(), input)
		require.NoError(t, err)
		require.NotEqual(t, event.ID, again.ID)
		require.Len(t, publisher.eventSnapshot(), before+2)
	})
}

// resendFaultAdapter checks rollback after real writes, including adapter contract violations.
type resendFaultAdapter struct {
	v4.Adapter
	mismatch bool
	writes   int
}

func (a *resendFaultAdapter) UpdateEventDeliveryStatus(ctx context.Context, input v4.UpdateEventDeliveryStatusInput) (*v4.EventDeliveryStatus, error) {
	status, err := a.Adapter.UpdateEventDeliveryStatus(ctx, input)
	if err != nil {
		return nil, err
	}

	a.writes++
	if a.writes == 2 {
		if a.mismatch {
			status.DispatchGeneration++
		} else {
			return nil, errors.New("delivery update failed")
		}
	}

	return status, nil
}

// resendDiscoveryAdapter lets a competing Channel change commit after discovery
// but before resend obtains its locks, proving eligibility uses the subsequent read.
type resendDiscoveryAdapter struct {
	v4.Adapter
	discovered chan struct{}
	proceed    chan struct{}
}

func (a *resendDiscoveryAdapter) ListEventDeliveryStatuses(ctx context.Context, input v4.ListEventDeliveryStatusesInput) (*v4.ListEventDeliveryStatusesResult, error) {
	statuses, err := a.Adapter.ListEventDeliveryStatuses(ctx, input)
	if err != nil {
		return nil, err
	}

	close(a.discovered)
	select {
	case <-a.proceed:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	return statuses, nil
}

// isolationAdapter exercises service calls inside caller-owned snapshots.
type isolationAdapter struct {
	v4.Adapter
	client    *entdb.Client
	isolation sql.IsolationLevel
}

func (a *isolationAdapter) Tx(ctx context.Context) (context.Context, transaction.Driver, error) {
	ctx, config, driver, err := a.client.HijackTx(ctx, &sql.TxOptions{Isolation: a.isolation})
	if err != nil {
		return nil, nil, err
	}

	return ctx, entutils.NewTxDriver(driver, config), nil
}

func TestResendEventService(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	client := testDB.EntDriver.Client()
	t.Cleanup(func() {
		require.NoError(t, client.Close())

		testDB.Close(t)
	})

	logger := testutils.NewDiscardLogger(t)
	recorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, tracerProvider.Shutdown(context.WithoutCancel(t.Context()))) })
	adapter, err := notificationadapter.New(notificationadapter.Config{Client: client, Logger: logger, Tracer: tracerProvider.Tracer("adapter")})
	require.NoError(t, err)

	locker, err := lockr.NewLocker(&lockr.LockerConfig{Logger: logger})
	require.NoError(t, err)

	publisher := &recordingPublisher{Publisher: eventbus.NewMock(t)}
	config := notificationservice.Config{Adapter: adapter, EventRegistry: &testEventRegistry{}, Locker: locker, Publisher: publisher, Logger: logger, Tracer: tracerProvider.Tracer("service")}
	service, err := notificationservice.New(config)
	require.NoError(t, err)

	// Creation uses a registry; resend deliberately receives one that rejects every lookup.
	producerConfig := config
	producerConfig.EventRegistry = &testEventRegistry{payloadLookup: func(v4.EventType) (v4.PayloadValidatorFunc, error) {
		return func(context.Context, string, json.RawMessage) error { return nil }, nil
	}}
	producer, err := notificationservice.New(producerConfig)
	require.NoError(t, err)

	type fixture struct {
		event    *v4.Event
		channels []*v4.WebhookChannel
		statuses []v4.EventDeliveryStatus
	}
	createFixture := func(t *testing.T, states ...v4.EventDeliveryStatusState) fixture {
		t.Helper()

		namespace := ulid.Make().String()
		var result fixture
		for idx := range states {
			channel, err := service.CreateChannel(t.Context(), v4.CreateChannelInput{Namespace: namespace, Type: v4.ChannelTypeWebhook, Name: fmt.Sprintf("channel-%d", idx), EventTypeFilter: v4.EventTypeFilter{"v1.invoice.created"}, Config: v4.WebhookConfig{URL: "https://example.com"}})
			require.NoError(t, err)

			result.channels = append(result.channels, channel.(*v4.WebhookChannel))
		}

		result.event, err = producer.CreateEvent(t.Context(), v4.CreateEventInput{Namespace: namespace, EventType: v4.EventType{Name: "invoice.created", Version: 1}, Payload: json.RawMessage(`{"invoice":"historical"}`)})
		require.NoError(t, err)

		result.event, err = service.GetEvent(t.Context(), v4.GetEventInput{NamespacedID: result.event.NamespacedID})
		require.NoError(t, err)

		for idx, channel := range result.channels {
			status, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: namespace, EventID: result.event.ID, ChannelID: channel.ID})
			require.NoError(t, err)

			status, err = transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
				return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
					NamespacedID: status.NamespacedID, State: new(states[idx]), Reason: new("previous reason"),
					Attempts:     &[]v4.EventDeliveryAttempt{{State: v4.EventDeliveryStatusStateFailed, Timestamp: time.Now().UTC(), Response: json.RawMessage(`{"status":500}`)}},
					ProviderData: &map[string]string{"svix.baseline": "attempt-1"}, Annotations: &models.Annotations{"observed": true},
				})
			})
			require.NoError(t, err)

			result.statuses = append(result.statuses, *status)
		}

		return result
	}

	t.Run("LastValidGeneration", func(t *testing.T) {
		// Given a terminal delivery one generation below the storage limit.
		f := createFixture(t, v4.EventDeliveryStatusStateFailed)
		_, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
			return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{
				NamespacedID:       f.statuses[0].NamespacedID,
				DispatchGeneration: new(math.MaxInt32 - 1),
			})
		})
		require.NoError(t, err)

		// When resent, the last representable generation remains usable.
		require.NoError(t, service.ResendEvent(t.Context(), v4.ResendEventInput{NamespacedID: f.event.NamespacedID}))

		// Then persistence and the service agree on the integer boundary.
		status, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{
			Namespace: f.event.Namespace, EventID: f.event.ID, ChannelID: f.channels[0].ID,
		})
		require.NoError(t, err)

		require.Equal(t, math.MaxInt32, status.DispatchGeneration)
		require.Equal(t, v4.EventDeliveryStatusStateResending, status.State)
	})

	t.Run("SelectedDestinations", func(t *testing.T) {
		// Given one terminal and one active delivery, selecting only the terminal one preserves unrelated work.
		f := createFixture(t, v4.EventDeliveryStatusStateFailed, v4.EventDeliveryStatusStateSending)
		selected := []string{f.channels[0].ID}
		ctx := context.WithValue(t.Context(), session.AuthenticationSessionKey, &session.AuthenticationSession{UserID: "operator"})
		before := len(publisher.eventSnapshot())

		// Filter changes affect future Events, not the original destination set.
		_, err := service.UpdateChannel(t.Context(), v4.UpdateChannelInput{NamespacedID: f.channels[0].NamespacedID, EventTypeFilter: &v4.EventTypeFilter{"v2.other.created"}})
		require.NoError(t, err)

		require.NoError(t, service.ResendEvent(ctx, v4.ResendEventInput{NamespacedID: f.event.NamespacedID, ChannelIDs: &selected}))

		status, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: f.event.Namespace, EventID: f.event.ID, ChannelID: selected[0]})
		require.NoError(t, err)
		require.Equal(t, v4.EventDeliveryStatusStateResending, status.State)
		require.EqualValues(t, 2, status.DispatchGeneration)
		require.Empty(t, status.Reason)
		require.Equal(t, f.statuses[0].Attempts, status.Attempts)
		require.Equal(t, f.statuses[0].ProviderData, status.ProviderData)
		require.Equal(t, f.statuses[0].Annotations, status.Annotations)

		unchanged, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: f.event.Namespace, EventID: f.event.ID, ChannelID: f.channels[1].ID})
		require.NoError(t, err)
		require.Equal(t, f.statuses[1], *unchanged)

		storedEvent, err := service.GetEvent(t.Context(), v4.GetEventInput{NamespacedID: f.event.NamespacedID})
		require.NoError(t, err)
		require.Equal(t, f.event, storedEvent)
		require.Len(t, publisher.eventSnapshot(), before+1)

		notification := publisher.eventSnapshot()[before].Event.(v4.EventResendEvent)
		require.Equal(t, new("operator"), notification.UserID)
		require.Equal(t, selected, notification.ChannelIDs)
		require.Equal(t, notification.RequestedAt, notification.EventMetadata().Time)
		require.Contains(t, notification.EventName(), "event.resend_requested")

		// A second request cannot advance the same delivery while resend is active.
		require.Error(t, service.ResendEvent(ctx, v4.ResendEventInput{NamespacedID: f.event.NamespacedID, ChannelIDs: &selected}))
		require.Len(t, publisher.eventSnapshot(), before+1)

		selected[0] = "mutated"
		require.Equal(t, f.channels[0].ID, notification.ChannelIDs[0])
	})

	t.Run("AllDestinations", func(t *testing.T) {
		// Given more than one service page, omission must reset every terminal destination.
		states := make([]v4.EventDeliveryStatusState, 101)
		for idx := range states {
			states[idx] = v4.EventDeliveryStatusStateSuccess
		}

		f := createFixture(t, states...)
		require.NoError(t, service.ResendEvent(t.Context(), v4.ResendEventInput{NamespacedID: f.event.NamespacedID}))

		statuses, err := adapter.ListEventDeliveryStatuses(t.Context(), v4.ListEventDeliveryStatusesInput{ListInput: v4.ListInput{Namespace: f.event.Namespace}})
		require.NoError(t, err)
		require.Len(t, statuses.Items, 101)

		for _, status := range statuses.Items {
			require.Equal(t, v4.EventDeliveryStatusStateResending, status.State)
			require.EqualValues(t, 2, status.DispatchGeneration)
		}
	})

	t.Run("RejectSelectionAtomically", func(t *testing.T) {
		cases := []struct {
			name                        string
			state                       v4.EventDeliveryStatusState
			disabled, deleted, overflow bool
		}{
			{name: "pending", state: v4.EventDeliveryStatusStatePending},
			{name: "sending", state: v4.EventDeliveryStatusStateSending},
			{name: "resending", state: v4.EventDeliveryStatusStateResending},
			{name: "disabled", state: v4.EventDeliveryStatusStateFailed, disabled: true},
			{name: "deleted", state: v4.EventDeliveryStatusStateFailed, deleted: true},
			{name: "generation exhausted", state: v4.EventDeliveryStatusStateSuccess, overflow: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// Given a valid first destination and ineligible second one, reject without changing either.
				f := createFixture(t, v4.EventDeliveryStatusStateSuccess, tc.state)
				if tc.disabled {
					_, err := service.UpdateChannel(t.Context(), v4.UpdateChannelInput{NamespacedID: f.channels[1].NamespacedID, Disabled: new(true)})
					require.NoError(t, err)
				}

				if tc.deleted {
					require.NoError(t, service.DeleteChannel(t.Context(), v4.DeleteChannelInput{NamespacedID: f.channels[1].NamespacedID}))
				}

				if tc.overflow {
					updated, err := transaction.Run(t.Context(), adapter, func(ctx context.Context) (*v4.EventDeliveryStatus, error) {
						return adapter.UpdateEventDeliveryStatus(ctx, v4.UpdateEventDeliveryStatusInput{NamespacedID: f.statuses[1].NamespacedID, DispatchGeneration: new(math.MaxInt32)})
					})
					require.NoError(t, err)

					f.statuses[1] = *updated
				}

				before := len(publisher.eventSnapshot())
				err := service.ResendEvent(t.Context(), v4.ResendEventInput{NamespacedID: f.event.NamespacedID})
				require.Error(t, err)
				require.Len(t, publisher.eventSnapshot(), before)

				for idx, channel := range f.channels {
					actual, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: f.event.Namespace, EventID: f.event.ID, ChannelID: channel.ID})
					require.NoError(t, err)
					require.Equal(t, f.statuses[idx], *actual)
				}
			})
		}
	})

	t.Run("InvalidOrMissingSelection", func(t *testing.T) {
		// Given invalid or nonexistent destinations, the service must neither reroute nor create statuses.
		f := createFixture(t, v4.EventDeliveryStatusStateSuccess)
		cases := []struct {
			name  string
			input v4.ResendEventInput
		}{
			{name: "empty", input: v4.ResendEventInput{NamespacedID: f.event.NamespacedID, ChannelIDs: &[]string{}}},
			{name: "duplicate", input: v4.ResendEventInput{NamespacedID: f.event.NamespacedID, ChannelIDs: &[]string{f.channels[0].ID, f.channels[0].ID}}},
			{name: "missing destination", input: v4.ResendEventInput{NamespacedID: f.event.NamespacedID, ChannelIDs: &[]string{f.channels[0].ID, ulid.Make().String()}}},
			{name: "missing event", input: v4.ResendEventInput{NamespacedID: models.NamespacedID{Namespace: f.event.Namespace, ID: ulid.Make().String()}}},
			{name: "other namespace", input: v4.ResendEventInput{NamespacedID: models.NamespacedID{Namespace: ulid.Make().String(), ID: f.event.ID}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := len(publisher.eventSnapshot())
				require.Error(t, service.ResendEvent(t.Context(), tc.input))
				require.Len(t, publisher.eventSnapshot(), before)
			})
		}

		empty := createFixture(t)
		require.ErrorContains(t, service.ResendEvent(t.Context(), v4.ResendEventInput{NamespacedID: empty.event.NamespacedID}), "no existing destinations")
	})

	t.Run("Rollback", func(t *testing.T) {
		for _, mismatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("contract_mismatch_%t", mismatch), func(t *testing.T) {
				// Given a failure on the second write, the first write and publication must also roll back.
				f := createFixture(t, v4.EventDeliveryStatusStateSuccess, v4.EventDeliveryStatusStateFailed)
				faultyConfig := config
				faultyConfig.Adapter = &resendFaultAdapter{Adapter: adapter, mismatch: mismatch}
				faulty, err := notificationservice.New(faultyConfig)
				require.NoError(t, err)

				before := len(publisher.eventSnapshot())
				require.Error(t, faulty.ResendEvent(t.Context(), v4.ResendEventInput{NamespacedID: f.event.NamespacedID}))
				require.Len(t, publisher.eventSnapshot(), before)

				for idx, channel := range f.channels {
					actual, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: f.event.Namespace, EventID: f.event.ID, ChannelID: channel.ID})
					require.NoError(t, err)
					require.Equal(t, f.statuses[idx], *actual)
				}
			})
		}
	})

	t.Run("OuterTransaction", func(t *testing.T) {
		// Given an outer transaction, wakeups wait for commit and are discarded on rollback.
		f := createFixture(t, v4.EventDeliveryStatusStateFailed)
		before := len(publisher.eventSnapshot())
		rollback := errors.New("rollback")
		err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			require.NoError(t, service.ResendEvent(ctx, v4.ResendEventInput{NamespacedID: f.event.NamespacedID}))
			require.Len(t, publisher.eventSnapshot(), before)

			return rollback
		})
		require.ErrorIs(t, err, rollback)
		require.Len(t, publisher.eventSnapshot(), before)

		status, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: f.event.Namespace, EventID: f.event.ID, ChannelID: f.channels[0].ID})
		require.NoError(t, err)
		require.Equal(t, f.statuses[0], *status)

		err = transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			require.NoError(t, service.ResendEvent(ctx, v4.ResendEventInput{NamespacedID: f.event.NamespacedID}))
			require.Len(t, publisher.eventSnapshot(), before)

			return nil
		})
		require.NoError(t, err)
		require.Len(t, publisher.eventSnapshot(), before+1)
	})

	t.Run("PublicationFailure", func(t *testing.T) {
		// Given a failed publication, persisted resending state remains available to the recovery poller.
		f := createFixture(t, v4.EventDeliveryStatusStateFailed)
		publisher.failure = errors.New("bus unavailable")
		defer func() { publisher.failure = nil }()

		require.NoError(t, service.ResendEvent(t.Context(), v4.ResendEventInput{NamespacedID: f.event.NamespacedID}))

		status, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: f.event.Namespace, EventID: f.event.ID, ChannelID: f.channels[0].ID})
		require.NoError(t, err)
		require.Equal(t, v4.EventDeliveryStatusStateResending, status.State)
		require.EqualValues(t, 2, status.DispatchGeneration)
	})

	t.Run("ConcurrentResends", func(t *testing.T) {
		// Given overlapping requests with reversed destination order, only one may advance the generation.
		f := createFixture(t, v4.EventDeliveryStatusStateSuccess, v4.EventDeliveryStatusStateFailed)
		racingConfig := config
		racingConfig.Adapter = &racingEventAdapter{Adapter: adapter, ready: make(chan struct{})}
		racing, err := notificationservice.New(racingConfig)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		start := make(chan struct{})
		results := make(chan error, 2)
		for _, ids := range [][]string{{f.channels[0].ID, f.channels[1].ID}, {f.channels[1].ID, f.channels[0].ID}} {
			go func() {
				<-start
				results <- racing.ResendEvent(ctx, v4.ResendEventInput{NamespacedID: f.event.NamespacedID, ChannelIDs: &ids})
			}()
		}

		close(start)
		first, second := <-results, <-results
		require.True(t, (first == nil) != (second == nil), "one request must succeed: %v, %v", first, second)
		require.NoError(t, ctx.Err())

		losing := first
		if losing == nil {
			losing = second
		}

		require.ErrorAs(t, losing, new(*models.GenericConflictError))
		require.ErrorContains(t, losing, "delivery is not terminal")

		for _, channel := range f.channels {
			status, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: f.event.Namespace, EventID: f.event.ID, ChannelID: channel.ID})
			require.NoError(t, err)
			require.EqualValues(t, 2, status.DispatchGeneration)
		}
	})

	for name, test := range map[string]struct {
		isolation sql.IsolationLevel
		message   string
	}{
		"ChannelChangeAfterDiscovery":              {isolation: sql.LevelReadCommitted, message: "channel is disabled or deleted"},
		"ChannelChangeAfterRepeatableReadSnapshot": {isolation: sql.LevelRepeatableRead, message: "could not serialize access"},
	} {
		t.Run(name, func(t *testing.T) {
			// Given a Channel disabled after discovery, post-lock eligibility must reject the resend.
			f := createFixture(t, v4.EventDeliveryStatusStateFailed)
			discovery := &resendDiscoveryAdapter{Adapter: adapter, discovered: make(chan struct{}), proceed: make(chan struct{})}
			discoveryConfig := config
			discoveryConfig.Adapter = discovery
			competing, err := notificationservice.New(discoveryConfig)
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			result := make(chan error, 1)
			go func() {
				result <- transaction.RunWithNoValue(ctx, &isolationAdapter{Adapter: adapter, client: client, isolation: test.isolation}, func(ctx context.Context) error {
					return competing.ResendEvent(ctx, v4.ResendEventInput{NamespacedID: f.event.NamespacedID})
				})
			}()

			select {
			case <-discovery.discovered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			_, err = service.UpdateChannel(t.Context(), v4.UpdateChannelInput{NamespacedID: f.channels[0].NamespacedID, Disabled: new(true)})
			require.NoError(t, err)

			close(discovery.proceed)
			require.ErrorContains(t, <-result, test.message)

			status, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: f.event.Namespace, EventID: f.event.ID, ChannelID: f.channels[0].ID})
			require.NoError(t, err)
			require.Equal(t, f.statuses[0], *status)
		})
	}

	t.Run("ChannelLock", func(t *testing.T) {
		// Given an uncommitted Channel change, resend must wait rather than accept stale eligibility.
		f := createFixture(t, v4.EventDeliveryStatusStateFailed)
		err := transaction.RunWithNoValue(t.Context(), adapter, func(ctx context.Context) error {
			_, err := service.UpdateChannel(ctx, v4.UpdateChannelInput{NamespacedID: f.channels[0].NamespacedID, Disabled: new(true)})
			if err != nil {
				return err
			}

			competing, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()

			err = service.ResendEvent(competing, v4.ResendEventInput{NamespacedID: f.event.NamespacedID})
			require.Error(t, err)
			require.ErrorIs(t, competing.Err(), context.DeadlineExceeded)

			return nil
		})
		require.NoError(t, err)

		status, err := service.GetEventDeliveryStatus(t.Context(), v4.GetEventDeliveryStatusInput{Namespace: f.event.Namespace, EventID: f.event.ID, ChannelID: f.channels[0].ID})
		require.NoError(t, err)
		require.Equal(t, f.statuses[0], *status)
	})

	t.Run("TracingAndCancellation", func(t *testing.T) {
		// Given caller context, resend keeps the parent trace and propagates cancellation without writes.
		f := createFixture(t, v4.EventDeliveryStatusStateSuccess)
		ctx, parent := tracerProvider.Tracer("caller").Start(t.Context(), "resend")
		defer parent.End()

		require.NoError(t, service.ResendEvent(ctx, v4.ResendEventInput{NamespacedID: f.event.NamespacedID}))

		var found bool
		for _, span := range recorder.Ended() {
			if span.Name() == "notification.service.resend_event" && span.Parent().SpanID() == parent.SpanContext().SpanID() {
				found = true
			}
		}

		require.True(t, found)

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, service.ResendEvent(canceled, v4.ResendEventInput{NamespacedID: f.event.NamespacedID}), context.Canceled)
	})
}

func TestServiceEventRegistry(t *testing.T) {
	// Given the real registry and generated domain contracts, exercise validation through the service boundary.
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	client := testDB.EntDriver.Client()
	t.Cleanup(func() {
		require.NoError(t, client.Close())

		testDB.Close(t)
	})

	logger := testutils.NewDiscardLogger(t)
	tracer := noop.NewTracerProvider().Tracer("registry integration")
	adapter, err := notificationadapter.New(notificationadapter.Config{Client: client, Logger: logger, Tracer: tracer})
	require.NoError(t, err)

	locker, err := lockr.NewLocker(&lockr.LockerConfig{Logger: logger})
	require.NoError(t, err)

	namespace := ulid.Make().String()
	var domainCalls int
	var domainErr error
	systemType := v4.EventType{Name: "test.resource.created", Version: 1}
	registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{
		Logger: logger,
		Definitions: []v4.EventTypeDefinition{
			definitions.BillingInvoiceCreatedV1Definition,
			definitions.EntitlementBalanceThresholdTriggeredV1Definition,
			{EventType: systemType, PayloadJSONSchema: json.RawMessage(`{"type":"object","required":["id"],"properties":{"id":{"type":"string"}}}`)},
		},
		RuleConfigValidators: []v4.RuleConfigValidatorBinding{{
			EventType: definitions.EntitlementBalanceThresholdTriggeredV1EventType,
			Validate: func(ctx context.Context, gotNamespace string, _ json.RawMessage) error {
				domainCalls++
				require.Equal(t, namespace, gotNamespace)
				require.NoError(t, ctx.Err())

				return domainErr
			},
		}},
	})
	require.NoError(t, err)

	publisher := &recordingPublisher{Publisher: eventbus.NewMock(t)}
	service, err := notificationservice.New(notificationservice.Config{
		Adapter: adapter, EventRegistry: registry, Locker: locker, Publisher: publisher, Logger: logger, Tracer: tracer,
	})
	require.NoError(t, err)

	invoicePayload := json.RawMessage(`{
		"id":"01G65Z755AFWAKHE12NY0CQ9FH",
		"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z",
		"type":"standard","supplier":{},"customer":{"usage_attribution":{"subject_keys":[]}},
		"number":"INV-1","currency":"USD",
		"totals":{"amount":"0","charges_total":"0","discounts_total":"0","credits_total":"0",
			"taxes_inclusive_total":"0","taxes_exclusive_total":"0","taxes_total":"0","total":"0"},
		"status":"draft","status_details":{"immutable":false,"failed":false,"extended_status":"draft.created","available_actions":{}},
		"workflow":{"source_billing_profile_id":"01G65Z755AFWAKHE12NY0CQ9FH","workflow":{}}
	}`)
	ruleConfig := json.RawMessage(`{"thresholds":[{"type":"balance_value","value":10}]}`)
	balancePayload := json.RawMessage(`{
		"entitlement":{
			"type":"metered","id":"01G65Z755AFWAKHE12NY0CQ9FH",
			"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z",
			"active_from":"2026-01-01T00:00:00Z","last_reset":"2026-01-01T00:00:00Z",
			"subject_key":"customer-1","feature_key":"tokens","feature_id":"01G65Z755AFWAKHE12NY0CQ9FH",
			"current_usage_period":{"from":"2026-01-01T00:00:00Z","to":"2026-02-01T00:00:00Z"},
			"measure_usage_from":"2026-01-01T00:00:00Z",
			"usage_period":{"interval":"MONTH","anchor":"2026-01-01T00:00:00Z","interval_iso":"P1M"}
		},
		"feature":{"id":"01G65Z755AFWAKHE12NY0CQ9FH","key":"tokens","name":"Tokens",
			"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"},
		"subject":{"id":"customer-1","key":"customer-1",
			"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"},
		"value":{"has_access":true,"balance":5},"threshold":{"value":10,"type":"NUMBER"}
	}`)

	t.Run("SystemEvent", func(t *testing.T) {
		// When a system Event is created, only its payload contract applies.
		event, err := service.CreateEvent(t.Context(), v4.CreateEventInput{
			Namespace: namespace, EventType: definitions.BillingInvoiceCreatedV1EventType, Payload: invoicePayload,
		})
		require.NoError(t, err)
		require.JSONEq(t, string(invoicePayload), string(event.Payload))
		require.Nil(t, event.RuleSnapshot)
		require.Zero(t, domainCalls)
	})

	t.Run("RuleAndHistoricalSnapshot", func(t *testing.T) {
		// Given a Rule accepted by schema and domain validation, capture its evaluated configuration.
		rule, err := service.CreateRule(t.Context(), v4.CreateRuleInput{
			Namespace: namespace, Name: "Low balance", EventType: definitions.EntitlementBalanceThresholdTriggeredV1EventType, Config: ruleConfig,
		})
		require.NoError(t, err)
		require.Equal(t, 1, domainCalls)

		// When domain state changes, live configuration updates fail but historical snapshots stay valid.
		domainErr = models.NewGenericValidationError(errors.New("feature unavailable"))
		defer func() { domainErr = nil }()

		_, err = service.UpdateRule(t.Context(), v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Config: new(ruleConfig)})
		require.ErrorIs(t, err, domainErr)
		require.Equal(t, 2, domainCalls)

		stored, err := service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: rule.NamespacedID})
		require.NoError(t, err)
		require.Equal(t, rule.Revision, stored.Revision)

		event, err := service.CreateEvent(t.Context(), v4.CreateEventInput{
			Namespace: namespace, EventType: rule.EventType, Payload: balancePayload,
			RuleSnapshot: &v4.RuleSnapshot{Name: rule.Name, EventType: rule.EventType, Revision: rule.Revision, Configuration: ruleConfig},
		})
		require.NoError(t, err)
		require.NotNil(t, event.RuleSnapshot)
		require.JSONEq(t, string(ruleConfig), string(event.RuleSnapshot.Configuration))
		require.Equal(t, 2, domainCalls)
	})

	t.Run("RejectedEvents", func(t *testing.T) {
		// Given unsupported or invalid contracts, no Event or wakeup may be created.
		cases := []struct {
			name     string
			input    v4.CreateEventInput
			notFound bool
		}{
			{
				name:  "payload schema",
				input: v4.CreateEventInput{EventType: definitions.BillingInvoiceCreatedV1EventType, Payload: json.RawMessage(`{}`)},
			},
			{
				name:     "unknown version",
				input:    v4.CreateEventInput{EventType: v4.EventType{Name: definitions.BillingInvoiceCreatedV1EventType.Name, Version: 2}, Payload: invoicePayload},
				notFound: true,
			},
			{
				name: "snapshot schema",
				input: v4.CreateEventInput{
					EventType: definitions.EntitlementBalanceThresholdTriggeredV1EventType, Payload: balancePayload,
					RuleSnapshot: &v4.RuleSnapshot{Name: "Low balance", EventType: definitions.EntitlementBalanceThresholdTriggeredV1EventType, Revision: 1, Configuration: json.RawMessage(`{"thresholds":[]}`)},
				},
			},
			{
				name: "system type cannot have rule snapshot",
				input: v4.CreateEventInput{
					EventType: systemType, Payload: json.RawMessage(`{"id":"resource-1"}`),
					RuleSnapshot: &v4.RuleSnapshot{Name: "Resource", EventType: systemType, Revision: 1, Configuration: ruleConfig},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				input := tc.input
				input.Namespace = ulid.Make().String()
				before := len(publisher.eventSnapshot())
				calls := domainCalls

				event, err := service.CreateEvent(t.Context(), input)
				require.Nil(t, event)

				if tc.notFound {
					require.ErrorAs(t, err, new(*models.GenericNotFoundError))
				} else {
					require.ErrorAs(t, err, new(*models.GenericValidationError))
				}

				require.Len(t, publisher.eventSnapshot(), before)
				require.Equal(t, calls, domainCalls)

				events, err := adapter.ListEvents(t.Context(), v4.ListEventsInput{ListInput: v4.ListInput{Namespace: input.Namespace}})
				require.NoError(t, err)
				require.Empty(t, events.Items)
			})
		}
	})
}

func TestRuleServiceFeatureValidation(t *testing.T) {
	// Given the shared database, actual FeatureResolver and registered domain validators.
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEntMigrated)
	client := testDB.EntDriver.Client()
	t.Cleanup(func() {
		require.NoError(t, client.Close())

		testDB.Close(t)
	})

	logger := testutils.NewDiscardLogger(t)
	tracer := noop.NewTracerProvider().Tracer("feature validation")
	adapter, err := notificationadapter.New(notificationadapter.Config{Client: client, Logger: logger, Tracer: tracer})
	require.NoError(t, err)

	locker, err := lockr.NewLocker(&lockr.LockerConfig{Logger: logger})
	require.NoError(t, err)

	featureRepo := productcatalogadapter.NewPostgresFeatureRepo(client, logger)
	resolver, err := featureresolver.New(feature.NewFeatureConnector(featureRepo, nil, eventbus.NewMock(t)))
	require.NoError(t, err)

	registry, err := v4.NewEventRegistry(v4.EventRegistryConfig{
		Logger:      logger,
		Definitions: definitions.All(),
		RuleConfigValidators: []v4.RuleConfigValidatorBinding{
			{
				EventType: definitions.EntitlementBalanceThresholdTriggeredV1EventType,
				Validate:  entitlementnotification.BalanceThresholdRuleConfigValidator(resolver),
			},
			{
				EventType: definitions.EntitlementUsagePeriodResetV1EventType,
				Validate:  entitlementnotification.UsagePeriodResetRuleConfigValidator(resolver),
			},
		},
	})
	require.NoError(t, err)

	publisher := &recordingPublisher{Publisher: eventbus.NewMock(t)}
	service, err := notificationservice.New(notificationservice.Config{
		Adapter: adapter, EventRegistry: registry, Locker: locker, Publisher: publisher, Logger: logger, Tracer: tracer,
	})
	require.NoError(t, err)

	tests := []struct {
		name      string
		eventType v4.EventType
		config    string
	}{
		{
			name:      "balance threshold",
			eventType: definitions.EntitlementBalanceThresholdTriggeredV1EventType,
			config:    `{"thresholds":[{"type":"usage_value","value":10}],"features":[{"id":"%s"}]}`,
		},
		{
			name:      "usage period reset",
			eventType: definitions.EntitlementUsagePeriodResetV1EventType,
			config:    `{"features":[{"id":"%s"}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Given a Feature and a Rule in the same namespace.
			namespace := ulid.Make().String()
			f, err := featureRepo.CreateFeature(t.Context(), feature.CreateFeatureInputs{Namespace: namespace, Key: "calls", Name: "Calls"})
			require.NoError(t, err)

			input := v4.CreateRuleInput{
				Namespace: namespace, Name: "Rule", EventType: tt.eventType,
				Config: json.RawMessage(fmt.Sprintf(tt.config, f.ID)),
			}
			original := string(input.Config)
			rule, err := service.CreateRule(t.Context(), input)
			require.NoError(t, err)

			require.JSONEq(t, original, string(rule.Config))
			require.Equal(t, original, string(input.Config))

			// When the config is replaced with another valid config, it remains unmodified.
			rule, err = service.UpdateRule(t.Context(), v4.UpdateRuleInput{NamespacedID: rule.NamespacedID, Config: &input.Config, Disabled: new(true)})
			require.NoError(t, err)

			require.JSONEq(t, original, string(rule.Config))

			// A live Feature in another namespace cannot satisfy the same ID reference.
			otherNamespaceInput := input
			otherNamespaceInput.Namespace = ulid.Make().String()
			_, err = service.CreateRule(t.Context(), otherNamespaceInput)
			require.True(t, models.IsGenericValidationError(err), "%v", err)

			// Then archiving the Feature prevents new configs and enabling, without blocking reads.
			require.NoError(t, featureRepo.ArchiveFeature(t.Context(), feature.ArchiveFeatureInput{Namespace: namespace, ID: f.ID}))

			beforeEvents := len(publisher.ruleSnapshot())
			_, err = service.CreateRule(t.Context(), input)
			require.True(t, models.IsGenericValidationError(err), "%v", err)

			for _, update := range []v4.UpdateRuleInput{
				{NamespacedID: rule.NamespacedID, Config: &input.Config},
				{NamespacedID: rule.NamespacedID, Disabled: new(false)},
			} {
				_, err := service.UpdateRule(t.Context(), update)
				require.True(t, models.IsGenericValidationError(err), "%v", err)
			}

			stored, err := service.GetRule(t.Context(), v4.GetRuleInput{NamespacedID: rule.NamespacedID})
			require.NoError(t, err)

			require.Equal(t, rule, stored)
			require.Len(t, publisher.ruleSnapshot(), beforeEvents)

			listed, err := service.ListRules(t.Context(), v4.ListRulesInput{ListInput: v4.ListInput{Namespace: namespace}})
			require.NoError(t, err)

			require.Len(t, listed.Items, 1)
		})
	}
}
