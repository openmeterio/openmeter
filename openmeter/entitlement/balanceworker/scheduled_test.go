package balanceworker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/IBM/sarama"
	"github.com/ThreeDotsLabs/watermill"
	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/ThreeDotsLabs/watermill/pubsub/gochannel"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/openmeterio/openmeter/app/config"
	creditadapter "github.com/openmeterio/openmeter/openmeter/credit/adapter"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/events"
	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/filters"
	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/scheduler"
	metered "github.com/openmeterio/openmeter/openmeter/entitlement/metered"
	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	eventmodels "github.com/openmeterio/openmeter/openmeter/event/models"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/notification"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	progressadapter "github.com/openmeterio/openmeter/openmeter/progressmanager/adapter"
	"github.com/openmeterio/openmeter/openmeter/registry"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	streamingclickhouse "github.com/openmeterio/openmeter/openmeter/streaming/clickhouse"
	"github.com/openmeterio/openmeter/openmeter/subject"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/driver/kafka"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
	"github.com/openmeterio/openmeter/openmeter/watermill/outbox"
	"github.com/openmeterio/openmeter/openmeter/watermill/router"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestScheduledRecalculationUsesCurrentStateAndHighWatermark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a real worker, scheduler and event bus with a seed due in one minute.
		f := newScheduledWorkerFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
		f.worker.opts.PeriodicRecalculationScheduler.ClaimStarted(ctx, claim)
		event := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now().Add(time.Minute)}
		require.NoError(t, f.worker.opts.PeriodicRecalculationScheduler.Enqueue(scheduler.EnqueueInput{Claim: claim, Event: event}))
		done := make(chan error, 1)
		go func() { done <- f.worker.Run(ctx) }()
		synctest.Wait()
		require.Zero(t, f.entitlements.calls.Load())

		// When the schedule is due, it calculates current state and publishes the usual snapshot.
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, int32(1), f.entitlements.calls.Load())
		snapshots := f.snapshots(t)
		require.Len(t, snapshots, 1)
		require.True(t, time.Now().Equal(*snapshots[0].CalculatedAt))
		require.Equal(t, "customer-key", *snapshots[0].Customer.Key)
		require.Equal(t, 12.0, *snapshots[0].Value.Overage)
		require.Equal(t, snapshot.ValueOperationUpdate, snapshots[0].Operation)
		require.True(t, f.entitlements.entity.CurrentUsagePeriod.From.Equal(snapshots[0].CurrentUsagePeriod.From))
		require.True(t, f.entitlements.entity.CurrentUsagePeriod.To.Equal(snapshots[0].CurrentUsagePeriod.To))

		// Then an overdue occurrence runs again using its execution time.
		time.Sleep(time.Second)
		event.RecalculateAt = event.RecalculateAt.Add(-time.Hour)
		require.NoError(t, f.worker.opts.PeriodicRecalculationScheduler.Enqueue(scheduler.EnqueueInput{Claim: claim, Event: event}))
		synctest.Wait()
		require.Equal(t, int32(2), f.entitlements.calls.Load())
		snapshots = f.snapshots(t)
		require.Len(t, snapshots, 2)
		require.True(t, time.Now().Equal(*snapshots[1].CalculatedAt))
		require.Equal(t, []scheduler.PartitionStats{{Topic: "balance"}}, f.worker.opts.PeriodicRecalculationScheduler.Stats())
		require.NoError(t, f.worker.Close())
		require.NoError(t, <-done)
		require.Empty(t, f.worker.opts.PeriodicRecalculationScheduler.Stats())
	})
}

func TestScheduledAndLiveRecalculationSerializeThroughPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a scheduled calculation whose snapshot publication is still in flight.
		f := newScheduledWorkerFixture(t)
		release := make(chan struct{})
		f.transport.beforePublish = func(_ context.Context, attempt int32) error {
			if attempt == 1 {
				// An already-started publication may ignore cancellation.
				<-release
			}

			return nil
		}
		scheduled := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now().Add(-time.Hour)}
		scheduledDone := make(chan error, 1)
		go func() { scheduledDone <- f.worker.executeScheduledRecalculation(t.Context(), scheduled) }()
		synctest.Wait()
		require.Equal(t, int32(1), f.entitlements.calls.Load())
		require.Equal(t, int32(1), f.transport.attempts.Load())

		// When a newer Kafka event arrives, it waits through publication, not just calculation.
		time.Sleep(10 * time.Millisecond)
		live := events.RecalculateEvent{Entitlement: f.id, AsOf: time.Now(), SourceOperation: events.OperationTypeIngest, OriginalEventSource: "test-ingest"}
		msg, err := f.worker.opts.EventBus.Marshaler().Marshal(live)
		require.NoError(t, err)
		msg.SetContext(t.Context())
		liveDone := make(chan error, 1)
		go func() { liveDone <- f.worker.nonPublishingHandler.Handle(msg) }()
		synctest.Wait()
		require.Equal(t, int32(1), f.entitlements.calls.Load())
		require.Equal(t, int32(1), f.transport.attempts.Load())

		// Then publications and watermarks advance in calculation order.
		close(release)
		require.NoError(t, <-scheduledDone)
		require.NoError(t, <-liveDone)
		snapshots := f.snapshots(t)
		require.Len(t, snapshots, 2)
		require.True(t, snapshots[1].CalculatedAt.After(*snapshots[0].CalculatedAt))
		require.NoError(t, f.worker.executeScheduledRecalculation(t.Context(), scheduled))
		require.Equal(t, int32(3), f.entitlements.calls.Load(), "an overdue run uses execution time rather than the older due time")
	})
}

func TestScheduledRecalculationFailedPublicationRemainsEligible(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a publish failure after a successful value calculation.
		f := newScheduledWorkerFixture(t)
		f.transport.beforePublish = func(_ context.Context, attempt int32) error {
			if attempt == 1 {
				return errors.New("temporary publish failure")
			}

			return nil
		}
		event := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now().Add(-time.Hour)}

		// When publication fails, return the error without retrying.
		require.ErrorContains(t, f.worker.executeScheduledRecalculation(t.Context(), event), "temporary publish failure")
		require.Equal(t, int32(1), f.entitlements.calls.Load())
		require.Equal(t, int32(1), f.transport.attempts.Load())
		require.Empty(t, f.snapshots(t))

		// Then an older live event still calculates and publishes: the failed
		// scheduled publication must not have advanced the watermark.
		require.NoError(t, f.worker.handleEntitlementEvent(t.Context(), f.id,
			WithEventAt(event.RecalculateAt), WithSnapshotSource("live")))
		require.Equal(t, int32(2), f.entitlements.calls.Load())
		require.Equal(t, int32(2), f.transport.attempts.Load())
		require.Len(t, f.snapshots(t), 1)

		// Successful publication makes that same older live event unnecessary.
		require.NoError(t, f.worker.handleEntitlementEvent(t.Context(), f.id,
			WithEventAt(event.RecalculateAt), WithSnapshotSource("live")))
		require.Equal(t, int32(2), f.entitlements.calls.Load())
		require.Equal(t, int32(2), f.transport.attempts.Load())
		require.Len(t, f.snapshots(t), 1)
	})
}

func TestScheduledRecalculationUsesCallerDeadlineWithoutRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a value query that waits for cancellation, with a one-second Kafka timeout.
		f := newScheduledWorkerFixture(t)
		f.entitlements.query = func(ctx context.Context, _ time.Time) (entitlement.EntitlementValue, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		started := time.Now()
		event := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: started}

		// When the scheduler supplies a longer deadline, ignore the Kafka timeout.
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		err := f.worker.executeScheduledRecalculation(ctx, event)

		// Then only one calculation runs, using the supplied deadline.
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, int32(1), f.entitlements.calls.Load())
		require.Equal(t, 3*time.Second, time.Since(started))
		require.Empty(t, f.worker.calculations.ongoing)
		require.Zero(t, f.transport.attempts.Load())
	})
}

func TestScheduledRecalculationClaimLossCancelsWithoutPublishing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given one in-flight calculation and a second seed owned by the same claim.
		f := newScheduledWorkerFixture(t)
		f.entitlements.query = func(ctx context.Context, _ time.Time) (entitlement.EntitlementValue, error) {
			<-ctx.Done()
			// Even a connector returning a value after cancellation must not publish it.
			return &metered.MeteredEntitlementValue{Balance: 1}, nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
		f.worker.opts.PeriodicRecalculationScheduler.ClaimStarted(ctx, claim)
		event := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now()}
		require.NoError(t, f.worker.opts.PeriodicRecalculationScheduler.Enqueue(scheduler.EnqueueInput{Claim: claim, Event: event}))
		event.Entitlement.ID = "pending"
		event.RecalculateAt = time.Now().Add(time.Hour)
		require.NoError(t, f.worker.opts.PeriodicRecalculationScheduler.Enqueue(scheduler.EnqueueInput{Claim: claim, Event: event}))
		done := make(chan error, 1)
		go func() { done <- f.worker.Run(ctx) }()
		synctest.Wait()
		require.Equal(t, int32(1), f.entitlements.calls.Load())

		// When the partition is revoked, both the running calculation and pending seed disappear.
		f.worker.opts.PeriodicRecalculationScheduler.ClaimStopped(claim)
		synctest.Wait()

		// Then no retry or snapshot escapes the old claim; a replacement starts empty.
		require.Zero(t, f.transport.attempts.Load())
		require.Empty(t, f.worker.opts.PeriodicRecalculationScheduler.Stats())
		claim.ID++
		f.worker.opts.PeriodicRecalculationScheduler.ClaimStarted(ctx, claim)
		require.Equal(t, []scheduler.PartitionStats{{Topic: "balance"}}, f.worker.opts.PeriodicRecalculationScheduler.Stats())
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Equal(t, int32(1), f.entitlements.calls.Load())
		cancel()
		require.NoError(t, <-done)
	})
}

