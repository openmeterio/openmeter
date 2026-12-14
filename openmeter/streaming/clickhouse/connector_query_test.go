package clickhouse

import (
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/openmeterio/openmeter/openmeter/meter"
	progressmanager "github.com/openmeterio/openmeter/openmeter/progressmanager/adapter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/pkg/models"
)

const (
	eventsTableName = "events"
	namespace       = "test-namespace"
)

type ConnectorTestSuite struct {
	CHTestSuite
	Connector *Connector
}

func (s *ConnectorTestSuite) SetupTest() {
	if s.T().Skipped() {
		return
	}

	s.CHTestSuite.SetupTest()

	connector, err := New(s.T().Context(), Config{
		Logger:          slog.Default(),
		ClickHouse:      s.ClickHouse,
		Database:        s.Database,
		EventsTableName: eventsTableName,
		ProgressManager: progressmanager.NewMockProgressManager(),
		AsyncInsert:     false,
	})
	s.NoError(err, "failed to create connector")
	s.Connector = connector
}

func (s *ConnectorTestSuite) TearDownTest() {
	if s.T().Skipped() {
		return
	}

	s.CHTestSuite.TearDownTest()

	s.Connector = nil
}

func (s *ConnectorTestSuite) TestDistinctCountsAtBoundaries() {
	t := s.T()
	ctx := t.Context()
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	var events []streaming.RawEvent
	for _, event := range []struct {
		minute  int
		subject string
		data    string
	}{
		{-1, "a", `{"value":"outside"}`},
		{0, "a", `{"value":"first"}`},
		{30, "b", `{"value":"other subject"}`},
		{60, "a", `{"value":"first"}`},
		{60, "a", `{"value":"second"}`},
		{90, "a", `{"value":"null"}`},
		{120, "a", `{"value":"outside"}`},
	} {
		events = append(events, streaming.RawEvent{
			Namespace: namespace, ID: ulid.Make().String(), Subject: event.subject, Type: "usage", Source: "test",
			Time: start.Add(time.Duration(event.minute) * time.Minute), Data: event.data, IngestedAt: start, StoredAt: start,
		})
	}

	require.NoError(t, s.Connector.BatchInsert(ctx, events))
	end := start.Add(2 * time.Hour)
	bounds := []time.Time{start, start.Add(time.Hour), start.Add(61 * time.Minute), end}
	rows, err := s.Connector.QueryMeter(ctx, namespace, meter.Meter{
		Aggregation: meter.MeterAggregationUniqueCount, EventType: "usage", ValueProperty: lo.ToPtr("$.value"),
	}, streaming.QueryParams{From: &start, To: &end, FilterSubject: []string{"a"}, UniqueCountAt: bounds})
	require.NoError(t, err)
	require.Len(t, rows, len(bounds))
	for i, want := range []float64{0, 1, 2, 2} {
		require.True(t, rows[i].WindowStart.Equal(start))
		require.True(t, rows[i].WindowEnd.Equal(bounds[i]))
		require.Equal(t, want, rows[i].Value)
	}
}

