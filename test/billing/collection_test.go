package billing

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/invopop/gobl/currency"
	"github.com/samber/lo"
	"github.com/stretchr/testify/suite"

	"github.com/openmeterio/openmeter/openmeter/billing"
	billingworkercollect "github.com/openmeterio/openmeter/openmeter/billing/worker/collect"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type CollectionTestSuite struct {
	BaseSuite
}

func TestCollection(t *testing.T) {
	suite.Run(t, new(CollectionTestSuite))
}

type collectionNSResult struct {
	TestFeature
	customer *customer.Customer
}

func (s *CollectionTestSuite) setupNS(ctx context.Context, namespace string) collectionNSResult {
	s.T().Helper()

	sandboxApp := s.InstallSandboxApp(s.T(), namespace)

	customer := s.CreateTestCustomer(namespace, "test-customer")
	s.NotNil(customer)

	apiRequestsTotalFeature := s.SetupApiRequestsTotalFeature(ctx, namespace)

	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID(),
		WithProgressiveBilling(),
		WithCollectionInterval(datetime.MustParseDuration(s.T(), "PT1H")),
	)

	return collectionNSResult{
		TestFeature: apiRequestsTotalFeature,
		customer:    customer,
	}
}

func (s *CollectionTestSuite) TestUncollectableCollection() {
	// Test that the InvoicePendingLines returns the correct error when there are no lines to invoice,
	// as sync depends on this.

	// Given
	//  a customer with a gathering invoice, that is not collectible
	// When
	//  invoice pending lines is called
	// Then
	//  ErrInvoiceCreateNoLines is returned
	namespace := "ns-uncollectable-collection"
	ctx := s.T().Context()

	appSandbox := s.InstallSandboxApp(s.T(), namespace)

	customer := s.CreateTestCustomer(namespace, "test-customer")
	s.NotNil(customer)

	s.ProvisionBillingProfile(ctx, namespace, appSandbox.GetID())

	// Test no gathering invoice state
	s.Run("no gathering invoice", func() {
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: customer.GetID(),
		})
		s.Error(err)
		s.ErrorIs(err, billing.ErrInvoiceCreateNoLines)
		s.ErrorAs(err, &billing.ValidationError{})
		s.Len(invoices, 0)
	})

	apiRequestsTotalFeature := s.SetupApiRequestsTotalFeature(ctx, namespace)
	defer apiRequestsTotalFeature.Cleanup()

	lineServicePeriod := timeutil.ClosedPeriod{
		From: lo.Must(time.Parse(time.RFC3339, "2025-01-01T00:00:00Z")),
		To:   lo.Must(time.Parse(time.RFC3339, "2025-01-02T00:00:00Z")),
	}

	clock.SetTime(lineServicePeriod.From)
	defer clock.ResetTime()

	pendingLines, err := s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     customer.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
			{
				GatheringLineBase: billing.GatheringLineBase{
					ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
						Name: "UBP - unit",
					}),
					ServicePeriod: lineServicePeriod,
					InvoiceAt:     lineServicePeriod.To,
					ManagedBy:     billing.ManuallyManagedLine,
					FeatureKey:    apiRequestsTotalFeature.Feature.Key,
					Price: lo.FromPtr(productcatalog.NewPriceFrom(
						productcatalog.UnitPrice{
							Amount: alpacadecimal.NewFromFloat(1),
						},
					)),
				},
			},
		}),
	})

	s.NoError(err)
	s.Len(pendingLines.Lines, 1)

	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: customer.GetID(),
	})
	s.Error(err)
	s.ErrorIs(err, billing.ErrInvoiceCreateNoLines)
	s.Len(invoices, 0)
}

func (s *CollectionTestSuite) TestCollectionWaitsForInvoiceAtAfterServicePeriodEnd() {
	namespace := "ns-collection-waits-for-invoice-at"
	ctx := s.T().Context()

	appSandbox := s.InstallSandboxApp(s.T(), namespace)
	customer := s.CreateTestCustomer(namespace, "test-customer")
	s.Require().NotNil(customer)
	s.ProvisionBillingProfile(ctx, namespace, appSandbox.GetID())

	testFeature := s.SetupApiRequestsTotalFeature(ctx, namespace)
	defer testFeature.Cleanup()

	servicePeriod := timeutil.ClosedPeriod{
		From: lo.Must(time.Parse(time.RFC3339, "2025-01-01T00:00:00Z")),
		To:   lo.Must(time.Parse(time.RFC3339, "2025-01-02T00:00:00Z")),
	}
	invoiceAt := lo.Must(time.Parse(time.RFC3339, "2025-02-01T00:00:00Z"))

	clock.FreezeTime(servicePeriod.From)
	defer clock.UnFreeze()

	testFeatureKey := testFeature.Feature.Key
	s.MockStreamingConnector.AddSimpleEvent(testFeatureKey, 1, servicePeriod.From.Add(time.Hour))

	// Given a non-progressively billed line whose service period ends before its invoice time.
	pendingLines, err := s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     customer.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
			{
				ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
					Name: "UBP - unit",
				}),
				ServicePeriod: servicePeriod,
				InvoiceAt:     invoiceAt,
				ManagedBy:     billing.ManuallyManagedLine,
				FeatureKey:    testFeatureKey,
				Price: lo.FromPtr(productcatalog.NewPriceFrom(productcatalog.UnitPrice{
					Amount: alpacadecimal.NewFromFloat(1),
				})),
			},
		}),
	})
	s.Require().NoError(err)
	s.Require().Len(pendingLines.Lines, 1)

	// When collection is attempted after service completion but before InvoiceAt.
	clock.FreezeTime(servicePeriod.To)
	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: customer.GetID(),
		AsOf:     lo.ToPtr(servicePeriod.To),
	})

	// Then the line remains on the gathering invoice and no standard invoice is created.
	s.ErrorIs(err, billing.ErrInvoiceCreateNoLines)
	s.Empty(invoices)

	gatheringInvoice, err := s.BillingService.GetGatheringInvoiceById(ctx, billing.GetGatheringInvoiceByIdInput{
		Invoice: pendingLines.Invoice.GetInvoiceID(),
		Expand:  billing.GatheringInvoiceExpands{billing.GatheringInvoiceExpandLines},
	})
	s.Require().NoError(err)
	s.Require().Len(gatheringInvoice.Lines.OrEmpty(), 1)

	// When collection reaches InvoiceAt, the complete service period becomes billable.
	clock.FreezeTime(invoiceAt)
	invoices, err = s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: customer.GetID(),
		AsOf:     lo.ToPtr(invoiceAt),
	})

	// Then one standard invoice contains the full line.
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)
	s.Require().Len(invoices[0].Lines.OrEmpty(), 1)
	s.True(servicePeriod.Equal(invoices[0].Lines.OrEmpty()[0].Period))
}

