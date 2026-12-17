package service

import (
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/samber/mo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/costbasis"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditrealization"
	chargedetailedline "github.com/openmeterio/openmeter/openmeter/billing/charges/models/detailedline"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/invoicedusage"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/billing/models/stddetailedline"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestMapUsageBasedDetailedLinesPreservesDiscountSnapshots(t *testing.T) {
	t.Parallel()
	for _, sign := range []int64{1, -1} {
		t.Run(alpacadecimal.NewFromInt(sign).String(), func(t *testing.T) {
			// given: a realization snapshot, including a possible discount reversal
			period := timeutil.ClosedPeriod{
				From: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
				To:   time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
			}
			line := newUsageBasedStandardLineForTest(period)
			snapshot := newUsageBasedDetailedLineForTest("usage", period, alpacadecimal.NewFromInt(1))
			snapshot.Quantity = alpacadecimal.NewFromInt(100 * sign)
			snapshot.Totals = totals.Totals{
				Amount:         alpacadecimal.NewFromInt(100 * sign),
				DiscountsTotal: alpacadecimal.NewFromInt(50 * sign),
				Total:          alpacadecimal.NewFromInt(50 * sign),
			}
			snapshot.AmountDiscounts = chargedetailedline.AmountDiscounts{{
				ChildUniqueReferenceID: "discount-reference",
				Description:            lo.ToPtr("percentage discount"),
				Reason: billing.NewDiscountReasonFrom(billing.PercentageDiscount{
					PercentageDiscount: productcatalog.PercentageDiscount{Percentage: models.NewPercentage(50)},
					CorrelationID:      "percentage-discount",
				}),
				Amount:         alpacadecimal.NewFromFloat(49.99 * float64(sign)),
				RoundingAmount: alpacadecimal.NewFromFloat(0.01 * float64(sign)),
			}}
			currency, err := line.Currency.AsFiatCurrency()
			require.NoError(t, err)

			// when: the charge facts are mapped into billing-managed resources
			mapped, err := mapUsageBasedDetailedLines(line, usagebased.CreditThenInvoiceRealizationRun{
				RealizationRunBase: usagebased.RealizationRunBase{
					DetailedLines: mo.Some(usagebased.DetailedLines{snapshot}),
				},
			}, currency)
			require.NoError(t, err)

			// then: facts survive mapping, but invoice validation rejects negative discounts
			require.Len(t, mapped, 1)
			detail := mapped[0]
			require.NoError(t, detail.Validate())

			require.Equal(t, snapshot.Totals, detail.Totals)
			require.Equal(t, line.InvoiceID, detail.InvoiceID)
			require.Equal(t, snapshot.ChildUniqueReferenceID, detail.ChildUniqueReferenceID)
			require.Len(t, detail.AmountDiscounts, 1)
			discount := detail.AmountDiscounts[0]
			require.Equal(t, models.ManagedModelWithID{}, discount.ManagedModelWithID)
			require.Equal(t, "discount-reference", lo.FromPtr(discount.ChildUniqueReferenceID))
			require.Equal(t, snapshot.AmountDiscounts[0].Reason, discount.Reason)
			require.Equal(t, 49.99*float64(sign), discount.Amount.InexactFloat64())
			require.Equal(t, 0.01*float64(sign), discount.RoundingAmount.InexactFloat64())
			require.True(t, detail.AmountDiscounts.SumAmount(currency).Equal(detail.Totals.DiscountsTotal))
			*discount.Description = "invoice-only description"
			require.Equal(t, "percentage discount", *snapshot.AmountDiscounts[0].Description)
		})
	}
}

func TestPopulateUsageBasedStandardLineFromRunProjectsDetailsAndCredits(t *testing.T) {
	period := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}

	line := newUsageBasedStandardLineForTest(period)
	line.DetailedLines = billing.DetailedLines{
		{
			DetailedLineBase: billing.DetailedLineBase{
				Base: stddetailedline.Base{
					ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
						ID:        "existing-detail-id",
						Namespace: line.Namespace,
						Name:      "existing",
					}),
					ChildUniqueReferenceID: "usage-a",
				},
			},
		},
	}

	run := usagebased.CreditThenInvoiceRealizationRun{
		RealizationRunBase: usagebased.RealizationRunBase{
			ID: usagebased.RealizationRunID{
				Namespace: line.Namespace,
				ID:        "run-id",
			},
			Type:            usagebased.RealizationRunTypeFinalRealization,
			StoredAtLT:      period.To,
			ServicePeriodTo: period.To,
			MeteredQuantity: alpacadecimal.NewFromInt(20),
			Totals: totals.DeltaTotals{
				Amount:       alpacadecimal.NewFromInt(20),
				CreditsTotal: alpacadecimal.NewFromInt(7),
				Total:        alpacadecimal.NewFromInt(13),
			},
			IncludesRecognizedRevenueFrom: []usagebased.RecognizedRevenueID{{
				Namespace: line.Namespace,
				ID:        "run-id",
			}},
			DetailedLines: mo.Some(usagebased.DetailedLines{
				newUsageBasedDetailedLineForTest("usage-a", period, alpacadecimal.NewFromInt(10)),
				newUsageBasedDetailedLineForTest("usage-b", period, alpacadecimal.NewFromInt(10)),
			}),
		},
	}
	recognizedRevenue := usagebased.CreditThenInvoiceRecognizedRevenue{
		RecognizedRevenueBase: newRecognizedRevenueBaseForRunTest(run.RealizationRunBase),
	}
	recognizedRevenue.CreditsAllocated = creditrealization.Realizations{
		{
			NamespacedModel: models.NamespacedModel{
				Namespace: line.Namespace,
			},
			CreateInput: creditrealization.CreateInput{
				ID: "credit-realization-id",
				LedgerTransaction: ledgertransaction.GroupReference{
					TransactionGroupID: "ledger-transaction-id",
				},
				ServicePeriod: period,
				Amount:        alpacadecimal.NewFromInt(7),
				Type:          creditrealization.TypeAllocation,
			},
		},
	}

	priorRun := usagebased.CreditThenInvoiceRealizationRun{
		RealizationRunBase: usagebased.RealizationRunBase{
			ID: usagebased.RealizationRunID{
				Namespace: line.Namespace,
				ID:        "prior-run-id",
			},
			Type:            usagebased.RealizationRunTypePartialInvoice,
			StoredAtLT:      period.From,
			ServicePeriodTo: period.From.Add(24 * time.Hour),
			MeteredQuantity: alpacadecimal.NewFromInt(5),
			Totals: totals.DeltaTotals{
				Amount: alpacadecimal.NewFromInt(5),
				Total:  alpacadecimal.NewFromInt(5),
			},
			IncludesRecognizedRevenueFrom: []usagebased.RecognizedRevenueID{{
				Namespace: line.Namespace,
				ID:        "prior-run-id",
			}},
		},
	}
	run.PriorRunID = lo.ToPtr(priorRun.ID)

	err := populateStandardLineFromRun(line, populateStandardLineFromRunInput{
		Charge: usagebased.CreditThenInvoiceCharge{
			Realizations: usagebased.CreditThenInvoiceRealizationRuns{priorRun, run},
			RevenueRecognitions: usagebased.CreditThenInvoiceRecognizedRevenues{
				{RecognizedRevenueBase: newRecognizedRevenueBaseForRunTest(priorRun.RealizationRunBase)},
				recognizedRevenue,
			},
		},
		Run:               run,
		RecognizedRevenue: recognizedRevenue,
		Stage:             standardLinePopulationStageInvoiceCreated,
	})
	require.NoError(t, err)

	require.Len(t, line.DetailedLines, 2)
	require.Equal(t, "existing-detail-id", line.DetailedLines[0].ID)
	require.Equal(t, line.InvoiceID, line.DetailedLines[0].InvoiceID)
	require.Equal(t, line.Namespace, line.DetailedLines[0].Namespace)
	require.Len(t, line.DetailedLines[0].CreditsApplied, 1)
	require.Equal(t, float64(7), line.DetailedLines[0].CreditsApplied[0].Amount.InexactFloat64())
	require.Equal(t, float64(3), line.DetailedLines[0].Totals.Total.InexactFloat64())
	require.Empty(t, line.DetailedLines[1].CreditsApplied)
	require.Equal(t, float64(10), line.DetailedLines[1].Totals.Total.InexactFloat64())
	require.Len(t, line.CreditsApplied, 1)
	require.Equal(t, float64(13), line.Totals.Total.InexactFloat64())
	require.Equal(t, float64(15), lo.FromPtr(line.UsageBased.Quantity).InexactFloat64())
	require.Equal(t, float64(15), lo.FromPtr(line.UsageBased.MeteredQuantity).InexactFloat64())
	require.Equal(t, float64(5), lo.FromPtr(line.UsageBased.PreLinePeriodQuantity).InexactFloat64())
	require.Equal(t, float64(5), lo.FromPtr(line.UsageBased.MeteredPreLinePeriodQuantity).InexactFloat64())
}

