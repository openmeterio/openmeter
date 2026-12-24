package subscriptions

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/subscription"
	subscriptiontestutils "github.com/openmeterio/openmeter/openmeter/subscription/testutils"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestToAPIBillingSubscriptionCurrencySemantics(t *testing.T) {
	// given:
	// - a pinned subscription with a materialized invoice fiat and cost-basis pin
	sub := subscription.Subscription{
		InvoiceCurrency: currencyx.Code("USD"),
		CostBasisMode:   subscription.CostBasisModePinned,
		CostBasisPins: []subscription.CostBasisPin{
			{
				CustomCurrencyID: "currency_credits",
				InvoiceCurrency:  currencyx.Code("USD"),
				CostBasis: currencies.CostBasis{
					NamespacedID: models.NamespacedID{ID: "cost_basis_credits_usd"},
				},
			},
		},
	}

	// when:
	// - the subscription's own fields are mapped to the v3 API
	result := subscriptionBaseFields(sub, clock.Now())

	// then:
	// - the invoice currency, mode, and pin resource identities are preserved
	require.Equal(t, "USD", result.InvoiceCurrency)
	require.Equal(t, "pinned", string(result.CostBasisMode))
	require.Equal(t, "currency_credits", result.CostBasisPins[0].CustomCurrencyId)
	require.Equal(t, "USD", result.CostBasisPins[0].InvoiceCurrency)
	require.Equal(t, "cost_basis_credits_usd", result.CostBasisPins[0].CostBasisId)
}

func TestFromAPIBillingSubscriptionCreateCostBasisMode(t *testing.T) {
	// given:
	// - a v3 create request explicitly selecting pinned cost bases
	mode := apiv3models.BillingSubscriptionCostBasisMode("pinned")
	request := apiv3models.BillingSubscriptionCreate{CostBasisMode: &mode}

	// when:
	// - the request is mapped to the subscription workflow input
	result, err := FromAPIBillingSubscriptionCreate(
		"default",
		customer.CustomerID{ID: "customer_1", Namespace: "default"},
		"Subscription",
		request,
	)

	// then:
	// - the mode survives the API boundary
	require.NoError(t, err)
	require.Equal(t, subscription.CostBasisModePinned, result.CostBasisMode)
}

func TestFromAPIBillingSubscriptionCreateBillingStartsAt(t *testing.T) {
	// given:
	// - a v3 create request for a subscription whose billing starts later than the subscription
	billingStartsAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	request := apiv3models.BillingSubscriptionCreate{BillingStartsAt: &billingStartsAt}

	// when:
	// - the request is mapped to the subscription workflow input
	result, err := FromAPIBillingSubscriptionCreate(
		"default",
		customer.CustomerID{ID: "customer_1", Namespace: "default"},
		"Subscription",
		request,
	)

	// then:
	// - the billing start survives the API boundary
	require.NoError(t, err)
	require.Equal(t, &billingStartsAt, result.BillingStartsAt)
}

// TestFromAPIBillingSubscriptionCreateTiming verifies the create request's optional
// timing maps to the domain scheduling timing: omitted defaults to immediate, the
// enum values pass through, and a custom timestamp becomes a scheduled start. The
// domain validates the resolved timing (e.g. rejecting a past instant); the
// converter only maps.
func TestFromAPIBillingSubscriptionCreateTiming(t *testing.T) {
	customerID := customer.CustomerID{ID: "customer_1", Namespace: "default"}

	mapTiming := func(t *testing.T, timing *apiv3models.BillingSubscriptionCreateTiming) subscription.Timing {
		t.Helper()
		result, err := FromAPIBillingSubscriptionCreate(
			"default",
			customerID,
			"Subscription",
			apiv3models.BillingSubscriptionCreate{Timing: timing},
		)
		require.NoError(t, err)

		return result.Timing
	}

	t.Run("defaults to immediate when omitted", func(t *testing.T) {
		got := mapTiming(t, nil)
		require.NotNil(t, got.Enum)
		require.Equal(t, subscription.TimingImmediate, *got.Enum)
		require.Nil(t, got.Custom)
	})

	t.Run("maps the immediate enum", func(t *testing.T) {
		var timing apiv3models.BillingSubscriptionCreateTiming
		require.NoError(t, timing.FromBillingSubscriptionCreateTimingEnum(apiv3models.BillingSubscriptionCreateTimingEnumImmediate))

		got := mapTiming(t, &timing)
		require.NotNil(t, got.Enum)
		require.Equal(t, subscription.TimingImmediate, *got.Enum)
		require.Nil(t, got.Custom)
	})

	t.Run("maps a custom timestamp to a scheduled start", func(t *testing.T) {
		at := testutils.GetRFC3339Time(t, "2026-01-01T00:00:00Z")
		var timing apiv3models.BillingSubscriptionCreateTiming
		require.NoError(t, timing.FromDateTime(at))

		got := mapTiming(t, &timing)
		require.Nil(t, got.Enum)
		require.NotNil(t, got.Custom)
		require.True(t, got.Custom.Equal(at))
	})
}