func (s *CollectionTestSuite) TestGatheringLineUnitConfigSnapshotRoundTrip() {
	// given:
	// - a legacy (non-charges) usage-based gathering line whose rate card carries a unit_config
	// when:
	// - it is persisted via CreatePendingInvoiceLines and read back from the gathering invoice
	// then:
	// - the unit_config snapshot round-trips on the gathering line, so the legacy line-engine
	//   path carries it onto the standard line (AsNewStandardLine) at collection time and
	//   GetUnitConfig converts from raw metered units instead of billing raw
	namespace := "ns-collection-gathering-unit-config"
	ctx := s.T().Context()

	res := s.setupNS(ctx, namespace)
	defer res.Cleanup()

	servicePeriod := timeutil.ClosedPeriod{
		From: lo.Must(time.Parse(time.RFC3339, "2025-01-01T00:00:00Z")),
		To:   lo.Must(time.Parse(time.RFC3339, "2025-01-02T00:00:00Z")),
	}

	clock.SetTime(servicePeriod.From)
	defer clock.ResetTime()

	unitConfig := &productcatalog.UnitConfig{
		Operation:        productcatalog.UnitConfigOperationDivide,
		ConversionFactor: alpacadecimal.NewFromInt(1000),
		Rounding:         productcatalog.UnitConfigRoundingModeCeiling,
		DisplayUnit:      lo.ToPtr("GB"),
	}

	created, err := s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     res.customer.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
			{
				GatheringLineBase: billing.GatheringLineBase{
					ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
						Name: "UBP - unit with unit_config",
					}),
					ServicePeriod: servicePeriod,
					InvoiceAt:     servicePeriod.To,
					ManagedBy:     billing.ManuallyManagedLine,
					FeatureKey:    res.TestFeature.Feature.Key,
					Price: lo.FromPtr(productcatalog.NewPriceFrom(
						productcatalog.UnitPrice{Amount: alpacadecimal.NewFromFloat(1)},
					)),
					UnitConfig: unitConfig,
				},
			},
		}),
	})
	s.Require().NoError(err)
	s.Len(created.Lines, 1)

	gatheringInvoice, err := s.BillingService.GetGatheringInvoiceById(ctx, billing.GetGatheringInvoiceByIdInput{
		Invoice: created.Invoice.GetInvoiceID(),
		Expand:  billing.GatheringInvoiceExpands{billing.GatheringInvoiceExpandLines},
	})
	s.Require().NoError(err)

	lines := gatheringInvoice.Lines.OrEmpty()
	s.Require().Len(lines, 1)
	s.Require().NotNil(lines[0].UnitConfig)
	s.True(unitConfig.Equal(lines[0].UnitConfig))

	// The gathering→standard conversion must carry the snapshot onto the standard line's
	// UnitConfig (where the rating mutator reads it via GetUnitConfig).
	stdLine, err := lines[0].AsNewStandardLine("invoice-id")
	s.Require().NoError(err)
	s.Require().NotNil(stdLine.UsageBased.UnitConfig)
	s.True(unitConfig.Equal(stdLine.GetUnitConfig()))
}