func TestScheduledRecalculationPreservesResetAndNotificationFiltering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a completed ordinary calculation with a fresh high-watermark.
		f := newScheduledWorkerFixture(t)
		event := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now().Add(-time.Hour)}
		require.NoError(t, f.worker.executeScheduledRecalculation(t.Context(), event))

		// When a reset arrives, it still calculates at the current usage period start.
		require.NoError(t, f.worker.handleEntitlementEvent(t.Context(), f.id,
			WithSnapshotSource("reset"), WithEventAt(f.entitlements.entity.CurrentUsagePeriod.From), WithSourceOperation(snapshot.ValueOperationReset)))
		snapshots := f.snapshots(t)
		require.Len(t, snapshots, 2)
		require.Equal(t, snapshot.ValueOperationReset, snapshots[1].Operation)
		require.True(t, f.entitlements.entity.CurrentUsagePeriod.From.Equal(*snapshots[1].CalculatedAt))

		// Then reset does not move the ordinary high-watermark backwards.
		require.NoError(t, f.worker.handleEntitlementEvent(t.Context(), f.id,
			WithEventAt(time.Now().Add(-time.Minute)), WithSnapshotSource("live")))
		require.Equal(t, int32(2), f.entitlements.calls.Load())

		// An entitlement with no matching notification rule needs no scheduled calculation.
		excluded := newScheduledWorkerFixture(t)
		excluded.notifications.features = []string{"another-feature"}
		require.NoError(t, excluded.worker.executeScheduledRecalculation(t.Context(), event))
		require.Zero(t, excluded.entitlements.calls.Load())
		require.Zero(t, excluded.transport.attempts.Load())
	})
}

func TestCalculationLockCancellationAndIndependence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a held entitlement lock and a waiting calculation of the same entitlement.
		locks := &calculationLocks{}
		key := models.NamespacedID{Namespace: "test", ID: "ent"}
		lease, err := locks.acquire(t.Context(), calculationLockInput{Entitlement: key, Operation: snapshot.ValueOperationUpdate, Source: EventSourceLive})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := locks.acquire(ctx, calculationLockInput{Entitlement: key, Operation: snapshot.ValueOperationUpdate, Source: EventSourceLive})
			done <- err
		}()
		synctest.Wait()

		// When another namespace uses the same ID it is independent, and canceled waiters exit promptly.
		otherKey := models.NamespacedID{Namespace: "other", ID: key.ID}
		other, err := locks.acquire(t.Context(), calculationLockInput{Entitlement: otherKey, Operation: snapshot.ValueOperationUpdate, Source: EventSourceLive})
		require.NoError(t, err)
		other.release()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		lease.release()

		// Then a canceled waiter has not retained ownership or prevented future calculations.
		next, err := locks.acquire(t.Context(), calculationLockInput{Entitlement: key, Operation: snapshot.ValueOperationUpdate, Source: EventSourceLive})
		require.NoError(t, err)
		next.release()
	})
}

func TestScheduledSeedRequiresDeliveryMetadata(t *testing.T) {
	f := newScheduledWorkerFixture(t)
	event := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now()}
	require.ErrorContains(t, f.worker.enqueueScheduledRecalculation(t.Context(), &event), "partition metadata")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, f.worker.enqueueScheduledRecalculation(ctx, &event), context.Canceled)
	require.Empty(t, f.worker.opts.PeriodicRecalculationScheduler.Stats())
}

type scheduledWorkerFixture struct {
	worker        *Worker
	id            models.NamespacedID
	entitlements  *scheduledEntitlementService
	notifications *scheduledNotificationService
	transport     *scheduledTestTransport
}

func newScheduledWorkerFixture(t *testing.T) *scheduledWorkerFixture {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	meter := noop.NewMeterProvider().Meter("test")
	schedules, err := scheduler.New(scheduler.Config{
		Timeout:      120 * time.Second,
		Workers:      1,
		MaxQueueSize: 2_000_000,
		Logger:       logger,
		MetricMeter:  meter,
	})
	require.NoError(t, err)
	transport := &scheduledTestTransport{}
	bus, err := eventbus.New(eventbus.Options{
		Publisher:    transport,
		TopicMapping: eventbus.TopicMapping{SystemEventsTopic: "system", IngestEventsTopic: "ingest", BalanceWorkerEventsTopic: "balance"},
		Logger:       logger,
	})
	require.NoError(t, err)
	entitlements := &scheduledEntitlementService{entity: entitlement.Entitlement{
		Namespace:          "test",
		ID:                 "ent",
		CustomerID:         "customer",
		FeatureID:          "feature",
		FeatureKey:         "feature-key",
		EntitlementType:    entitlement.EntitlementTypeMetered,
		CurrentUsagePeriod: &timeutil.ClosedPeriod{From: time.Now().Add(-24 * time.Hour), To: time.Now().Add(24 * time.Hour)},
	}}
	notifications := &scheduledNotificationService{}
	subscriber := gochannel.NewGoChannel(gochannel.Config{}, watermill.NewSlogLogger(logger))
	t.Cleanup(func() { require.NoError(t, subscriber.Close()) })
	worker, err := New(WorkerOptions{
		SystemEventsTopic:              "system",
		IngestEventsTopic:              "ingest",
		BalanceWorkerEventsTopic:       "balance",
		PeriodicRecalculationScheduler: schedules,
		Router: router.Options{
			Subscriber:  subscriber,
			Publisher:   transport,
			Logger:      logger,
			MetricMeter: meter,
			Tracer:      tracenoop.NewTracerProvider().Tracer("test"),
			Config: config.ConsumerConfiguration{
				ConsumerGroupName: "test",
				ProcessingTimeout: time.Second,
				Retry:             config.RetryConfiguration{MaxRetries: 3, InitialInterval: time.Millisecond, MaxInterval: time.Millisecond},
			},
		},
		EventBus:               bus,
		Entitlement:            &registry.Entitlement{Entitlement: entitlements, Feature: &scheduledFeatureConnector{}},
		Repo:                   &scheduledTestRepo{},
		NotificationService:    notifications,
		Subject:                &scheduledSubjectService{},
		Customer:               &scheduledCustomerService{},
		MetricMeter:            meter,
		Logger:                 logger,
		HighWatermarkCacheSize: 10,
	})
	require.NoError(t, err)

	return &scheduledWorkerFixture{worker: worker, id: models.NamespacedID{Namespace: "test", ID: "ent"}, entitlements: entitlements, notifications: notifications, transport: transport}
}

func (f *scheduledWorkerFixture) snapshots(t *testing.T) []snapshot.SnapshotEvent {
	t.Helper()
	f.transport.mu.Lock()
	messages := slices.Clone(f.transport.messages)
	f.transport.mu.Unlock()
	snapshots := make([]snapshot.SnapshotEvent, len(messages))
	for i, msg := range messages {
		require.NoError(t, f.worker.opts.EventBus.Marshaler().Unmarshal(msg, &snapshots[i]))
	}

	return snapshots
}

type scheduledTestTransport struct {
	mu            sync.Mutex
	messages      []*message.Message
	topics        []string
	attempts      atomic.Int32
	beforePublish func(context.Context, int32) error
}

func (p *scheduledTestTransport) Publish(topic string, messages ...*message.Message) error {
	for _, msg := range messages {
		attempt := p.attempts.Add(1)
		if p.beforePublish != nil {
			if err := p.beforePublish(msg.Context(), attempt); err != nil {
				return err
			}
		}

		p.mu.Lock()
		p.messages = append(p.messages, msg)
		p.topics = append(p.topics, topic)
		p.mu.Unlock()
	}

	return nil
}
func (*scheduledTestTransport) Close() error { return nil }

type scheduledEntitlementService struct {
	entitlement.Service
	entity     entitlement.Entitlement
	calls      atomic.Int32
	query      func(context.Context, time.Time) (entitlement.EntitlementValue, error)
	beforeList func(context.Context)
}

func (s *scheduledEntitlementService) ListEntitlements(ctx context.Context, _ entitlement.ListEntitlementsParams) (pagination.Result[entitlement.Entitlement], error) {
	if s.beforeList != nil {
		s.beforeList(ctx)
	}

	return pagination.Result[entitlement.Entitlement]{Items: []entitlement.Entitlement{s.entity}}, nil
}

func (s *scheduledEntitlementService) GetEntitlementValue(ctx context.Context, _, _, _ string, at time.Time) (entitlement.EntitlementValue, error) {
	s.calls.Add(1)
	if s.query != nil {
		return s.query(ctx, at)
	}

	return &metered.MeteredEntitlementValue{UsageInPeriod: 32, Overage: 12, TotalAvailableGrantAmount: 20}, nil
}

type scheduledFeatureConnector struct{ feature.FeatureConnector }

func (*scheduledFeatureConnector) GetFeature(_ context.Context, namespace, id string, _ feature.IncludeArchivedFeature) (*feature.Feature, error) {
	return &feature.Feature{Namespace: namespace, ID: id, Key: "feature-key"}, nil
}

type scheduledNotificationService struct {
	notification.Service
	features []string
}

func (s *scheduledNotificationService) ListRules(context.Context, notification.ListRulesInput) (notification.ListRulesResult, error) {
	return notification.ListRulesResult{Items: []notification.Rule{{Config: notification.RuleConfig{BalanceThreshold: &notification.BalanceThresholdRuleConfig{Features: s.features}}}}}, nil
}

type scheduledCustomerService struct{ customer.Service }

func (*scheduledCustomerService) GetCustomer(_ context.Context, input customer.GetCustomerInput) (*customer.Customer, error) {
	return &customer.Customer{Namespace: input.CustomerID.Namespace, ID: input.CustomerID.ID, Name: "Test customer", Key: lo.ToPtr("customer-key"), CreatedAt: time.Now().Add(-time.Hour), UpdatedAt: time.Now().Add(-time.Hour)}, nil
}

type (
	scheduledSubjectService struct{ subject.Service }
	scheduledTestRepo       struct{ BalanceWorkerRepository }
)

