package httpdriver

import (
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	apiv1models "github.com/openmeterio/openmeter/api/models"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	currenciestestutils "github.com/openmeterio/openmeter/openmeter/currencies/testutils"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/subscription"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestMapSubscriptionToAPICurrencySemantics(t *testing.T) {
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
	// - the subscription is mapped to the v1 API
	result := MapSubscriptionToAPI(sub)

	// then:
	// - the existing currency field carries invoice fiat and the new pin fields are exposed
	require.Equal(t, "USD", result.Currency)
	require.Equal(t, "pinned", string(result.CostBasisMode))
	require.Equal(t, "currency_credits", result.CostBasisPins[0].CustomCurrencyId)
	require.Equal(t, "USD", result.CostBasisPins[0].InvoiceCurrency)
	require.Equal(t, "cost_basis_credits_usd", result.CostBasisPins[0].CostBasisId)
}

func TestMapSubscriptionItemToAPIMaterializedCurrency(t *testing.T) {
	// given:
	// - a subscription item carrying a managed custom currency on its rate card
	customCurrency := currenciestestutils.NewManagedCurrency(t, "default", "currency_credits", "CREDITS")
	item := subscription.SubscriptionItemView{
		SubscriptionItem: subscription.SubscriptionItem{
			RateCard: &productcatalog.FlatFeeRateCard{
				RateCardMeta: productcatalog.RateCardMeta{
					Currency: lo.ToPtr(customCurrency.Reference()),
				},
			},
		},
	}

	// when:
	// - the item is mapped to the expanded v1 subscription response
	result, err := MapSubscriptionItemToAPI(item, nil)

	// then:
	// - the materialized currency code is exposed
	require.NoError(t, err)
	require.Equal(t, "CREDITS", *result.Currency)
}

func TestMapSubscriptionViewToAPICurrentAlignedBillingPeriod(t *testing.T) {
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
		want       *apiv1models.Period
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
			want:       &apiv1models.Period{From: december1, To: january1},
		},
		{
			name:       "canceled but not ended",
			activeTo:   &endsAt,
			now:        time.Date(2025, time.December, 5, 0, 0, 0, 0, time.UTC),
			wantStatus: subscription.SubscriptionStatusCanceled,
			want:       &apiv1models.Period{From: december1, To: endsAt},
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
			// - the view is mapped to the v1 API
			result, err := MapSubscriptionViewToAPI(view, nil)

			// then:
			// - only a running subscription exposes a current period
			require.NoError(t, err)
			require.Equal(t, string(tt.wantStatus), string(result.Status))
			require.NotNil(t, result.Alignment)
			require.Equal(t, tt.want, result.Alignment.CurrentAlignedBillingPeriod)
		})
	}
}
