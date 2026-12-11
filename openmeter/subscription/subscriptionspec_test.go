package subscription_test

import (
	"errors"
	"testing"
	"time"

	decimal "github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/subscription"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestSubscriptionSpecValidateBillingCadence(t *testing.T) {
	for _, tc := range []struct {
		cadence string
		valid   bool
	}{
		{"PT0S", false},
		{"PT1H", false},
		{"PT23H59M59S", false},
		{"P1D", true},
		{"PT24H", true},
		{"P1M", true},
	} {
		t.Run(tc.cadence, func(t *testing.T) {
			spec := subscription.SubscriptionSpec{
				CreateSubscriptionPlanInput: subscription.CreateSubscriptionPlanInput{
					BillingCadence: datetime.MustParseDuration(t, tc.cadence),
				},
				CreateSubscriptionCustomerInput: subscription.CreateSubscriptionCustomerInput{
					InvoiceCurrency: "USD", BillingAnchor: time.Now(),
				},
			}
			err := spec.Validate()
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, subscription.ErrSubscriptionBillingCadenceTooShort)
				issues, conversionErr := models.AsValidationIssues(err)
				require.NoError(t, conversionErr)
				require.Len(t, issues, 1)
				require.Equal(t, subscription.ErrCodeSubscriptionBillingCadenceTooShort, issues[0].Code())
				require.Equal(t, "billingCadence", issues[0].Field().String())
			}
		})
	}
}

func TestSubscriptionSpecValidateRejectsLegacyShortBillingCadence(t *testing.T) {
	// Cancellation deliberately ignores this issue for existing subscriptions;
	// general spec validation must still reject their short billing period.
	start := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	legacy := subscription.SubscriptionSpec{
		CreateSubscriptionPlanInput: subscription.CreateSubscriptionPlanInput{
			BillingCadence: datetime.MustParseDuration(t, "PT1H"),
		},
		CreateSubscriptionCustomerInput: subscription.CreateSubscriptionCustomerInput{
			InvoiceCurrency: "USD", BillingAnchor: start, ActiveFrom: start, ActiveTo: &end,
		},
	}
	require.ErrorIs(t, legacy.Validate(), subscription.ErrSubscriptionBillingCadenceTooShort)
}