func TestScheduledSeedKafkaDeliveryDoesNotBlockLiveWork(t *testing.T) {
	// Given a real Kafka subscriber and router, backed by Sarama's protocol test broker.
	f := newScheduledWorkerFixture(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	subscriber, err := kafka.NewSubscriber(kafka.SubscriberOptions{
		Broker: kafka.BrokerOptions{
			KafkaConfig: config.KafkaConfiguration{Broker: listener.Addr().String()},
			ClientID:    "test-schedule", Logger: f.worker.opts.Logger, MetricMeter: f.worker.opts.MetricMeter,
		},
		ConsumerGroupName: "test",
		PartitionObserver: f.worker.opts.PeriodicRecalculationScheduler,
	})
	require.NoError(t, err)
	defer subscriber.Close()
	// Configure Sarama's process-global logger before starting the mock broker goroutines.
	broker := sarama.NewMockBrokerListener(t, 0, listener)
	defer broker.Close()
	broker.SetLatency(time.Millisecond)
	seed := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now().Add(time.Hour)}
	live := events.RecalculateEvent{Entitlement: f.id, AsOf: time.Now(), OriginalEventSource: "test-ingest", SourceOperation: events.OperationTypeIngest}
	seedMsg, err := f.worker.opts.EventBus.Marshaler().Marshal(seed)
	require.NoError(t, err)
	liveMsg, err := f.worker.opts.EventBus.Marshaler().Marshal(live)
	require.NoError(t, err)
	fetch := &sarama.FetchResponse{Version: 12}
	for i, msg := range []*message.Message{seedMsg, liveMsg} {
		fetch.AddRecord("balance", 0, sarama.StringEncoder("ent"), sarama.ByteEncoder(msg.Payload), int64(i))
		record := fetch.Blocks["balance"][0].RecordsSet[0].RecordBatch.Records[i]
		for key, value := range msg.Metadata {
			record.Headers = append(record.Headers, &sarama.RecordHeader{Key: []byte(key), Value: []byte(value)})
		}
	}

	fetch.Blocks["balance"][0].HighWaterMarkOffset = 2
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest":        sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).SetLeader("balance", 0, broker.BrokerID()),
		"OffsetRequest":          sarama.NewMockOffsetResponse(t).SetOffset("balance", 0, sarama.OffsetOldest, 0).SetOffset("balance", 0, sarama.OffsetNewest, 2),
		"FindCoordinatorRequest": sarama.NewMockFindCoordinatorResponse(t).SetCoordinator(sarama.CoordinatorGroup, "test", broker),
		"HeartbeatRequest":       sarama.NewMockHeartbeatResponse(t),
		"JoinGroupRequest":       sarama.NewMockJoinGroupResponse(t).SetGroupProtocol(sarama.RangeBalanceStrategyName).SetMemberId("member").SetLeaderId("leader"),
		"SyncGroupRequest":       sarama.NewMockSyncGroupResponse(t).SetMemberAssignment(&sarama.ConsumerGroupMemberAssignment{Topics: map[string][]int32{"balance": {0}}}),
		"OffsetFetchRequest":     sarama.NewMockOffsetFetchResponse(t).SetOffset("test", "balance", 0, 0, "", sarama.ErrNoError),
		"FetchRequest":           sarama.NewMockSequence(fetch, sarama.NewMockFetchResponse(t, 1).SetHighWaterMark("balance", 0, 2)),
		"OffsetCommitRequest":    sarama.NewMockOffsetCommitResponse(t),
		"LeaveGroupRequest":      sarama.NewMockLeaveGroupResponse(t),
	})
	r, err := message.NewRouter(message.RouterConfig{}, watermill.NewSlogLogger(f.worker.opts.Logger))
	require.NoError(t, err)
	defer r.Close()
	r.AddConsumerHandler("balance", "balance", subscriber, f.worker.nonPublishingHandler.Handle)
	published := make(chan struct{}, 1)
	f.transport.beforePublish = func(context.Context, int32) error { published <- struct{}{}; return nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()

	// When the future seed is followed by live work on the same Kafka partition,
	// the live event completes without waiting for the seed's due time.
	select {
	case <-published:
	case <-time.After(5 * time.Second):
		t.Fatal("Kafka seed blocked live work or was not handled")
	}

	// Then the seed is in the claim-owned queue and the ordinary calculation ran once.
	require.Equal(t, []scheduler.PartitionStats{{Topic: "balance", Pending: 1}}, f.worker.opts.PeriodicRecalculationScheduler.Stats())
	require.Equal(t, int32(1), f.entitlements.calls.Load())
	cancel()
	require.NoError(t, r.Close())
	require.NoError(t, <-done)
	require.Empty(t, f.worker.opts.PeriodicRecalculationScheduler.Stats(), "subscriber shutdown must revoke queued work")
}

func TestCalculationLockIndependentPeriodicCalculations(t *testing.T) {
	// Given a current-state calculation running for one entitlement.
	locks := &calculationLocks{}
	first := models.NamespacedID{Namespace: "test", ID: "first"}
	lease, err := locks.acquire(t.Context(), calculationLockInput{Entitlement: first, Operation: snapshot.ValueOperationUpdate, Source: EventSourceLive})
	require.NoError(t, err)
	lease.markCalculating()

	// When another entitlement is scheduled, it proceeds independently.
	second := models.NamespacedID{Namespace: "test", ID: "second"}
	other, err := locks.acquire(t.Context(), calculationLockInput{Entitlement: second, Operation: snapshot.ValueOperationUpdate, Source: EventSourcePeriodicRecalculation})
	require.NoError(t, err)
	require.NotNil(t, other)
	other.markCalculating()
	lease.release()

	// Then removing the first calculation preserves the second's busy-skip behavior.
	duplicate, err := locks.acquire(t.Context(), calculationLockInput{Entitlement: second, Operation: snapshot.ValueOperationUpdate, Source: EventSourcePeriodicRecalculation})
	require.NoError(t, err)
	require.Nil(t, duplicate)
	other.release()
	require.Empty(t, locks.ongoing)
}

func TestRecalculationTimeMetricsBySource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a worker with a collecting meter for the shared calculation histogram.
		f := newScheduledWorkerFixture(t)
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { require.NoError(t, provider.Shutdown(t.Context())) }()

		f.worker.opts.MetricMeter = provider.Meter("test")
		require.NoError(t, f.worker.initMetrics())

		// When the scheduled callback and Kafka handler each calculate a balance.
		scheduled := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now()}
		require.NoError(t, f.worker.executeScheduledRecalculation(t.Context(), scheduled))
		time.Sleep(time.Second)

		live := events.RecalculateEvent{
			Entitlement:         f.id,
			AsOf:                time.Now(),
			SourceOperation:     events.OperationTypeIngest,
			OriginalEventSource: "test-ingest",
		}
		msg, err := f.worker.opts.EventBus.Marshaler().Marshal(live)
		require.NoError(t, err)
		msg.SetContext(t.Context())
		require.NoError(t, f.worker.nonPublishingHandler.Handle(msg))
		require.Len(t, f.snapshots(t), 2)

		// A failed value calculation must not count as another successful observation.
		time.Sleep(time.Second)
		queryErr := errors.New("calculation failed")
		f.entitlements.query = func(context.Context, time.Time) (entitlement.EntitlementValue, error) {
			return nil, queryErr
		}
		require.ErrorIs(t, f.worker.executeScheduledRecalculation(t.Context(), scheduled), queryErr)

		// Then the histogram contains one observation per source, retaining the type label.
		metrics := readScheduledMetrics(t, reader)
		histogram, ok := metrics[metricNameRecalculationTime].(metricdata.Histogram[int64])
		require.True(t, ok)
		require.Len(t, histogram.DataPoints, 2)

		counts := make(map[string]uint64)
		for _, point := range histogram.DataPoints {
			source, ok := point.Attributes.Value(attribute.Key("source"))
			require.True(t, ok)
			entitlementType, ok := point.Attributes.Value(attribute.Key("entitlement_type"))
			require.True(t, ok)
			require.Equal(t, "metered", entitlementType.AsString())
			counts[source.AsString()] += point.Count
		}

		require.Equal(t, map[string]uint64{"live": 1, "periodic_recalculation": 1}, counts)
	})
}

func TestScheduledRecalculationMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given real scheduler instruments, its worker callback, and one future seed.
		f := newScheduledWorkerFixture(t)
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { require.NoError(t, provider.Shutdown(t.Context())) }()
		schedules, err := scheduler.New(scheduler.Config{
			Timeout:      120 * time.Second,
			Workers:      1,
			MaxQueueSize: 2_000_000,
			Logger:       f.worker.opts.Logger,
			MetricMeter:  provider.Meter("test"),
		})
		require.NoError(t, err)
		f.worker.opts.PeriodicRecalculationScheduler = schedules
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claim := kafka.PartitionClaim{Topic: "balance", Partition: 2, ID: 1}
		schedules.ClaimStarted(ctx, claim)
		queued := events.ScheduleRecalculationEvent{Entitlement: models.NamespacedID{Namespace: "test", ID: "future"}, RecalculateAt: time.Now().Add(time.Hour)}
		require.NoError(t, schedules.Enqueue(scheduler.EnqueueInput{Claim: claim, Event: queued}))
		done := make(chan error, 1)
		go func() { done <- schedules.Run(ctx, f.worker.executeScheduledRecalculation) }()

		// When two runs succeed, one fails, and one is canceled, count each outcome.
		event := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now().Add(-time.Hour)}
		for range 2 {
			require.NoError(t, schedules.Enqueue(scheduler.EnqueueInput{Claim: claim, Event: event}))
			synctest.Wait()
		}

		time.Sleep(time.Second)
		event.RecalculateAt = time.Now()
		f.entitlements.query = func(context.Context, time.Time) (entitlement.EntitlementValue, error) {
			return nil, errors.New("query failed")
		}
		require.NoError(t, schedules.Enqueue(scheduler.EnqueueInput{Claim: claim, Event: event}))
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		f.entitlements.query = func(ctx context.Context, _ time.Time) (entitlement.EntitlementValue, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		require.NoError(t, schedules.Enqueue(scheduler.EnqueueInput{Claim: claim, Event: event}))
		synctest.Wait()
		metrics := readScheduledMetrics(t, reader)
		pending := metrics["balance_worker.scheduled.pending"].(metricdata.Gauge[int64])
		require.Len(t, pending.DataPoints, 1)
		require.Equal(t, int64(1), pending.DataPoints[0].Value)
		require.Equal(t, attribute.NewSet(attribute.String("topic", "balance"), attribute.Int("partition", 2)), pending.DataPoints[0].Attributes)
		schedules.ClaimStopped(claim)
		synctest.Wait()

		// Then revoked partitions disappear and final outcomes include the canceled callback.
		metrics = readScheduledMetrics(t, reader)
		outcomes := make(map[string]int64)
		for _, point := range metrics["balance_worker.scheduled.executions"].(metricdata.Sum[int64]).DataPoints {
			outcome, ok := point.Attributes.Value("outcome")
			require.True(t, ok)
			outcomes[outcome.AsString()] = point.Value
		}

		require.Equal(t, map[string]int64{"success": 2, "error": 1, "canceled": 1}, outcomes)
		require.Contains(t, metrics, "balance_worker.scheduled.duration")
		require.Contains(t, metrics, "balance_worker.scheduled.lateness")
		if pending, ok := metrics["balance_worker.scheduled.pending"]; ok {
			require.Empty(t, pending.(metricdata.Gauge[int64]).DataPoints)
		}

		cancel()
		require.NoError(t, <-done)
	})
}