func (s *CollectionTestSuite) TestCollectionFlow() {
	namespace := "ns-collection-flow"
	ctx := context.Background()

	res := s.setupNS(ctx, namespace)
	defer res.Cleanup()

	customer := res.customer
	apiRequestsTotalFeature := res.TestFeature

	periodStart := lo.Must(time.Parse(time.RFC3339, "2025-01-01T00:00:00Z"))
	periodEnd := periodStart.Add(time.Hour * 12)
	period2End := periodStart.Add(time.Hour * 24)

	clock.SetTime(periodStart)
	defer clock.ResetTime()

	// Given a profile with subscription aligned collection
	// When a gathering invoice have multiple lines with different billing periods
	// Then the collection_at should be set to the min of the invoice_at of the lines

	var gatheringInvoiceID billing.InvoiceID
	s.Run("validate collection_at calculation", func() {
		res, err := s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
			ChangeSource: billing.ChangeSourceAPIRequest,
			Customer:     customer.GetID(),
			Currency:     currencyx.FiatCode(currency.USD),
			Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
				{
					GatheringLineBase: billing.GatheringLineBase{
						ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
							Name: "UBP - unit",
						}),
						ServicePeriod: timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
						InvoiceAt:     periodEnd,
						ManagedBy:     billing.ManuallyManagedLine,
						FeatureKey:    apiRequestsTotalFeature.Feature.Key,
						Price:         lo.FromPtr(productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: alpacadecimal.NewFromFloat(1)})),
					},
				},
				{
					GatheringLineBase: billing.GatheringLineBase{
						ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
							Name: "UBP - volume",
						}),
						ServicePeriod: timeutil.ClosedPeriod{From: periodStart, To: period2End},
						InvoiceAt:     period2End,
						ManagedBy:     billing.ManuallyManagedLine,
						FeatureKey:    apiRequestsTotalFeature.Feature.Key,
						Price: lo.FromPtr(productcatalog.NewPriceFrom(productcatalog.TieredPrice{
							Mode: productcatalog.VolumeTieredPrice,
							Tiers: []productcatalog.PriceTier{
								{
									UpToAmount: lo.ToPtr(alpacadecimal.NewFromFloat(1000)),
									UnitPrice:  &productcatalog.PriceTierUnitPrice{Amount: alpacadecimal.NewFromFloat(1)},
								},
								{
									UpToAmount: nil,
									UnitPrice:  &productcatalog.PriceTierUnitPrice{Amount: alpacadecimal.NewFromFloat(0.5)},
								},
							},
						})),
					},
				},
			}),
		})
		s.NoError(err)
		s.Len(res.Lines, 2)

		gatheringInvoiceID = res.Invoice.GetInvoiceID()

		// Validate collection_at calculation
		s.NotNil(res.Invoice.NextCollectionAt)
		s.Equal(periodEnd, *res.Invoice.NextCollectionAt, "collection_at should be the min of the invoice_at of the lines")
	})

	// Given a gatherting invoice exists
	// When fetching the fully expanded gathering invoice
	// Then collection at is properly returned

	s.Run("validate collection_at for expanded gathering invoice", func() {
		gatheringInvoice, err := s.BillingService.GetGatheringInvoiceById(ctx, billing.GetGatheringInvoiceByIdInput{
			Invoice: gatheringInvoiceID,
			Expand: billing.GatheringInvoiceExpands{
				billing.GatheringInvoiceExpandLines,
			},
		})
		s.NoError(err)

		s.NotNil(gatheringInvoice.NextCollectionAt)
		s.Equal(periodEnd, *gatheringInvoice.NextCollectionAt, "collection_at should be the min of the invoice_at of the lines")
	})

	s.NotEmpty(gatheringInvoiceID)

	// Given the previous gathering invoice exists
	// When:
	// - Clock is periodEnd + 30min
	// - A pending invoice has been created
	// - 1 usage is record at periodStart + 30min
	// Then:
	// - The collection at of the invoice is periodEnd + 1hr
	// - The invoice should wait for collection
	// - The invoice should not have trigger_next available
	// - The invoice should have correct totals based on the event (total=$2)

	s.MockStreamingConnector.AddSimpleEvent(apiRequestsTotalFeature.Feature.Key, 1, periodStart.Add(time.Minute*30))
	defer s.MockStreamingConnector.Reset()

	var invoiceID billing.InvoiceID
	clock.SetTime(period2End.Add(time.Minute * 30))
	s.Run("validate collection_at for pending invoice", func() {
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: customer.GetID(),
		})
		s.NoError(err)
		s.Len(invoices, 1)

		invoice := invoices[0]

		s.NotNil(invoice.CollectionAt)
		s.Nil(invoice.QuantitySnapshotedAt)
		s.Equal(period2End.Add(time.Hour), *invoice.CollectionAt, "collection_at should be periodEnd + 1hr")

		s.Equal(billing.StandardInvoiceStatusDraftWaitingForCollection, invoice.Status)
		s.Nil(invoice.StatusDetails.AvailableActions.Advance)

		// total should be $2
		s.Equal(float64(2), invoice.Totals.Amount.InexactFloat64())

		invoiceID = invoice.GetInvoiceID()
	})

	// Given the draft invoice is in waiting for collection state
	// When:
	// - Clock is period2End + 1hr
	// - A new usage of 2 is recorded at periodStart + 35min (late event)
	// Then:
	// - The invoice should be advancable
	// - The invoice should be in waiting for approval state
	// - The invoice should have correct totals based on the event (total=$2+$4)

	s.MockStreamingConnector.AddSimpleEvent(apiRequestsTotalFeature.Feature.Key, 2, periodStart.Add(time.Minute*35))

	clock.SetTime(period2End.Add(time.Hour))
	s.Run("validate invoice is advancable", func() {
		invoice, err := s.BillingService.GetStandardInvoiceById(ctx, billing.GetStandardInvoiceByIdInput{
			Invoice: invoiceID,
			Expand: billing.StandardInvoiceExpands{
				billing.StandardInvoiceExpandLines,
			},
		})
		s.NoError(err)

		s.Equal(billing.StandardInvoiceStatusDraftWaitingForCollection, invoice.Status)
		s.NotNil(invoice.StatusDetails.AvailableActions.Advance)

		// advancement should work
		invoice, err = s.BillingService.AdvanceInvoice(ctx, invoiceID)
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftWaitingAutoApproval, invoice.Status)
		s.NotNil(invoice.QuantitySnapshotedAt)
		s.True(!invoice.QuantitySnapshotedAt.After(clock.Now()), "quantity should be snapshoted before now()")

		// total should be $6 (snapshot occurred)
		s.Equal(float64(6), invoice.Totals.Amount.InexactFloat64())
	})
}