func (s *ConnectorTestSuite) TestConnectorQueryMeter() {
	t := s.T()
	ctx := t.Context()
	now := time.Now().UTC()
	from := now.Add(-time.Hour)
	to := now
	eventTime := now.Add(-time.Minute)
	beforeFrom := from.Add(-time.Minute)
	subject := "test-subject"
	eventType := "test-event"

	err := s.Connector.BatchInsert(ctx, []streaming.RawEvent{
		{
			Namespace:  namespace,
			ID:         ulid.Make().String(),
			Time:       eventTime,
			Type:       eventType,
			Source:     "test-source",
			Subject:    subject,
			Data:       `{"value": 123, "name": 1}`,
			IngestedAt: now,
			StoredAt:   now,
		},
		{
			Namespace:  namespace,
			ID:         ulid.Make().String(),
			Time:       eventTime.Add(time.Second),
			Type:       eventType,
			Source:     "test-source",
			Subject:    subject,
			Data:       `{"value": "0.4567890123456789", "name": "a"}`,
			IngestedAt: now,
			StoredAt:   now,
		},
		{
			Namespace:  namespace,
			ID:         ulid.Make().String(),
			Time:       eventTime.Add(2 * time.Second),
			Type:       eventType,
			Source:     "test-source",
			Subject:    subject,
			Data:       `{"value": null,"name": null}`,
			IngestedAt: now,
			StoredAt:   now,
		},
		{
			// Neither the value nor the name property is present: every
			// aggregation must ignore this event except COUNT.
			Namespace:  namespace,
			ID:         ulid.Make().String(),
			Time:       eventTime.Add(-time.Second),
			Type:       eventType,
			Source:     "test-source",
			Subject:    subject,
			Data:       `{"other": 1}`,
			IngestedAt: now,
			StoredAt:   now,
		},
		{
			// The name property is present but empty: UNIQUE_COUNT must count
			// it as a distinct value. It is stored before `from`, so the
			// [from, to] cases only see the missing name above (a missing name
			// and an empty name both read as '' through JSON_VALUE, so keeping
			// them in the same window would hide a missing name being counted).
			// The [beforeFrom, to] cases cover it.
			Namespace:  namespace,
			ID:         ulid.Make().String(),
			Time:       beforeFrom,
			Type:       eventType,
			Source:     "test-source",
			Subject:    subject,
			Data:       `{"name": ""}`,
			IngestedAt: now,
			StoredAt:   now,
		},
	})
	s.NoError(err)

	tests := []struct {
		meterAggregation       meter.MeterAggregation
		valueProperty          *string
		enableDecimalPrecision bool
		from                   time.Time
		to                     time.Time
		wantValue              *float64
		// Optional exact assertion; float-only cases leave this nil.
		wantValueDecimal *string
	}{
		{
			meterAggregation:       meter.MeterAggregationSum,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: false,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(123.45678901234568),
		},
		{
			meterAggregation:       meter.MeterAggregationSum,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: true,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(123.45678901234568),
			wantValueDecimal:       lo.ToPtr("123.4567890123456789"),
		},
		{
			meterAggregation:       meter.MeterAggregationSum,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: false,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              nil,
		},
		{
			meterAggregation:       meter.MeterAggregationSum,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: true,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              nil,
		},
		{
			meterAggregation:       meter.MeterAggregationCount,
			enableDecimalPrecision: false,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(float64(4)),
			wantValueDecimal:       lo.ToPtr("4"),
		},
		{
			meterAggregation:       meter.MeterAggregationCount,
			enableDecimalPrecision: true,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(float64(4)),
			wantValueDecimal:       lo.ToPtr("4"),
		},
		{
			meterAggregation:       meter.MeterAggregationCount,
			enableDecimalPrecision: false,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              lo.ToPtr(float64(0)),
			wantValueDecimal:       lo.ToPtr("0"),
		},
		{
			meterAggregation:       meter.MeterAggregationCount,
			enableDecimalPrecision: true,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              lo.ToPtr(float64(0)),
			wantValueDecimal:       lo.ToPtr("0"),
		},
		{
			meterAggregation:       meter.MeterAggregationAvg,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: false,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(61.72839450617284),
		},
		{
			meterAggregation:       meter.MeterAggregationAvg,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: true,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(61.72839450617284),
		},
		{
			meterAggregation:       meter.MeterAggregationAvg,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: false,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              nil,
		},
		{
			meterAggregation:       meter.MeterAggregationAvg,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: true,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              nil,
		},
		{
			meterAggregation:       meter.MeterAggregationMin,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: false,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(0.4567890123456789),
		},
		{
			meterAggregation:       meter.MeterAggregationMin,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: true,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(0.4567890123456789),
			wantValueDecimal:       lo.ToPtr("0.4567890123456789"),
		},
		{
			meterAggregation:       meter.MeterAggregationMin,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: false,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              nil,
		},
		{
			meterAggregation:       meter.MeterAggregationMin,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: true,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              nil,
		},
		{
			meterAggregation:       meter.MeterAggregationMax,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: false,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(float64(123)),
		},
		{
			meterAggregation:       meter.MeterAggregationMax,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: true,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(float64(123)),
			wantValueDecimal:       lo.ToPtr("123"),
		},
		{
			meterAggregation:       meter.MeterAggregationMax,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: false,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              nil,
		},
		{
			meterAggregation:       meter.MeterAggregationMax,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: true,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              nil,
		},
		{
			// "1" and "a": the event without a name is not counted.
			meterAggregation:       meter.MeterAggregationUniqueCount,
			valueProperty:          lo.ToPtr("$.name"),
			enableDecimalPrecision: false,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(float64(2)),
			wantValueDecimal:       lo.ToPtr("2"),
		},
		{
			meterAggregation:       meter.MeterAggregationUniqueCount,
			valueProperty:          lo.ToPtr("$.name"),
			enableDecimalPrecision: true,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(float64(2)),
			wantValueDecimal:       lo.ToPtr("2"),
		},
		{
			// "1", "a" and the present empty name.
			meterAggregation:       meter.MeterAggregationUniqueCount,
			valueProperty:          lo.ToPtr("$.name"),
			enableDecimalPrecision: false,
			from:                   beforeFrom,
			to:                     to,
			wantValue:              lo.ToPtr(float64(3)),
			wantValueDecimal:       lo.ToPtr("3"),
		},
		{
			meterAggregation:       meter.MeterAggregationUniqueCount,
			valueProperty:          lo.ToPtr("$.name"),
			enableDecimalPrecision: true,
			from:                   beforeFrom,
			to:                     to,
			wantValue:              lo.ToPtr(float64(3)),
			wantValueDecimal:       lo.ToPtr("3"),
		},
		{
			meterAggregation:       meter.MeterAggregationUniqueCount,
			valueProperty:          lo.ToPtr("$.name"),
			enableDecimalPrecision: false,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              lo.ToPtr(float64(0)),
			wantValueDecimal:       lo.ToPtr("0"),
		},
		{
			meterAggregation:       meter.MeterAggregationUniqueCount,
			valueProperty:          lo.ToPtr("$.name"),
			enableDecimalPrecision: true,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              lo.ToPtr(float64(0)),
			wantValueDecimal:       lo.ToPtr("0"),
		},
		{
			meterAggregation:       meter.MeterAggregationLatest,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: false,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(0.4567890123456789),
		},
		{
			meterAggregation:       meter.MeterAggregationLatest,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: true,
			from:                   from,
			to:                     to,
			wantValue:              lo.ToPtr(0.4567890123456789),
			wantValueDecimal:       lo.ToPtr("0.4567890123456789"),
		},
		{
			meterAggregation:       meter.MeterAggregationLatest,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: false,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              nil,
		},
		{
			meterAggregation:       meter.MeterAggregationLatest,
			valueProperty:          lo.ToPtr("$.value"),
			enableDecimalPrecision: true,
			from:                   to,
			to:                     to.Add(time.Hour),
			wantValue:              nil,
		},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("meter aggregation: %s, enable decimal precision: %t", tt.meterAggregation, tt.enableDecimalPrecision), func(t *testing.T) {
			m := meter.Meter{
				ManagedResource: models.ManagedResource{
					ID:   ulid.Make().String(),
					Name: "test-meter",
					NamespacedModel: models.NamespacedModel{
						Namespace: namespace,
					},
					ManagedModel: models.ManagedModel{
						CreatedAt: now,
						UpdatedAt: now,
					},
				},
				Key:           "test-meter",
				EventType:     eventType,
				ValueProperty: tt.valueProperty,
				Aggregation:   tt.meterAggregation,
			}
			err = m.Validate()
			require.NoError(t, err)

			s.Connector.config.EnableDecimalPrecision = tt.enableDecimalPrecision

			rows, err := s.Connector.QueryMeter(ctx, namespace, m, streaming.QueryParams{
				From: &tt.from,
				To:   &tt.to,
			})

			require.NoError(t, err)

			if tt.wantValue == nil {
				require.Len(t, rows, 0)
				return
			}

			require.Len(t, rows, 1)
			if tt.wantValueDecimal != nil {
				expectedDecimal, err := alpacadecimal.NewFromString(*tt.wantValueDecimal)
				require.NoError(t, err)
				require.True(t, expectedDecimal.Equal(rows[0].ValueDecimal), "expected %s, got %s", expectedDecimal, rows[0].ValueDecimal)
			}

			// Check the remaining response fields independently of decimal representation.
			rows[0].ValueDecimal = alpacadecimal.Zero
			require.Equal(t, []meter.MeterQueryRow{
				{
					WindowStart:  tt.from,
					WindowEnd:    tt.to,
					Value:        *tt.wantValue,
					ValueDecimal: alpacadecimal.Zero,
					GroupBy:      map[string]*string{},
				},
			}, rows)
		})
	}
}

func TestConnector(t *testing.T) {
	suite.Run(t, new(ConnectorTestSuite))
}

func (s *ConnectorTestSuite) TestConnectorValidateJSONPath() {
	ctx := s.T().Context()

	for _, tc := range []struct {
		jsonPath string
		valid    bool
	}{
		{jsonPath: "$.value", valid: true},
		{jsonPath: "$['transaction-count']", valid: true},
		{jsonPath: "$.transaction-count", valid: false},
	} {
		valid, err := s.Connector.ValidateJSONPath(ctx, tc.jsonPath)
		s.NoError(err, tc.jsonPath)
		s.Equal(tc.valid, valid, tc.jsonPath)
	}
}