func readScheduledMetrics(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricdata.Aggregation {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &collected))
	metrics := make(map[string]metricdata.Aggregation)
	for _, scope := range collected.ScopeMetrics {
		for _, item := range scope.Metrics {
			metrics[item.Name] = item.Data
		}
	}

	return metrics
}

func TestPeriodicDuplicateSkipsRunningLiveCalculation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a live calculation blocked in publication for this entitlement.
		f := newScheduledWorkerFixture(t)
		release := make(chan struct{})
		f.transport.beforePublish = func(ctx context.Context, attempt int32) error {
			if attempt == 1 {
				select {
				case <-release:
					return errors.New("publish failed")
				case <-ctx.Done():
					return ctx.Err()
				}
			}

			return nil
		}
		first := make(chan error, 1)
		go func() {
			first <- f.worker.handleEntitlementEvent(t.Context(), f.id, WithEventAt(time.Now()), WithSnapshotSource("live"))
		}()
		synctest.Wait()
		event := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now().Add(-time.Hour)}

		// When a periodic duplicate arrives, it skips immediately; newer live work still waits.
		require.NoError(t, f.worker.executeScheduledRecalculation(t.Context(), event))
		require.Equal(t, int32(1), f.entitlements.calls.Load())
		time.Sleep(10 * time.Millisecond)
		newer := make(chan error, 1)
		go func() {
			newer <- f.worker.handleEntitlementEvent(t.Context(), f.id, WithEventAt(time.Now()), WithSnapshotSource("new-live"))
		}()
		synctest.Wait()
		require.Equal(t, int32(1), f.entitlements.calls.Load())

		// Then failure of the first publication does not revive the disposable periodic
		// seed, but the newer live event still calculates and publishes successfully.
		close(release)
		require.ErrorContains(t, <-first, "publish failed")
		require.NoError(t, <-newer)
		require.Equal(t, int32(2), f.entitlements.calls.Load())
		require.Len(t, f.snapshots(t), 1)
	})
}

func TestPeriodicCalculationWaitsForOngoingReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a reset snapshot being published at the historical period start.
		f := newScheduledWorkerFixture(t)
		release := make(chan struct{})
		f.transport.beforePublish = func(ctx context.Context, attempt int32) error {
			if attempt == 1 {
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}

			return nil
		}
		reset := make(chan error, 1)
		go func() {
			reset <- f.worker.handleEntitlementEvent(t.Context(), f.id, WithEventAt(time.Now()), WithSnapshotSource("reset"), WithSourceOperation(snapshot.ValueOperationReset))
		}()
		synctest.Wait()
		event := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now().Add(-time.Hour)}
		periodic := make(chan error, 1)
		go func() { periodic <- f.worker.executeScheduledRecalculation(t.Context(), event) }()
		synctest.Wait()

		// When a periodic update arrives, the reset cannot substitute for a current balance.
		select {
		case err := <-periodic:
			t.Fatalf("periodic work was skipped behind a reset: %v", err)
		default:
		}

		require.Equal(t, int32(1), f.entitlements.calls.Load())
		close(release)
		require.NoError(t, <-reset)
		require.NoError(t, <-periodic)

		// Then both snapshots are published, with their original distinct calculation times.
		snapshots := f.snapshots(t)
		require.Len(t, snapshots, 2)
		require.Equal(t, snapshot.ValueOperationReset, snapshots[0].Operation)
		require.Equal(t, snapshot.ValueOperationUpdate, snapshots[1].Operation)
		require.True(t, f.entitlements.entity.CurrentUsagePeriod.From.Equal(*snapshots[0].CalculatedAt))
		require.True(t, snapshots[1].CalculatedAt.After(*snapshots[0].CalculatedAt))
	})
}

func TestPeriodicDuplicateWaitsForFilteringWithoutCalculation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a live event still checking whether its older event time is in scope.
		locks := &calculationLocks{}
		key := models.NamespacedID{Namespace: "test", ID: "ent"}
		live, err := locks.acquire(t.Context(), calculationLockInput{Entitlement: key, Operation: snapshot.ValueOperationUpdate, Source: EventSourceLive})
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() {
			periodic, err := locks.acquire(t.Context(), calculationLockInput{Entitlement: key, Operation: snapshot.ValueOperationUpdate, Source: EventSourcePeriodicRecalculation})
			if err == nil {
				if periodic == nil {
					err = errors.New("filter-only work incorrectly satisfied the periodic seed")
				} else {
					periodic.release()
				}
			}

			done <- err
		}()
		synctest.Wait()

		// When the old event is filtered out, it releases ownership without ever calculating.
		select {
		case err := <-done:
			t.Fatalf("periodic work skipped before filtering completed: %v", err)
		default:
		}

		live.release()

		// Then the periodic seed acquires ownership and can calculate the current balance.
		require.NoError(t, <-done)
	})
}

func TestLiveEventPreemptsPeriodicThroughRouter(t *testing.T) {
	for _, tc := range []struct {
		name      string
		operation events.OperationType
		expected  snapshot.ValueOperationType
	}{
		{name: "reset", operation: events.OperationTypeMeteredEntitlementReset, expected: snapshot.ValueOperationReset},
		{name: "ingest", operation: events.OperationTypeIngest, expected: snapshot.ValueOperationUpdate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Given periodic work that would take 90 seconds, and the real live
				// router with 30-second attempts, a one-minute retry budget and DLQ.
				f := newScheduledWorkerFixture(t)
				reader := sdkmetric.NewManualReader()
				provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
				defer func() { require.NoError(t, provider.Shutdown(t.Context())) }()
				var logs bytes.Buffer
				schedules, err := scheduler.New(scheduler.Config{
					Workers:      4,
					Timeout:      120 * time.Second,
					MaxQueueSize: 2_000_000,
					Logger:       slog.New(slog.NewTextHandler(&logs, nil)),
					MetricMeter:  provider.Meter("test"),
				})
				require.NoError(t, err)
				f.worker.opts.PeriodicRecalculationScheduler = schedules
				cleanup := make(chan struct{})
				var queryTimes []time.Time
				f.entitlements.query = func(ctx context.Context, at time.Time) (entitlement.EntitlementValue, error) {
					queryTimes = append(queryTimes, at)
					if f.entitlements.calls.Load() == 1 {
						select {
						case <-time.After(90 * time.Second):
						case <-ctx.Done():
							<-cleanup
							return nil, ctx.Err()
						}
					}

					return &metered.MeteredEntitlementValue{Balance: 1}, nil
				}
				opts := f.worker.opts.Router
				opts.Config.ProcessingTimeout = 30 * time.Second
				opts.Config.Retry = config.RetryConfiguration{
					MaxRetries:      10,
					InitialInterval: 10 * time.Millisecond,
					MaxInterval:     time.Second,
					MaxElapsedTime:  time.Minute,
				}
				opts.Config.DLQ = config.DLQConfiguration{Enabled: true, Topic: "dlq"}
				r, err := router.NewDefaultRouter(opts)
				require.NoError(t, err)
				r.AddConsumerHandler("live", "balance", opts.Subscriber, f.worker.nonPublishingHandler.Handle)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				routerDone := make(chan error, 1)
				go func() { routerDone <- r.Run(ctx) }()
				<-r.Running()
				claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
				schedules.ClaimStarted(ctx, claim)
				require.NoError(t, schedules.Enqueue(scheduler.EnqueueInput{
					Claim: claim,
					Event: events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now()},
				}))
				scheduledDone := make(chan error, 1)
				go func() { scheduledDone <- schedules.Run(ctx, f.worker.executeScheduledRecalculation) }()
				synctest.Wait()
				require.Equal(t, int32(1), f.entitlements.calls.Load())

				// When live work arrives, cancellation cannot hand off the lock
				// until the periodic query has finished cleaning up.
				started := time.Now()
				var live marshaler.Event = events.RecalculateEvent{Entitlement: f.id, AsOf: started, OriginalEventSource: "live", SourceOperation: tc.operation}
				if tc.expected == snapshot.ValueOperationReset {
					live = metered.EntitlementResetEventV3{
						EntitlementID:    f.id.ID,
						Namespace:        eventmodels.NamespaceID{ID: f.id.Namespace},
						CustomerID:       f.entitlements.entity.CustomerID,
						ResetAt:          f.entitlements.entity.CurrentUsagePeriod.From,
						ResetRequestedAt: started,
					}
				}

				msg, err := f.worker.opts.EventBus.Marshaler().Marshal(live)
				require.NoError(t, err)
				msg.SetContext(ctx)
				require.NoError(t, opts.Subscriber.(*gochannel.GoChannel).Publish("balance", msg))
				synctest.Wait()
				require.Equal(t, int32(1), f.entitlements.calls.Load())
				require.Zero(t, f.transport.attempts.Load())
				time.Sleep(time.Second)
				close(cleanup)
				synctest.Wait()

				// Then only the live snapshot is published, before the first attempt
				// expires. Preemption is counted separately and is never retried.
				require.Equal(t, time.Second, time.Since(started))
				require.Equal(t, int32(2), f.entitlements.calls.Load())
				require.Equal(t, []string{"system"}, f.transport.topics, "nothing should be delivered to DLQ")
				snapshots := f.snapshots(t)
				require.Len(t, snapshots, 1)
				require.Equal(t, tc.expected, snapshots[0].Operation)
				expectedAt := time.Now()
				if tc.expected == snapshot.ValueOperationReset {
					expectedAt = f.entitlements.entity.CurrentUsagePeriod.From
				}

				require.True(t, expectedAt.Equal(queryTimes[1]))
				require.True(t, expectedAt.Equal(*snapshots[0].CalculatedAt))
				metrics := readScheduledMetrics(t, reader)
				executions := metrics["balance_worker.scheduled.executions"].(metricdata.Sum[int64])
				require.Len(t, executions.DataPoints, 1)
				require.Equal(t, int64(1), executions.DataPoints[0].Value)
				require.Equal(t, attribute.NewSet(attribute.String("outcome", "preempted")), executions.DataPoints[0].Attributes)
				require.NotContains(t, logs.String(), "scheduled entitlement recalculation failed")
				require.Empty(t, f.worker.calculations.ongoing)
				time.Sleep(2 * time.Minute)
				synctest.Wait()
				require.Equal(t, int32(2), f.entitlements.calls.Load())
				cancel()
				require.NoError(t, r.Close())
				require.NoError(t, <-routerDone)
				require.NoError(t, <-scheduledDone)
			})
		})
	}
}