func (s *CollectionTestSuite) TestCollectionFlowWithFlatFeeOnly() {
	periodStart := lo.Must(time.Parse(time.RFC3339, "2025-01-01T00:00:00Z"))
	periodEnd := periodStart.Add(time.Hour * 12)

	// TODO[later]: When flat_fee on invoice is deprecated, we can remove the multiple testcase approach here and test UBP only
	tcs := []struct {
		name      string
		namespace string
		line      billing.GatheringLine
	}{
		{
			name:      "flat fee only",
			namespace: "ns-collection-flow-flat-fee",
			line: billing.NewFlatFeeGatheringLine(billing.NewFlatFeeLineInput{
				Period:    timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
				InvoiceAt: periodStart,
				Name:      "Flat fee",

				PerUnitAmount: alpacadecimal.NewFromFloat(10),
				PaymentTerm:   productcatalog.InAdvancePaymentTerm,
			}),
		},
		{
			name:      "ubp flat fee only",
			namespace: "ns-collection-flow-ubp-flat-fee",
			line: billing.NewFlatFeeGatheringLine(billing.NewFlatFeeLineInput{
				Period:    timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
				InvoiceAt: periodStart,
				Name:      "Flat fee",

				PerUnitAmount: alpacadecimal.NewFromFloat(10),
				PaymentTerm:   productcatalog.InAdvancePaymentTerm,
			}),
		},
	}

	for _, tc := range tcs {
		s.Run(tc.name, func() {
			namespace := tc.namespace
			ctx := context.Background()

			// Given a gathering invoice with a flat fee only line
			// When the invoice is created
			// Then the freshly created invoice should skip the collection period

			res := s.setupNS(ctx, namespace)
			defer res.Cleanup()

			customer := res.customer

			clock.SetTime(periodStart)
			defer clock.ResetTime()

			// Given
			pendingLineResult, err := s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
				ChangeSource: billing.ChangeSourceAPIRequest,
				Customer:     customer.GetID(),
				Currency:     currencyx.FiatCode(currency.USD),
				Lines:        billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{tc.line}),
			})
			s.NoError(err)
			s.Len(pendingLineResult.Lines, 1)
			s.NotNil(pendingLineResult.Invoice.NextCollectionAt)

			// When
			clock.SetTime(periodStart.Add(time.Hour * 1))
			invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
				Customer: customer.GetID(),
			})
			s.NoError(err)
			s.Len(invoices, 1)

			invoice := invoices[0]

			// Then
			s.Nil(invoice.CollectionAt)
			s.NotNil(invoice.QuantitySnapshotedAt)
			s.Equal(billing.StandardInvoiceStatusDraftWaitingAutoApproval, invoice.Status)
		})
	}
}

func (s *CollectionTestSuite) TestCollectionFlowWithFlatFeeEditing() {
	namespace := "ns-collection-flow-flat-fee-editing"
	ctx := context.Background()

	res := s.setupNS(ctx, namespace)
	defer res.Cleanup()
	s.TaxCodeEnv.ProvisionProviderDefaultTaxCode(s.T(), namespace)

	customer := res.customer
	apiRequestsTotalFeature := res.TestFeature

	periodStart := lo.Must(time.Parse(time.RFC3339, "2025-01-01T00:00:00Z"))
	periodEnd := periodStart.Add(time.Hour * 12)

	clock.SetTime(periodStart)
	defer clock.ResetTime()

	// Given an invoice with UBP, collection done, in waiting for auto approval state
	// When a flat fee is added
	// Then the invoice:
	// - should reach waiting for auto approval state again
	// - there should be no new snapshot happening (to prevent suprises, later we can implement late events handling)

	// Given
	s.MockStreamingConnector.AddSimpleEvent(apiRequestsTotalFeature.Feature.Key, 1, periodStart.Add(time.Minute*30))
	defer s.MockStreamingConnector.Reset()

	pendingLineResult, err := s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     customer.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
			{
				GatheringLineBase: billing.GatheringLineBase{
					ManagedResource: models.NewManagedResource(models.ManagedResourceInput{Name: "UBP - unit"}),
					ServicePeriod:   timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
					InvoiceAt:       periodEnd,
					ManagedBy:       billing.ManuallyManagedLine,
					FeatureKey:      apiRequestsTotalFeature.Feature.Key,
					Price:           *productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: alpacadecimal.NewFromFloat(1)}),
				},
			},
		}),
	})
	s.NoError(err)
	s.Len(pendingLineResult.Lines, 1)
	s.NotNil(pendingLineResult.Invoice.NextCollectionAt)

	clock.SetTime(periodEnd.Add(time.Hour * 1))
	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: customer.GetID(),
	})
	s.NoError(err)
	s.Len(invoices, 1)

	invoice := invoices[0]
	s.Equal(billing.StandardInvoiceStatusDraftWaitingAutoApproval, invoice.Status)
	s.Equal(float64(1), invoice.Totals.Amount.InexactFloat64())

	s.NotNil(invoice.QuantitySnapshotedAt)
	clock.FreezeTime(*invoice.QuantitySnapshotedAt)
	previousSnapshot := *invoice.QuantitySnapshotedAt
	s.NotEmpty(previousSnapshot)

	// When adding a flat fee (in arrears)
	s.MockStreamingConnector.AddSimpleEvent(apiRequestsTotalFeature.Feature.Key, 1, periodStart.Add(time.Minute*35))

	invoice, err = s.BillingService.UpdateStandardInvoice(ctx, billing.UpdateStandardInvoiceInput{
		Invoice:      invoice.GetInvoiceID(),
		ChangeSource: billing.ChangeSourceAPIRequest,
		EditFn: func(invoice *billing.StandardInvoice) error {
			linePeriod := timeutil.ClosedPeriod{
				From: periodEnd.Add(time.Hour * 1),
				To:   periodEnd.Add(time.Hour * 2),
			}

			invoice.Lines.Append(
				billing.NewFlatFeeLine(billing.NewFlatFeeLineInput{
					Namespace: namespace,
					Currency:  currencyx.FiatCode(currency.USD),
					InvoiceID: invoice.ID,
					Period:    linePeriod,
					InvoiceAt: linePeriod.To,
					Name:      "Flat fee",

					PerUnitAmount: alpacadecimal.NewFromFloat(10),
					PaymentTerm:   productcatalog.InArrearsPaymentTerm,
				}),
			)

			return nil
		},
	})
	s.NoError(err)

	// Then the flat fee line does not affect collectionAt, so the invoice remains advanceable.
	s.Equal(billing.StandardInvoiceStatusDraftWaitingAutoApproval, invoice.Status)

	// No new snapshot should happen
	s.Equal(float64(11), invoice.Totals.Amount.InexactFloat64()) // Event at periodStart + 35min is ignored
	s.NotNil(invoice.QuantitySnapshotedAt)
	s.Equal(previousSnapshot, *invoice.QuantitySnapshotedAt)
}