func TestPopulateUsageBasedStandardLineFromRunAppliesUsageDiscount(t *testing.T) {
	period := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}

	line := newUsageBasedStandardLineForTest(period)
	line.RateCardDiscounts.Usage = &billing.UsageDiscount{
		UsageDiscount: productcatalog.UsageDiscount{
			Quantity: alpacadecimal.NewFromInt(10),
		},
		CorrelationID: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	}

	run := usagebased.CreditThenInvoiceRealizationRun{
		RealizationRunBase: usagebased.RealizationRunBase{
			ID: usagebased.RealizationRunID{
				Namespace: line.Namespace,
				ID:        "run-id",
			},
			Type:            usagebased.RealizationRunTypeFinalRealization,
			StoredAtLT:      period.To,
			ServicePeriodTo: period.To,
			MeteredQuantity: alpacadecimal.NewFromInt(20),
			Totals: totals.DeltaTotals{
				Amount: alpacadecimal.NewFromInt(10),
				Total:  alpacadecimal.NewFromInt(10),
			},
			IncludesRecognizedRevenueFrom: []usagebased.RecognizedRevenueID{{
				Namespace: line.Namespace,
				ID:        "run-id",
			}},
			DetailedLines: mo.Some(usagebased.DetailedLines{
				newUsageBasedDetailedLineForTest("usage-a", period, alpacadecimal.NewFromInt(10)),
			}),
		},
	}
	recognizedRevenue := usagebased.CreditThenInvoiceRecognizedRevenue{
		RecognizedRevenueBase: newRecognizedRevenueBaseForRunTest(run.RealizationRunBase),
	}

	priorRun := usagebased.CreditThenInvoiceRealizationRun{
		RealizationRunBase: usagebased.RealizationRunBase{
			ID: usagebased.RealizationRunID{
				Namespace: line.Namespace,
				ID:        "prior-run-id",
			},
			Type:            usagebased.RealizationRunTypePartialInvoice,
			StoredAtLT:      period.From,
			ServicePeriodTo: period.From.Add(24 * time.Hour),
			MeteredQuantity: alpacadecimal.NewFromInt(5),
			IncludesRecognizedRevenueFrom: []usagebased.RecognizedRevenueID{{
				Namespace: line.Namespace,
				ID:        "prior-run-id",
			}},
		},
	}
	run.PriorRunID = lo.ToPtr(priorRun.ID)

	err := populateStandardLineFromRun(line, populateStandardLineFromRunInput{
		Charge: usagebased.CreditThenInvoiceCharge{
			Realizations: usagebased.CreditThenInvoiceRealizationRuns{priorRun, run},
			RevenueRecognitions: usagebased.CreditThenInvoiceRecognizedRevenues{
				{RecognizedRevenueBase: newRecognizedRevenueBaseForRunTest(priorRun.RealizationRunBase)},
				recognizedRevenue,
			},
		},
		Run:               run,
		RecognizedRevenue: recognizedRevenue,
		Stage:             standardLinePopulationStageInvoiceCreated,
	})
	require.NoError(t, err)

	require.Equal(t, float64(10), lo.FromPtr(line.UsageBased.Quantity).InexactFloat64())
	require.Equal(t, float64(15), lo.FromPtr(line.UsageBased.MeteredQuantity).InexactFloat64())
	require.Equal(t, float64(0), lo.FromPtr(line.UsageBased.PreLinePeriodQuantity).InexactFloat64())
	require.Equal(t, float64(5), lo.FromPtr(line.UsageBased.MeteredPreLinePeriodQuantity).InexactFloat64())

	require.Len(t, line.Discounts.Usage, 1)
	usageDiscount := line.Discounts.Usage[0]
	require.Equal(t, "rateCardDiscount/correlationID=01ARZ3NDEKTSV4RRFFQ69G5FAV", lo.FromPtr(usageDiscount.ChildUniqueReferenceID))
	require.Equal(t, float64(5), usageDiscount.Quantity.InexactFloat64())
	require.Equal(t, float64(5), lo.FromPtr(usageDiscount.PreLinePeriodQuantity).InexactFloat64())

	reason, err := usageDiscount.Reason.AsRatecardUsage()
	require.NoError(t, err)
	require.Equal(t, "01ARZ3NDEKTSV4RRFFQ69G5FAV", reason.CorrelationID)
	require.Equal(t, float64(10), reason.Quantity.InexactFloat64())
}