func TestGetFullServicePeriodAtInputValidate(t *testing.T) {
	clock.FreezeTime(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	t.Cleanup(clock.UnFreeze)

	tests := []struct {
		name string
		inp  subscription.GetFullServicePeriodAtInput
		want error
	}{
		{
			name: "missing at",
			inp:  subscription.GetFullServicePeriodAtInput{},
			want: errors.New("at is zero"),
		},
		{
			name: "missing aligned billing anchor",
			inp: subscription.GetFullServicePeriodAtInput{
				At: clock.Now(),
			},
			want: errors.New("aligned billing anchor is zero"),
		},
		{
			name: "at outside of subscription period",
			inp: subscription.GetFullServicePeriodAtInput{
				At:                   clock.Now().Add(time.Hour),
				AlignedBillingAnchor: clock.Now(),
				SubscriptionCadence: models.CadencedModel{
					ActiveFrom: clock.Now().Add(-time.Hour),
					ActiveTo:   lo.ToPtr(clock.Now()),
				},
			},
			want: errors.New("subscription is not active at 2020-01-01 01:00:00 +0000 UTC: [2019-12-31 23:00:00 +0000 UTC, 2020-01-01 00:00:00 +0000 UTC]"),
		},
		{
			name: "at outside of phase cadence",
			inp: subscription.GetFullServicePeriodAtInput{
				At:                   clock.Now().Add(time.Minute),
				AlignedBillingAnchor: clock.Now(),
				SubscriptionCadence: models.CadencedModel{
					ActiveFrom: clock.Now().Add(-time.Hour),
					ActiveTo:   lo.ToPtr(clock.Now().Add(time.Hour)),
				},
				PhaseCadence: models.CadencedModel{
					ActiveFrom: clock.Now().Add(-time.Hour),
					ActiveTo:   lo.ToPtr(clock.Now()),
				},
			},
			want: errors.New("phase is not active at 2020-01-01 00:01:00 +0000 UTC: [2019-12-31 23:00:00 +0000 UTC, 2020-01-01 00:00:00 +0000 UTC]"),
		},
		{
			name: "at outside of item cadence",
			inp: subscription.GetFullServicePeriodAtInput{
				At:                   clock.Now().Add(time.Minute),
				AlignedBillingAnchor: clock.Now(),
				SubscriptionCadence: models.CadencedModel{
					ActiveFrom: clock.Now().Add(-time.Hour),
					ActiveTo:   lo.ToPtr(clock.Now().Add(time.Hour)),
				},
				PhaseCadence: models.CadencedModel{
					ActiveFrom: clock.Now().Add(-time.Hour),
					ActiveTo:   lo.ToPtr(clock.Now().Add(time.Hour)),
				},
				ItemCadence: models.CadencedModel{
					ActiveFrom: clock.Now().Add(-time.Hour),
					ActiveTo:   lo.ToPtr(clock.Now()),
				},
			},
			want: errors.New("item is not active at 2020-01-01 00:01:00 +0000 UTC: [2019-12-31 23:00:00 +0000 UTC, 2020-01-01 00:00:00 +0000 UTC]"),
		},
		{
			name: "for a zero length item during a phase",
			inp: subscription.GetFullServicePeriodAtInput{
				At:                   clock.Now(),
				AlignedBillingAnchor: clock.Now(),
				SubscriptionCadence: models.CadencedModel{
					ActiveFrom: clock.Now().Add(-time.Hour),
					ActiveTo:   lo.ToPtr(clock.Now().Add(time.Hour)),
				},
				PhaseCadence: models.CadencedModel{
					ActiveFrom: clock.Now().Add(-time.Hour),
					ActiveTo:   lo.ToPtr(clock.Now().Add(time.Hour)),
				},
				ItemCadence: models.CadencedModel{
					ActiveFrom: clock.Now(),
					ActiveTo:   lo.ToPtr(clock.Now()),
				},
			},
			want: nil,
		},
		{
			name: "at end of subscription for a zero length last item",
			inp: subscription.GetFullServicePeriodAtInput{
				At:                   clock.Now(),
				AlignedBillingAnchor: clock.Now(),
				SubscriptionCadence: models.CadencedModel{
					ActiveFrom: clock.Now().Add(-time.Hour),
					ActiveTo:   lo.ToPtr(clock.Now()),
				},
				PhaseCadence: models.CadencedModel{
					ActiveFrom: clock.Now().Add(-time.Hour),
					ActiveTo:   lo.ToPtr(clock.Now()),
				},
				ItemCadence: models.CadencedModel{
					ActiveFrom: clock.Now(),
					ActiveTo:   lo.ToPtr(clock.Now()),
				},
			},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.want == nil {
				require.NoError(t, tt.inp.Validate())
			} else {
				require.ErrorContains(t, tt.inp.Validate(), tt.want.Error())
			}
		})
	}
}