func (s *CollectionTestSuite) TestAnchoredAlignment_StandardInvoiceUsesLateEventWindow() {
	namespace := "ns-anchored-standard-invoice-late-event-window"
	ctx := s.T().Context()
	defer clock.ResetTime()

	now := lo.Must(time.Parse(time.RFC3339, "2025-06-15T12:00:00Z"))
	clock.SetTime(now)

	sandboxApp := s.InstallSandboxApp(s.T(), namespace)

	// Billing profile with anchored daily alignment and a one-hour late-event window.
	s.ProvisionBillingProfile(
		ctx,
		namespace,
		sandboxApp.GetID(),
		WithCollectionInterval(lo.Must(datetime.ISODurationString("PT1H").Parse())),
		WithBillingProfileEditFn(func(profile *billing.CreateProfileInput) {
			profile.WorkflowConfig.Collection.Alignment = billing.AlignmentKindAnchored
			profile.WorkflowConfig.Collection.AnchoredAlignmentDetail = lo.ToPtr(billing.AnchoredAlignmentDetail{
				Interval: lo.Must(datetime.ISODurationString("P1D").Parse()),
				Anchor:   time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC),
			})
		}),
	)

	// Create customer
	customerEntity, err := s.CustomerService.CreateCustomer(ctx, customer.CreateCustomerInput{
		Namespace: namespace,
		CustomerMutate: customer.CustomerMutate{
			Name:           "Test Customer",
			BillingAddress: &models.Address{Country: lo.ToPtr(models.CountryCode("US"))},
			UsageAttribution: &customer.CustomerUsageAttribution{
				SubjectKeys: []string{"test-subject-1"},
			},
		},
	})
	s.NoError(err)

	// Create a minimal pending usage-based line that invoices at end of day
	periodStart := now
	periodEnd := now.Add(12 * time.Hour)
	_, err = s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     customerEntity.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
			{
				GatheringLineBase: billing.GatheringLineBase{
					ManagedResource: models.NewManagedResource(models.ManagedResourceInput{Name: "UBP - unit"}),
					ServicePeriod:   timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
					InvoiceAt:       periodEnd,
					ManagedBy:       billing.ManuallyManagedLine,
					FeatureKey:      s.SetupApiRequestsTotalFeature(ctx, namespace).Feature.Key,
					Price:           *productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: alpacadecimal.NewFromFloat(1)}),
				},
			},
		}),
	})
	s.NoError(err)

	s.Run("mid period automatic collection does not create invoice", func() {
		// Given:
		// - anchored collection alignment is configured
		// - a usage-based gathering line exists for a period ending at periodEnd
		// When:
		// - invoice pending lines is called automatically before invoice_at
		// Then:
		// - no invoice is created
		clock.SetTime(periodStart.Add(6 * time.Hour))

		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: customerEntity.GetID(),
		})
		s.ErrorIs(err, billing.ErrInvoiceCreateNoLines)
		s.Nil(invoices)
	})

	s.Run("automatic collection creates invoice once anchor and late event window both passed", func() {
		// Given:
		// - anchored collection alignment is configured on the customer
		// - the usage-based line's late-event window is one hour
		// - invoice_at plus the late-event window is already in the past
		// - the next anchored collection point is also in the past
		// When:
		// - invoice pending lines is called automatically after the anchor passed
		// Then:
		// - the invoice is created
		// - collection_at is invoice_at plus the late-event window
		// - the invoice is immediately ready for collection
		// - the anchored workflow snapshot is preserved on the invoice
		clock.SetTime(time.Date(now.Year(), now.Month(), now.Day()+1, 2, 0, 0, 0, time.UTC))

		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: customerEntity.GetID(),
		})
		s.NoError(err)
		s.Len(invoices, 1)

		inv := invoices[0]
		s.NoError(err)
		s.NotNil(inv.CollectionAt)
		s.Equal(periodEnd.Add(time.Hour), *inv.CollectionAt)
		s.NotNil(inv.QuantitySnapshotedAt)
		s.Equal(billing.StandardInvoiceStatusDraftWaitingAutoApproval, inv.Status)

		s.Equal(billing.AlignmentKindAnchored, inv.Workflow.Config.Collection.Alignment)
		s.NotNil(inv.Workflow.Config.Collection.AnchoredAlignmentDetail)
		s.Equal("P1D", inv.Workflow.Config.Collection.AnchoredAlignmentDetail.Interval.String())
	})
}