// TestToAPIBillingSubscriptionViewRoundtrip exercises the full view -> API conversion
// against a real subscription created through the service. Unlike the scalar-field
// test above, this asserts the spec-driven parts the converter resolves from the view
func TestToAPIBillingSubscriptionViewRoundtrip(t *testing.T) {
	ctx := t.Context()

	currentTime := testutils.GetRFC3339Time(t, "2021-01-01T00:00:11Z")
	clock.FreezeTime(currentTime)
	defer clock.UnFreeze()

	dbDeps := subscriptiontestutils.SetupDBDeps(t)
	defer dbDeps.Cleanup(t)

	deps := subscriptiontestutils.NewService(t, dbDeps)
	service := deps.SubscriptionService

	// given: a subscription created from the example plan, which has phases and rate cards
	cust := deps.CustomerAdapter.CreateExampleCustomer(t)
	_ = deps.FeatureConnector.CreateExampleFeatures(t, deps.ExampleMeterID)
	taxCode := deps.TaxCodeEnv.CreateTaxCode(t, subscriptiontestutils.ExampleNamespace, subscriptiontestutils.GetExampleTaxCodeInput())
	taxConfig := subscriptiontestutils.ExampleTaxConfig(taxCode)
	plan := deps.PlanHelper.CreatePlan(t, subscriptiontestutils.GetExamplePlanInput(t, taxConfig))

	spec, err := subscription.NewSpecFromPlan(plan, subscription.CreateSubscriptionCustomerInput{
		CustomerId:      cust.ID,
		InvoiceCurrency: "USD",
		ActiveFrom:      currentTime,
		BillingAnchor:   currentTime,
		BillingStartsAt: &currentTime,
		Name:            "Test Subscription",
		Annotations:     models.Annotations{},
	})
	require.NoError(t, err)

	sub, err := service.Create(ctx, subscriptiontestutils.ExampleNamespace, spec)
	require.NoError(t, err)

	view, err := service.GetView(ctx, models.NamespacedID{ID: sub.ID, Namespace: sub.Namespace})
	require.NoError(t, err)

	// when: the view is mapped to the v3 API subscription
	result, err := ToAPIBillingSubscription(view)
	require.NoError(t, err)

	// then: the scalar fields survive
	require.Equal(t, sub.ID, result.Id)
	require.Equal(t, cust.ID, result.CustomerId)
	require.Equal(t, "USD", result.InvoiceCurrency)
	require.Equal(t, &currentTime, result.BillingStartsAt)

	// then: the phases roundtrip, each carrying resolved items with rate cards
	require.NotEmpty(t, result.Phases, "expected phases on the expanded subscription")

	foundItem := false
	for _, phase := range result.Phases {
		require.NotEmpty(t, phase.Key)
		require.False(t, phase.ActiveFrom.IsZero())

		for _, item := range phase.Items {
			require.NotEmpty(t, item.RateCard.Key, "resolved item should carry a rate card")
			require.False(t, item.ActiveFrom.IsZero())
			foundItem = true
		}
	}

	require.True(t, foundItem, "expected at least one resolved item across phases")

	// then: the current aligned billing period is populated for the active subscription
	require.NotNil(t, result.CurrentPeriod, "active subscription should expose a current period")
	require.True(t, result.CurrentPeriod.To.After(result.CurrentPeriod.From))

	// The base response carries every subscription field, without either view field.
	baseJSON, err := json.Marshal(ToAPIBillingSubscriptionBase(view.Subscription))
	require.NoError(t, err)
	fullJSON, err := json.Marshal(result)
	require.NoError(t, err)

	var baseFields, fullFields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(baseJSON, &baseFields))
	require.NoError(t, json.Unmarshal(fullJSON, &fullFields))
	require.NotContains(t, baseFields, "phases")
	require.NotContains(t, baseFields, "current_period")
	delete(fullFields, "phases")
	delete(fullFields, "current_period")
	require.Equal(t, fullFields, baseFields)
}

