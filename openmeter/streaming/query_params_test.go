package streaming

import (
	"fmt"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
)

type testCustomer struct {
	ID          string
	Key         *string
	SubjectKeys []string
}

func (c testCustomer) GetUsageAttribution() CustomerUsageAttribution {
	return NewCustomerUsageAttribution(c.ID, c.Key, c.SubjectKeys)
}

func TestQueryParamsClone(t *testing.T) {
	// Given query parameters with mutable bounds, collections and nested filters.
	from := time.Date(2025, 1, 1, 0, 0, 17, 0, time.UTC)
	to := from.Add(time.Hour)
	customer := &testCustomer{ID: "customer", SubjectKeys: []string{"subject"}}
	original := QueryParams{
		ClientID:       lo.ToPtr("client"),
		From:           &from,
		To:             &to,
		FilterCustomer: []Customer{customer},
		FilterSubject:  []string{"subject"},
		FilterGroupBy: map[string]filter.FilterString{
			"region": {
				And: lo.ToPtr([]filter.FilterString{
					{Eq: lo.ToPtr("eu")},
					{Or: lo.ToPtr([]filter.FilterString{{In: lo.ToPtr([]string{"eu", "us"})}})},
				}),
			},
		},
		FilterStoredAt: &filter.FilterTimeUnix{FilterTime: filter.FilterTime{
			And: lo.ToPtr([]filter.FilterTime{
				{Gte: lo.ToPtr(from)},
				{Or: lo.ToPtr([]filter.FilterTime{{Lt: lo.ToPtr(to)}, {Exists: lo.ToPtr(true)}})},
			}),
		}},
		GroupBy:        []string{"region"},
		WindowSize:     lo.ToPtr(meter.WindowSizeHour),
		WindowTimeZone: time.UTC,
	}
	cloned := original.Clone()
	require.Equal(t, original, cloned)
	require.Same(t, customer, cloned.FilterCustomer[0])
	require.Same(t, original.WindowTimeZone, cloned.WindowTimeZone)

	// When a caller adjusts a clone, including operands inside filter trees.
	*cloned.ClientID = "other"
	*cloned.From = from.Add(time.Second)
	*cloned.To = to.Add(time.Second)
	cloned.FilterCustomer[0] = &testCustomer{ID: "other"}
	cloned.FilterSubject[0] = "other"
	cloned.GroupBy[0] = "other"
	*cloned.WindowSize = meter.WindowSizeDay
	*(*cloned.FilterGroupBy["region"].And)[0].Eq = "other"
	(*(*(*cloned.FilterGroupBy["region"].And)[1].Or)[0].In)[0] = "other"
	cloned.FilterGroupBy["new"] = filter.FilterString{Eq: lo.ToPtr("new")}
	*(*cloned.FilterStoredAt.And)[0].Gte = from.Add(time.Second)
	*(*(*cloned.FilterStoredAt.And)[1].Or)[0].Lt = to.Add(time.Second)
	*(*(*cloned.FilterStoredAt.And)[1].Or)[1].Exists = false

	// Then the original query and all of its filter operands remain unchanged.
	require.Equal(t, "client", *original.ClientID)
	require.Equal(t, from, *original.From)
	require.Equal(t, to, *original.To)
	require.Same(t, customer, original.FilterCustomer[0])
	require.Equal(t, []string{"subject"}, original.FilterSubject)
	require.Equal(t, []string{"region"}, original.GroupBy)
	require.Equal(t, meter.WindowSizeHour, *original.WindowSize)
	require.Len(t, original.FilterGroupBy, 1)
	require.Equal(t, "eu", *(*original.FilterGroupBy["region"].And)[0].Eq)
	require.Equal(t, []string{"eu", "us"}, *(*(*original.FilterGroupBy["region"].And)[1].Or)[0].In)
	require.Equal(t, from, *(*original.FilterStoredAt.And)[0].Gte)
	require.Equal(t, to, *(*(*original.FilterStoredAt.And)[1].Or)[0].Lt)
	require.True(t, *(*(*original.FilterStoredAt.And)[1].Or)[1].Exists)

	require.Equal(t, QueryParams{}, (QueryParams{}).Clone())
}

func TestQueryParamsValidate(t *testing.T) {
	queryWindowSizeMinute := meter.WindowSizeMinute

	tests := []struct {
		name                string
		paramFrom           string
		paramTo             string
		paramWindowTimeZone string
		paramWindowSize     *meter.WindowSize
		paramFilterCustomer []Customer
		want                error
	}{
		{
			name:            "should fail when from and to are equal",
			paramFrom:       "2023-01-01T00:00:00Z",
			paramTo:         "2023-01-01T00:00:00Z",
			paramWindowSize: &queryWindowSizeMinute,
			want:            models.NewGenericValidationError(fmt.Errorf("from and to cannot be equal")),
		},
		{
			name:            "should fail when from is before to",
			paramFrom:       "2023-01-02T00:00:00Z",
			paramTo:         "2023-01-01T00:00:00Z",
			paramWindowSize: &queryWindowSizeMinute,
			want:            models.NewGenericValidationError(fmt.Errorf("from must be before to")),
		},
		{
			name:            "should fail when filter customer has no id",
			paramFrom:       "2023-01-01T00:00:00Z",
			paramTo:         "2023-01-02T00:00:00Z",
			paramWindowSize: &queryWindowSizeMinute,
			paramFilterCustomer: []Customer{
				testCustomer{
					ID: "",
				},
			},
			want: models.NewGenericValidationError(fmt.Errorf("usage attribution must have an id")),
		},
	}

	for _, tt := range tests {
		tt := tt
		paramWindowSize := "none"
		if tt.paramWindowSize != nil {
			paramWindowSize = string(*tt.paramWindowSize)
		}

		name := fmt.Sprintf("%s/%s", paramWindowSize, tt.name)
		t.Run(name, func(t *testing.T) {
			from, err := time.Parse(time.RFC3339, tt.paramFrom)
			if err != nil {
				t.Fatal(fmt.Errorf("failed to parse from: %w", err))
				return
			}

			to, err := time.Parse(time.RFC3339, tt.paramTo)
			if err != nil {
				t.Fatal(fmt.Errorf("failed to parse to: %w", err))
				return
			}

			p := QueryParams{
				From:           &from,
				To:             &to,
				WindowSize:     tt.paramWindowSize,
				FilterCustomer: tt.paramFilterCustomer,
			}

			got := p.Validate()
			if tt.want == nil {
				assert.NoError(t, got)
			} else {
				assert.ErrorAs(t, got, &tt.want)
			}
		})
	}
}
