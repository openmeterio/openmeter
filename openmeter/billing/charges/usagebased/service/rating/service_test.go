package rating

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/samber/mo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/billing"
	chargesmeta "github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	chargedetailedline "github.com/openmeterio/openmeter/openmeter/billing/charges/models/detailedline"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	ratingtestutils "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating/testutils"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/billing/models/stddetailedline"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	billingrating "github.com/openmeterio/openmeter/openmeter/billing/rating"
	billingratingservice "github.com/openmeterio/openmeter/openmeter/billing/rating/service"
	currenciestestutils "github.com/openmeterio/openmeter/openmeter/currencies/testutils"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	streamingtestutils "github.com/openmeterio/openmeter/openmeter/streaming/testutils"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type getDetailedRatingForUsageFixture struct {
	config Config
	input  GetDetailedRatingForUsageInput
}

func TestFormatDetailedLineChildUniqueReferenceID(t *testing.T) {
	t.Parallel()

	servicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2025, 1, 1, 12, 30, 45, 0, time.FixedZone("CET", 3600)),
		To:   time.Date(2025, 2, 1, 1, 2, 3, 0, time.FixedZone("PST", -8*3600)),
	}

	require.Equal(
		t,
		"unit-price-usage@[2025-01-01T11:30:45Z..2025-02-01T09:02:03Z]",
		ratingtestutils.FormatDetailedLineChildUniqueReferenceID("unit-price-usage", servicePeriod),
	)
}

func TestGetPreferredRatingEngineFor(t *testing.T) {
	t.Parallel()

	fixture := newGetDetailedRatingForUsageFixture(t, billingrating.GenerateDetailedLinesResult{})

	svc, err := New(fixture.config)
	require.NoError(t, err)

	require.Equal(t, usagebased.RatingEngineDelta, svc.GetPreferredRatingEngineFor(usagebased.Intent{}))
}

func TestNewDetailedLinesFromBilling(t *testing.T) {
	t.Parallel()

	defaultServicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC),
	}
	explicitServicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2025, 1, 15, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC),
	}
	out := usagebased.NewDetailedLinesFromBilling(
		defaultServicePeriod,
		billingrating.DetailedLines{
			{
				Name:                   "Usage",
				Quantity:               alpacadecimal.NewFromInt(12),
				PerUnitAmount:          alpacadecimal.NewFromInt(3),
				ChildUniqueReferenceID: "unit-price-usage",
				AmountDiscounts: billing.AmountLineDiscountsManaged{
					{
						AmountLineDiscount: billing.AmountLineDiscount{
							LineDiscountBase: billing.LineDiscountBase{
								ChildUniqueReferenceID: lo.ToPtr("rateCardDiscount/correlationID=discount-10pct"),
								Reason: billing.NewDiscountReasonFrom(billing.PercentageDiscount{
									PercentageDiscount: productcatalog.PercentageDiscount{
										Percentage: models.NewPercentage(10),
									},
									CorrelationID: "discount-10pct",
								}),
							},
							Amount: alpacadecimal.NewFromFloat(3.6),
						},
					},
				},
				Totals: totals.Totals{
					Amount:         alpacadecimal.NewFromInt(36),
					DiscountsTotal: alpacadecimal.NewFromFloat(3.6),
					Total:          alpacadecimal.NewFromFloat(32.4),
				},
			},
			{
				Name:                   "Commitment",
				Quantity:               alpacadecimal.NewFromInt(1),
				PerUnitAmount:          alpacadecimal.NewFromInt(100),
				ChildUniqueReferenceID: "minimum-spend",
				Period:                 lo.ToPtr(explicitServicePeriod),
				PaymentTerm:            productcatalog.InAdvancePaymentTerm,
				Category:               stddetailedline.CategoryCommitment,
			},
		},
	)

	require.Len(t, out, 2)
	require.Empty(t, out[0].Namespace)
	require.Equal(t, "Usage", out[0].Name)
	require.Equal(t, defaultServicePeriod, out[0].ServicePeriod)
	require.Equal(t, productcatalog.InArrearsPaymentTerm, out[0].PaymentTerm)
	require.Equal(t, stddetailedline.CategoryRegular, out[0].Category)
	require.Equal(t, float64(12), out[0].Quantity.InexactFloat64())
	require.Equal(t, float64(3), out[0].PerUnitAmount.InexactFloat64())
	require.Equal(t, float64(32.4), out[0].Totals.Total.InexactFloat64())
	discounts := out[0].AmountDiscounts
	require.Len(t, discounts, 1)
	require.Equal(t, "rateCardDiscount/correlationID=discount-10pct", discounts[0].ChildUniqueReferenceID)
	require.Equal(t, float64(3.6), discounts[0].Amount.InexactFloat64())
	require.Equal(t, billing.RatecardPercentageDiscountReason, discounts[0].Reason.Type())
	percentageDiscount, err := discounts[0].Reason.AsRatecardPercentage()
	require.NoError(t, err)
	require.Equal(t, "discount-10pct", percentageDiscount.CorrelationID)

	require.Equal(t, explicitServicePeriod, out[1].ServicePeriod)
	require.Empty(t, out[1].AmountDiscounts)
	require.Equal(t, productcatalog.InAdvancePaymentTerm, out[1].PaymentTerm)
	require.Equal(t, stddetailedline.CategoryCommitment, out[1].Category)
}