func TestSubscriptionSpecHasUnitConfig(t *testing.T) {
	card := func(uc *productcatalog.UnitConfig) productcatalog.RateCard {
		return &productcatalog.UsageBasedRateCard{
			RateCardMeta: productcatalog.RateCardMeta{
				Key:        "feat-1",
				Name:       "Feature 1",
				Feature:    productcatalog.NewFeatureReference(nil, lo.ToPtr("feat-1")),
				Price:      productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: decimal.NewFromInt(1)}),
				UnitConfig: uc,
			},
		}
	}
	item := func(uc *productcatalog.UnitConfig) *subscription.SubscriptionItemSpec {
		return &subscription.SubscriptionItemSpec{
			CreateSubscriptionItemInput: subscription.CreateSubscriptionItemInput{
				CreateSubscriptionItemPlanInput: subscription.CreateSubscriptionItemPlanInput{
					PhaseKey: "phase-1",
					ItemKey:  "item-1",
					RateCard: card(uc),
				},
			},
		}
	}
	specWith := func(items ...*subscription.SubscriptionItemSpec) subscription.SubscriptionSpec {
		return subscription.SubscriptionSpec{
			Phases: map[string]*subscription.SubscriptionPhaseSpec{
				"phase-1": {
					ItemsByKey: map[string][]*subscription.SubscriptionItemSpec{"item-1": items},
				},
			},
		}
	}
	divide := &productcatalog.UnitConfig{Operation: productcatalog.UnitConfigOperationDivide, ConversionFactor: decimal.NewFromInt(1000)}

	t.Run("empty spec has none", func(t *testing.T) {
		s := subscription.SubscriptionSpec{}
		assert.False(t, s.HasUnitConfig())
	})

	t.Run("no item carries unit_config", func(t *testing.T) {
		s := specWith(item(nil))
		assert.False(t, s.HasUnitConfig())
	})

	t.Run("an item carrying unit_config is detected", func(t *testing.T) {
		s := specWith(item(nil), item(divide))
		assert.True(t, s.HasUnitConfig())
	})
}

func TestSubscriptionSpecValidateRateCardBillingCadence(t *testing.T) {
	makeSpec := func(cadence string) subscription.SubscriptionSpec {
		period := datetime.MustParseDuration(t, cadence)

		return subscription.SubscriptionSpec{
			CreateSubscriptionPlanInput:     subscription.CreateSubscriptionPlanInput{BillingCadence: datetime.MustParseDuration(t, "P1D")},
			CreateSubscriptionCustomerInput: subscription.CreateSubscriptionCustomerInput{InvoiceCurrency: "USD", BillingAnchor: time.Now()},
			Phases: map[string]*subscription.SubscriptionPhaseSpec{
				"default": {CreateSubscriptionPhasePlanInput: subscription.CreateSubscriptionPhasePlanInput{PhaseKey: "default", Name: "Default"}, ItemsByKey: map[string][]*subscription.SubscriptionItemSpec{
					"fee": {{CreateSubscriptionItemInput: subscription.CreateSubscriptionItemInput{
						CreateSubscriptionItemPlanInput: subscription.CreateSubscriptionItemPlanInput{
							PhaseKey: "default",
							ItemKey:  "fee",
							RateCard: &productcatalog.FlatFeeRateCard{
								RateCardMeta:   productcatalog.RateCardMeta{Key: "fee", Name: "Fee"},
								BillingCadence: &period,
							},
						},
					}}},
				}},
			},
		}
	}
	hourly := makeSpec("PT1H")
	validationErr := hourly.Validate()
	require.ErrorIs(t, validationErr, productcatalog.ErrRateCardBillingCadenceTooShort)
	issues, err := models.AsValidationIssues(validationErr)
	require.NoError(t, err)
	found := false
	for _, issue := range issues {
		if issue.Code() == productcatalog.ErrCodeRateCardBillingCadenceTooShort {
			require.Equal(t, "phases.default.itemsByKey.fee[0].billingCadence", issue.Field().String())
			found = true
		}
	}

	require.True(t, found)
	daily := makeSpec("P1D")
	require.NoError(t, daily.Validate())
	fixed := makeSpec("PT24H")
	require.NoError(t, fixed.Validate())
}

