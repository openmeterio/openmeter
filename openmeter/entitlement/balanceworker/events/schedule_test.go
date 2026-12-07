package events_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/events"
	"github.com/openmeterio/openmeter/openmeter/watermill/driver/kafka"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestScheduleRecalculationDailySlot(t *testing.T) {
	// CRC32/IEEE("123456789") is 0xcbf43926: its daily slot is 22:31:02 UTC.
	for _, tc := range []struct {
		name string
		now  string
		want string
	}{
		{name: "before slot", now: "2026-12-07T00:00:00Z", want: "2026-12-07T22:31:02Z"},
		{name: "exact slot", now: "2026-12-07T22:31:02Z", want: "2026-12-07T22:31:02Z"},
		{name: "past slot", now: "2026-12-07T22:31:02.000000001Z", want: "2026-12-08T22:31:02Z"},
		{name: "UTC rather than local date", now: "2026-12-08T00:00:00+02:00", want: "2026-12-07T22:31:02Z"},
		{name: "year boundary", now: "2026-12-31T23:59:59Z", want: "2027-01-01T22:31:02Z"},
		{name: "leap day", now: "2028-02-28T23:00:00Z", want: "2028-02-29T22:31:02Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339Nano, tc.now)
			require.NoError(t, err)
			event, err := events.NewScheduleRecalculationEvent(events.ScheduleRecalculationInput{
				Entitlement: models.NamespacedID{Namespace: "test", ID: "123456789"},
				Now:         now,
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, event.RecalculateAt.Format(time.RFC3339Nano))
			require.Equal(t, time.UTC, event.RecalculateAt.Location())
		})
	}
}

func TestScheduleRecalculationValidation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input events.ScheduleRecalculationInput
	}{
		{name: "missing namespace", input: events.ScheduleRecalculationInput{Entitlement: models.NamespacedID{ID: "ent"}, Now: time.Now()}},
		{name: "missing entitlement", input: events.ScheduleRecalculationInput{Entitlement: models.NamespacedID{Namespace: "test"}, Now: time.Now()}},
		{name: "missing seed time", input: events.ScheduleRecalculationInput{Entitlement: models.NamespacedID{Namespace: "test", ID: "ent"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := events.NewScheduleRecalculationEvent(tc.input)
			require.Error(t, err)
		})
	}

	require.Error(t, (events.ScheduleRecalculationEvent{Entitlement: models.NamespacedID{Namespace: "test", ID: "ent"}}).Validate())
	require.Error(t, (events.ScheduleRecalculationEvent{RecalculateAt: time.Now()}).Validate())
}

func TestScheduleRecalculationRoutingAndRoundTrip(t *testing.T) {
	// Given the real event bus and partition-key transform with a recording transport.
	transport := &scheduleTestPublisher{}
	bus, err := eventbus.New(eventbus.Options{
		Publisher: transport,
		TopicMapping: eventbus.TopicMapping{
			SystemEventsTopic:        "system",
			IngestEventsTopic:        "ingest",
			BalanceWorkerEventsTopic: "balance",
		},
		Logger:                 slog.New(slog.DiscardHandler),
		MarshalerTransformFunc: kafka.AddPartitionKeyFromSubject,
	})
	require.NoError(t, err)
	entitlement := models.NamespacedID{Namespace: "test", ID: "ent-1"}
	scheduled, err := events.NewScheduleRecalculationEvent(events.ScheduleRecalculationInput{
		Entitlement: entitlement,
		Now:         time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	immediate := events.RecalculateEvent{
		Entitlement:         entitlement,
		AsOf:                scheduled.RecalculateAt,
		OriginalEventSource: scheduled.EventMetadata().Source,
		SourceOperation:     events.OperationTypeRecalculate,
	}

	// When both event types are published, they target the same topic and exact key.
	require.NoError(t, bus.Publish(t.Context(), immediate))
	require.NoError(t, bus.Publish(t.Context(), scheduled))
	require.Equal(t, []string{"balance", "balance"}, transport.topics)
	require.NotEqual(t, immediate.EventName(), scheduled.EventName())
	require.Equal(t, immediate.EventMetadata().Subject, scheduled.EventMetadata().Subject)
	require.NotEmpty(t, transport.messages[0].Metadata.Get(kafka.PartitionKeyMetadataKey))
	require.Equal(t, transport.messages[0].Metadata.Get(kafka.PartitionKeyMetadataKey), transport.messages[1].Metadata.Get(kafka.PartitionKeyMetadataKey))

	// Then the due time survives the wire format, including an already-overdue seed.
	var decoded events.ScheduleRecalculationEvent
	require.NoError(t, bus.Marshaler().Unmarshal(transport.messages[1], &decoded))
	require.Equal(t, scheduled, decoded)
	decoded.RecalculateAt = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, decoded.Validate())
}

type scheduleTestPublisher struct {
	topics   []string
	messages []*message.Message
}

func (p *scheduleTestPublisher) Publish(topic string, messages ...*message.Message) error {
	for _, msg := range messages {
		p.topics = append(p.topics, topic)
		p.messages = append(p.messages, msg)
	}

	return nil
}

func (*scheduleTestPublisher) Close() error { return nil }

var _ message.Publisher = (*scheduleTestPublisher)(nil)