func TestGetDetailedRatingForUsageIgnoresCurrentRunOnCharge(t *testing.T) {
	t.Parallel()

	fixture := newGetDetailedRatingForUsageFixture(t, billingrating.GenerateDetailedLinesResult{})
	currentRun := newDetailedRatingTestRun("current", fixture.input.ServicePeriodTo, 0)
	charge, err := fixture.input.Charge.AsCharge().AsCreditThenInvoice()
	require.NoError(t, err)
	charge.Realizations = usagebased.CreditThenInvoiceRealizationRuns{currentRun}
	charge.RevenueRecognitions = newDetailedRatingTestRecognizedRevenues(charge.Realizations)
	fixture.input.Charge = charge

	svc, err := New(fixture.config)
	require.NoError(t, err)

	_, err = svc.GetDetailedRatingForUsage(t.Context(), fixture.input)
	require.NoError(t, err)
}

func TestGetDetailedRatingForUsageUsesPeriodPreservingRatingEngine(t *testing.T) {
	t.Parallel()

	servicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC),
	}
	priorPeriod := timeutil.ClosedPeriod{
		From: servicePeriod.From,
		To:   servicePeriod.From.Add(24 * time.Hour),
	}
	currentPeriod := timeutil.ClosedPeriod{
		From: priorPeriod.To,
		To:   servicePeriod.To,
	}

	streamingConnector := streamingtestutils.NewMockStreamingConnector(t)
	streamingConnector.AddSimpleEvent("meter-1", 4, servicePeriod.From.Add(30*time.Minute))
	streamingConnector.AddSimpleEvent("meter-1", 3, priorPeriod.To.Add(30*time.Minute))

	priorRun := newDetailedRatingTestRun("prior", priorPeriod.To, 3)
	priorRun.DetailedLines = mo.Some(usagebased.DetailedLines{
		{
			PricerReferenceID: billingrating.UnitPriceUsageChildUniqueReferenceID,
			Base: chargedetailedline.Base{
				Base: stddetailedline.Base{
					ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
						Name: "Usage",
					}),
					ServicePeriod:          priorPeriod,
					ChildUniqueReferenceID: ratingtestutils.FormatDetailedLineChildUniqueReferenceID(billingrating.UnitPriceUsageChildUniqueReferenceID, priorPeriod),
					PaymentTerm:            productcatalog.InArrearsPaymentTerm,
					PerUnitAmount:          alpacadecimal.NewFromInt(3),
					Quantity:               alpacadecimal.NewFromInt(3),
					Category:               stddetailedline.CategoryRegular,
					Totals: totals.Totals{
						Amount: alpacadecimal.NewFromInt(9),
						Total:  alpacadecimal.NewFromInt(9),
					},
				},
			},
		},
	})

	charge := newDetailedRatingTestCharge(t, servicePeriod, usagebased.CreditThenInvoiceRealizationRuns{priorRun})
	charge.State.RatingEngine = usagebased.RatingEnginePeriodPreserving

	svc, err := New(Config{
		StreamingConnector:   streamingConnector,
		RatingService:        billingratingservice.New(billingratingservice.Config{}),
		DetailedLinesFetcher: passthroughDetailedLinesFetcher,
	})
	require.NoError(t, err)

	out, err := svc.GetDetailedRatingForUsage(t.Context(), GetDetailedRatingForUsageInput{
		Charge:          charge,
		ServicePeriodTo: servicePeriod.To,
		StoredAtLT:      servicePeriod.To,
		Customer:        newDetailedRatingTestCustomer(),
		FeatureMeter:    newDetailedRatingTestFeatureMeter(),
	})
	require.NoError(t, err)

	require.Equal(t, []ratingtestutils.ExpectedDetailedLine{
		{
			ChildUniqueReferenceID: ratingtestutils.FormatDetailedLineChildUniqueReferenceID(billingrating.UnitPriceUsageChildUniqueReferenceID, priorPeriod),
			Category:               stddetailedline.CategoryRegular,
			ServicePeriod:          lo.ToPtr(priorPeriod),
			CorrectsRunID:          lo.ToPtr("prior"),
			PerUnitAmount:          3,
			Quantity:               1,
			Totals: ratingtestutils.ExpectedTotals{
				Amount: 3,
				Total:  3,
			},
		},
		{
			ChildUniqueReferenceID: ratingtestutils.FormatDetailedLineChildUniqueReferenceID(billingrating.UnitPriceUsageChildUniqueReferenceID, currentPeriod),
			Category:               stddetailedline.CategoryRegular,
			ServicePeriod:          lo.ToPtr(currentPeriod),
			PerUnitAmount:          3,
			Quantity:               3,
			Totals: ratingtestutils.ExpectedTotals{
				Amount: 9,
				Total:  9,
			},
		},
	}, ratingtestutils.ToExpectedDetailedLinesWithServicePeriod(out.DetailedLines))
	require.Equal(t, ratingtestutils.ExpectedTotals{
		Amount: 12,
		Total:  12,
	}, ratingtestutils.ToExpectedTotals(out.Totals.Totals))
}