func (s *CollectionTestSuite) TestAnchoredAlignment_AutomaticCollectionWaitsForAnchor() {
	namespace := "ns-anchored-automatic-collection"
	ctx := s.T().Context()
	defer clock.ResetTime()

	now := lo.Must(time.Parse(time.RFC3339, "2025-06-15T12:00:00Z"))
	clock.SetTime(now)

	sandboxApp := s.InstallSandboxApp(s.T(), namespace)

	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID(), WithBillingProfileEditFn(func(profile *billing.CreateProfileInput) {
		profile.WorkflowConfig.Collection.Alignment = billing.AlignmentKindAnchored
		profile.WorkflowConfig.Collection.AnchoredAlignmentDetail = lo.ToPtr(billing.AnchoredAlignmentDetail{
			Interval: lo.Must(datetime.ISODurationString("P1M").Parse()),
			Anchor:   time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC),
		})
	}))

	customerEntity, err := s.CustomerService.CreateCustomer(ctx, customer.CreateCustomerInput{
		Namespace: namespace,
		CustomerMutate: customer.CustomerMutate{
			Name:             "Test Customer",
			BillingAddress:   &models.Address{Country: lo.ToPtr(models.CountryCode("US"))},
			UsageAttribution: &customer.CustomerUsageAttribution{SubjectKeys: []string{"test-subject-1"}},
		},
	})
	s.NoError(err)

	periodStart := now
	periodEnd := now.Add(12 * time.Hour)
	_, err = s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     customerEntity.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
			{
				GatheringLineBase: billing.GatheringLineBase{
					ManagedResource: models.NewManagedResource(models.ManagedResourceInput{Name: "UBP - unit"}),
					ServicePeriod:   timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
					InvoiceAt:       periodEnd,
					ManagedBy:       billing.ManuallyManagedLine,
					FeatureKey:      s.SetupApiRequestsTotalFeature(ctx, namespace).Feature.Key,
					Price:           *productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: alpacadecimal.NewFromFloat(1)}),
				},
			},
		}),
	})
	s.NoError(err)

	clock.SetTime(periodEnd.Add(time.Hour))

	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: customerEntity.GetID(),
	})
	s.ErrorIs(err, billing.ErrInvoiceCreateNoLines)
	s.Nil(invoices)
}

func (s *CollectionTestSuite) TestAnchoredAlignment_StandardInvoiceWaitsForLateEventWindowEvenPastAnchor() {
	namespace := "ns-anchored-standard-invoice-waits-for-late-event-window"
	ctx := s.T().Context()
	defer clock.ResetTime()

	initialTime := lo.Must(time.Parse(time.RFC3339, "2025-06-15T00:00:00Z"))
	clock.SetTime(initialTime)

	sandboxApp := s.InstallSandboxApp(s.T(), namespace)

	s.ProvisionBillingProfile(
		ctx,
		namespace,
		sandboxApp.GetID(),
		WithCollectionInterval(lo.Must(datetime.ISODurationString("P1D").Parse())),
		WithBillingProfileEditFn(func(profile *billing.CreateProfileInput) {
			profile.WorkflowConfig.Collection.Alignment = billing.AlignmentKindAnchored
			profile.WorkflowConfig.Collection.AnchoredAlignmentDetail = lo.ToPtr(billing.AnchoredAlignmentDetail{
				Interval: lo.Must(datetime.ISODurationString("P1D").Parse()),
				Anchor:   time.Date(2025, 6, 15, 0, 0, 0, 0, time.UTC),
			})
		}),
	)

	customerEntity, err := s.CustomerService.CreateCustomer(ctx, customer.CreateCustomerInput{
		Namespace: namespace,
		CustomerMutate: customer.CustomerMutate{
			Name:             "Test Customer",
			BillingAddress:   &models.Address{Country: lo.ToPtr(models.CountryCode("US"))},
			UsageAttribution: &customer.CustomerUsageAttribution{SubjectKeys: []string{"test-subject-1"}},
		},
	})
	s.NoError(err)

	periodStart := lo.Must(time.Parse(time.RFC3339, "2025-06-15T00:00:00Z"))
	periodEnd := lo.Must(time.Parse(time.RFC3339, "2025-06-15T12:00:00Z"))
	_, err = s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     customerEntity.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
			{
				GatheringLineBase: billing.GatheringLineBase{
					ManagedResource: models.NewManagedResource(models.ManagedResourceInput{Name: "UBP - unit"}),
					ServicePeriod:   timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
					InvoiceAt:       periodEnd,
					ManagedBy:       billing.ManuallyManagedLine,
					FeatureKey:      s.SetupApiRequestsTotalFeature(ctx, namespace).Feature.Key,
					Price:           *productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: alpacadecimal.NewFromFloat(1)}),
				},
			},
		}),
	})
	s.NoError(err)

	// Given:
	// - anchored collection alignment is configured with a daily anchor on the customer
	// - a standard invoice is created directly from an existing gathering line
	// - the usage-based line has a one-day late-event window
	// - invoice_at plus the late-event window is after the next anchor
	// When:
	// - the standard invoice is created after invoice_at but before invoice_at plus the late-event window
	// Then:
	// - collection_at is still invoice_at plus the late-event window
	// - the invoice waits for quantity snapshotting until collection is actually over
	clock.SetTime(lo.Must(time.Parse(time.RFC3339, "2025-06-15T13:00:00Z")))
	expectedCollectionAt := lo.Must(time.Parse(time.RFC3339, "2025-06-16T12:00:00Z"))

	invoices, err := s.BillingService.ListGatheringInvoices(ctx, billing.ListGatheringInvoicesInput{
		Namespace: namespace,
		Customers: []string{customerEntity.ID},
		Expand:    billing.GatheringInvoiceExpandAll,
	})
	s.NoError(err)
	s.Len(invoices.Items, 1)
	s.Len(invoices.Items[0].Lines.OrEmpty(), 1)

	inv, err := s.BillingService.CreateStandardInvoiceFromGatheringLines(ctx, billing.CreateStandardInvoiceFromGatheringLinesInput{
		Customer: customerEntity.GetID(),
		Currency: currencyx.FiatCode(currency.USD),
		Lines:    invoices.Items[0].Lines.OrEmpty(),
	})
	s.NoError(err)
	s.NotNil(inv.CollectionAt)
	s.Equal(expectedCollectionAt, *inv.CollectionAt)
	s.Nil(inv.QuantitySnapshotedAt)
	s.Equal(billing.StandardInvoiceStatusDraftWaitingForCollection, inv.Status)
}