func TestPopulateUsageBasedStandardLineFromRunReconcilesNegativePriorSnapshot(t *testing.T) {
	// Given a prior run with a negative raw cumulative snapshot and a later
	// run whose cumulative snapshot has recovered to three.
	period := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}
	line := newUsageBasedStandardLineForTest(period)
	priorRun := usagebased.CreditThenInvoiceRealizationRun{RealizationRunBase: usagebased.RealizationRunBase{
		ID:                            usagebased.RealizationRunID{Namespace: line.Namespace, ID: "prior-run"},
		MeteredQuantity:               alpacadecimal.NewFromInt(-5),
		IncludesRecognizedRevenueFrom: []usagebased.RecognizedRevenueID{{Namespace: line.Namespace, ID: "prior-run"}},
	}}
	run := usagebased.CreditThenInvoiceRealizationRun{
		RealizationRunBase: usagebased.RealizationRunBase{
			ID:                            usagebased.RealizationRunID{Namespace: line.Namespace, ID: "current-run"},
			PriorRunID:                    lo.ToPtr(priorRun.ID),
			StoredAtLT:                    period.To,
			MeteredQuantity:               alpacadecimal.NewFromInt(3),
			IncludesRecognizedRevenueFrom: []usagebased.RecognizedRevenueID{{Namespace: line.Namespace, ID: "current-run"}},
			DetailedLines:                 mo.Some(usagebased.DetailedLines{}),
		},
	}
	recognizedRevenue := usagebased.CreditThenInvoiceRecognizedRevenue{
		RecognizedRevenueBase: newRecognizedRevenueBaseForRunTest(run.RealizationRunBase),
	}

	// When the charge run is projected onto its standard invoice line.
	err := populateStandardLineFromRun(line, populateStandardLineFromRunInput{
		Charge: usagebased.CreditThenInvoiceCharge{
			Realizations: usagebased.CreditThenInvoiceRealizationRuns{priorRun, run},
			RevenueRecognitions: usagebased.CreditThenInvoiceRecognizedRevenues{
				{RecognizedRevenueBase: newRecognizedRevenueBaseForRunTest(priorRun.RealizationRunBase)},
				recognizedRevenue,
			},
		},
		Run:               run,
		RecognizedRevenue: recognizedRevenue,
		Stage:             standardLinePopulationStageInvoiceCreated,
	})
	require.NoError(t, err)

	// Then audit quantities remain raw while the billable quantity reconciles
	// the nonnegative cumulative snapshots.
	require.Equal(t, float64(8), line.UsageBased.MeteredQuantity.InexactFloat64())
	require.Equal(t, float64(-5), line.UsageBased.MeteredPreLinePeriodQuantity.InexactFloat64())
	require.Equal(t, float64(3), line.UsageBased.Quantity.InexactFloat64())
	require.Equal(t, float64(0), line.UsageBased.PreLinePeriodQuantity.InexactFloat64())
}