func TestGetDetailedRatingForUsageLoadsPriorDetailedLines(t *testing.T) {
	t.Parallel()

	fixture := newGetDetailedRatingForUsageFixture(t, billingrating.GenerateDetailedLinesResult{})
	priorRun := newDetailedRatingTestRun("prior", fixture.input.Charge.GetIntent().GetEffectiveServicePeriod().From.Add(24*time.Hour), 0)
	charge, err := fixture.input.Charge.AsCharge().AsCreditThenInvoice()
	require.NoError(t, err)
	charge.Realizations = usagebased.CreditThenInvoiceRealizationRuns{priorRun}
	charge.RevenueRecognitions = newDetailedRatingTestRecognizedRevenues(charge.Realizations)
	fixture.input.Charge = charge

	var called int
	fixture.config.DetailedLinesFetcher = detailedLinesFetcherFunc(func(_ context.Context, charge usagebased.Charge) (usagebased.Charge, error) {
		called++
		creditThenInvoiceCharge, err := charge.AsCreditThenInvoice()
		if err != nil {
			return usagebased.Charge{}, err
		}

		creditThenInvoiceCharge.Realizations[0].DetailedLines = mo.Some(usagebased.DetailedLines{})

		return usagebased.NewCharge(creditThenInvoiceCharge), nil
	})

	svc, err := New(fixture.config)
	require.NoError(t, err)

	_, err = svc.GetDetailedRatingForUsage(t.Context(), fixture.input)
	require.NoError(t, err)
	require.Equal(t, 1, called)
}