func (s *CollectionTestSuite) TestCollectionFlowWithUBPEditingExtendingCollectionPeriod() {
	namespace := "ns-collection-flow-ubp-editing-extending-collection-period"
	ctx := context.Background()

	res := s.setupNS(ctx, namespace)
	defer res.Cleanup()
	s.TaxCodeEnv.ProvisionProviderDefaultTaxCode(s.T(), namespace)

	customer := res.customer
	apiRequestsTotalFeature := res.TestFeature

	periodStart := lo.Must(time.Parse(time.RFC3339, "2025-01-01T00:00:00Z"))
	periodEnd := periodStart.Add(time.Hour * 12)

	clock.SetTime(periodStart)
	defer clock.ResetTime()

	// Given an invoice with UBP, collection done, in waiting for auto approval state
	// When:
	// - a UBP is edited, that would require extending the collection period
	// Then the invoice:
	// - should wait for collection again

	// Given
	s.MockStreamingConnector.AddSimpleEvent(apiRequestsTotalFeature.Feature.Key, 1, periodStart.Add(time.Minute*30))
	defer s.MockStreamingConnector.Reset()

	pendingLineResult, err := s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     customer.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
			{
				GatheringLineBase: billing.GatheringLineBase{
					ManagedResource: models.NewManagedResource(models.ManagedResourceInput{Name: "UBP - unit"}),
					ServicePeriod:   timeutil.ClosedPeriod{From: periodStart, To: periodEnd},
					InvoiceAt:       periodEnd,
					ManagedBy:       billing.ManuallyManagedLine,
					FeatureKey:      apiRequestsTotalFeature.Feature.Key,
					Price:           *productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: alpacadecimal.NewFromFloat(1)}),
				},
			},
		}),
	})
	s.NoError(err)
	s.Len(pendingLineResult.Lines, 1)
	s.NotNil(pendingLineResult.Invoice.NextCollectionAt)

	clock.SetTime(periodEnd.Add(time.Hour * 1))
	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: customer.GetID(),
	})
	s.NoError(err)
	s.Len(invoices, 1)

	invoice := invoices[0]
	s.Equal(billing.StandardInvoiceStatusDraftWaitingAutoApproval, invoice.Status)
	s.Equal(float64(1), invoice.Totals.Amount.InexactFloat64())

	previousSnapshot := *invoice.QuantitySnapshotedAt
	s.NotNil(previousSnapshot)

	// When adding an UBP line with a new billing period
	newLinePeriod := timeutil.ClosedPeriod{
		From: lo.Must(time.Parse(time.RFC3339, "2025-01-02T00:00:00Z")),
		To:   lo.Must(time.Parse(time.RFC3339, "2025-01-03T00:00:00Z")),
	}
	s.Run("adding a new line extends the collection period", func() {
		invoice, err = s.BillingService.UpdateStandardInvoice(ctx, billing.UpdateStandardInvoiceInput{
			Invoice:      invoice.GetInvoiceID(),
			ChangeSource: billing.ChangeSourceAPIRequest,
			EditFn: func(invoice *billing.StandardInvoice) error {
				invoice.Lines.Append(&billing.StandardLine{
					StandardLineBase: billing.StandardLineBase{
						ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
							Namespace: namespace,
							Name:      "UBP - unit - new",
						}),
						Currency:  currencyx.FiatCode(currency.USD),
						InvoiceID: invoice.ID,
						Period:    newLinePeriod,
						InvoiceAt: newLinePeriod.To,
						ManagedBy: billing.ManuallyManagedLine,
					},
					UsageBased: &billing.UsageBasedLine{
						FeatureKey: apiRequestsTotalFeature.Feature.Key,
						Price:      productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: alpacadecimal.NewFromFloat(3)}),

						// Note: this emulates a per line quantity snapshot, that would be done by a normal edit flow
						Quantity:                     lo.ToPtr(alpacadecimal.NewFromFloat(0)),
						MeteredQuantity:              lo.ToPtr(alpacadecimal.NewFromFloat(0)),
						PreLinePeriodQuantity:        lo.ToPtr(alpacadecimal.NewFromFloat(0)),
						MeteredPreLinePeriodQuantity: lo.ToPtr(alpacadecimal.NewFromFloat(0)),
					},
				})

				return nil
			},
		})
		s.NoError(err)

		// Then
		s.Equal(billing.StandardInvoiceStatusDraftWaitingForCollection, invoice.Status)

		// No new snapshot should happen
		s.Equal(float64(1), invoice.Totals.Amount.InexactFloat64(), "no new total is registered")
		s.NotNil(invoice.QuantitySnapshotedAt, "snapshot should be set")
		s.Equal(previousSnapshot, *invoice.QuantitySnapshotedAt, "no new snapshot should happen")
	})

	// When:
	// - the invoice is advancable
	// - a new event is recorded
	// Then:
	// - the invoice should be in waiting for approval state
	// - the invoice should have updated snapshots, quantity snapshoted at and totals

	s.Run("advancing the invoice updates the snapshot", func() {
		clock.SetTime(newLinePeriod.To.Add(time.Hour))
		s.MockStreamingConnector.AddSimpleEvent(apiRequestsTotalFeature.Feature.Key, 1, newLinePeriod.From.Add(time.Minute*30))

		invoice, err = s.BillingService.GetStandardInvoiceById(ctx, billing.GetStandardInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.StandardInvoiceExpands{
				billing.StandardInvoiceExpandLines,
			},
		})
		s.NoError(err)

		s.Equal(billing.StandardInvoiceStatusDraftWaitingForCollection, invoice.Status)

		invoice, err = s.BillingService.AdvanceInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)

		s.Equal(billing.StandardInvoiceStatusDraftWaitingAutoApproval, invoice.Status)
		s.NotNil(invoice.QuantitySnapshotedAt)
		s.Equal(float64(4), invoice.Totals.Amount.InexactFloat64())
		s.NotEqual(previousSnapshot, *invoice.QuantitySnapshotedAt)
		s.True(!invoice.QuantitySnapshotedAt.Before(newLinePeriod.To), "quantity should be snapshoted after the new line period")
	})
}