func TestPopulateUsageBasedStandardLineFromRunRequiresExpandedDetails(t *testing.T) {
	period := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}

	line := newUsageBasedStandardLineForTest(period)
	run := usagebased.CreditThenInvoiceRealizationRun{
		RealizationRunBase: usagebased.RealizationRunBase{
			ID: usagebased.RealizationRunID{
				Namespace: line.Namespace,
				ID:        "run-id",
			},
			Type:            usagebased.RealizationRunTypeFinalRealization,
			StoredAtLT:      period.To,
			ServicePeriodTo: period.To,
			MeteredQuantity: alpacadecimal.NewFromInt(20),
			Totals: totals.DeltaTotals{
				Amount: alpacadecimal.NewFromInt(20),
				Total:  alpacadecimal.NewFromInt(20),
			},
			IncludesRecognizedRevenueFrom: []usagebased.RecognizedRevenueID{{
				Namespace: line.Namespace,
				ID:        "run-id",
			}},
		},
	}
	recognizedRevenue := usagebased.CreditThenInvoiceRecognizedRevenue{
		RecognizedRevenueBase: newRecognizedRevenueBaseForRunTest(run.RealizationRunBase),
	}
	err := populateStandardLineFromRun(line, populateStandardLineFromRunInput{
		Charge: usagebased.CreditThenInvoiceCharge{
			Realizations:        usagebased.CreditThenInvoiceRealizationRuns{run},
			RevenueRecognitions: usagebased.CreditThenInvoiceRecognizedRevenues{recognizedRevenue},
		},
		Run:               run,
		RecognizedRevenue: recognizedRevenue,
		Stage:             standardLinePopulationStageInvoiceCreated,
	})
	require.ErrorContains(t, err, "detailed lines must be expanded")
}