func TestGetDetailedRatingForUsageIgnoresInvalidUnsupportedCreditNotePriorRuns(t *testing.T) {
	t.Parallel()

	fixture := newGetDetailedRatingForUsageFixture(t, billingrating.GenerateDetailedLinesResult{})
	priorRun := newDetailedRatingTestRun("prior", fixture.input.Charge.GetIntent().GetEffectiveServicePeriod().From.Add(24*time.Hour), 0)
	priorRun.Type = usagebased.RealizationRunTypeInvalidDueToUnsupportedCreditNote
	charge, err := fixture.input.Charge.AsCharge().AsCreditThenInvoice()
	require.NoError(t, err)
	charge.Realizations = usagebased.CreditThenInvoiceRealizationRuns{priorRun}
	charge.RevenueRecognitions = newDetailedRatingTestRecognizedRevenues(charge.Realizations)
	fixture.input.Charge = charge

	var called int
	fixture.config.DetailedLinesFetcher = detailedLinesFetcherFunc(func(_ context.Context, charge usagebased.Charge) (usagebased.Charge, error) {
		called++
		return charge, nil
	})

	svc, err := New(fixture.config)
	require.NoError(t, err)

	_, err = svc.GetDetailedRatingForUsage(t.Context(), fixture.input)
	require.NoError(t, err)
	require.Zero(t, called)
}

func TestGetDetailedRatingForUsageDoesNotLoadCurrentRunDetailedLines(t *testing.T) {
	t.Parallel()

	fixture := newGetDetailedRatingForUsageFixture(t, billingrating.GenerateDetailedLinesResult{})
	currentRun := newDetailedRatingTestRun("current", fixture.input.ServicePeriodTo, 0)
	charge, err := fixture.input.Charge.AsCharge().AsCreditThenInvoice()
	require.NoError(t, err)
	charge.Realizations = usagebased.CreditThenInvoiceRealizationRuns{currentRun}
	charge.RevenueRecognitions = newDetailedRatingTestRecognizedRevenues(charge.Realizations)
	fixture.input.Charge = charge

	var called int
	fixture.config.DetailedLinesFetcher = detailedLinesFetcherFunc(func(_ context.Context, charge usagebased.Charge) (usagebased.Charge, error) {
		called++

		return charge, nil
	})

	svc, err := New(fixture.config)
	require.NoError(t, err)

	_, err = svc.GetDetailedRatingForUsage(t.Context(), fixture.input)
	require.NoError(t, err)
	require.Zero(t, called)
}

func TestGetDetailedRatingForUsageWrapsDetailedLinesLoadError(t *testing.T) {
	t.Parallel()

	fixture := newGetDetailedRatingForUsageFixture(t, billingrating.GenerateDetailedLinesResult{})
	priorRun := newDetailedRatingTestRun("prior", fixture.input.Charge.GetIntent().GetEffectiveServicePeriod().From.Add(24*time.Hour), 0)
	charge, err := fixture.input.Charge.AsCharge().AsCreditThenInvoice()
	require.NoError(t, err)
	charge.Realizations = usagebased.CreditThenInvoiceRealizationRuns{priorRun}
	charge.RevenueRecognitions = newDetailedRatingTestRecognizedRevenues(charge.Realizations)
	fixture.input.Charge = charge
	fixture.config.DetailedLinesFetcher = detailedLinesFetcherFunc(func(_ context.Context, charge usagebased.Charge) (usagebased.Charge, error) {
		return charge, errors.New("boom")
	})

	svc, err := New(fixture.config)
	require.NoError(t, err)

	_, err = svc.GetDetailedRatingForUsage(t.Context(), fixture.input)
	require.ErrorContains(t, err, "fetch detailed lines")
	require.ErrorContains(t, err, "boom")
}