func TestLiveEventPreemptsPeriodicClickHouseQuery(t *testing.T) {
	dsn := os.Getenv("TEST_CLICKHOUSE_DSN")
	if dsn == "" {
		t.Skip("TEST_CLICKHOUSE_DSN is not set; skipping ClickHouse integration test")
	}

	// Given a real native ClickHouse meter query that takes about 90 seconds.
	opts, err := clickhouse.ParseDSN(dsn)
	require.NoError(t, err)
	conn, err := clickhouse.Open(opts)
	require.NoError(t, err)
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	database := "periodic_cancel_" + ulid.Make().String()
	require.NoError(t, conn.Exec(ctx, "CREATE DATABASE "+database))
	defer func() { require.NoError(t, conn.Exec(t.Context(), "DROP DATABASE "+database+" SYNC")) }()
	require.NoError(t, conn.Exec(ctx, fmt.Sprintf(`CREATE VIEW %s.events AS
		SELECT 'test' AS namespace, 'test-event' AS type, now() AS time,
		'test-subject' AS subject, toJSONString(map('value', sleepEachRow(1) + 1)) AS data
		FROM numbers(90)`, database)))
	f := newScheduledWorkerFixture(t)
	connector, err := streamingclickhouse.New(ctx, streamingclickhouse.Config{
		Logger:             f.worker.opts.Logger,
		ClickHouse:         conn,
		Database:           database,
		EventsTableName:    "events",
		SkipCreateTables:   true,
		ProgressManager:    progressadapter.NewMockProgressManager(),
		MeterQuerySettings: map[string]string{"max_block_size": "1"},
	})
	require.NoError(t, err)
	queryID := ulid.Make().String()
	queryError := make(chan error, 1)
	f.entitlements.query = func(ctx context.Context, at time.Time) (entitlement.EntitlementValue, error) {
		if f.entitlements.calls.Load() == 1 {
			_, err := connector.QueryMeter(clickhouse.Context(ctx, clickhouse.WithQueryID(queryID)), "test", meter.Meter{
				Key:           "test-meter",
				EventType:     "test-event",
				Aggregation:   meter.MeterAggregationSum,
				ValueProperty: lo.ToPtr("$.value"),
			}, streaming.QueryParams{From: lo.ToPtr(at.Add(-time.Hour)), To: lo.ToPtr(at.Add(time.Minute))})
			queryError <- err

			return nil, err
		}

		return &metered.MeteredEntitlementValue{Balance: 1}, nil
	}
	routerOpts := f.worker.opts.Router
	routerOpts.Config.ProcessingTimeout = 30 * time.Second
	routerOpts.Config.Retry = config.RetryConfiguration{
		MaxRetries:      10,
		InitialInterval: 10 * time.Millisecond,
		MaxInterval:     time.Second,
		MaxElapsedTime:  time.Minute,
	}
	routerOpts.Config.DLQ = config.DLQConfiguration{Enabled: true, Topic: "dlq"}
	r, err := router.NewDefaultRouter(routerOpts)
	require.NoError(t, err)
	liveDone := make(chan error, 10)
	r.AddConsumerHandler("live", "balance", routerOpts.Subscriber, func(msg *message.Message) error {
		err := f.worker.nonPublishingHandler.Handle(msg)
		liveDone <- err

		return err
	})
	routerDone := make(chan error, 1)
	go func() { routerDone <- r.Run(ctx) }()
	<-r.Running()
	defer func() {
		cancel()
		require.NoError(t, r.Close())
		require.NoError(t, <-routerDone)
	}()
	schedules := f.worker.opts.PeriodicRecalculationScheduler
	claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
	schedules.ClaimStarted(ctx, claim)
	require.NoError(t, schedules.Enqueue(scheduler.EnqueueInput{
		Claim: claim,
		Event: events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now()},
	}))
	scheduledDone := make(chan error, 1)
	go func() { scheduledDone <- schedules.Run(ctx, f.worker.executeScheduledRecalculation) }()
	defer func() {
		cancel()
		require.NoError(t, <-scheduledDone)
	}()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var running uint64
		require.NoError(c, conn.QueryRow(ctx, "SELECT count() FROM system.processes WHERE query_id = ?", queryID).Scan(&running))
		require.Equal(c, uint64(1), running)
	}, 5*time.Second, 10*time.Millisecond)

	// When live work arrives, cancellation must reach ClickHouse instead of
	// waiting for the periodic deadline and exhausting the live retry budget.
	live := events.RecalculateEvent{Entitlement: f.id, AsOf: time.Now().Add(-time.Hour), OriginalEventSource: "live", SourceOperation: events.OperationTypeIngest}
	msg, err := f.worker.opts.EventBus.Marshaler().Marshal(live)
	require.NoError(t, err)
	msg.SetContext(ctx)
	require.NoError(t, routerOpts.Subscriber.(*gochannel.GoChannel).Publish("balance", msg))
	select {
	case err := <-liveDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("live event did not finish after preempting the ClickHouse query")
	}

	// Then the native query reports cancellation and only live work publishes.
	require.ErrorIs(t, <-queryError, context.Canceled)
	require.Equal(t, int32(2), f.entitlements.calls.Load())
	require.Equal(t, []string{"system"}, f.transport.topics)
	require.Len(t, f.snapshots(t), 1)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var running uint64
		require.NoError(c, conn.QueryRow(ctx, "SELECT count() FROM system.processes WHERE query_id = ?", queryID).Scan(&running))
		require.Zero(c, running)
	}, 5*time.Second, 10*time.Millisecond)
}