func TestSubscriptionSpecGetAlignedBillingPeriodAt(t *testing.T) {
	jan := func(day int) time.Time { return time.Date(2026, time.January, day, 0, 0, 0, 0, time.UTC) }

	newSpec := func(t *testing.T, anchor time.Time, activeTo *time.Time, phaseStarts ...string) subscription.SubscriptionSpec {
		t.Helper()

		phases := make(map[string]*subscription.SubscriptionPhaseSpec, len(phaseStarts))
		for _, startAfter := range phaseStarts {
			phases[startAfter] = &subscription.SubscriptionPhaseSpec{
				CreateSubscriptionPhasePlanInput: subscription.CreateSubscriptionPhasePlanInput{
					PhaseKey:   startAfter,
					StartAfter: datetime.MustParseDuration(t, startAfter),
				},
			}
		}

		return subscription.SubscriptionSpec{
			CreateSubscriptionPlanInput: subscription.CreateSubscriptionPlanInput{
				BillingCadence: datetime.MustParseDuration(t, "P1M"),
			},
			CreateSubscriptionCustomerInput: subscription.CreateSubscriptionCustomerInput{
				ActiveFrom:    jan(1),
				ActiveTo:      activeTo,
				BillingAnchor: anchor,
			},
			Phases: phases,
		}
	}

	tests := []struct {
		name string
		spec func(t *testing.T) subscription.SubscriptionSpec
		at   time.Time
		want timeutil.ClosedPeriod
	}{
		{
			name: "mid period",
			spec: func(t *testing.T) subscription.SubscriptionSpec { return newSpec(t, jan(1), nil, "P0D") },
			at:   jan(15),
			want: timeutil.ClosedPeriod{From: jan(1), To: time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)},
		},
		{
			name: "on a boundary the next period starts",
			spec: func(t *testing.T) subscription.SubscriptionSpec { return newSpec(t, jan(1), nil, "P0D") },
			at:   time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC),
			want: timeutil.ClosedPeriod{
				From: time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC),
				To:   time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
			},
		},
		{
			// An anchor on the 31st is clamped to the 28th in February and goes back to the 31st in March.
			name: "month end anchor does not drift",
			spec: func(t *testing.T) subscription.SubscriptionSpec { return newSpec(t, jan(31), nil, "P0D") },
			at:   time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
			want: timeutil.ClosedPeriod{
				From: time.Date(2026, time.February, 28, 0, 0, 0, 0, time.UTC),
				To:   time.Date(2026, time.March, 31, 0, 0, 0, 0, time.UTC),
			},
		},
		{
			name: "period is cut at the end of the phase",
			spec: func(t *testing.T) subscription.SubscriptionSpec { return newSpec(t, jan(1), nil, "P0D", "P10D") },
			at:   jan(5),
			want: timeutil.ClosedPeriod{From: jan(1), To: jan(11)},
		},
		{
			name: "period starts at the start of the phase",
			spec: func(t *testing.T) subscription.SubscriptionSpec { return newSpec(t, jan(1), nil, "P0D", "P10D") },
			at:   jan(20),
			want: timeutil.ClosedPeriod{From: jan(11), To: time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)},
		},
		{
			name: "period is cut at the end of a canceled subscription",
			spec: func(t *testing.T) subscription.SubscriptionSpec {
				activeTo := jan(20)
				return newSpec(t, jan(1), &activeTo, "P0D")
			},
			at:   jan(10),
			want: timeutil.ClosedPeriod{From: jan(1), To: jan(20)},
		},
		{
			// The subscription is no longer active at its end, but the last period can still be looked up there.
			name: "at the end of a canceled subscription",
			spec: func(t *testing.T) subscription.SubscriptionSpec {
				activeTo := jan(20)
				return newSpec(t, jan(1), &activeTo, "P0D")
			},
			at:   jan(20),
			want: timeutil.ClosedPeriod{From: jan(1), To: jan(20)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := tt.spec(t)

			period, err := spec.GetAlignedBillingPeriodAt(tt.at)
			require.NoError(t, err)
			require.Equal(t, tt.want, period)
		})
	}

	t.Run("before the subscription starts", func(t *testing.T) {
		spec := newSpec(t, jan(1), nil, "P0D")

		_, err := spec.GetAlignedBillingPeriodAt(jan(1).Add(-time.Second))
		require.True(t, subscription.IsErrSubscriptionBillingPeriodQueriedBeforeSubscriptionStart(err), "unexpected error: %v", err)
	})

	t.Run("without a billing cadence", func(t *testing.T) {
		spec := newSpec(t, jan(1), nil, "P0D")
		spec.BillingCadence = datetime.ISODuration{}

		_, err := spec.GetAlignedBillingPeriodAt(jan(15))
		require.ErrorContains(t, err, "subscription has no billing cadence")
	})
}
