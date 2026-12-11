package service

import (
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	"github.com/openmeterio/openmeter/pkg/filter"
)

func TestQueryKey(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*cache.QueryMeterInput)
		same   bool
	}{
		{name: "moving end", same: true, change: func(i *cache.QueryMeterInput) { i.Params.To = lo.ToPtr(i.Params.To.Add(time.Hour)) }},
		{name: "meter name", same: true, change: func(i *cache.QueryMeterInput) { i.Meter.Name = "renamed" }},
		{name: "namespace", change: func(i *cache.QueryMeterInput) { i.Namespace = "other" }},
		{name: "identifier", change: func(i *cache.QueryMeterInput) { i.Identifier = "other" }},
		{name: "from", change: func(i *cache.QueryMeterInput) { i.Params.From = lo.ToPtr(i.Params.From.Add(time.Second)) }},
		{name: "meter id", change: func(i *cache.QueryMeterInput) { i.Meter.ID = "other" }},
		{name: "meter definition", change: func(i *cache.QueryMeterInput) { i.Meter.ValueProperty = lo.ToPtr("$.other") }},
		{name: "aggregation", change: func(i *cache.QueryMeterInput) { i.Meter.Aggregation = meter.MeterAggregationCount }},
		{name: "filter", change: func(i *cache.QueryMeterInput) {
			i.Params.FilterGroupBy = map[string]filter.FilterString{"region": {Eq: lo.ToPtr("other")}}
		}},
		{name: "map ordering", same: true, change: func(i *cache.QueryMeterInput) {
			i.Meter.GroupBy = map[string]string{"plan": "$.plan", "region": "$.region"}
			i.Params.FilterGroupBy = map[string]filter.FilterString{
				"plan":   {Eq: lo.ToPtr("pro")},
				"region": {Eq: lo.ToPtr("us")},
			}
		}},
		{name: "attribution order", same: true, change: func(i *cache.QueryMeterInput) {
			i.Params.FilterCustomer = []streaming.Customer{testCustomer{streaming.NewCustomerUsageAttribution("customer", nil, []string{"b", "a", "a"})}}
		}},
		{name: "attribution change", change: func(i *cache.QueryMeterInput) {
			i.Params.FilterCustomer = []streaming.Customer{testCustomer{streaming.NewCustomerUsageAttribution("customer", nil, []string{"a", "c"})}}
		}},
		{name: "customer key", change: func(i *cache.QueryMeterInput) {
			i.Params.FilterCustomer = []streaming.Customer{testCustomer{streaming.NewCustomerUsageAttribution("customer", lo.ToPtr("customer-key"), []string{"a", "b"})}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
			input := cache.QueryMeterInput{
				Namespace:  "test",
				Identifier: "entitlements/test",
				Meter: meter.Meter{
					Key:           "usage",
					Aggregation:   meter.MeterAggregationSum,
					EventType:     "usage",
					ValueProperty: lo.ToPtr("$.value"),
					GroupBy:       map[string]string{"region": "$.region", "plan": "$.plan"},
				},
				Params: streaming.QueryParams{
					From:           &from,
					To:             lo.ToPtr(from.Add(time.Hour)),
					FilterCustomer: []streaming.Customer{testCustomer{streaming.NewCustomerUsageAttribution("customer", nil, []string{"a", "b"})}},
					FilterGroupBy: map[string]filter.FilterString{
						"region": {Eq: lo.ToPtr("us")},
						"plan":   {Eq: lo.ToPtr("pro")},
					},
				},
			}
			before := queryKey(input)
			require.Len(t, before.QueryHash, 32)
			require.NoError(t, before.Validate())
			tc.change(&input)
			after := queryKey(input)
			require.Equal(t, tc.same, before == after)
		})
	}
}

func TestQueryKeyFieldBoundaries(t *testing.T) {
	from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	input := cache.QueryMeterInput{
		Meter: meter.Meter{
			Key:       "ab",
			EventType: "c",
		},
		Params: streaming.QueryParams{From: &from},
	}
	original := queryKey(input)
	input.Meter.Key = "a"
	input.Meter.EventType = "bc"
	require.NotEqual(t, original.QueryHash, queryKey(input).QueryHash, "field boundaries must survive concatenation")

	withoutValue := queryKey(input)
	input.Meter.ValueProperty = lo.ToPtr("")
	require.NotEqual(t, withoutValue.QueryHash, queryKey(input).QueryHash, "nil and empty properties must differ")

	input.Meter.EventFrom = &from
	utc := queryKey(input)
	input.Meter.EventFrom = lo.ToPtr(from.In(time.FixedZone("offset", 3600)))
	require.Equal(t, utc, queryKey(input), "event-from timezone must not change coverage identity")
}