func TestPopulateUsageBasedStandardLineFromRunRequiresStage(t *testing.T) {
	err := populateStandardLineFromRun(&billing.StandardLine{}, populateStandardLineFromRunInput{})
	require.ErrorContains(t, err, "standard line population stage is required")
}

func TestPopulateUsageBasedStandardLineFromCustomCurrencyRunCreatesFiatOverage(t *testing.T) {
	period := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}

	customCurrency, err := currencyx.NewCurrencyBuilder(currencyx.CurrencyTypeCustom).
		WithCode("TOKENS").
		WithName("Tokens").
		WithPrecision(4).
		Build()
	require.NoError(t, err)

	fiatCurrency, err := currencyx.NewFiatCurrency("USD")
	require.NoError(t, err)

	costBasisIntent := costbasis.NewIntent(costbasis.ManualIntent{
		FiatCurrency: fiatCurrency,
		Rate:         alpacadecimal.NewFromInt(2),
	})
	charge := usagebased.CreditThenInvoiceCharge{
		ChargeBase: usagebased.ChargeBase{
			ManagedResource: meta.ManagedResource{
				NamespacedModel: models.NamespacedModel{
					Namespace: "namespace",
				},
				ID: "charge-id",
			},
			Intent: usagebased.Intent{
				Intent: meta.Intent{
					Currency: currencies.Currency{
						NamespacedID: models.NamespacedID{
							Namespace: "namespace",
							ID:        "custom-currency-id",
						},
						Currency: customCurrency,
					},
				},
				SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
				CostBasis:      &costBasisIntent,
			}.AsOverridableIntent(),
			State: usagebased.State{
				ResolvedCostBasis: &costbasis.State{
					CostBasis:  alpacadecimal.NewFromInt(2),
					ResolvedAt: period.From,
				},
			},
		},
	}

	line := newUsageBasedStandardLineForTest(period)
	line.Annotations = models.Annotations{
		billing.AnnotationKeyReason: lo.ToPtr(billing.AnnotationValueReasonOveragePlaceholder),
	}
	line.UsageBased.UnitConfig = &productcatalog.UnitConfig{
		Operation:        productcatalog.UnitConfigOperationDivide,
		ConversionFactor: alpacadecimal.NewFromInt(100),
	}
	line.RateCardDiscounts = billing.Discounts{
		Usage: &billing.UsageDiscount{},
	}
	line.Discounts = billing.StandardLineDiscounts{
		Usage: billing.UsageLineDiscountsManaged{{}},
	}
	line.CreditsApplied = billing.CreditsApplied{{}}
	line.DetailedLines = billing.DetailedLines{
		{
			DetailedLineBase: billing.DetailedLineBase{
				Base: stddetailedline.Base{
					ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
						ID:        "existing-overage-id",
						Namespace: line.Namespace,
						Name:      "existing overage",
					}),
					ChildUniqueReferenceID: creditpurchase.CreditPurchaseChildUniqueReferenceID,
				},
			},
		},
	}

	run := usagebased.CreditThenInvoiceRealizationRun{
		RealizationRunBase: usagebased.RealizationRunBase{
			ID: usagebased.RealizationRunID{
				Namespace: line.Namespace,
				ID:        "run-id",
			},
			Type:       usagebased.RealizationRunTypeFinalRealization,
			StoredAtLT: period.To,
			Totals: totals.DeltaTotals{
				Total: alpacadecimal.NewFromInt(3),
			},
			IncludesRecognizedRevenueFrom: []usagebased.RecognizedRevenueID{{
				Namespace: line.Namespace,
				ID:        "run-id",
			}},
		},
	}
	recognizedRevenue := usagebased.CreditThenInvoiceRecognizedRevenue{
		RecognizedRevenueBase: newRecognizedRevenueBaseForRunTest(run.RealizationRunBase),
	}
	charge.Realizations = usagebased.CreditThenInvoiceRealizationRuns{run}
	charge.RevenueRecognitions = usagebased.CreditThenInvoiceRecognizedRevenues{recognizedRevenue}

	err = populateStandardLineFromRun(line, populateStandardLineFromRunInput{
		Charge:            charge,
		Run:               run,
		RecognizedRevenue: recognizedRevenue,
		Stage:             standardLinePopulationStageInvoiceCreated,
	})
	require.NoError(t, err)

	require.Equal(t, productcatalog.FlatPriceType, line.UsageBased.Price.Type())
	require.Equal(t, "feature", line.UsageBased.FeatureKey)
	require.Nil(t, line.UsageBased.UnitConfig)
	require.Equal(t, float64(1), lo.FromPtr(line.UsageBased.MeteredQuantity).InexactFloat64())
	require.Equal(t, float64(1), lo.FromPtr(line.UsageBased.Quantity).InexactFloat64())
	require.Equal(t, float64(0), lo.FromPtr(line.UsageBased.MeteredPreLinePeriodQuantity).InexactFloat64())
	require.Equal(t, float64(0), lo.FromPtr(line.UsageBased.PreLinePeriodQuantity).InexactFloat64())
	require.True(t, line.RateCardDiscounts.IsEmpty())
	require.Empty(t, line.Discounts.Usage)
	require.Empty(t, line.CreditsApplied)
	require.Equal(t, period.To.Add(usagebased.InternalCollectionPeriod), *line.OverrideCollectionPeriodEnd)

	require.Len(t, line.DetailedLines, 1)
	require.Equal(t, "existing-overage-id", line.DetailedLines[0].ID)
	require.NoError(t, line.Validate())

	err = populateStandardLineFromRun(line, populateStandardLineFromRunInput{
		Charge:            charge,
		Run:               run,
		RecognizedRevenue: recognizedRevenue,
		Stage:             standardLinePopulationStageInvoiceCreated,
	})
	require.NoError(t, err)
	require.Len(t, line.DetailedLines, 1)
	require.Equal(t, "existing-overage-id", line.DetailedLines[0].ID)
	require.Nil(t, line.DeletedAt)

	preparedRun := run
	preparedRun.FiatOverageInvoiceUsage = &invoicedusage.AccruedUsage{
		ServicePeriod: period,
		Totals: totals.DeltaTotals{
			Amount: alpacadecimal.NewFromInt(5),
			Total:  alpacadecimal.NewFromInt(5),
		},
	}

	// The current cost basis would convert the run to 6 USD. Finalization must
	// reuse the persisted 5 USD result instead of converting again.
	preparedFiatOverage, err := resolveFiatOverageForLinePopulation(populateStandardLineFromRunInput{
		Charge:            charge,
		Run:               preparedRun,
		RecognizedRevenue: recognizedRevenue,
		Stage:             standardLinePopulationStageInvoiceFinalizing,
	})
	require.NoError(t, err)
	require.Equal(t, float64(5), preparedFiatOverage.FiatOverage.InexactFloat64())

	for _, stage := range []standardLinePopulationStage{
		standardLinePopulationStageGatheringPreview,
		standardLinePopulationStageCollectionCompleted,
	} {
		t.Run(string(stage), func(t *testing.T) {
			t.Run("zero converted overage deletes the line", func(t *testing.T) {
				// given: a zero converted overage whose transaction flag does not request payment skipping
				zeroOverageRun := run
				zeroOverageRun.NoFiatTransactionRequired = false
				zeroOverageRun.Totals = totals.DeltaTotals{
					Amount:       alpacadecimal.NewFromInt(3),
					CreditsTotal: alpacadecimal.NewFromInt(3),
				}
				line := newUsageBasedStandardLineForTest(period)

				// when: the overage line is populated at a deletion-capable stage
				err := populateStandardLineFromRun(line, populateStandardLineFromRunInput{
					Charge:            charge,
					Run:               zeroOverageRun,
					RecognizedRevenue: recognizedRevenue,
					Stage:             stage,
				})

				// then: line omission follows the converted overage
				require.NoError(t, err)
				require.NotNil(t, line.DeletedAt)
			})

			t.Run("positive converted overage retains the line without a transaction", func(t *testing.T) {
				// given: a positive converted overage whose settlement does not require a fiat transaction
				noTransactionRun := run
				noTransactionRun.NoFiatTransactionRequired = true
				line := newUsageBasedStandardLineForTest(period)

				// when: the overage line is populated at a deletion-capable stage
				err := populateStandardLineFromRun(line, populateStandardLineFromRunInput{
					Charge:            charge,
					Run:               noTransactionRun,
					RecognizedRevenue: recognizedRevenue,
					Stage:             stage,
				})

				// then: the positive billable line is retained independently of payment handling
				require.NoError(t, err)
				require.Nil(t, line.DeletedAt)

				flatPrice, err := line.UsageBased.Price.AsFlat()
				require.NoError(t, err)
				require.Equal(t, float64(6), flatPrice.Amount.InexactFloat64())

				require.Len(t, line.DetailedLines, 1)
				require.Equal(t, creditpurchase.CreditPurchaseChildUniqueReferenceID, line.DetailedLines[0].ChildUniqueReferenceID)
				require.Equal(t, float64(6), line.DetailedLines[0].Totals.Amount.InexactFloat64())
			})

			t.Run("conversion failure returns an error without deleting the line", func(t *testing.T) {
				// given: a custom-currency run whose resolved cost basis is unavailable
				charge := charge
				charge.State.ResolvedCostBasis = nil
				line := newUsageBasedStandardLineForTest(period)

				// when: the overage line is populated at a deletion-capable stage
				err := populateStandardLineFromRun(line, populateStandardLineFromRunInput{
					Charge:            charge,
					Run:               run,
					RecognizedRevenue: recognizedRevenue,
					Stage:             stage,
				})

				// then: conversion failure is exposed before the line can be deleted
				require.ErrorContains(t, err, "resolved cost basis is required")
				require.Nil(t, line.DeletedAt)
			})
		})
	}
}