type recalculationCountingGatheringInvoiceService struct {
	billing.GatheringInvoiceService

	recalculations int
}

func (s *recalculationCountingGatheringInvoiceService) RecalculateGatheringInvoices(ctx context.Context, input billing.RecalculateGatheringInvoicesInput) error {
	s.recalculations++

	return s.GatheringInvoiceService.RecalculateGatheringInvoices(ctx, input)
}

func (s *CollectionTestSuite) TestCollectorRecalculatesOnlyWhenGatheringInvoiceIsDue() {
	namespace := "ns-collector-stale-trigger"
	ctx := s.T().Context()

	res := s.setupNS(ctx, namespace)
	defer res.Cleanup()

	customerID := res.customer.GetID()

	gatheringInvoices := &recalculationCountingGatheringInvoiceService{GatheringInvoiceService: s.BillingService}
	collector, err := billingworkercollect.NewInvoiceCollector(billingworkercollect.Config{
		GatheringInvoiceService: gatheringInvoices,
		BillingService:          s.BillingService,
		Logger:                  slog.New(slog.DiscardHandler),
	})
	s.Require().NoError(err)

	servicePeriod := timeutil.ClosedPeriod{
		From: lo.Must(time.Parse(time.RFC3339, "2025-01-01T00:00:00Z")),
		To:   lo.Must(time.Parse(time.RFC3339, "2025-01-02T00:00:00Z")),
	}
	asOf := servicePeriod.To.Add(time.Minute)

	clock.FreezeTime(servicePeriod.From)
	defer clock.UnFreeze()

	newLine := func(period timeutil.ClosedPeriod) billing.GatheringLine {
		return billing.GatheringLine{
			GatheringLineBase: billing.GatheringLineBase{
				ManagedResource: models.NewManagedResource(models.ManagedResourceInput{Name: "UBP - unit"}),
				ServicePeriod:   period,
				InvoiceAt:       period.To,
				ManagedBy:       billing.ManuallyManagedLine,
				FeatureKey:      res.Feature.Key,
				Price:           lo.FromPtr(productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: alpacadecimal.NewFromFloat(1)})),
			},
		}
	}

	s.MockStreamingConnector.AddSimpleEvent(res.Feature.Key, 1, servicePeriod.From.Add(time.Hour))
	defer s.MockStreamingConnector.Reset()

	_, err = s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		Customer: customerID,
		Currency: currencyx.FiatCode(currency.USD),
		Lines:    billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{newLine(servicePeriod)}),
	})
	s.Require().NoError(err)

	clock.FreezeTime(asOf)

	s.RequireRun("stale trigger after a successful collection", func() {
		// given: the customer's pending lines were collected
		invoices, err := collector.CollectCustomerInvoice(ctx, billingworkercollect.CollectCustomerInvoiceInput{CustomerID: customerID, AsOf: asOf})
		s.Require().NoError(err)
		s.Require().Len(invoices, 1)

		// when: a duplicate trigger for the same AsOf arrives
		invoices, err = collector.CollectCustomerInvoice(ctx, billingworkercollect.CollectCustomerInvoiceInput{CustomerID: customerID, AsOf: asOf})

		// then: it is a no-op without recalculation
		s.Require().NoError(err)
		s.Empty(invoices)
		s.Zero(gatheringInvoices.recalculations)
	})

	s.RequireRun("gathering invoice due without billable lines", func() {
		// given: a gathering invoice whose collection_at claims it is due, while its only line is not yet billable
		futurePeriod := timeutil.ClosedPeriod{From: asOf, To: asOf.Add(48 * time.Hour)}
		pending, err := s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
			Customer: customerID,
			Currency: currencyx.FiatCode(currency.USD),
			Lines:    billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{newLine(futurePeriod)}),
		})
		s.Require().NoError(err)

		err = s.DBClient.BillingInvoice.UpdateOneID(pending.Invoice.ID).SetCollectionAt(asOf).Exec(ctx)
		s.Require().NoError(err)

		// when: collection runs
		invoices, err := collector.CollectCustomerInvoice(ctx, billingworkercollect.CollectCustomerInvoiceInput{CustomerID: customerID, AsOf: asOf})

		// then: the gathering invoice is recalculated and collection_at points at the line again
		s.Require().NoError(err)
		s.Empty(invoices)
		s.Equal(1, gatheringInvoices.recalculations)

		gatheringInvoice, err := s.BillingService.GetGatheringInvoiceById(ctx, billing.GetGatheringInvoiceByIdInput{Invoice: pending.Invoice.GetInvoiceID()})
		s.Require().NoError(err)
		s.Require().NotNil(gatheringInvoice.NextCollectionAt)
		s.Equal(futurePeriod.To, gatheringInvoice.NextCollectionAt.UTC())
	})
}