func TestToAPIBillingSubscriptionCurrentPeriod(t *testing.T) {
	// given:
	// - a monthly subscription, billed on the 1st, that started on November 1
	startsAt := time.Date(2025, time.November, 1, 0, 0, 0, 0, time.UTC)
	december1 := time.Date(2025, time.December, 1, 0, 0, 0, 0, time.UTC)
	endsAt := time.Date(2025, time.December, 10, 0, 0, 0, 0, time.UTC)
	january1 := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		activeTo   *time.Time
		now        time.Time
		wantStatus subscription.SubscriptionStatus
		want       *apiv3models.ClosedPeriod
	}{
		{
			name:       "not started",
			now:        startsAt.Add(-time.Second),
			wantStatus: subscription.SubscriptionStatusScheduled,
		},
		{
			name:       "active",
			now:        time.Date(2025, time.December, 5, 0, 0, 0, 0, time.UTC),
			wantStatus: subscription.SubscriptionStatusActive,
			want:       &apiv3models.ClosedPeriod{From: december1, To: january1},
		},
		{
			name:       "canceled but not ended",
			activeTo:   &endsAt,
			now:        time.Date(2025, time.December, 5, 0, 0, 0, 0, time.UTC),
			wantStatus: subscription.SubscriptionStatusCanceled,
			want:       &apiv3models.ClosedPeriod{From: december1, To: endsAt},
		},
		{
			name:       "at the exact end",
			activeTo:   &endsAt,
			now:        endsAt,
			wantStatus: subscription.SubscriptionStatusInactive,
		},
		{
			name:       "ended in the same period",
			activeTo:   &endsAt,
			now:        time.Date(2025, time.December, 23, 0, 0, 0, 0, time.UTC),
			wantStatus: subscription.SubscriptionStatusInactive,
		},
		{
			name:       "ended in an earlier period",
			activeTo:   &endsAt,
			now:        time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC),
			wantStatus: subscription.SubscriptionStatusInactive,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock.FreezeTime(tt.now)
			defer clock.UnFreeze()

			billingCadence := datetime.MustParseDuration(t, "P1M")
			view := subscription.SubscriptionView{
				Subscription: subscription.Subscription{
					CadencedModel:  models.CadencedModel{ActiveFrom: startsAt, ActiveTo: tt.activeTo},
					BillingCadence: billingCadence,
					BillingAnchor:  startsAt,
				},
				Spec: subscription.SubscriptionSpec{
					CreateSubscriptionPlanInput: subscription.CreateSubscriptionPlanInput{
						BillingCadence: billingCadence,
					},
					CreateSubscriptionCustomerInput: subscription.CreateSubscriptionCustomerInput{
						ActiveFrom:    startsAt,
						ActiveTo:      tt.activeTo,
						BillingAnchor: startsAt,
					},
					Phases: map[string]*subscription.SubscriptionPhaseSpec{
						"default": {
							CreateSubscriptionPhasePlanInput: subscription.CreateSubscriptionPhasePlanInput{
								PhaseKey:   "default",
								StartAfter: datetime.MustParseDuration(t, "P0D"),
							},
						},
					},
				},
			}

			// when:
			// - the view is mapped to the v3 API
			result, err := ToAPIBillingSubscription(view)

			// then:
			// - only a running subscription exposes a current period
			require.NoError(t, err)
			require.Equal(t, string(tt.wantStatus), string(result.Status))
			require.Equal(t, tt.want, result.CurrentPeriod)
		})
	}
}