func TestGetDetailedRatingForUsageFiltersQuantityByServicePeriodToAndStoredAtLT(t *testing.T) {
	t.Parallel()

	servicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC),
	}
	servicePeriodTo := servicePeriod.From.Add(24 * time.Hour)
	storedAtLT := servicePeriod.From.Add(48 * time.Hour)

	streamingConnector := streamingtestutils.NewMockStreamingConnector(t)
	streamingConnector.AddSimpleEvent("meter-1", 2, servicePeriod.From.Add(time.Hour), streamingtestutils.WithStoredAt(storedAtLT.Add(-time.Second)))
	streamingConnector.AddSimpleEvent("meter-1", 3, servicePeriod.From.Add(2*time.Hour), streamingtestutils.WithStoredAt(storedAtLT))
	streamingConnector.AddSimpleEvent("meter-1", 5, servicePeriodTo, streamingtestutils.WithStoredAt(storedAtLT.Add(-time.Second)))
	streamingConnector.AddSimpleEvent("meter-1", 7, servicePeriodTo.Add(time.Hour), streamingtestutils.WithStoredAt(storedAtLT.Add(-time.Second)))

	svc, err := New(Config{
		StreamingConnector:   streamingConnector,
		RatingService:        &stubRatingService{},
		DetailedLinesFetcher: passthroughDetailedLinesFetcher,
	})
	require.NoError(t, err)

	out, err := svc.GetDetailedRatingForUsage(t.Context(), GetDetailedRatingForUsageInput{
		Charge:          newDetailedRatingTestCharge(t, servicePeriod, usagebased.CreditThenInvoiceRealizationRuns{}),
		ServicePeriodTo: servicePeriodTo,
		StoredAtLT:      storedAtLT,
		Customer:        newDetailedRatingTestCustomer(),
		FeatureMeter:    newDetailedRatingTestFeatureMeter(),
	})
	require.NoError(t, err)

	require.Equal(t, float64(2), out.Quantity.InexactFloat64())
}

func TestGetTotalsForUsageMinimumCommitment(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                    string
		ignoreMinimumCommitment bool
		expectTotal             float64
	}{
		{
			name:                    "ignored",
			ignoreMinimumCommitment: true,
			expectTotal:             36,
		},
		{
			name:                    "included",
			ignoreMinimumCommitment: false,
			expectTotal:             100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			servicePeriod := timeutil.ClosedPeriod{
				From: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
				To:   time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC),
			}

			streamingConnector := streamingtestutils.NewMockStreamingConnector(t)
			streamingConnector.AddSimpleEvent("meter-1", 12, servicePeriod.From.Add(30*time.Minute))

			svc, err := New(Config{
				StreamingConnector:   streamingConnector,
				RatingService:        billingratingservice.New(billingratingservice.Config{}),
				DetailedLinesFetcher: passthroughDetailedLinesFetcher,
			})
			require.NoError(t, err)

			charge := newDetailedRatingTestCharge(t, servicePeriod, usagebased.CreditThenInvoiceRealizationRuns{})
			err = charge.Intent.MutateEffective(func(fields *usagebased.IntentMutableFields) error {
				fields.Price = *productcatalog.NewPriceFrom(productcatalog.UnitPrice{
					Amount: alpacadecimal.NewFromInt(3),
					Commitments: productcatalog.Commitments{
						MinimumAmount: lo.ToPtr(alpacadecimal.NewFromInt(100)),
					},
				})

				return nil
			})
			require.NoError(t, err)

			out, err := svc.GetTotalsForUsage(t.Context(), GetTotalsForUsageInput{
				Charge:                  charge,
				Customer:                newDetailedRatingTestCustomer(),
				FeatureMeter:            newDetailedRatingTestFeatureMeter(),
				StoredAtLT:              servicePeriod.To,
				IgnoreMinimumCommitment: tt.ignoreMinimumCommitment,
			})
			require.NoError(t, err)

			require.Equal(t, tt.expectTotal, out.Totals.Total.InexactFloat64())
			require.Equal(t, float64(12), out.MeteredQuantity.InexactFloat64())
		})
	}
}