func TestLiveEventPreemptsBlockedPeriodicOutbox(t *testing.T) {
	// Given a periodic snapshot blocked on the real PostgreSQL outbox table.
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateAtlasMigrated)
	defer testDB.Close(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	f := newScheduledWorkerFixture(t)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { require.NoError(t, provider.Shutdown(t.Context())) }()
	schedules, err := scheduler.New(scheduler.Config{
		Workers:      1,
		Timeout:      120 * time.Second,
		MaxQueueSize: 2_000_000,
		Logger:       f.worker.opts.Logger,
		MetricMeter:  provider.Meter("test"),
	})
	require.NoError(t, err)
	f.worker.opts.PeriodicRecalculationScheduler = schedules
	publisher, err := outbox.NewPublisher(ctx, outbox.Config{
		DB:               testDB.EntDriver.Client(),
		Publisher:        f.transport,
		OutboxTopics:     []string{"system"},
		Logger:           f.worker.opts.Logger,
		DrainLimit:       100,
		DrainTimeout:     30 * time.Second,
		DrainConcurrency: 1,
		RetryInterval:    time.Hour,
		MaxAttempts:      10,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, publisher.Close()) }()
	bus, err := eventbus.New(eventbus.Options{
		Publisher:    publisher,
		TopicMapping: eventbus.TopicMapping{SystemEventsTopic: "system", IngestEventsTopic: "ingest", BalanceWorkerEventsTopic: "balance"},
		Logger:       f.worker.opts.Logger,
	})
	require.NoError(t, err)
	f.worker.opts.EventBus = bus

	blocker, err := testDB.PGDriver.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.ExecContext(ctx, "LOCK TABLE event_outboxes IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	liveQueryStarted := make(chan struct{})
	f.entitlements.query = func(context.Context, time.Time) (entitlement.EntitlementValue, error) {
		if f.entitlements.calls.Load() == 2 {
			close(liveQueryStarted)
		}

		return &metered.MeteredEntitlementValue{Balance: 1}, nil
	}
	opts := f.worker.opts.Router
	opts.Config.ProcessingTimeout = 30 * time.Second
	opts.Config.Retry = config.RetryConfiguration{
		MaxRetries:      10,
		InitialInterval: 10 * time.Millisecond,
		MaxInterval:     time.Second,
		MaxElapsedTime:  time.Minute,
	}
	opts.Config.DLQ = config.DLQConfiguration{Enabled: true, Topic: "dlq"}
	r, err := router.NewDefaultRouter(opts)
	require.NoError(t, err)
	liveDone := make(chan error, 10)
	r.AddConsumerHandler("live", "balance", opts.Subscriber, func(msg *message.Message) error {
		err := f.worker.nonPublishingHandler.Handle(msg)
		liveDone <- err

		return err
	})
	routerDone := make(chan error, 1)
	go func() { routerDone <- r.Run(ctx) }()
	<-r.Running()
	defer func() {
		cancel()
		require.NoError(t, r.Close())
		require.NoError(t, <-routerDone)
	}()
	claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
	schedules.ClaimStarted(ctx, claim)
	require.NoError(t, schedules.Enqueue(scheduler.EnqueueInput{
		Claim: claim,
		Event: events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now()},
	}))
	scheduledDone := make(chan struct{})
	var scheduledErr error
	go func() {
		defer close(scheduledDone)
		scheduledErr = schedules.Run(ctx, f.worker.executeScheduledRecalculation)
	}()
	defer func() {
		cancel()
		<-scheduledDone
		require.NoError(t, scheduledErr)
	}()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var blocked bool
		err := testDB.PGDriver.DB().QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE 'INSERT INTO "event_outboxes"%'
		)`).Scan(&blocked)
		require.NoError(c, err)
		require.True(c, blocked)
	}, 5*time.Second, 10*time.Millisecond)

	// When an older live event arrives, it cancels the blocked enqueue. The
	// table stays locked until live work acquires the entitlement lease.
	live := events.RecalculateEvent{Entitlement: f.id, AsOf: time.Now().Add(-time.Hour), OriginalEventSource: "live", SourceOperation: events.OperationTypeIngest}
	msg, err := bus.Marshaler().Marshal(live)
	require.NoError(t, err)
	msg.SetContext(ctx)
	require.NoError(t, opts.Subscriber.(*gochannel.GoChannel).Publish("balance", msg))
	select {
	case <-liveQueryStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("live event did not acquire the lease after canceling the blocked outbox insert")
	}

	require.NoError(t, blocker.Rollback())
	select {
	case err := <-liveDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("live event did not finish within its first processing attempt")
	}

	// Then only the live snapshot is delivered. The canceled enqueue never
	// advanced the watermark, so the older live event was still eligible.
	require.Eventually(t, func() bool { return f.transport.attempts.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	// The handler releases its lease before the scheduler records its outcome.
	// Wait for the scheduler before collecting the preemption metric.
	<-scheduledDone
	require.NoError(t, scheduledErr)
	require.NoError(t, publisher.Close())
	require.Equal(t, int32(2), f.entitlements.calls.Load())
	require.Equal(t, []string{"system"}, f.transport.topics)
	require.Len(t, f.snapshots(t), 1)
	metrics := readScheduledMetrics(t, reader)
	executions := metrics["balance_worker.scheduled.executions"].(metricdata.Sum[int64])
	require.Len(t, executions.DataPoints, 1)
	require.Equal(t, int64(1), executions.DataPoints[0].Value)
	require.Equal(t, attribute.NewSet(attribute.String("outcome", "preempted")), executions.DataPoints[0].Attributes)
}

func TestPeriodicRecalculationYieldsToWaitingLiveEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given an entitlement lease with a live handler waiting to acquire it.
		f := newScheduledWorkerFixture(t)
		holder, err := f.worker.calculations.acquire(t.Context(), calculationLockInput{
			Entitlement: f.id,
			Operation:   snapshot.ValueOperationUpdate,
			Source:      EventSourceLive,
		})
		require.NoError(t, err)
		defer holder.release()
		liveCtx, cancelLive := context.WithCancel(t.Context())
		defer cancelLive()
		liveDone := make(chan error, 1)
		go func() {
			liveDone <- f.worker.handleEntitlementEvent(liveCtx, f.id, WithEventAt(time.Now()))
		}()
		synctest.Wait()
		require.Equal(t, 1, holder.calculation.liveWaiters)

		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { require.NoError(t, provider.Shutdown(t.Context())) }()
		var logs bytes.Buffer
		schedules, err := scheduler.New(scheduler.Config{
			Workers:      1,
			Timeout:      120 * time.Second,
			MaxQueueSize: 2_000_000,
			Logger:       slog.New(slog.NewTextHandler(&logs, nil)),
			MetricMeter:  provider.Meter("test"),
		})
		require.NoError(t, err)
		f.worker.opts.PeriodicRecalculationScheduler = schedules
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claim := kafka.PartitionClaim{Topic: "balance", ID: 1}
		schedules.ClaimStarted(ctx, claim)

		// When the scheduler calls the real periodic handler, it yields before
		// acquiring the lease, without querying or publishing a balance.
		require.NoError(t, schedules.Enqueue(scheduler.EnqueueInput{
			Claim: claim,
			Event: events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now()},
		}))
		done := make(chan error, 1)
		go func() { done <- schedules.Run(ctx, f.worker.executeScheduledRecalculation) }()
		synctest.Wait()
		require.Equal(t, []scheduler.PartitionStats{{Topic: "balance"}}, schedules.Stats())

		// Then the discarded occurrence is counted once as preempted, without
		// a failure warning or another attempt after its execution timeout.
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		require.Zero(t, f.entitlements.calls.Load())
		require.Zero(t, f.transport.attempts.Load())
		metrics := readScheduledMetrics(t, reader)
		executions := metrics["balance_worker.scheduled.executions"].(metricdata.Sum[int64])
		require.Len(t, executions.DataPoints, 1)
		require.Equal(t, int64(1), executions.DataPoints[0].Value)
		require.Equal(t, attribute.NewSet(attribute.String("outcome", "preempted")), executions.DataPoints[0].Attributes)
		require.NotContains(t, logs.String(), "scheduled entitlement recalculation failed")
		cancel()
		require.NoError(t, <-done)
		cancelLive()
		require.ErrorIs(t, <-liveDone, context.Canceled)
	})
}

func TestCalculationLockLivePriorityAndCanceledWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a periodic calculation and three live events waiting for cleanup.
		locks := &calculationLocks{}
		key := models.NamespacedID{Namespace: "test", ID: "ent"}
		periodicInput := calculationLockInput{Entitlement: key, Operation: snapshot.ValueOperationUpdate, Source: EventSourcePeriodicRecalculation}
		periodic, err := locks.acquire(t.Context(), periodicInput)
		require.NoError(t, err)
		liveInput := calculationLockInput{Entitlement: key, Operation: snapshot.ValueOperationUpdate, Source: EventSourceLive}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() {
			_, err := locks.acquire(ctx, liveInput)
			canceled <- err
		}()
		liveDone := make(chan *calculationLease, 2)
		for range 2 {
			go func() {
				lease, err := locks.acquire(t.Context(), liveInput)
				if err != nil {
					t.Error(err)
					liveDone <- nil

					return
				}

				lease.markCalculating()
				liveDone <- lease
			}()
		}

		synctest.Wait()
		require.ErrorIs(t, context.Cause(periodic.ctx), scheduler.ErrRecalculationPreempted)
		require.Equal(t, 3, periodic.calculation.liveWaiters)
		other, err := locks.acquire(t.Context(), calculationLockInput{
			Entitlement: models.NamespacedID{Namespace: "other", ID: key.ID},
			Operation:   snapshot.ValueOperationUpdate,
			Source:      EventSourceLive,
		})
		require.NoError(t, err)
		other.release()

		// When one waiter cancels, the remaining live events retain priority.
		cancel()
		require.ErrorIs(t, <-canceled, context.Canceled)
		require.Equal(t, 2, periodic.calculation.liveWaiters)
		skip, err := locks.acquire(t.Context(), periodicInput)
		require.ErrorIs(t, err, scheduler.ErrRecalculationPreempted)
		require.Nil(t, skip)
		periodic.release()
		first := <-liveDone
		require.NotNil(t, first)
		require.NoError(t, first.ctx.Err())

		// Then periodic work yields to the second waiting live event as well.
		// The first lease remains held until this test explicitly releases it.
		skip, err = locks.acquire(t.Context(), periodicInput)
		require.ErrorIs(t, err, scheduler.ErrRecalculationPreempted)
		require.Nil(t, skip)
		require.NoError(t, first.ctx.Err(), "live waiters must not cancel a live holder")
		first.release()
		second := <-liveDone
		require.NotNil(t, second)
		require.NoError(t, second.ctx.Err())
		skip, err = locks.acquire(t.Context(), periodicInput)
		require.NoError(t, err, "an actual current-state calculation is a busy skip")
		require.Nil(t, skip)
		second.release()

		// No waiter state remains and a later periodic calculation can run.
		require.Empty(t, locks.ongoing)
		next, err := locks.acquire(t.Context(), periodicInput)
		require.NoError(t, err)
		require.NotNil(t, next)
		next.release()
		require.Empty(t, locks.ongoing)
	})
}

func TestCalculationLockCanceledPeriodicWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a reset holder, periodic work must wait for a current balance.
		locks := &calculationLocks{}
		key := models.NamespacedID{Namespace: "test", ID: "ent"}
		reset, err := locks.acquire(t.Context(), calculationLockInput{
			Entitlement: key,
			Operation:   snapshot.ValueOperationReset,
			Source:      EventSourceLive,
		})
		require.NoError(t, err)
		reset.markCalculating()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			lease, err := locks.acquire(ctx, calculationLockInput{
				Entitlement: key,
				Operation:   snapshot.ValueOperationUpdate,
				Source:      EventSourcePeriodicRecalculation,
			})
			if lease != nil {
				lease.release()
			}

			done <- err
		}()
		synctest.Wait()
		require.Equal(t, 1, reset.calculation.waiters)

		// When the scheduled calculation is canceled, it releases its reference
		// without canceling the live reset or leaking the entitlement entry.
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		require.NoError(t, reset.ctx.Err())
		require.Zero(t, reset.calculation.waiters)
		reset.release()
		require.Empty(t, locks.ongoing)
	})
}

func TestPeriodicPreemptionPreservesQueryFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a periodic query that fails while live work requests cancellation.
		f := newScheduledWorkerFixture(t)
		queryErr := errors.New("query failed independently of cancellation")
		f.entitlements.query = func(ctx context.Context, _ time.Time) (entitlement.EntitlementValue, error) {
			if f.entitlements.calls.Load() == 1 {
				<-ctx.Done()
				return nil, queryErr
			}

			return &metered.MeteredEntitlementValue{Balance: 1}, nil
		}
		done := make(chan error, 1)
		go func() {
			done <- f.worker.executeScheduledRecalculation(t.Context(), events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now()})
		}()
		synctest.Wait()

		// When live work preempts the query, its actual error must not disappear
		// behind the expected preemption outcome.
		require.NoError(t, f.worker.handleEntitlementEvent(t.Context(), f.id, WithEventAt(time.Now()), WithSnapshotSource("live")))
		err := <-done
		require.ErrorIs(t, err, queryErr)
		require.NotErrorIs(t, err, scheduler.ErrRecalculationPreempted)

		// Then live work still publishes and releases all coordination state.
		require.Len(t, f.snapshots(t), 1)
		require.Empty(t, f.worker.calculations.ongoing)
	})
}

func TestCalculationLockPeriodicWaitsForPreemptedHolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a periodic calculation preempted by a live event that times out
		// before the periodic dependency finishes cleaning up.
		locks := &calculationLocks{}
		key := models.NamespacedID{Namespace: "test", ID: "ent"}
		periodicInput := calculationLockInput{Entitlement: key, Operation: snapshot.ValueOperationUpdate, Source: EventSourcePeriodicRecalculation}
		first, err := locks.acquire(t.Context(), periodicInput)
		require.NoError(t, err)
		first.markCalculating()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		liveDone := make(chan error, 1)
		go func() {
			lease, err := locks.acquire(ctx, calculationLockInput{
				Entitlement: key,
				Operation:   snapshot.ValueOperationUpdate,
				Source:      EventSourceLive,
			})
			if lease != nil {
				lease.release()
			}

			liveDone <- err
		}()
		synctest.Wait()
		require.ErrorIs(t, context.Cause(first.ctx), scheduler.ErrRecalculationPreempted)
		time.Sleep(30 * time.Second)
		require.ErrorIs(t, <-liveDone, context.DeadlineExceeded)

		// When another seed arrives, canceled work must not count as a useful
		// ongoing calculation. The seed waits rather than busy-skipping it.
		periodicDone := make(chan *calculationLease, 1)
		go func() {
			lease, err := locks.acquire(t.Context(), periodicInput)
			if err != nil {
				t.Error(err)
			}

			periodicDone <- lease
		}()
		synctest.Wait()
		require.Empty(t, periodicDone)
		first.release()

		// Then cleanup hands ownership to the new seed, whose context is fresh.
		next := <-periodicDone
		require.NotNil(t, next)
		require.NoError(t, next.ctx.Err())
		next.release()
		require.Empty(t, locks.ongoing)
	})
}

func TestPeriodicRecalculationWaitsForActivation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a live request captured before activation, still loading the
		// entitlement when its activation time arrives.
		f := newScheduledWorkerFixture(t)
		activation := time.Now().Add(time.Minute)
		f.entitlements.entity.ActiveFrom = &activation
		releaseList := make(chan struct{})
		var liveLease *calculationLease
		f.entitlements.beforeList = func(context.Context) {
			if liveLease != nil {
				return
			}

			f.worker.calculations.mu.Lock()
			liveLease = f.worker.calculations.ongoing[0].holder
			f.worker.calculations.mu.Unlock()
			<-releaseList
		}
		liveDone := make(chan error, 1)
		go func() {
			liveDone <- f.worker.handleEntitlementEvent(t.Context(), f.id, WithEventAt(time.Now()), WithSnapshotSource("live"))
		}()
		synctest.Wait()
		require.NotNil(t, liveLease)
		time.Sleep(time.Minute)

		// When a periodic seed arrives at activation, it waits for the older
		// live request instead of treating its filter-only work as a balance.
		periodicDone := make(chan error, 1)
		go func() {
			periodicDone <- f.worker.executeScheduledRecalculation(t.Context(), events.ScheduleRecalculationEvent{
				Entitlement:   f.id,
				RecalculateAt: activation,
			})
		}()
		synctest.Wait()
		require.Empty(t, periodicDone)
		close(releaseList)
		require.NoError(t, <-liveDone)
		require.NoError(t, <-periodicDone)

		// Then the inactive request never marked itself as calculating, and
		// only the periodic request publishes the now-active balance.
		require.False(t, liveLease.calculating)
		require.Equal(t, int32(1), f.entitlements.calls.Load())
		snapshots := f.snapshots(t)
		require.Len(t, snapshots, 1)
		require.True(t, activation.Equal(*snapshots[0].CalculatedAt))
	})
}

func TestOverduePeriodicRecalculationQueriesExecutionTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a seed whose due time differs from the time it is executed.
		f := newScheduledWorkerFixture(t)
		var queriedAt time.Time
		f.entitlements.query = func(_ context.Context, at time.Time) (entitlement.EntitlementValue, error) {
			queriedAt = at
			return &metered.MeteredEntitlementValue{Balance: 1}, nil
		}
		executionTime := time.Now()
		event := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: executionTime.Add(-time.Hour)}

		// When the overdue seed runs, both the query and snapshot use current time.
		require.NoError(t, f.worker.executeScheduledRecalculation(t.Context(), event))
		require.True(t, executionTime.Equal(queriedAt))
		require.False(t, event.RecalculateAt.Equal(queriedAt))
		snapshots := f.snapshots(t)
		require.Len(t, snapshots, 1)
		require.True(t, executionTime.Equal(*snapshots[0].CalculatedAt))
	})
}

func TestWorkerOptionsValidation(t *testing.T) {
	// Given valid worker options with several independent configuration errors.
	f := newScheduledWorkerFixture(t)
	opts := f.worker.opts
	require.NoError(t, opts.Validate())
	opts.PeriodicRecalculationScheduler = nil
	opts.SystemEventsTopic = ""
	opts.HighWatermarkCacheSize = -1

	// When construction validates the options, report every invalid field.
	worker, err := New(opts)
	require.Nil(t, worker)
	require.True(t, models.IsGenericValidationError(err))
	require.ErrorContains(t, err, "periodic recalculation scheduler is required")
	require.ErrorContains(t, err, "system events topic is required")
	require.ErrorContains(t, err, "high watermark cache size must be positive")
}

func TestHandleEntitlementEventOptionsValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options handleEntitlementEventOptions
		wantErr string
	}{
		{
			name: "live with event time",
			options: handleEntitlementEventOptions{
				source:  EventSourceLive,
				eventAt: time.Now(),
			},
		},
		{
			name:    "periodic without event time",
			options: handleEntitlementEventOptions{source: EventSourcePeriodicRecalculation},
		},
		{
			name:    "live without event time",
			options: handleEntitlementEventOptions{source: EventSourceLive},
			wantErr: "eventAt is required",
		},
		{
			name:    "invalid source",
			options: handleEntitlementEventOptions{source: EventSource("unknown")},
			wantErr: "source: validation error: invalid event source: unknown",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.options.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}

			require.True(t, models.IsGenericValidationError(err))
			require.ErrorContains(t, err, tc.wantErr)
			f := newScheduledWorkerFixture(t)
			err = f.worker.handleEntitlementEvent(t.Context(), f.id,
				WithSource(tc.options.source), WithEventAt(tc.options.eventAt))
			require.True(t, models.IsGenericValidationError(err))
			require.ErrorContains(t, err, tc.wantErr)
			require.Zero(t, f.entitlements.calls.Load())
			require.Zero(t, f.transport.attempts.Load())
		})
	}
}

func TestEventSourceValidation(t *testing.T) {
	for _, source := range []EventSource{EventSourceLive, EventSourcePeriodicRecalculation} {
		t.Run(string(source), func(t *testing.T) {
			require.NoError(t, source.Validate())
		})
	}

	for _, source := range []EventSource{"", "unknown"} {
		t.Run("invalid "+string(source), func(t *testing.T) {
			err := source.Validate()
			require.True(t, models.IsGenericValidationError(err))
			require.ErrorContains(t, err, "invalid event source")
		})
	}
}

func TestOverduePeriodicRecalculationAfterReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given a scheduled due time followed by a live calculation and a reset.
		f := newScheduledWorkerFixture(t)
		event := events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now()}
		var queryTimes []time.Time
		f.entitlements.query = func(_ context.Context, at time.Time) (entitlement.EntitlementValue, error) {
			queryTimes = append(queryTimes, at)
			return &metered.MeteredEntitlementValue{Balance: 1}, nil
		}
		time.Sleep(5 * time.Minute)
		require.NoError(t, f.worker.handleEntitlementEvent(t.Context(), f.id,
			WithEventAt(time.Now()), WithSnapshotSource("live")))
		time.Sleep(15 * time.Minute)
		resetAt := time.Now()
		f.entitlements.entity.CurrentUsagePeriod = &timeutil.ClosedPeriod{
			From: resetAt,
			To:   resetAt.Add(24 * time.Hour),
		}
		require.NoError(t, f.worker.handleEntitlementEvent(t.Context(), f.id,
			WithEventAt(resetAt), WithSnapshotSource("reset"), WithSourceOperation(snapshot.ValueOperationReset)))
		require.Equal(t, 2, len(queryTimes))
		require.True(t, resetAt.Equal(queryTimes[1]))

		// When the overdue run executes after the reset, the pre-reset watermark
		// cannot suppress a calculation requested at execution time.
		time.Sleep(10 * time.Minute)
		executionTime := time.Now()
		require.NoError(t, f.worker.executeScheduledRecalculation(t.Context(), event))

		// Then it queries and publishes the current balance in the new period.
		require.Len(t, queryTimes, 3)
		require.True(t, executionTime.Equal(queryTimes[2]))
		snapshots := f.snapshots(t)
		require.Len(t, snapshots, 3)
		require.Equal(t, snapshot.ValueOperationReset, snapshots[1].Operation)
		require.Equal(t, snapshot.ValueOperationUpdate, snapshots[2].Operation)
		require.True(t, executionTime.Equal(*snapshots[2].CalculatedAt))
		require.True(t, resetAt.Equal(snapshots[2].CurrentUsagePeriod.From))
	})
}

func TestScheduledRecalculationStillAppliesHighWatermarkFilter(t *testing.T) {
	for _, tc := range []struct {
		name            string
		watermarkOffset time.Duration
		deleted         bool
	}{
		{name: "future watermark", watermarkOffset: time.Minute},
		{name: "deleted entitlement marker", watermarkOffset: -time.Hour, deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Given a watermark that excludes a calculation at execution time.
				f := newScheduledWorkerFixture(t)
				require.NoError(t, f.worker.filters.RecordLastCalculation(t.Context(), filters.RecordLastCalculationRequest{
					Entitlement:  f.entitlements.entity,
					CalculatedAt: time.Now().Add(tc.watermarkOffset),
					IsDeleted:    tc.deleted,
				}))

				// When periodic work runs, it still uses the shared high-watermark filter.
				require.NoError(t, f.worker.executeScheduledRecalculation(t.Context(), events.ScheduleRecalculationEvent{
					Entitlement:   f.id,
					RecalculateAt: time.Now().Add(-time.Hour),
				}))

				// Then neither a value query nor publication occurs.
				require.Zero(t, f.entitlements.calls.Load())
				require.Empty(t, f.snapshots(t))
			})
		})
	}
}

func TestLifecycleRecalculationUsesReceiptTime(t *testing.T) {
	for _, tc := range []struct {
		name              string
		operation         events.OperationType
		snapshotOperation snapshot.ValueOperationType
		setup             func(*scheduledWorkerFixture, grant.Grant) marshaler.Event
	}{
		{
			name:              "grant created v1",
			operation:         events.OperationTypeGrantCreated,
			snapshotOperation: snapshot.ValueOperationUpdate,
			setup: func(f *scheduledWorkerFixture, g grant.Grant) marshaler.Event {
				return grant.CreatedEvent{Namespace: eventmodels.NamespaceID{ID: f.id.Namespace}, Subject: subject.SubjectKey{Key: "subject"}, Grant: g}
			},
		},
		{
			name:              "grant created v2",
			operation:         events.OperationTypeGrantCreated,
			snapshotOperation: snapshot.ValueOperationUpdate,
			setup: func(f *scheduledWorkerFixture, g grant.Grant) marshaler.Event {
				return grant.NewCreatedEventV2FromGrant(g, customer.Customer{ID: f.entitlements.entity.CustomerID})
			},
		},
		{
			name:              "grant voided v1",
			operation:         events.OperationTypeGrantVoided,
			snapshotOperation: snapshot.ValueOperationUpdate,
			setup: func(f *scheduledWorkerFixture, g grant.Grant) marshaler.Event {
				return grant.VoidedEvent{Namespace: eventmodels.NamespaceID{ID: f.id.Namespace}, Subject: subject.SubjectKey{Key: "subject"}, Grant: g}
			},
		},
		{
			name:              "grant voided v2",
			operation:         events.OperationTypeGrantVoided,
			snapshotOperation: snapshot.ValueOperationUpdate,
			setup: func(f *scheduledWorkerFixture, g grant.Grant) marshaler.Event {
				return grant.NewVoidedEventV2FromGrant(g, customer.Customer{ID: f.entitlements.entity.CustomerID}, g.UpdatedAt)
			},
		},
		{
			name:              "entitlement deleted",
			operation:         events.OperationTypeEntitlementDeleted,
			snapshotOperation: snapshot.ValueOperationDelete,
			setup: func(f *scheduledWorkerFixture, g grant.Grant) marshaler.Event {
				f.entitlements.entity.DeletedAt = lo.ToPtr(g.UpdatedAt)
				return entitlement.NewEntitlementDeletedEventPayloadV2(f.entitlements.entity, &customer.Customer{ID: f.entitlements.entity.CustomerID})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Given a resource mutation timestamp older than a completed periodic read.
				f := newScheduledWorkerFixture(t)
				old := time.Now().Add(-time.Hour)
				g := grant.Grant{
					ID:              "grant",
					OwnerID:         f.id.ID,
					Amount:          50,
					EffectiveAt:     old,
					ManagedModel:    models.ManagedModel{CreatedAt: old, UpdatedAt: old},
					NamespacedModel: models.NamespacedModel{Namespace: f.id.Namespace},
				}
				require.NoError(t, f.worker.executeScheduledRecalculation(t.Context(), events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now()}))
				time.Sleep(time.Second)
				sourceEvent := tc.setup(f, g)

				// When the committed mutation arrives, translation uses receipt time without changing its cause.
				receivedAt := time.Now()
				triggerMessage, trigger := f.translateLifecycleEvent(t, sourceEvent)
				require.Equal(t, tc.operation, trigger.SourceOperation)
				require.Equal(t, sourceEvent.EventMetadata().Source, trigger.OriginalEventSource)
				require.Equal(t, f.id, trigger.Entitlement)
				time.Sleep(time.Second)
				require.NoError(t, f.worker.nonPublishingHandler.Handle(triggerMessage))

				// Then the mutation publishes a new snapshot, while replay of its translated event is filtered.
				require.Len(t, f.transport.messages, 3)
				require.True(t, trigger.AsOf.Equal(receivedAt))
				var result snapshot.SnapshotEvent
				require.NoError(t, f.worker.opts.EventBus.Marshaler().Unmarshal(f.transport.messages[2], &result))
				require.Equal(t, tc.snapshotOperation, result.Operation)
				calls := f.entitlements.calls.Load()
				require.NoError(t, f.worker.nonPublishingHandler.Handle(triggerMessage))
				require.Len(t, f.transport.messages, 3)
				require.Equal(t, calls, f.entitlements.calls.Load())

				// Delete publication must establish its own marker. Other cases
				// seed one to check that it suppresses newly received grant events.
				if tc.snapshotOperation != snapshot.ValueOperationDelete {
					require.NoError(t, f.worker.filters.RecordLastCalculation(t.Context(), filters.RecordLastCalculationRequest{
						Entitlement:  f.entitlements.entity,
						CalculatedAt: time.Now(),
						IsDeleted:    true,
					}))
				}

				time.Sleep(time.Second)
				deletedTriggerMessage, _ := f.translateLifecycleEvent(t, grant.NewCreatedEventV2FromGrant(g, customer.Customer{ID: f.entitlements.entity.CustomerID}))
				require.NoError(t, f.worker.nonPublishingHandler.Handle(deletedTriggerMessage))
				require.Len(t, f.transport.messages, 4, "only the translated trigger is added, without a snapshot")
				require.Equal(t, calls, f.entitlements.calls.Load())
			})
		})
	}
}

// translateLifecycleEvent exercises the system-event handler and returns its Kafka recalculation trigger.
func (f *scheduledWorkerFixture) translateLifecycleEvent(t *testing.T, event marshaler.Event) (*message.Message, events.RecalculateEvent) {
	t.Helper()
	msg, err := f.worker.opts.EventBus.Marshaler().Marshal(event)
	require.NoError(t, err)
	msg.SetContext(t.Context())
	before := len(f.transport.messages)
	require.NoError(t, f.worker.nonPublishingHandler.Handle(msg))
	require.Len(t, f.transport.messages, before+1)
	require.Equal(t, "balance", f.transport.topics[before])
	triggerMessage := f.transport.messages[before]
	triggerMessage.SetContext(t.Context())
	var trigger events.RecalculateEvent
	require.NoError(t, f.worker.opts.EventBus.Marshaler().Unmarshal(triggerMessage, &trigger))

	return triggerMessage, trigger
}

func TestGrantCommitAfterPeriodicReadRemainsEligible(t *testing.T) {
	// Given a real grant repository and transactional system-event outbox.
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateAtlasMigrated)
	defer testDB.Close(t)
	ctx := t.Context()
	dbClient := testDB.EntDriver.Client()
	f := newScheduledWorkerFixture(t)
	dbCustomer, err := dbClient.Customer.Create().SetNamespace(f.id.Namespace).SetName("customer").SetKey("customer-key").Save(ctx)
	require.NoError(t, err)
	dbFeature, err := dbClient.Feature.Create().SetNamespace(f.id.Namespace).SetName("feature").SetKey("feature-key").Save(ctx)
	require.NoError(t, err)
	ent, err := dbClient.Entitlement.Create().
		SetNamespace(f.id.Namespace).
		SetFeatureID(dbFeature.ID).
		SetFeatureKey(dbFeature.Key).
		SetCustomerID(dbCustomer.ID).
		SetEntitlementType("metered").
		Save(ctx)
	require.NoError(t, err)
	f.id.ID = ent.ID
	f.entitlements.entity.ID = ent.ID
	f.entitlements.entity.CustomerID = dbCustomer.ID
	repo := creditadapter.NewPostgresGrantRepo(dbClient)
	f.entitlements.query = func(ctx context.Context, at time.Time) (entitlement.EntitlementValue, error) {
		grants, err := repo.ListGrants(ctx, grant.ListParams{Namespace: f.id.Namespace, OwnerID: &f.id.ID})
		if err != nil {
			return nil, err
		}

		value := &metered.MeteredEntitlementValue{}
		for _, g := range grants.Items {
			if g.ActiveAt(at) {
				value.Balance += g.Amount
			}
		}

		return value, nil
	}
	sourceTransport := &scheduledTestTransport{}
	publisher, err := outbox.NewPublisher(ctx, outbox.Config{
		DB:               dbClient,
		Publisher:        sourceTransport,
		OutboxTopics:     []string{"system"},
		Logger:           f.worker.opts.Logger,
		DrainLimit:       100,
		DrainTimeout:     5 * time.Second,
		DrainConcurrency: 1,
		RetryInterval:    time.Hour,
		MaxAttempts:      10,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, publisher.Close()) }()
	bus, err := eventbus.New(eventbus.Options{
		Publisher:    publisher,
		TopicMapping: eventbus.TopicMapping{SystemEventsTopic: "system", IngestEventsTopic: "ingest", BalanceWorkerEventsTopic: "balance"},
		Logger:       f.worker.opts.Logger,
	})
	require.NoError(t, err)
	var sourceEvent grant.CreatedEventV2
	var visibleOutboxRowsBeforeCommit int
	var deliveriesBeforeCommit int32

	// When the periodic read completes before the grant and its event commit, it sees no grant.
	require.NoError(t, transaction.RunWithNoValue(ctx, repo, func(txCtx context.Context) error {
		tx, err := entutils.GetDriverFromContext(txCtx)
		if err != nil {
			return err
		}

		g, err := repo.WithTx(txCtx, tx).CreateGrant(txCtx, grant.RepoCreateInput{
			Namespace:   f.id.Namespace,
			OwnerID:     f.id.ID,
			Amount:      50,
			EffectiveAt: time.Now().Add(-time.Hour),
		})
		if err != nil {
			return err
		}

		sourceEvent = grant.NewCreatedEventV2FromGrant(*g, customer.Customer{ID: dbCustomer.ID})
		if err := bus.Publish(txCtx, sourceEvent); err != nil {
			return err
		}

		time.Sleep(10 * time.Millisecond) // Separate CreatedAt from the watermark beyond the clock-drift allowance.
		if err := f.worker.executeScheduledRecalculation(ctx, events.ScheduleRecalculationEvent{Entitlement: f.id, RecalculateAt: time.Now()}); err != nil {
			return err
		}

		// Query outside the grant transaction: delivery may be delayed even if
		// publication accidentally committed a separate outbox transaction.
		visibleOutboxRowsBeforeCommit, err = dbClient.EventOutbox.Query().Count(ctx)
		if err != nil {
			return fmt.Errorf("count outbox rows visible before grant commit: %w", err)
		}

		deliveriesBeforeCommit = sourceTransport.attempts.Load()

		return nil
	}))
	require.Zero(t, visibleOutboxRowsBeforeCommit)
	require.Zero(t, deliveriesBeforeCommit, "uncommitted outbox event must not be delivered")
	beforeCommit := f.snapshots(t)
	require.Len(t, beforeCommit, 1)
	require.Equal(t, 0.0, *beforeCommit[0].Value.Balance)

	// Then the committed outbox event triggers a read that sees the grant despite its old CreatedAt.
	require.Eventually(t, func() bool {
		sourceTransport.mu.Lock()
		defer sourceTransport.mu.Unlock()

		return len(sourceTransport.messages) == 1
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, publisher.Close())
	var delivered grant.CreatedEventV2
	require.NoError(t, bus.Marshaler().Unmarshal(sourceTransport.messages[0], &delivered))
	require.Equal(t, sourceEvent.Grant.ID, delivered.Grant.ID)
	triggerMessage, trigger := f.translateLifecycleEvent(t, delivered)
	require.NoError(t, f.worker.nonPublishingHandler.Handle(triggerMessage))
	require.Equal(t, int32(2), f.entitlements.calls.Load())
	require.True(t, trigger.AsOf.After(sourceEvent.Grant.ManagedModel.CreatedAt))
	require.Len(t, f.transport.messages, 3)
	var result snapshot.SnapshotEvent
	require.NoError(t, bus.Marshaler().Unmarshal(f.transport.messages[2], &result))
	require.Equal(t, 50.0, *result.Value.Balance)
}