func newUsageBasedStandardLineForTest(period timeutil.ClosedPeriod) *billing.StandardLine {
	price := productcatalog.NewPriceFrom(productcatalog.UnitPrice{
		Amount: alpacadecimal.NewFromInt(1),
	})

	return &billing.StandardLine{
		StandardLineBase: billing.StandardLineBase{
			ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
				ID:        "line-id",
				Namespace: "namespace",
				Name:      "line",
			}),
			ManagedBy: billing.SystemManagedLine,
			Engine:    billing.LineEngineTypeChargeUsageBased,
			InvoiceID: "invoice-id",
			Currency:  currencyx.FiatCode("USD"),
			Period:    period,
			InvoiceAt: period.To,
			ChargeID:  lo.ToPtr("charge-id"),
		},
		UsageBased: &billing.UsageBasedLine{
			Price:      price,
			FeatureKey: "feature",
		},
	}
}

func newUsageBasedDetailedLineForTest(ref string, period timeutil.ClosedPeriod, amount alpacadecimal.Decimal) usagebased.DetailedLine {
	return usagebased.DetailedLine{
		PricerReferenceID: ref,
		Base: chargedetailedline.Base{
			Base: stddetailedline.Base{
				ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
					Namespace: "namespace",
					Name:      ref,
				}),
				Category:               stddetailedline.CategoryRegular,
				ChildUniqueReferenceID: ref,
				Index:                  lo.ToPtr(0),
				PaymentTerm:            productcatalog.InArrearsPaymentTerm,
				ServicePeriod:          period,
				PerUnitAmount:          amount,
				Quantity:               alpacadecimal.NewFromInt(1),
				Totals: totals.Totals{
					Amount: amount,
					Total:  amount,
				},
			},
		},
	}
}