func newGetDetailedRatingForUsageFixture(t *testing.T, result billingrating.GenerateDetailedLinesResult) getDetailedRatingForUsageFixture {
	t.Helper()

	// TODO: add a fixture where the override layer changes ServicePeriod.From
	// and a prior realization exists before that effective start, so rating tests
	// cover override-window behavior instead of only base/effective-identical intents.
	servicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC),
	}

	streamingConnector := streamingtestutils.NewMockStreamingConnector(t)
	streamingConnector.AddSimpleEvent("meter-1", 12, servicePeriod.From.Add(30*time.Minute))

	ratingService := &stubRatingService{result: result}
	currentRun := newDetailedRatingTestRun("current", servicePeriod.To, 0)

	return getDetailedRatingForUsageFixture{
		config: Config{
			StreamingConnector:   streamingConnector,
			RatingService:        ratingService,
			DetailedLinesFetcher: passthroughDetailedLinesFetcher,
		},
		input: GetDetailedRatingForUsageInput{
			Charge:          newDetailedRatingTestCharge(t, servicePeriod, usagebased.CreditThenInvoiceRealizationRuns{}),
			ServicePeriodTo: servicePeriod.To,
			StoredAtLT:      currentRun.StoredAtLT,
			Customer:        newDetailedRatingTestCustomer(),
			FeatureMeter:    newDetailedRatingTestFeatureMeter(),
		},
	}
}

func newDetailedRatingTestRun(id string, servicePeriodTo time.Time, meteredQuantity int64) usagebased.CreditThenInvoiceRealizationRun {
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	runID := usagebased.RealizationRunID{
		Namespace: "ns",
		ID:        id,
	}

	return usagebased.CreditThenInvoiceRealizationRun{
		RealizationRunBase: usagebased.RealizationRunBase{
			ID:              runID,
			ManagedModel:    models.ManagedModel{CreatedAt: now, UpdatedAt: now},
			FeatureID:       "feature-1",
			Type:            usagebased.RealizationRunTypeFinalRealization,
			InitialType:     usagebased.RealizationRunTypeFinalRealization,
			StoredAtLT:      time.Date(2025, 2, 2, 0, 0, 0, 0, time.UTC),
			ServicePeriodTo: servicePeriodTo,
			MeteredQuantity: alpacadecimal.NewFromInt(meteredQuantity),
			Totals: totals.DeltaTotals{
				Amount: alpacadecimal.NewFromInt(meteredQuantity),
				Total:  alpacadecimal.NewFromInt(meteredQuantity),
			},
			IncludesRecognizedRevenueFrom: []usagebased.RecognizedRevenueID{usagebased.RecognizedRevenueID(runID)},
		},
	}
}

func newDetailedRatingTestRecognizedRevenues(runs usagebased.CreditThenInvoiceRealizationRuns) usagebased.CreditThenInvoiceRecognizedRevenues {
	return lo.Map(runs, func(run usagebased.CreditThenInvoiceRealizationRun, _ int) usagebased.CreditThenInvoiceRecognizedRevenue {
		return usagebased.CreditThenInvoiceRecognizedRevenue{
			RecognizedRevenueBase: usagebased.RecognizedRevenueBase{
				ID:               usagebased.RecognizedRevenueID(run.ID),
				ManagedModel:     run.ManagedModel,
				FeatureID:        run.FeatureID,
				ServicePeriodTo:  run.ServicePeriodTo,
				RealizationRunID: lo.ToPtr(run.ID),
				StoredAtLT:       run.StoredAtLT,
				MeteredQuantity:  run.MeteredQuantity,
				Totals:           run.Totals,
			},
		}
	})
}