func TestQueryKeyFilterOperators(t *testing.T) {
	from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	input := cache.QueryMeterInput{Params: streaming.QueryParams{From: &from}}
	seen := make(map[string]filter.FilterString)
	for _, value := range []filter.FilterString{
		{},
		{Eq: lo.ToPtr("x")},
		{Ne: lo.ToPtr("x")},
		{Like: lo.ToPtr("x")},
		{Nlike: lo.ToPtr("x")},
		{Ilike: lo.ToPtr("x")},
		{Nilike: lo.ToPtr("x")},
		{Contains: lo.ToPtr("x")},
		{Ncontains: lo.ToPtr("x")},
		{Gt: lo.ToPtr("x")},
		{Gte: lo.ToPtr("x")},
		{Lt: lo.ToPtr("x")},
		{Lte: lo.ToPtr("x")},
		{Exists: lo.ToPtr(true)},
		{Exists: lo.ToPtr(false)},
		{In: lo.ToPtr([]string{})},
		{In: lo.ToPtr([]string{"x"})},
		{Nin: lo.ToPtr([]string{})},
		{Nin: lo.ToPtr([]string{"x"})},
		{And: lo.ToPtr([]filter.FilterString{})},
		{Or: lo.ToPtr([]filter.FilterString{})},
		{And: lo.ToPtr([]filter.FilterString{{Eq: lo.ToPtr("x")}})},
		{Or: lo.ToPtr([]filter.FilterString{{Eq: lo.ToPtr("x")}})},
		{Or: lo.ToPtr([]filter.FilterString{{And: lo.ToPtr([]filter.FilterString{{Eq: lo.ToPtr("x")}})}})},
	} {
		input.Params.FilterGroupBy = map[string]filter.FilterString{"dimension": value}
		key := queryKey(input)
		require.NotContains(t, seen, key.QueryHash, "distinct predicates must have distinct fingerprints: %+v", value)
		seen[key.QueryHash] = value
	}
}

type testCustomer struct {
	streaming.CustomerUsageAttribution
}

func (c testCustomer) GetUsageAttribution() streaming.CustomerUsageAttribution {
	return c.CustomerUsageAttribution
}

func TestRefreshJobOwnsQueryInputs(t *testing.T) {
	// Given mutable query parameters and customer attribution owned by a request.
	from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	customer := &testCustomer{streaming.NewCustomerUsageAttribution("customer", lo.ToPtr("key"), []string{"subject"})}
	input := cache.QueryMeterInput{
		Namespace:  "test",
		Identifier: "entitlements/test",
		Meter: meter.Meter{
			Key:           "usage",
			EventFrom:     lo.ToPtr(from),
			ValueProperty: lo.ToPtr("$.value"),
			GroupBy:       map[string]string{"region": "$.region"},
		},
		Params: streaming.QueryParams{
			From:           lo.ToPtr(from),
			To:             lo.ToPtr(from.Add(time.Hour)),
			FilterCustomer: []streaming.Customer{customer},
			FilterSubject:  []string{"subject"},
			FilterGroupBy:  map[string]filter.FilterString{"region": {Eq: lo.ToPtr("us")}},
		},
	}
	key := queryKey(input)
	job := newRefreshJob(input, key)

	// When the request mutates its objects after submitting background work.
	*input.Params.From = from.Add(time.Minute)
	*input.Params.To = from.Add(2 * time.Hour)
	*input.Meter.EventFrom = from.Add(time.Minute)
	*input.Meter.ValueProperty = "$.changed"
	input.Meter.GroupBy["region"] = "$.changed"
	input.Params.FilterSubject[0] = "changed"
	*input.Params.FilterGroupBy["region"].Eq = "changed"
	*customer.CustomerUsageAttribution.Key = "changed"
	customer.CustomerUsageAttribution.SubjectKeys[0] = "changed"

	// Then the queued query still matches its original cache key and end bound.
	require.Equal(t, key, queryKey(job.input))
	require.Equal(t, from.Add(time.Hour), *job.input.Params.To)
}