func newDetailedRatingTestCharge(t testing.TB, period timeutil.ClosedPeriod, runs usagebased.CreditThenInvoiceRealizationRuns) usagebased.CreditThenInvoiceCharge {
	t.Helper()

	return usagebased.CreditThenInvoiceCharge{
		ChargeBase: usagebased.ChargeBase{
			ManagedResource: chargesmeta.ManagedResource{
				NamespacedModel: models.NamespacedModel{Namespace: "ns"},
				ManagedModel: models.ManagedModel{
					CreatedAt: period.From,
					UpdatedAt: period.From,
				},
				ID: "charge-1",
			},
			Intent: usagebased.Intent{
				Intent: chargesmeta.Intent{
					ManagedBy:  billing.SubscriptionManagedLine,
					CustomerID: "customer-1",
					Currency:   currenciestestutils.NewFiatCurrency(t, "USD"),
					TaxConfig: productcatalog.TaxCodeConfig{
						TaxCodeID: "tax-code-id",
					},
				},
				IntentMutableFields: usagebased.IntentMutableFields{
					IntentMutableFields: chargesmeta.IntentMutableFields{
						Name:              "usage-charge",
						ServicePeriod:     period,
						FullServicePeriod: period,
						BillingPeriod:     period,
					},
					InvoiceAt: period.To,
					Price: *productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(3),
					}),
				},
				SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
				FeatureKey:     "feature-1",
			}.AsOverridableIntent(),
			Status: usagebased.StatusCreated,
			State: usagebased.State{
				FeatureID:    "feature-1",
				RatingEngine: usagebased.RatingEngineDelta,
			},
		},
		Realizations:        runs,
		RevenueRecognitions: newDetailedRatingTestRecognizedRevenues(runs),
	}
}

func newDetailedRatingTestCustomer() billing.CustomerBillingProfile {
	return billing.CustomerBillingProfile{
		Customer: &customer.Customer{
			ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
				Namespace: "ns",
				ID:        "customer-1",
				Name:      "Customer 1",
				CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
				UpdatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
			}),
			Key: lo.ToPtr("cust-1"),
		},
	}
}

func newDetailedRatingTestFeatureMeter() billingfeaturemeter.FeatureMeter {
	return billingfeaturemeter.FeatureMeter{
		Feature: feature.Feature{
			Namespace: "ns",
			ID:        "feature-1",
			Name:      "Feature 1",
			Key:       "feature-1",
			MeterID:   lo.ToPtr("meter-1"),
			CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
			UpdatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		Meter: &meter.Meter{
			ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
				Namespace: "ns",
				ID:        "meter-1",
				Name:      "Meter 1",
				CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
				UpdatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
			}),
			Key:           "meter-1",
			Aggregation:   meter.MeterAggregationSum,
			EventType:     "event.type",
			ValueProperty: lo.ToPtr("value"),
		},
	}
}

type stubRatingService struct {
	result billingrating.GenerateDetailedLinesResult
}

// detailedLinesFetcherFunc keeps rating tests focused on the FetchDetailedLines behavior under test
// without forcing each case to define a one-off struct for the single-method dependency.
type detailedLinesFetcherFunc func(ctx context.Context, charge usagebased.Charge) (usagebased.Charge, error)

func (f detailedLinesFetcherFunc) FetchDetailedLines(ctx context.Context, charge usagebased.Charge) (usagebased.Charge, error) {
	return f(ctx, charge)
}

var passthroughDetailedLinesFetcher = detailedLinesFetcherFunc(func(_ context.Context, charge usagebased.Charge) (usagebased.Charge, error) {
	return charge, nil
})

func (s *stubRatingService) ResolveBillablePeriod(in billingrating.ResolveBillablePeriodInput) (billing.IsLineBillableAsOfResult, error) {
	return billing.IsLineBillableAsOfResult{}, nil
}

func (s *stubRatingService) GenerateDetailedLines(in billingrating.StandardLineAccessor, opts ...billingrating.GenerateDetailedLinesOption) (billingrating.GenerateDetailedLinesResult, error) {
	return s.result, nil
}

func (s *stubRatingService) GenerateLegacyProgressiveBilledLines(in billingrating.LegacyProgressivelyBillableLineAccessor, opts ...billingrating.GenerateDetailedLinesOption) (billingrating.GenerateDetailedLinesResult, error) {
	return s.GenerateDetailedLines(in, opts...)
}
