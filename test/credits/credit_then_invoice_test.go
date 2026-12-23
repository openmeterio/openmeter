package credits

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/samber/mo"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	appcustominvoicing "github.com/openmeterio/openmeter/openmeter/app/custominvoicing"
	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/costbasis"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/payment"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/addon"
	pcfeature "github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/plan"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/planaddon"
	productcatalogsubscription "github.com/openmeterio/openmeter/openmeter/productcatalog/subscription"
	"github.com/openmeterio/openmeter/openmeter/subscription"
	subscriptionworkflow "github.com/openmeterio/openmeter/openmeter/subscription/workflow"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
	"github.com/openmeterio/openmeter/pkg/timeutil"
	billingtest "github.com/openmeterio/openmeter/test/billing"
)

func TestCreditThenInvoiceTestSuite(t *testing.T) {
	suite.Run(t, new(CreditThenInvoiceTestSuite))
}

type CreditThenInvoiceTestSuite struct {
	BaseSuite
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceDeletePatchDeletesPendingGatheringLine() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-delete-gathering")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var usageBasedChargeID meta.ChargeID
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.None[*alpacadecimal.Decimal](),
	}
	startLedger := s.CreateLedgerSnapshot(ledgerSnapshotInput)

	s.Run("given a credit-then-invoice usage charge with a pending gathering line", func() {
		// given:
		// - a ledger-backed customer has no credit allocations or invoice bookings
		// when:
		// - a credit-then-invoice usage charge is created for a future service period
		// then:
		// - billing has one active gathering line for the charge and the ledger remains unchanged
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-delete-gathering",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-delete-gathering",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusCreated)

		activeLines := s.mustGatheringLinesForCharge(ns, cust.ID, usageBasedChargeID.ID, false)
		s.Len(activeLines, 1)
		s.Nil(activeLines[0].DeletedAt)

		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when the charge delete patch is applied", func() {
		// given:
		// - the only billing artifact is a mutable gathering line
		// when:
		// - the charge is deleted through the patch flow
		// then:
		// - the gathering line is soft-deleted
		s.MustRefundCharge(ctx, cust.GetID(), usageBasedChargeID)

		activeLines := s.mustGatheringLinesForCharge(ns, cust.ID, usageBasedChargeID.ID, false)
		s.Empty(activeLines)

		allLines := s.mustGatheringLinesForCharge(ns, cust.ID, usageBasedChargeID.ID, true)
		s.Len(allLines, 1)
		s.NotNil(allLines[0].DeletedAt)

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusDeleted)
	})

	s.Run("then no ledger transaction was reversed or created for the gathering-line-only delete", func() {
		// given:
		// - gathering lines do not have credit allocations, invoice accrual, or payment bookings
		// when:
		// - the deleted gathering line is inspected after the patch
		// then:
		// - every ledger balance is still identical to the pre-delete snapshot
		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusDeleted)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceCollectionPersistsMissingMeterValidationIssue() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-missing-meter-collection")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)
	defer apiRequestsTotal.Cleanup()
	meters, err := s.MeterAdapter.ListMeters(ctx, meter.ListMetersParams{Namespace: ns})
	s.NoError(err)
	s.Require().Len(meters.Items, 1)
	apiRequestsTotalMeter := meters.Items[0]

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var usageBasedChargeID meta.ChargeID

	s.Run("Given a charge-backed usage line whose feature initially has a meter", func() {
		// given:
		// - a metered feature can be resolved when a credit-then-invoice usage charge is created
		// when:
		// - charge creation persists the charge and its gathering line
		// then:
		// - the gathering line is owned by the usage-based charge line engine and is ready for later collection
		created, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-missing-meter-collection",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-missing-meter-collection",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Require().Len(created, 1)

		usageBasedChargeUnion, err := created[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()
		s.RequireChargeStatus(usageBasedCharge.GetChargeID(), usagebased.StatusCreated)

		lines := s.mustGatheringLinesForCharge(ns, cust.ID, usageBasedCharge.ID, false)
		s.Require().Len(lines, 1)
		s.Equal(billing.LineEngineTypeChargeUsageBased, lines[0].Engine)
	})

	s.Run("when the meter disappears collection leaves the line in gathering", func() {
		// given:
		// - the persisted charge and gathering line still reference the feature
		// when:
		// - the meter backing that feature is removed and the line becomes collectible
		// then:
		// - collection excludes the line and records the missing dependency on the charge
		err := s.MeterAdapter.ReplaceMeters(ctx, nil)
		s.NoError(err)

		clock.FreezeTime(servicePeriod.To.Add(time.Second))
		defer clock.UnFreeze()
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.Require().ErrorIs(err, billing.ErrInvoiceCreateAllLinesGated)
		s.Empty(invoices)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusCreated)
		s.Empty(charge.Realizations)
		s.Require().Len(charge.ValidationIssues, 1)
		issue := charge.ValidationIssues[0]
		s.Equal(billing.ValidationIssueSeverityCritical, issue.Severity)
		s.Equal(billing.ErrInvoiceLineFeatureHasNoMeters.Code, issue.Code)
		s.Equal(billing.ValidationComponentProductCatalog, issue.Component)
		s.Equal("/charges/"+usageBasedChargeID.ID, issue.Path)
		s.Equal(billing.ErrInvoiceLineFeatureHasNoMeters.Message, issue.Message)
		s.Equal(apiRequestsTotal.Feature.Key, issue.Attributes["feature_key"])
		s.Len(s.mustGatheringLinesForCharge(ns, cust.ID, usageBasedChargeID.ID, false), 1)

		invoicesResult, err := s.BillingService.ListStandardInvoices(ctx, billing.ListStandardInvoicesInput{
			Namespace: ns,
		})
		s.NoError(err)
		s.Empty(invoicesResult.Items)
	})

	s.Run("when the meter is restored collection creates the normal realization", func() {
		// given:
		// - the blocked gathering line and its charge validation issue remain persisted
		// when:
		// - the meter is restored and collection is retried
		// then:
		// - the line follows the existing invoice and rated-run lifecycle
		err := s.MeterAdapter.ReplaceMeters(ctx, []meter.Meter{apiRequestsTotalMeter})
		s.NoError(err)

		clock.FreezeTime(servicePeriod.To.Add(time.Second))
		defer clock.UnFreeze()
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.Require().NoError(err)
		s.Require().Len(invoices, 1)
		s.Equal(billing.StandardInvoiceStatusDraftWaitingForCollection, invoices[0].Status)
		s.Require().Len(invoices[0].Lines.OrEmpty(), 1)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationWaitingForCollection)
		s.Empty(charge.ValidationIssues)
		s.Require().Len(charge.Realizations, 1)
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		s.Equal(invoices[0].ID, lo.FromPtr(currentRun.InvoiceID))
		s.Equal(invoices[0].Lines.OrEmpty()[0].ID, lo.FromPtr(currentRun.LineID))
		s.Empty(s.mustGatheringLinesForCharge(ns, cust.ID, usageBasedChargeID.ID, false))
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceWaitingForCollectionMissingMeterIsRetryable() {
	// given:
	// - a charge-backed usage invoice and its realization run are waiting for collection
	// when:
	// - the feature's required meter disappears before collection
	// then:
	// - the invoice fails with a persisted validation issue and succeeds when retried after meter restoration
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-waiting-for-collection-missing-meter")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)
	defer apiRequestsTotal.Cleanup()

	meters, err := s.MeterAdapter.ListMeters(ctx, meter.ListMetersParams{Namespace: ns})
	s.NoError(err)
	s.Require().Len(meters.Items, 1)
	apiRequestsTotalMeter := meters.Items[0]

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID meta.ChargeID
		invoice            billing.StandardInvoice
		runID              usagebased.RealizationRunID
		lineID             billing.LineID
	)

	s.Run("given the charge invoice is waiting for collection", func() {
		// given:
		// - a metered credit-then-invoice usage charge has usage in its final service period
		// when:
		// - billing creates the invoice before its collection time
		// then:
		// - the invoice and its charge realization wait for collection
		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			10,
			datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		)

		created, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-waiting-for-collection-missing-meter",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-waiting-for-collection-missing-meter",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Require().Len(created, 1)

		usageBasedChargeUnion, err := created[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		clock.FreezeTime(servicePeriod.To)
		defer clock.UnFreeze()
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.NoError(err)
		s.Require().Len(invoices, 1)
		invoice = invoices[0]
		s.Equal(billing.StandardInvoiceStatusDraftWaitingForCollection, invoice.Status)
		s.False(invoice.StatusDetails.Failed)
		s.Require().Len(invoice.Lines.OrEmpty(), 1)
		lineID = invoice.Lines.OrEmpty()[0].GetLineID()

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationWaitingForCollection)
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		runID = currentRun.ID
		s.Equal(lineID.ID, lo.FromPtr(currentRun.LineID))
		s.Equal(invoice.ID, lo.FromPtr(currentRun.InvoiceID))
	})

	s.Run("when the required meter disappears during the wait", func() {
		// given:
		// - the persisted invoice and charge realization are waiting for collection
		// when:
		// - the feature's required meter disappears before collection
		// then:
		// - collection persists a retryable failed invoice and rolls the charge back to waiting
		err := s.MeterAdapter.ReplaceMeters(ctx, nil)
		s.NoError(err)

		clock.FreezeTime(invoice.DefaultCollectionAtForStandardInvoice())
		defer clock.UnFreeze()
		invoice, err = s.BillingService.AdvanceInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftInvalidCreated, invoice.Status)
		s.True(invoice.StatusDetails.Failed)
		s.Require().NotNil(invoice.StatusDetails.AvailableActions.Retry)
		s.Require().Len(invoice.ValidationIssues, 1)

		issue := invoice.ValidationIssues[0]
		s.Equal(billing.ValidationIssueSeverityCritical, issue.Severity)
		s.Equal(billing.ErrInvoiceLineFeatureHasNoMeters.Code, issue.Code)
		s.Equal(billing.LineEngineValidationComponent(billing.LineEngineTypeChargeUsageBased), issue.Component)
		s.Equal("/charges/"+usageBasedChargeID.ID, issue.Path)
		s.Equal(billing.ErrInvoiceLineFeatureHasNoMeters.Message, issue.Message)
		s.Equal(apiRequestsTotal.Feature.Key, issue.Attributes["feature_key"])

		persistedInvoice, err := s.BillingService.GetStandardInvoiceById(ctx, billing.GetStandardInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand:  billing.StandardInvoiceExpandAll,
		})
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftInvalidCreated, persistedInvoice.Status)
		s.True(persistedInvoice.StatusDetails.Failed)
		s.Require().NotNil(persistedInvoice.StatusDetails.AvailableActions.Retry)
		s.Require().Len(persistedInvoice.ValidationIssues, 1)
		s.Equal(billing.ErrInvoiceLineFeatureHasNoMeters.Code, persistedInvoice.ValidationIssues[0].Code)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationWaitingForCollection)
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		s.Equal(runID.ID, currentRun.ID.ID)
		s.Equal(lineID.ID, lo.FromPtr(currentRun.LineID))
		s.Equal(invoice.ID, lo.FromPtr(currentRun.InvoiceID))
	})

	s.Run("then restoring the meter allows the same invoice to retry", func() {
		// given:
		// - the failed invoice remains associated with the charge's waiting realization run
		// when:
		// - the meter is restored and the invoice is retried
		// then:
		// - collection succeeds without replacing the run or duplicating its invoice association
		clock.FreezeTime(invoice.DefaultCollectionAtForStandardInvoice())
		defer clock.UnFreeze()

		err := s.MeterAdapter.ReplaceMeters(ctx, []meter.Meter{apiRequestsTotalMeter})
		s.NoError(err)

		invoice, err = s.BillingService.RetryInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
		s.False(invoice.StatusDetails.Failed)
		s.Nil(invoice.StatusDetails.AvailableActions.Retry)
		s.Empty(invoice.ValidationIssues)
		s.NotNil(invoice.QuantitySnapshotedAt)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationProcessing)
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		s.Equal(runID.ID, currentRun.ID.ID)
		s.Equal(lineID.ID, lo.FromPtr(currentRun.LineID))
		s.Equal(invoice.ID, lo.FromPtr(currentRun.InvoiceID))
		s.Equal(alpacadecimal.NewFromInt(10), currentRun.MeteredQuantity)
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceCollectionPersistsMultipleMissingMeterValidationIssues() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-multiple-missing-meter-collection")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)
	defer apiRequestsTotal.Cleanup()

	aiTokens, err := s.FeatureService.CreateFeature(ctx, pcfeature.CreateFeatureInputs{
		Namespace: ns,
		Name:      "AI tokens",
		Key:       "ai-tokens",
		MeterID:   apiRequestsTotal.Feature.MeterID,
	})
	s.NoError(err)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	// given:
	// - two credit-then-invoice usage charges have gathering lines backed by different features
	// - both features resolve to a meter when the charges are created
	created, err := s.Charges.Create(ctx, charges.CreateInput{
		ChangeSource: billing.ChangeSourceSystem,
		Namespace:    ns,
		Intents: charges.NewCreateChargeIntents(
			s.CreateMockChargeIntent(CreateMockChargeIntentInput{
				Customer:       cust.GetID(),
				Currency:       USD,
				ServicePeriod:  servicePeriod,
				SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
				Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
					Amount: alpacadecimal.NewFromInt(1),
				}),
				Name:              "API requests",
				ManagedBy:         billing.SubscriptionManagedLine,
				UniqueReferenceID: "missing-meter-api-requests",
				FeatureKey:        apiRequestsTotal.Feature.Key,
			}),
			s.CreateMockChargeIntent(CreateMockChargeIntentInput{
				Customer:       cust.GetID(),
				Currency:       USD,
				ServicePeriod:  servicePeriod,
				SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
				Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
					Amount: alpacadecimal.NewFromInt(1),
				}),
				Name:              "AI tokens",
				ManagedBy:         billing.SubscriptionManagedLine,
				UniqueReferenceID: "missing-meter-ai-tokens",
				FeatureKey:        aiTokens.Key,
			}),
		),
	})
	s.NoError(err)
	s.Require().Len(created, 2)

	// when:
	// - the shared meter disappears and both gathering lines become collectible
	err = s.MeterAdapter.ReplaceMeters(ctx, nil)
	s.NoError(err)
	clock.FreezeTime(servicePeriod.To.Add(time.Second))

	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     lo.ToPtr(servicePeriod.To),
	})

	// then:
	// - collection excludes both lines and records a distinct critical issue on each charge
	s.Require().ErrorIs(err, billing.ErrInvoiceCreateAllLinesGated)
	s.Empty(invoices)

	issueFeatureKeys := make([]string, 0, len(created))
	for _, createdCharge := range created {
		usageBasedChargeUnion, err := createdCharge.AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedCharge.GetChargeID(), usagebased.StatusCreated)
		s.Empty(charge.Realizations)
		s.Require().Len(charge.ValidationIssues, 1)
		issue := charge.ValidationIssues[0]
		s.Equal(billing.ValidationIssueSeverityCritical, issue.Severity)
		s.Equal(billing.ErrInvoiceLineFeatureHasNoMeters.Code, issue.Code)
		s.Equal(billing.ValidationComponentProductCatalog, issue.Component)
		s.Equal("/charges/"+usageBasedCharge.ID, issue.Path)
		s.Equal(billing.ErrInvoiceLineFeatureHasNoMeters.Message, issue.Message)
		featureKey, ok := issue.Attributes["feature_key"].(string)
		s.Require().True(ok)
		issueFeatureKeys = append(issueFeatureKeys, featureKey)
		s.Len(s.mustGatheringLinesForCharge(ns, cust.ID, usageBasedCharge.ID, false), 1)
	}

	s.ElementsMatch([]string{
		apiRequestsTotal.Feature.Key,
		aiTokens.Key,
	}, issueFeatureKeys)

	invoicesResult, err := s.BillingService.ListStandardInvoices(ctx, billing.ListStandardInvoicesInput{
		Namespace: ns,
	})
	s.NoError(err)
	s.Empty(invoicesResult.Items)
}

func (s *CreditThenInvoiceTestSuite) TestAdvanceChargesIgnoresMissingMetersForUsageChargesThatAreNotDue() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-advance-ignores-not-due-missing-meters")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)
	defer apiRequestsTotal.Cleanup()

	aiTokens, err := s.FeatureService.CreateFeature(ctx, pcfeature.CreateFeatureInputs{
		Namespace: ns,
		Name:      "AI tokens",
		Key:       "ai-tokens",
		MeterID:   apiRequestsTotal.Feature.MeterID,
	})
	s.NoError(err)

	usageServicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	flatFeeServicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-15T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(usageServicePeriod.From)
	defer clock.UnFreeze()

	// given:
	// - two usage charges are active and are not due until the end of their service period
	usageCharges, err := s.Charges.Create(ctx, charges.CreateInput{
		ChangeSource: billing.ChangeSourceSystem,
		Namespace:    ns,
		Intents: charges.NewCreateChargeIntents(
			s.CreateMockChargeIntent(CreateMockChargeIntentInput{
				Customer:       cust.GetID(),
				Currency:       USD,
				ServicePeriod:  usageServicePeriod,
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
					Amount: alpacadecimal.NewFromInt(1),
				}),
				Name:              "API requests",
				ManagedBy:         billing.SubscriptionManagedLine,
				UniqueReferenceID: "not-due-api-requests",
				FeatureKey:        apiRequestsTotal.Feature.Key,
			}),
			s.CreateMockChargeIntent(CreateMockChargeIntentInput{
				Customer:       cust.GetID(),
				Currency:       USD,
				ServicePeriod:  usageServicePeriod,
				SettlementMode: productcatalog.CreditOnlySettlementMode,
				Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
					Amount: alpacadecimal.NewFromInt(1),
				}),
				Name:              "AI tokens",
				ManagedBy:         billing.SubscriptionManagedLine,
				UniqueReferenceID: "not-due-ai-tokens",
				FeatureKey:        aiTokens.Key,
			}),
		),
	})
	s.NoError(err)
	s.Require().Len(usageCharges, 2)

	usageChargeIDs := make([]meta.ChargeID, 0, len(usageCharges))
	for _, charge := range usageCharges {
		usageBasedUsageCharge, err := charge.AsUsageBasedCharge()
		s.NoError(err)
		usageCharge, err := usageBasedUsageCharge.AsCreditsOnly()
		s.NoError(err)
		s.Equal(usagebased.StatusActive, usageCharge.Status)
		s.Require().NotNil(usageCharge.State.AdvanceAfter)
		s.True(usageServicePeriod.To.Equal(*usageCharge.State.AdvanceAfter))
		usageChargeIDs = append(usageChargeIDs, usageCharge.GetChargeID())
	}

	// - an unrelated credit-then-invoice flat fee for the customer becomes due first
	flatFeeCharges, err := s.Charges.Create(ctx, charges.CreateInput{
		ChangeSource: billing.ChangeSourceSystem,
		Namespace:    ns,
		Intents: charges.NewCreateChargeIntents(
			s.CreateMockChargeIntent(CreateMockChargeIntentInput{
				Customer:       cust.GetID(),
				Currency:       USD,
				ServicePeriod:  flatFeeServicePeriod,
				SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
				Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
					Amount:      alpacadecimal.NewFromInt(10),
					PaymentTerm: productcatalog.InAdvancePaymentTerm,
				}),
				Name:              "monthly platform fee",
				ManagedBy:         billing.SubscriptionManagedLine,
				UniqueReferenceID: "due-platform-fee",
			}),
		),
	})
	s.NoError(err)
	s.Require().Len(flatFeeCharges, 1)
	flatFeeCharge, err := flatFeeCharges[0].AsFlatFeeCharge()
	s.NoError(err)
	s.Equal(flatfee.StatusCreated, flatFeeCharge.Status)

	// when:
	// - the usage meters disappear before the unrelated flat fee is advanced
	err = s.MeterAdapter.ReplaceMeters(ctx, nil)
	s.NoError(err)
	clock.FreezeTime(flatFeeServicePeriod.From)

	advancedCharges, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{
		Customer: cust.GetID(),
	})

	// then:
	// - the due flat fee advances without resolving meters for the not-due usage charges
	s.Require().NoError(err)
	s.Require().Len(advancedCharges, 1)
	advancedFlatFee, err := advancedCharges[0].AsFlatFeeCharge()
	s.NoError(err)
	s.Equal(flatfee.StatusActive, advancedFlatFee.Status)
	s.RequireChargeStatus(flatFeeCharge.GetChargeID(), flatfee.StatusActive)

	for _, usageChargeID := range usageChargeIDs {
		charge := s.RequireChargeStatus(usageChargeID, usagebased.StatusActive)
		usageBasedUsageCharge, err := charge.AsUsageBasedCharge()
		s.NoError(err)
		usageCharge, err := usageBasedUsageCharge.AsCreditsOnly()
		s.NoError(err)
		s.Require().NotNil(usageCharge.State.AdvanceAfter)
		s.True(usageServicePeriod.To.Equal(*usageCharge.State.AdvanceAfter))
	}
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceCollectionPersistsActiveRealizationRunValidationIssue() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-active-run-collection")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	sandboxApp := s.InstallSandboxApp(t, ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, sandboxApp.GetID(),
		billingtest.WithProgressiveBilling(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)
	defer apiRequestsTotal.Cleanup()

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	midPeriodInvoiceAt := datetime.MustParseTimeInLocation(t, "2026-01-16T00:00:00Z", time.UTC).AsTime()

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID meta.ChargeID
		partialInvoice     billing.StandardInvoice
	)

	s.Run("Given a credit-then-invoice usage charge", func() {
		// given:
		// - a metered usage charge is configured for progressive billing
		// when:
		// - the charge and its gathering line are created
		// then:
		// - the charge is ready for a partial realization during its service period
		created, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-active-run-collection",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-active-run-collection",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Require().Len(created, 1)

		usageBasedChargeUnion, err := created[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()
		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusCreated)
	})

	s.Run("When a partial invoice becomes invalid during app validation", func() {
		// given:
		// - usage exists for the first part of the service period
		// - the invoicing app rejects the customer configuration during invoice validation
		// when:
		// - the partial invoice reaches its collection time
		// then:
		// - the invoice is persisted as draft.invalid and retains the charge's active realization run
		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			10,
			datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		)
		clock.FreezeTime(midPeriodInvoiceAt)
		defer clock.UnFreeze()

		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(midPeriodInvoiceAt),
		})
		s.NoError(err)
		s.Require().Len(invoices, 1)
		partialInvoice = invoices[0]

		mockApp := s.SandboxApp.EnableMock(t)
		defer s.SandboxApp.DisableMock()
		mockApp.OnValidateStandardInvoice(billing.NewValidationError(
			"missing_app_customer_data",
			"customer has no data for the invoicing app",
		))

		clock.FreezeTime(partialInvoice.DefaultCollectionAtForStandardInvoice())
		partialInvoice, err = s.BillingService.AdvanceInvoice(ctx, partialInvoice.GetInvoiceID())
		s.NoError(err)
		mockApp.AssertExpectations(t)

		s.Equal(billing.StandardInvoiceStatusDraftInvalid, partialInvoice.Status)
		s.Require().Len(partialInvoice.ValidationIssues, 1)
		s.Equal("missing_app_customer_data", partialInvoice.ValidationIssues[0].Code)
		s.Equal(billing.ComponentName("app.sandbox.invoiceCustomers.validate"), partialInvoice.ValidationIssues[0].Component)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationProcessing)
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		s.Equal(usagebased.RealizationRunTypePartialInvoice, currentRun.Type)
		s.Equal(partialInvoice.ID, lo.FromPtr(currentRun.InvoiceID))
	})

	s.Run("Then final collection excludes the blocked line and records the issue on the charge", func() {
		// given:
		// - the earlier draft.invalid partial invoice still owns the charge's active realization run
		// when:
		// - billing collects the remaining line at the end of the service period
		// then:
		// - the assignment gate leaves the line gathering and records the blocking run on the charge
		clock.FreezeTime(servicePeriod.To)
		defer clock.UnFreeze()

		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.Require().ErrorIs(err, billing.ErrInvoiceCreateAllLinesGated)
		s.Empty(invoices)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationProcessing)
		s.Require().Len(charge.ValidationIssues, 1)
		issue := charge.ValidationIssues[0]
		s.Equal(billing.ValidationIssueSeverityCritical, issue.Severity)
		s.Equal(usagebased.ValidationIssueCodeInvoiceAssignmentBlockedActiveRun, issue.Code)
		s.Equal(usagebased.ValidationIssueComponentLineEngine, issue.Component)
		s.Contains(issue.Message, "must be completed before")
		s.Require().Len(partialInvoice.Lines.OrEmpty(), 1)
		s.Equal(partialInvoice.ID, issue.Attributes["invoice_id"])
		s.Equal(partialInvoice.Lines.OrEmpty()[0].ID, issue.Attributes["line_id"])

		gatheringLines := s.mustGatheringLinesForCharge(ns, cust.ID, usageBasedChargeID.ID, false)
		s.Require().Len(gatheringLines, 1)

		standardInvoices, err := s.BillingService.ListStandardInvoices(ctx, billing.ListStandardInvoicesInput{
			Namespace: ns,
		})
		s.NoError(err)
		s.Require().Len(standardInvoices.Items, 1)
		s.Equal(partialInvoice.ID, standardInvoices.Items[0].ID)
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceDeletePatchDeletesMutableStandardLineAndCorrectsCredits() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-delete-standard")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID meta.ChargeID
		invoice            billing.StandardInvoice
		lineID             billing.LineID
		runID              usagebased.RealizationRunID
		startLedger        LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given promotional credits and a credit-then-invoice usage charge", func() {
		// given:
		// - a ledger-backed customer receives 5 USD promotional credits
		// - 5 usage units are visible inside the service period
		// when:
		// - a unit-priced credit-then-invoice usage charge is created
		// then:
		// - credits are available in FBO and the charge has no invoice-backed run yet
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(5),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			5,
			datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		)

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-delete-standard",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-delete-standard",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusCreated)

		startLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), startLedger.FBO, "promotional credits should be available before invoicing")
		s.AssertDecimalEqual(alpacadecimal.Zero, startLedger.Accrued, "no usage should be accrued before invoicing")
	})

	s.Run("when the pending line is collected into a mutable draft invoice", func() {
		// given:
		// - usage is fully covered by available credits
		// when:
		// - billing creates and collects the standard invoice but does not approve it
		// then:
		// - the mutable standard line has credit allocations but no invoice accrued usage or payment booking
		clock.FreezeTime(servicePeriod.To.Add(time.Second))
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]

		clock.FreezeTime(invoice.DefaultCollectionAtForStandardInvoice())
		invoice, err = s.BillingService.AdvanceInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
		s.Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 5,
			Total:        0,
		}, line.Totals)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationProcessing)
		s.Len(charge.Realizations, 1)
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		runID = currentRun.ID
		s.Equal(lineID.ID, lo.FromPtr(currentRun.LineID))
		s.Equal(invoice.ID, lo.FromPtr(currentRun.InvoiceID))
		currentRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(currentRun)
		s.NoError(err)
		s.Equal(alpacadecimal.NewFromInt(5), currentRevenue.CreditsAllocated.Sum())
		s.Nil(currentRevenue.InvoiceUsage)
		s.Nil(currentRun.Payment)

		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerFBOBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "draft line credit allocation should consume FBO")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "draft line credit allocation should accrue credits")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "fully credited draft should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "fully credited draft should not create authorized receivable")
	})

	s.Run("when the charge delete patch removes the mutable standard line", func() {
		// given:
		// - the standard invoice is still mutable and has no payment or invoice accrued allocation
		// when:
		// - the charge is deleted through the patch flow
		// then:
		// - the standard line is soft-deleted and the realization run is marked deleted
		s.MustRefundCharge(ctx, cust.GetID(), usageBasedChargeID)

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
				billing.InvoiceExpandDeletedLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		deletedLine := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(deletedLine)
		s.NotNil(deletedLine.DeletedAt)
		s.Zero(standardInvoice.Lines.NonDeletedLineCount())

		charge := s.mustGetUsageBasedChargeByIDWithExpands(usageBasedChargeID, meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDeletedRealizations,
		})
		run, err := charge.Realizations.GetByID(runID.ID)
		s.NoError(err)
		s.NotNil(run.DeletedAt)

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusDeleted)
	})

	s.Run("then deleting the mutable line reverses only the credit allocation ledger transactions", func() {
		// given:
		// - the deleted draft line had only credit allocations
		// when:
		// - the line-engine cleanup has completed
		// then:
		// - credits are returned to FBO, accrued is cleared, and receivables stay unchanged
		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusDeleted)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should stay empty")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should stay empty")
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceDeletePatchKeepsImmutableStandardLineAndLedgerBookings() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-delete-immutable")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID meta.ChargeID
		invoice            billing.StandardInvoice
		lineID             billing.LineID
		runID              usagebased.RealizationRunID
		immutableLedger    LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given a credit-then-invoice usage charge with an immutable invoice", func() {
		// given:
		// - a ledger-backed customer has enough credits to cover the invoice line
		// - usage is visible inside the service period
		// when:
		// - the standard invoice is collected and approved
		// then:
		// - the invoice line is immutable and its credit/invoice-usage ledger bookings exist
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(5),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			5,
			datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		)

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-delete-immutable",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-delete-immutable",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusCreated)

		clock.FreezeTime(servicePeriod.To.Add(time.Second))
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]

		clock.FreezeTime(invoice.DefaultCollectionAtForStandardInvoice())
		invoice, err = s.BillingService.AdvanceInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
		s.Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 5,
			Total:        0,
		}, line.Totals)

		invoice, err = s.BillingService.ApproveInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)
		s.True(invoice.StatusDetails.Immutable)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusFinal)
		s.Len(charge.Realizations, 1)
		currentRun := charge.Realizations[0]
		runID = currentRun.ID
		s.Equal(lineID.ID, lo.FromPtr(currentRun.LineID))
		s.Equal(invoice.ID, lo.FromPtr(currentRun.InvoiceID))
		currentRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(currentRun)
		s.NoError(err)
		s.Equal(alpacadecimal.NewFromInt(5), currentRevenue.CreditsAllocated.Sum())
		s.NotNil(currentRevenue.InvoiceUsage)
		s.Nil(currentRun.Payment)

		immutableLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.Zero, immutableLedger.FBO, "immutable invoice credit allocation should keep FBO consumed")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), immutableLedger.Accrued, "immutable invoice should keep accrued credit booking")
		s.AssertDecimalEqual(alpacadecimal.Zero, immutableLedger.OpenReceivable, "fully credited immutable invoice should not create open receivable")
	})

	s.Run("when the charge delete patch targets the immutable standard line", func() {
		// given:
		// - the invoice line is immutable and cannot be deleted without prorating support
		// when:
		// - the charge is deleted through the patch flow
		// then:
		// - the invoice line and realization run remain active, and the invoice records a warning
		s.MustRefundCharge(ctx, cust.GetID(), usageBasedChargeID)

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, standardInvoice.Status)

		line := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(line)
		s.Nil(line.DeletedAt)
		s.Equal(1, standardInvoice.Lines.NonDeletedLineCount())

		s.Require().Len(standardInvoice.ValidationIssues, 1)
		issue := standardInvoice.ValidationIssues[0]
		s.Equal(billing.ValidationIssueSeverityWarning, issue.Severity)
		s.Equal(billing.ImmutableInvoiceHandlingNotSupportedErrorCode, issue.Code)
		s.Equal(billing.ComponentName("charges.invoiceupdater"), issue.Component)
		s.Equal("line should be deleted, but the invoice is immutable", issue.Message)
		s.Equal("lines/"+lineID.ID, issue.Path)

		charge := s.mustGetUsageBasedChargeByIDWithExpands(usageBasedChargeID, meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDeletedRealizations,
		})
		run, err := charge.Realizations.GetByID(runID.ID)
		s.NoError(err)
		s.Nil(run.DeletedAt)

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusDeleted)
	})

	s.Run("then immutable invoice deletion does not reverse ledger bookings", func() {
		// given:
		// - the delete request only produced an immutable-invoice warning
		// when:
		// - the ledger is inspected after the patch
		// then:
		// - the already-issued invoice credit and accrual bookings remain unchanged
		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusDeleted)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, immutableLedger)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should stay empty")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should stay empty")
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceCreatePatchCreatesPendingGatheringLine() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-create")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.None[*alpacadecimal.Decimal](),
	}
	startLedger := s.CreateLedgerSnapshot(ledgerSnapshotInput)

	s.Run("when a flat fee credit-then-invoice charge is created through patches", func() {
		// given:
		// - a ledger-backed customer has no active charges or credit bookings
		// when:
		// - the subscription patch flow creates a credit-then-invoice flat fee charge
		// then:
		// - one created flat fee charge and one pending gathering line are created
		err := s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
			CustomerID: cust.GetID(),
			Creates: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(5),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-create",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-create",
				}),
			),
		})
		s.NoError(err)

		result, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
			Page:        pagination.NewPage(1, 20),
			Namespace:   ns,
			CustomerIDs: []string{cust.ID},
			ChargeTypes: []meta.ChargeType{meta.ChargeTypeFlatFee},
			Expands:     meta.Expands{meta.ExpandRealizations},
		})
		s.NoError(err)
		s.Len(result.Items, 1)

		flatFeeCharge, err := result.Items[0].AsFlatFeeCharge()
		s.NoError(err)
		s.Equal(flatfee.StatusCreated, flatFeeCharge.Status)
		s.Equal(productcatalog.CreditThenInvoiceSettlementMode, flatFeeCharge.Intent.GetSettlementMode())

		activeLines := s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeCharge.ID, false)
		s.Len(activeLines, 1)
		s.Nil(activeLines[0].DeletedAt)
		s.Equal(flatFeeCharge.ID, lo.FromPtr(activeLines[0].ChargeID))

		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("then the charge becomes active at the service period start and can be invoiced", func() {
		// given:
		// - the charge has a due in-advance gathering line
		// when:
		// - charges advance at service period start and billing collects pending lines
		// then:
		// - the charge is active, the standard line is created, and the ledger remains unchanged
		clock.FreezeTime(servicePeriod.From)

		advancedCharges, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{
			Customer: cust.GetID(),
		})
		s.NoError(err)
		s.Len(advancedCharges, 1)

		flatFeeCharge, err := advancedCharges[0].AsFlatFeeCharge()
		s.NoError(err)
		s.Equal(flatfee.StatusActive, flatFeeCharge.Status)

		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoices[0].Status)
		s.Require().Len(invoices[0].Lines.OrEmpty(), 1)
		line := invoices[0].Lines.OrEmpty()[0]
		s.Equal(flatFeeCharge.ID, lo.FromPtr(line.ChargeID))
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount: 5,
			Total:  5,
		}, line.Totals)
		s.RequireFlatFeeChargeStatus(flatFeeCharge.GetChargeID(), flatfee.StatusActiveRealizationProcessing)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceDeletePatchDeletesPendingGatheringLine() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-delete-gathering")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var flatFeeChargeID meta.ChargeID
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.None[*alpacadecimal.Decimal](),
	}
	startLedger := s.CreateLedgerSnapshot(ledgerSnapshotInput)

	s.Run("given a credit-then-invoice flat fee charge with a pending gathering line", func() {
		// given:
		// - a ledger-backed customer has no credit allocations or invoice bookings
		// when:
		// - a credit-then-invoice flat fee charge is created for a future service period
		// then:
		// - billing has one active gathering line for the charge and the ledger remains unchanged
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(5),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-delete-gathering",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-delete-gathering",
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()

		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusCreated)

		activeLines := s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false)
		s.Len(activeLines, 1)
		s.Nil(activeLines[0].DeletedAt)

		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when the charge delete patch is applied", func() {
		// given:
		// - the only billing artifact is a mutable gathering line
		// when:
		// - the charge is deleted through the patch flow
		// then:
		// - the gathering line is soft-deleted
		s.MustRefundCharge(ctx, cust.GetID(), flatFeeChargeID)

		activeLines := s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false)
		s.Empty(activeLines)

		allLines := s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, true)
		s.Len(allLines, 1)
		s.NotNil(allLines[0].DeletedAt)

		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusDeleted)
	})

	s.Run("then no ledger transaction was reversed or created for the gathering-line-only delete", func() {
		// given:
		// - gathering lines do not have credit allocations, invoice accrual, or payment bookings
		// when:
		// - the deleted gathering line is inspected after the patch
		// then:
		// - every ledger balance is still identical to the pre-delete snapshot
		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusDeleted)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceDeletePatchDeletesMutableStandardLineAndCorrectsCredits() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-delete-standard")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		flatFeeChargeID meta.ChargeID
		invoice         billing.StandardInvoice
		lineID          billing.LineID
		startLedger     LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given promotional credits and a credit-then-invoice flat fee charge", func() {
		// given:
		// - a ledger-backed customer receives 5 USD promotional credits
		// when:
		// - a 7 USD credit-then-invoice flat fee charge is created
		// then:
		// - credits are available in FBO and the charge has no invoice-backed realizations yet
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(5),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(7),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-delete-standard",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-delete-standard",
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()

		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusCreated)

		startLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), startLedger.FBO, "promotional credits should be available before invoicing")
		s.AssertDecimalEqual(alpacadecimal.Zero, startLedger.Accrued, "no usage should be accrued before invoicing")
		s.AssertDecimalEqual(alpacadecimal.Zero, startLedger.OpenReceivable, "promotional credits should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, startLedger.AuthorizedReceivable, "promotional credits should not create authorized receivable")
	})

	s.Run("when the pending line is collected into a mutable draft invoice", func() {
		// given:
		// - the flat fee has 5 USD available credits and 2 USD remaining fiat amount
		// when:
		// - billing creates the standard invoice but does not approve it
		// then:
		// - the mutable standard line has credit allocations, but no fiat accrued usage or payment booking
		clock.FreezeTime(servicePeriod.From)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
		s.Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       7,
			CreditsTotal: 5,
			Total:        2,
		}, line.Totals)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveRealizationProcessing)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Len(charge.Realizations.CurrentRun.CreditRealizations, 1)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.CreditRealizations[0].LineID))
		s.Equal(alpacadecimal.NewFromInt(5), charge.Realizations.CurrentRun.CreditRealizations.Sum())
		s.Nil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Nil(charge.Realizations.CurrentRun.Payment)
		s.False(charge.Realizations.CurrentRun.Immutable)

		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerFBOBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "draft line credit allocation should consume FBO")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "draft line credit allocation should accrue credits")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal]()), "draft line should not accrue the fiat remainder")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "draft line should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "draft line should not create authorized receivable")
	})

	s.Run("when the charge delete patch removes the mutable standard line", func() {
		// given:
		// - the standard invoice is still mutable and has no payment or invoice accrued allocation
		// when:
		// - the charge is deleted through the patch flow
		// then:
		// - the standard line is soft-deleted and charge-owned draft realizations are cleaned up
		s.MustRefundCharge(ctx, cust.GetID(), flatFeeChargeID)

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
				billing.InvoiceExpandDeletedLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		deletedLine := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(deletedLine)
		s.NotNil(deletedLine.DeletedAt)
		s.Zero(standardInvoice.Lines.NonDeletedLineCount())

		charge := s.mustGetFlatFeeChargeByIDWithExpands(flatFeeChargeID, meta.Expands{
			meta.ExpandRealizations,
		})
		s.Equal(flatfee.StatusDeleted, charge.Status)
		run, err := charge.Realizations.GetByLineID(lineID.ID)
		s.NoError(err)
		s.NotNil(run.DeletedAt)
		s.Equal(alpacadecimal.Zero, run.CreditRealizations.Sum())
		s.Nil(run.AccruedUsage)
		s.Nil(run.Payment)
		s.False(run.Immutable)
	})

	s.Run("then deleting the mutable line reverses only the credit allocation ledger transactions", func() {
		// given:
		// - the deleted draft line had only credit allocations
		// when:
		// - the line-engine cleanup has completed
		// then:
		// - credits are returned to FBO, accrued is cleared, and receivables stay unchanged
		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusDeleted)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should stay empty")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should stay empty")
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceDeletePatchDeletesMutableStandardLineAndCorrectsPartialCredits() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-delete-standard-partial")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		flatFeeChargeID meta.ChargeID
		invoice         billing.StandardInvoice
		lineID          billing.LineID
		startLedger     LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given a partially credited flat fee charge", func() {
		// given:
		// - a ledger-backed customer receives 2 USD promotional credits
		// when:
		// - a 5 USD credit-then-invoice flat fee charge is created
		// then:
		// - the charge is created and the initial ledger snapshot has only the promotional credits
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(2),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(5),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-delete-standard-partial",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-delete-standard-partial",
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()
		startLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(2), startLedger.FBO, "promotional credits should be available before invoicing")
		s.AssertDecimalEqual(alpacadecimal.Zero, startLedger.Accrued, "no credits should be accrued before invoicing")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should be empty before invoicing")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should be empty before invoicing")
	})

	s.Run("when the pending line is collected into a mutable draft invoice", func() {
		// given:
		// - the flat fee has 2 USD available credits and 3 USD remaining fiat amount
		// when:
		// - billing creates the standard invoice but does not approve it
		// then:
		// - the current run has partial credit realizations and no invoice accrual or payment
		clock.FreezeTime(servicePeriod.From)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]
		s.Require().Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 2,
			Total:        3,
		}, line.Totals)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveRealizationProcessing)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Equal(alpacadecimal.NewFromInt(2), charge.Realizations.CurrentRun.CreditRealizations.Sum())
		s.Nil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Nil(charge.Realizations.CurrentRun.Payment)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerFBOBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "draft line credit allocation should consume FBO")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(2), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "draft line credit allocation should accrue credits")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "draft line should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "draft line should not create authorized receivable")
	})

	s.Run("when the charge delete patch removes the mutable standard line", func() {
		// given:
		// - the standard invoice is still mutable and has only draft credit allocations
		// when:
		// - the charge is deleted through the patch flow
		// then:
		// - the line is soft-deleted and charge-owned draft realizations are corrected
		s.MustRefundCharge(ctx, cust.GetID(), flatFeeChargeID)

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
				billing.InvoiceExpandDeletedLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		deletedLine := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(deletedLine)
		s.NotNil(deletedLine.DeletedAt)
		s.Zero(standardInvoice.Lines.NonDeletedLineCount())

		deletedCharge := s.mustGetFlatFeeChargeByIDWithExpands(flatFeeChargeID, meta.Expands{
			meta.ExpandRealizations,
		})
		s.Equal(flatfee.StatusDeleted, deletedCharge.Status)
		run, err := deletedCharge.Realizations.GetByLineID(lineID.ID)
		s.NoError(err)
		s.NotNil(run.DeletedAt)
		s.Equal(alpacadecimal.Zero, run.CreditRealizations.Sum())
		s.Nil(run.AccruedUsage)
		s.Nil(run.Payment)
	})

	s.Run("then deleting the mutable line restores the initial ledger state", func() {
		// given:
		// - the mutable line has been deleted by billing's line engine
		// when:
		// - the ledger is inspected after cleanup
		// then:
		// - the partial credit allocation is reversed and fiat receivables remain absent
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should stay empty")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should stay empty")
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceDeletePatchKeepsImmutableStandardLineAndLedgerBookings() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-delete-immutable")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		flatFeeChargeID meta.ChargeID
		invoice         billing.StandardInvoice
		lineID          billing.LineID
		immutableLedger LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given a credit-then-invoice flat fee charge with an immutable invoice", func() {
		// given:
		// - a ledger-backed customer has enough credits to cover the invoice line
		// when:
		// - the standard invoice is collected and approved
		// then:
		// - the invoice line is immutable and its credit ledger bookings exist
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(5),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(5),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-delete-immutable",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-delete-immutable",
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()

		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusCreated)

		clock.FreezeTime(servicePeriod.From)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
		s.Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 5,
			Total:        0,
		}, line.Totals)

		invoice, err = s.BillingService.ApproveInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)
		s.True(invoice.StatusDetails.Immutable)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Len(charge.Realizations.CurrentRun.CreditRealizations, 1)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.CreditRealizations[0].LineID))
		s.Nil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Nil(charge.Realizations.CurrentRun.Payment)
		s.True(charge.Realizations.CurrentRun.Immutable)

		immutableLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.Zero, immutableLedger.FBO, "immutable invoice credit allocation should keep FBO consumed")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), immutableLedger.Accrued, "immutable invoice should keep accrued credit booking")
		s.AssertDecimalEqual(alpacadecimal.Zero, immutableLedger.OpenReceivable, "fully credited immutable invoice should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, immutableLedger.AuthorizedReceivable, "fully credited immutable invoice should not create authorized receivable")
	})

	s.Run("when the charge delete patch targets the immutable standard line", func() {
		// given:
		// - the invoice line is immutable and cannot be deleted without prorating support
		// when:
		// - the charge is deleted through the patch flow
		// then:
		// - the invoice line remains active, and the invoice records a warning
		s.MustRefundCharge(ctx, cust.GetID(), flatFeeChargeID)

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, standardInvoice.Status)

		line := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(line)
		s.Nil(line.DeletedAt)
		s.Equal(1, standardInvoice.Lines.NonDeletedLineCount())

		s.Require().Len(standardInvoice.ValidationIssues, 1)
		issue := standardInvoice.ValidationIssues[0]
		s.Equal(billing.ValidationIssueSeverityWarning, issue.Severity)
		s.Equal(billing.ImmutableInvoiceHandlingNotSupportedErrorCode, issue.Code)
		s.Equal(billing.ComponentName("charges.invoiceupdater"), issue.Component)
		s.Equal("line should be deleted, but the invoice is immutable", issue.Message)
		s.Equal("lines/"+lineID.ID, issue.Path)

		charge := s.mustGetFlatFeeChargeByIDWithExpands(flatFeeChargeID, meta.Expands{
			meta.ExpandRealizations,
		})
		s.Equal(flatfee.StatusDeleted, charge.Status)
		run, err := charge.Realizations.GetByLineID(lineID.ID)
		s.NoError(err)
		s.Require().NotNil(run)
		s.Nil(run.DeletedAt)
		s.Len(run.CreditRealizations, 1)
		s.Equal(alpacadecimal.NewFromInt(5), run.CreditRealizations.Sum())
		s.True(run.Immutable)
	})

	s.Run("then immutable invoice deletion does not reverse ledger bookings", func() {
		// given:
		// - the delete request only produced an immutable-invoice warning
		// when:
		// - the ledger is inspected after the patch
		// then:
		// - the already-issued invoice credit bookings remain unchanged
		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusDeleted)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, immutableLedger)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should stay empty")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should stay empty")
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoicePartialCreditPaymentLifecyclePersistsRunState() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-partial-payment")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		flatFeeChargeID meta.ChargeID
		sourceChargeID  string
		invoice         billing.StandardInvoice
		lineID          billing.LineID
		startLedger     LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given a partially credited flat fee charge", func() {
		// given:
		// - a ledger-backed customer receives 2 USD promotional credits
		// when:
		// - a 5 USD credit-then-invoice flat fee charge is created
		// then:
		// - the charge starts as created with a pending gathering line
		funding := s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(2),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})
		sourceChargeID = funding.Charge.ID

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(5),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-partial-payment",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-partial-payment",
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()

		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusCreated)

		startLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(2), startLedger.FBO, "promotional credits should be available before invoicing")
		s.AssertDecimalEqual(alpacadecimal.Zero, startLedger.Accrued, "no credits should be accrued before invoicing")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should be empty before invoicing")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should be empty before invoicing")
	})

	s.Run("when the line is collected into a draft invoice", func() {
		// given:
		// - the charge has a pending gathering line at service period start
		// when:
		// - billing invoices pending lines
		// then:
		// - one draft invoice is created, run line identity is persisted, and duplicate collection is rejected
		clock.FreezeTime(servicePeriod.From)

		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)

		duplicateInvoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.Error(err)
		s.Empty(duplicateInvoices)

		s.Require().Len(invoice.Lines.OrEmpty(), 1)
		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 2,
			Total:        3,
		}, line.Totals)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveRealizationProcessing)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		s.Equal(invoice.ID, lo.FromPtr(charge.Realizations.CurrentRun.InvoiceID))
		s.Len(charge.Realizations.CurrentRun.CreditRealizations, 1)
		s.Equal(alpacadecimal.NewFromInt(2), charge.Realizations.CurrentRun.CreditRealizations.Sum())
		s.Nil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Nil(charge.Realizations.CurrentRun.Payment)
		s.False(charge.Realizations.CurrentRun.Immutable)

		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerFBOBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "draft line credit allocation should consume FBO")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(2), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "draft line credit allocation should accrue credits")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(2), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal]()), "draft line should not accrue the fiat remainder")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "draft line should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "draft line should not create authorized receivable")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-2), s.MustWashBalance(ns, USD, mo.None[*alpacadecimal.Decimal]()), "draft line should book credited portion to wash")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-2), s.MustWashBalance(ns, USD, mo.Some(&zeroCostBasis)), "draft line should book credited portion to zero-cost-basis wash")
		expectedCreditedFlatFeeAmount := float64(2) // 2 = credited flat-fee slice keeps source and spend provenance before invoice approval.
		s.requireCustomerAccruedSourceSpendBalanceBuckets(cust.GetID(), ledger.RouteFilter{
			Currency: currencies.NewCurrencyReference(USD),
		}, map[string]float64{
			sourceSpendChargeBucketKey(&sourceChargeID, &flatFeeChargeID.ID): expectedCreditedFlatFeeAmount,
		})
	})

	s.Run("when the invoice is approved", func() {
		// given:
		// - the draft standard invoice has a 3 USD fiat total after credits
		// when:
		// - the invoice is approved
		// then:
		// - invoice usage and detailed lines are persisted on the current run, but payment is not authorized yet
		var err error
		invoice, err = s.BillingService.ApproveInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)

		charge := s.mustGetFlatFeeChargeByIDWithExpands(flatFeeChargeID, meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDetailedLines,
		})
		s.Equal(flatfee.StatusActiveAwaitingPaymentSettlement, charge.Status)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		s.Equal(invoice.ID, lo.FromPtr(charge.Realizations.CurrentRun.InvoiceID))

		accruedUsage := charge.Realizations.CurrentRun.AccruedUsage
		s.Require().NotNil(accruedUsage)
		s.Equal(servicePeriod, accruedUsage.ServicePeriod)
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 2,
			Total:        3,
		}, accruedUsage.Totals.Totals)
		s.Nil(charge.Realizations.CurrentRun.Payment)
		s.True(charge.Realizations.CurrentRun.DetailedLines.IsPresent())
		s.Len(charge.Realizations.CurrentRun.DetailedLines.OrEmpty(), 1)
		s.True(charge.Realizations.CurrentRun.Immutable)

		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerFBOBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "approved invoice should keep credits consumed")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(2), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "approved invoice should keep credited portion accrued")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal]()), "approved invoice should accrue full line amount")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-3), s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "approved invoice should create open receivable for fiat remainder")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "payment should not be authorized yet")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-2), s.MustWashBalance(ns, USD, mo.None[*alpacadecimal.Decimal]()), "approval should not settle the fiat remainder")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-2), s.MustWashBalance(ns, USD, mo.Some(&zeroCostBasis)), "approval should keep only credited portion in zero-cost-basis wash")
		expectedCreditedFlatFeeAmount := float64(2)      // 2 = credited slice remains tied to the promotional source.
		expectedInvoiceBackedFlatFeeAmount := float64(3) // 3 = 5 flat fee less 2 promotional credits.
		expectedOpenReceivableAmount := float64(-3)      // -3 = approved invoice creates open receivable for the fiat remainder.
		s.requireCustomerAccruedSourceSpendBalanceBuckets(cust.GetID(), ledger.RouteFilter{
			Currency: currencies.NewCurrencyReference(USD),
		}, map[string]float64{
			sourceSpendChargeBucketKey(&sourceChargeID, &flatFeeChargeID.ID): expectedCreditedFlatFeeAmount,
			sourceSpendChargeBucketKey(nil, &flatFeeChargeID.ID):             expectedInvoiceBackedFlatFeeAmount,
		})
		s.requireCustomerReceivableSourceSpendBalanceBuckets(cust.GetID(), ledger.RouteFilter{
			Currency:                       currencies.NewCurrencyReference(USD),
			TransactionAuthorizationStatus: lo.ToPtr(ledger.TransactionAuthorizationStatusOpen),
		}, map[string]float64{
			sourceSpendChargeBucketKey(nil, &flatFeeChargeID.ID): expectedOpenReceivableAmount,
		})
	})

	s.Run("when payment is authorized but not settled", func() {
		// given:
		// - the invoice is payment-processing pending
		// when:
		// - the payment app reports authorization
		// then:
		// - the charge stays awaiting settlement with authorized payment state
		var err error
		invoice, err = s.BillingService.PaymentAuthorized(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingAuthorized, invoice.Status)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveAwaitingPaymentSettlement)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Require().NotNil(charge.Realizations.CurrentRun.Payment)
		s.Equal(payment.StatusAuthorized, charge.Realizations.CurrentRun.Payment.Status)
		s.NotNil(charge.Realizations.CurrentRun.Payment.Authorized)
		s.Nil(charge.Realizations.CurrentRun.Payment.Settled)

		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerFBOBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "authorized payment should keep credits consumed")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal]()), "authorized payment should keep accrued amount")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "authorized payment should clear open receivable")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-3), s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "authorized payment should move fiat remainder to authorized receivable")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-2), s.MustWashBalance(ns, USD, mo.None[*alpacadecimal.Decimal]()), "authorized payment should not settle the fiat remainder")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-2), s.MustWashBalance(ns, USD, mo.Some(&zeroCostBasis)), "authorized payment should keep zero-cost-basis wash unchanged")
		expectedAuthorizedReceivableAmount := float64(-3) // -3 = authorization preserves the fiat remainder's spend provenance.
		s.requireCustomerReceivableSourceSpendBalanceBuckets(cust.GetID(), ledger.RouteFilter{
			Currency:                       currencies.NewCurrencyReference(USD),
			TransactionAuthorizationStatus: lo.ToPtr(ledger.TransactionAuthorizationStatusOpen),
		}, map[string]float64{})
		s.requireCustomerReceivableSourceSpendBalanceBuckets(cust.GetID(), ledger.RouteFilter{
			Currency:                       currencies.NewCurrencyReference(USD),
			TransactionAuthorizationStatus: lo.ToPtr(ledger.TransactionAuthorizationStatusAuthorized),
		}, map[string]float64{
			sourceSpendChargeBucketKey(nil, &flatFeeChargeID.ID): expectedAuthorizedReceivableAmount,
		})
	})

	s.Run("when payment is settled", func() {
		// given:
		// - the invoice payment is authorized
		// when:
		// - the payment app reports paid
		// then:
		// - payment settlement is persisted and the charge becomes final
		var err error
		invoice, err = s.CustomInvoicingService.HandlePaymentTrigger(ctx, appcustominvoicing.HandlePaymentTriggerInput{
			InvoiceID: invoice.GetInvoiceID(),
			Trigger:   billing.TriggerPaid,
		})
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaid, invoice.Status)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Require().NotNil(charge.Realizations.CurrentRun.Payment)
		s.Equal(payment.StatusSettled, charge.Realizations.CurrentRun.Payment.Status)
		s.NotNil(charge.Realizations.CurrentRun.Payment.Authorized)
		s.NotNil(charge.Realizations.CurrentRun.Payment.Settled)

		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerFBOBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "settled payment should keep credits consumed")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal]()), "settled payment should keep accrued amount")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "settled payment should keep open receivable cleared")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "settled payment should clear authorized receivable")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-5), s.MustWashBalance(ns, USD, mo.None[*alpacadecimal.Decimal]()), "settled payment should book fiat remainder to wash in addition to credits")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-2), s.MustWashBalance(ns, USD, mo.Some(&zeroCostBasis)), "settled payment should leave zero-cost-basis wash at credited portion only")
		s.AssertDecimalEqual(startLedger.Earnings, s.MustEarningsBalance(ns, USD), "settled payment should not change earnings")
		expectedCreditedFlatFeeAmount := float64(2)      // 2 = credited slice remains attributed after payment settlement.
		expectedInvoiceBackedFlatFeeAmount := float64(3) // 3 = invoice-backed slice remains attributed after payment settlement.
		s.requireCustomerReceivableSourceSpendBalanceBuckets(cust.GetID(), ledger.RouteFilter{
			Currency:                       currencies.NewCurrencyReference(USD),
			TransactionAuthorizationStatus: lo.ToPtr(ledger.TransactionAuthorizationStatusOpen),
		}, map[string]float64{})
		s.requireCustomerReceivableSourceSpendBalanceBuckets(cust.GetID(), ledger.RouteFilter{
			Currency:                       currencies.NewCurrencyReference(USD),
			TransactionAuthorizationStatus: lo.ToPtr(ledger.TransactionAuthorizationStatusAuthorized),
		}, map[string]float64{})
		s.requireCustomerAccruedSourceSpendBalanceBuckets(cust.GetID(), ledger.RouteFilter{
			Currency: currencies.NewCurrencyReference(USD),
		}, map[string]float64{
			sourceSpendChargeBucketKey(&sourceChargeID, &flatFeeChargeID.ID): expectedCreditedFlatFeeAmount,
			sourceSpendChargeBucketKey(nil, &flatFeeChargeID.ID):             expectedInvoiceBackedFlatFeeAmount,
		})
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceDirectPaidTriggerAuthorizesAndSettlesPayment() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-direct-paid")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime())
	defer clock.UnFreeze()

	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.None[*alpacadecimal.Decimal](),
	}
	startLedger := s.CreateLedgerSnapshot(ledgerSnapshotInput)

	var (
		flatFeeChargeID meta.ChargeID
		invoice         billing.StandardInvoice
	)

	s.Run("given an unpaid credit-then-invoice flat fee invoice", func() {
		// given:
		// - a ledger-backed customer has no credits
		// when:
		// - a 5 USD flat fee charge is invoiced and approved
		// then:
		// - the invoice waits for payment processing
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(5),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-direct-paid",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-direct-paid",
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()

		clock.FreezeTime(servicePeriod.From)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)

		invoice, err = s.BillingService.ApproveInvoice(ctx, invoices[0].GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)

		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal]()), "approved invoice should accrue full line amount")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-5), s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "approved invoice should create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "payment should not be authorized yet")
		s.AssertDecimalEqual(startLedger.Wash, s.MustWashBalance(ns, USD, mo.None[*alpacadecimal.Decimal]()), "payment should not be settled yet")
	})

	s.Run("when the payment app reports paid directly", func() {
		// given:
		// - the invoice is payment-processing pending and payment has not been separately authorized
		// when:
		// - the payment app reports paid
		// then:
		// - authorization and settlement are both recorded and the charge becomes final
		var err error
		invoice, err = s.CustomInvoicingService.HandlePaymentTrigger(ctx, appcustominvoicing.HandlePaymentTriggerInput{
			InvoiceID: invoice.GetInvoiceID(),
			Trigger:   billing.TriggerPaid,
		})
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaid, invoice.Status)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Require().NotNil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Require().NotNil(charge.Realizations.CurrentRun.Payment)
		s.Equal(payment.StatusSettled, charge.Realizations.CurrentRun.Payment.Status)
		s.NotNil(charge.Realizations.CurrentRun.Payment.Authorized)
		s.NotNil(charge.Realizations.CurrentRun.Payment.Settled)

		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal]()), "settled invoice should keep accrued amount")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "direct paid trigger should clear open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "direct paid trigger should settle authorized receivable")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-5), s.MustWashBalance(ns, USD, mo.None[*alpacadecimal.Decimal]()), "direct paid trigger should book payment to wash")
		s.AssertDecimalEqual(startLedger.Earnings, s.MustEarningsBalance(ns, USD), "direct paid trigger should not change earnings")
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceFullyCreditedPaymentCallbacksSkipPaymentBooking() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-no-fiat-payment-callback")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		flatFeeChargeID meta.ChargeID
		invoice         billing.StandardInvoice
		lineID          billing.LineID
		approvedLedger  LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given a fully credited immutable flat fee invoice", func() {
		// given:
		// - a ledger-backed customer has enough promotional credits to cover the flat fee
		// when:
		// - the invoice is collected and approved
		// then:
		// - the run is no-fiat, final, and has no invoice accrued usage or payment record
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(5),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(5),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-no-fiat-payment-callback",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-no-fiat-payment-callback",
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()

		clock.FreezeTime(servicePeriod.From)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		s.Require().Len(invoices[0].Lines.OrEmpty(), 1)
		lineID = invoices[0].Lines.OrEmpty()[0].GetLineID()

		invoice, err = s.BillingService.ApproveInvoice(ctx, invoices[0].GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.True(charge.Realizations.CurrentRun.NoFiatTransactionRequired)
		s.Nil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Nil(charge.Realizations.CurrentRun.Payment)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))

		approvedLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.Zero, approvedLedger.FBO, "approved fully credited invoice should consume credits")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), approvedLedger.Accrued, "approved fully credited invoice should keep accrued credit booking")
		s.AssertDecimalEqual(alpacadecimal.Zero, approvedLedger.OpenReceivable, "fully credited invoice should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, approvedLedger.AuthorizedReceivable, "fully credited invoice should not create authorized receivable")
	})

	s.Run("when payment callbacks arrive for the fully credited invoice", func() {
		// given:
		// - the invoice total is zero after credits and the charge run is already final
		// when:
		// - the payment app reports the invoice as paid
		// then:
		// - no flat-fee payment record or fiat ledger booking is created
		var err error
		invoice, err = s.CustomInvoicingService.HandlePaymentTrigger(ctx, appcustominvoicing.HandlePaymentTriggerInput{
			InvoiceID: invoice.GetInvoiceID(),
			Trigger:   billing.TriggerPaid,
		})
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaid, invoice.Status)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.True(charge.Realizations.CurrentRun.NoFiatTransactionRequired)
		s.Nil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Nil(charge.Realizations.CurrentRun.Payment)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, approvedLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceZeroAmountFinalizesWithoutInvoiceAccrual() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-zero")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		flatFeeChargeID meta.ChargeID
		startLedger     LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.None[*alpacadecimal.Decimal](),
	}

	s.Run("given a zero flat fee amount", func() {
		// given:
		// - a ledger-backed customer has no credits
		// when:
		// - a zero USD flat fee is created
		// then:
		// - the persisted amount is zero, no gathering line exists, and no ledger booking exists
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.Zero,
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-zero",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-zero",
					ProRating: productcatalog.ProRatingConfig{
						Enabled: true,
						Mode:    productcatalog.ProRatingModeProratePrices,
					},
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()
		s.AssertDecimalEqual(alpacadecimal.Zero, flatFeeCharge.State.AmountAfterProration, "zero flat fee amount should stay zero")
		s.Empty(s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false))

		startLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.Zero, startLedger.FBO, "zero charge should not allocate credits")
		s.AssertDecimalEqual(alpacadecimal.Zero, startLedger.Accrued, "zero charge should not accrue usage")
		s.AssertDecimalEqual(alpacadecimal.Zero, startLedger.OpenReceivable, "zero charge should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, startLedger.AuthorizedReceivable, "zero charge should not create authorized receivable")
	})

	s.Run("when charges advance at the service period start", func() {
		// given:
		// - the flat fee amount is zero and has no gathering line
		// when:
		// - charge advancement runs at service period start
		// then:
		// - the charge reaches final without a realization run or invoice accrual
		clock.FreezeTime(servicePeriod.From)
		advancedCharges, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{
			Customer: cust.GetID(),
		})
		s.NoError(err)
		s.Len(advancedCharges, 1)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Nil(charge.State.AdvanceAfter)
		s.Nil(charge.Realizations.CurrentRun)
		s.Empty(s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false))
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when billing tries to invoice the zero charge", func() {
		// given:
		// - the zero charge is already final
		// when:
		// - billing tries to collect pending lines
		// then:
		// - no invoice is created
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.ErrorIs(err, billing.ErrInvoiceCreateNoLines)
		s.Len(invoices, 0)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Nil(charge.Realizations.CurrentRun)
		s.Empty(s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false))
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceShrinkToZeroThenExtendToNonZero() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-shrink-zero-extend")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	shrunkServicePeriodTo := servicePeriod.From.Add(time.Second)
	creditCostBasis := alpacadecimal.NewFromFloat(0.75)

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		flatFeeChargeID     meta.ChargeID
		invoice             billing.StandardInvoice
		lineID              billing.LineID
		ledgerSnapshotInput = LedgerSnapshotInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Currency:  USD,
			CostBasis: mo.Some(&creditCostBasis),
		}
		startLedger LedgerSnapshot
	)

	s.Run("given a non-zero flat fee with a pending gathering line", func() {
		// given:
		// - a ledger-backed customer buys externally settled 0.75 cost-basis credits
		// when:
		// - a non-zero credit-then-invoice flat fee is created for a future service period
		// then:
		// - the charge is created and billing has one active gathering line
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateCreditPurchaseIntent(CreateCreditPurchaseIntentInput{
					Customer: cust.GetID(),
					Currency: USD,
					Amount:   alpacadecimal.NewFromInt(1),
					ServicePeriod: timeutil.ClosedPeriod{
						From: setupAt,
						To:   setupAt,
					},
					Settlement: creditpurchase.NewSettlement(creditpurchase.ExternalSettlement{
						InitialStatus: creditpurchase.SettledInitialPaymentSettlementStatus,
					}),
					CostBasis: newFiatCreditPurchaseCostBasis(creditCostBasis),
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)
		s.Equal(meta.ChargeTypeCreditPurchase, res[0].Type())
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(1), s.MustCustomerFBOBalance(cust.GetID(), USD, mo.Some(&creditCostBasis)), "external settled credits should be available before invoicing")

		startLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)

		res, err = s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(1),
						PaymentTerm: productcatalog.InArrearsPaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-shrink-zero-extend",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-shrink-zero-extend",
					ProRating: productcatalog.ProRatingConfig{
						Enabled: true,
						Mode:    productcatalog.ProRatingModeProratePrices,
					},
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()
		s.Equal(flatfee.StatusCreated, flatFeeCharge.Status)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(1), flatFeeCharge.State.AmountAfterProration, "initial amount should be non-zero")

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, flatFeeChargeID.ID)
		flatPrice, err := activeLine.Price.AsFlat()
		s.NoError(err)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(1), flatPrice.Amount, "initial gathering line should carry the non-zero amount")
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when the pending line is collected into a mutable draft invoice", func() {
		// given:
		// - the customer has enough settled 0.75 cost-basis credits to cover the flat fee
		// when:
		// - billing creates a mutable standard invoice from the pending gathering line
		// then:
		// - credits are allocated to the draft line, making the later shrink correction visible
		clock.FreezeTime(servicePeriod.To)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
		s.Require().Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       1,
			CreditsTotal: 1,
			Total:        0,
		}, line.Totals)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveRealizationProcessing)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		s.Require().Len(charge.Realizations.CurrentRun.CreditRealizations, 1)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(1), charge.Realizations.CurrentRun.CreditRealizations.Sum(), "draft line should consume the external credits")
		s.Nil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Nil(charge.Realizations.CurrentRun.Payment)
		s.False(charge.Realizations.CurrentRun.Immutable)

		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerFBOBalance(cust.GetID(), USD, mo.Some(&creditCostBasis)), "draft line should consume FBO")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(1), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.Some(&creditCostBasis)), "draft line should accrue credited usage")
	})

	s.Run("when the charge is shrunk to a zero amount", func() {
		// given:
		// - the non-zero charge is represented by a mutable standard invoice line with credited usage
		// when:
		// - the service period is shrunk enough that USD precision rounds the amount to zero
		// then:
		// - the charge reaches final and the mutable standard line cleanup corrects credited usage
		patch, err := meta.NewPatchShrink(meta.NewPatchShrinkInput{
			ChangeSource:           billing.ChangeSourceSystem,
			NewServicePeriodTo:     shrunkServicePeriodTo,
			NewFullServicePeriodTo: servicePeriod.To,
			NewBillingPeriodTo:     shrunkServicePeriodTo,
			NewInvoiceAt:           shrunkServicePeriodTo,
		})
		s.NoError(err)
		s.NoError(s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
			CustomerID: cust.GetID(),
			PatchesByChargeID: map[string]charges.Patch{
				flatFeeChargeID.ID: patch,
			},
		}))

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.AssertDecimalEqual(alpacadecimal.Zero, charge.State.AmountAfterProration, "shrunk amount should round to zero")
		s.Nil(charge.State.AdvanceAfter)
		s.Nil(charge.Realizations.CurrentRun)
		s.Empty(s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false))

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
				billing.InvoiceExpandDeletedLines,
			},
		})
		s.NoError(err)
		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		deletedLine := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(deletedLine)
		s.NotNil(deletedLine.DeletedAt)
		s.Zero(standardInvoice.Lines.NonDeletedLineCount())

		chargeWithRuns := s.mustGetFlatFeeChargeByIDWithExpands(flatFeeChargeID, meta.Expands{
			meta.ExpandRealizations,
		})
		s.Require().Len(chargeWithRuns.Realizations.PriorRuns, 1)
		s.NotNil(chargeWithRuns.Realizations.PriorRuns[0].DeletedAt)
		s.Len(chargeWithRuns.Realizations.PriorRuns[0].CreditRealizations, 2)
		s.AssertDecimalEqual(alpacadecimal.Zero, chargeWithRuns.Realizations.PriorRuns[0].CreditRealizations.Sum(), "deleted run should keep allocation and correction rows that net to zero")
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when the zero charge is extended back to a non-zero amount", func() {
		// given:
		// - the charge is final without a realization run because it has zero amount
		// when:
		// - the service period is extended back to the full non-zero period
		// then:
		// - the gathering line is restored and the charge continues to active
		patch, err := meta.NewPatchExtend(meta.NewPatchExtendInput{
			ChangeSource:           billing.ChangeSourceSystem,
			NewServicePeriodTo:     servicePeriod.To,
			NewFullServicePeriodTo: servicePeriod.To,
			NewBillingPeriodTo:     servicePeriod.To,
			NewInvoiceAt:           servicePeriod.To,
		})
		s.NoError(err)
		s.NoError(s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
			CustomerID: cust.GetID(),
			PatchesByChargeID: map[string]charges.Patch{
				flatFeeChargeID.ID: patch,
			},
		}))

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActive)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(1), charge.State.AmountAfterProration, "extended amount should become non-zero")
		s.Require().NotNil(charge.State.AdvanceAfter)
		s.True(servicePeriod.To.Equal(*charge.State.AdvanceAfter))
		s.Nil(charge.Realizations.CurrentRun)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, flatFeeChargeID.ID)
		s.Equal(servicePeriod, activeLine.ServicePeriod)
		s.Equal(servicePeriod.To, activeLine.InvoiceAt)
		flatPrice, err := activeLine.Price.AsFlat()
		s.NoError(err)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(1), flatPrice.Amount, "extended gathering line should carry the non-zero amount")
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when scheduled advancement runs after the completed extension", func() {
		// given:
		// - patch application has already advanced the restored charge to active
		// when:
		// - scheduled charge advancement runs at invoice_at
		// then:
		// - no further lifecycle transition is available until an invoice-line callback
		clock.FreezeTime(servicePeriod.To)
		advancedCharges, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{
			Customer: cust.GetID(),
		})
		s.NoError(err)
		s.Empty(advancedCharges)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActive)
		s.Require().NotNil(charge.State.AdvanceAfter)
		s.True(servicePeriod.To.Equal(*charge.State.AdvanceAfter))
		s.Nil(charge.Realizations.CurrentRun)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceDeleteImmutableInvoiceWithPaymentKeepsBookings() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-delete-immutable-payment")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime())
	defer clock.UnFreeze()

	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.None[*alpacadecimal.Decimal](),
	}

	var (
		flatFeeChargeID meta.ChargeID
		invoice         billing.StandardInvoice
		lineID          billing.LineID
		immutableLedger LedgerSnapshot
	)

	s.Run("given an immutable invoice with accrued usage and authorized payment", func() {
		// given:
		// - a ledger-backed customer has no credits
		// when:
		// - a flat fee invoice is approved and payment is authorized
		// then:
		// - the line is immutable and the current run has invoice usage plus authorized payment
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(5),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-delete-immutable-payment",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-delete-immutable-payment",
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()

		clock.FreezeTime(servicePeriod.From)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]
		s.Require().Len(invoice.Lines.OrEmpty(), 1)
		lineID = invoice.Lines.OrEmpty()[0].GetLineID()

		invoice, err = s.BillingService.ApproveInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)
		invoice, err = s.BillingService.PaymentAuthorized(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingAuthorized, invoice.Status)

		immutableLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.Zero, immutableLedger.FBO, "invoice without credits should not change FBO")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), immutableLedger.Accrued, "authorized immutable invoice should keep accrued booking")
		s.AssertDecimalEqual(alpacadecimal.Zero, immutableLedger.OpenReceivable, "payment authorization should clear open receivable")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-5), immutableLedger.AuthorizedReceivable, "payment authorization should move receivable to authorized")
		s.AssertDecimalEqual(alpacadecimal.Zero, immutableLedger.Wash, "authorized payment should not be settled to wash")
		s.AssertDecimalEqual(alpacadecimal.Zero, immutableLedger.Earnings, "authorized payment should not change earnings")

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveAwaitingPaymentSettlement)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Require().NotNil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Require().NotNil(charge.Realizations.CurrentRun.Payment)
		s.Equal(payment.StatusAuthorized, charge.Realizations.CurrentRun.Payment.Status)
	})

	s.Run("when the charge delete patch targets the immutable standard line", func() {
		// given:
		// - the invoice line is immutable and payment authorization is booked
		// when:
		// - the charge is deleted through the patch flow
		// then:
		// - the line remains active, billing records an immutable-line warning, and run bookings remain
		s.MustRefundCharge(ctx, cust.GetID(), flatFeeChargeID)

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		line := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(line)
		s.Nil(line.DeletedAt)
		s.Equal(1, standardInvoice.Lines.NonDeletedLineCount())
		s.Require().Len(standardInvoice.ValidationIssues, 1)
		s.Equal(billing.ImmutableInvoiceHandlingNotSupportedErrorCode, standardInvoice.ValidationIssues[0].Code)

		deletedCharge := s.mustGetFlatFeeChargeByIDWithExpands(flatFeeChargeID, meta.Expands{
			meta.ExpandRealizations,
		})
		s.Equal(flatfee.StatusDeleted, deletedCharge.Status)
		run, err := deletedCharge.Realizations.GetByLineID(lineID.ID)
		s.NoError(err)
		s.Require().NotNil(run)
		s.NotNil(run.AccruedUsage)
		s.Require().NotNil(run.Payment)
		s.Equal(payment.StatusAuthorized, run.Payment.Status)
	})

	s.Run("then immutable invoice delete keeps ledger bookings unchanged", func() {
		// given:
		// - the delete request only produced an immutable invoice warning
		// when:
		// - the ledger is inspected after delete
		// then:
		// - invoice accrual and payment authorization bookings are preserved
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, immutableLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceAsyncPaymentBooksDetachedRun() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-async-prior-payment")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	shrunkServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-01-16T00:00:00Z", time.UTC).AsTime()

	clock.FreezeTime(datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime())
	defer clock.UnFreeze()

	var (
		flatFeeChargeID meta.ChargeID
		invoice         billing.StandardInvoice
		lineID          billing.LineID
		runID           flatfee.RealizationRunID
	)

	s.Run("given an immutable invoice waiting for payment", func() {
		// given:
		// - a ledger-backed customer has no credits
		// when:
		// - a flat fee invoice is approved but payment has not arrived yet
		// then:
		// - the current run has accrued invoice usage and no payment
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(5),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-async-prior-payment",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-async-prior-payment",
					ProRating: productcatalog.ProRatingConfig{
						Enabled: true,
						Mode:    productcatalog.ProRatingModeProratePrices,
					},
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()

		clock.FreezeTime(servicePeriod.From)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]
		s.Require().Len(invoice.Lines.OrEmpty(), 1)
		lineID = invoice.Lines.OrEmpty()[0].GetLineID()

		invoice, err = s.BillingService.ApproveInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveAwaitingPaymentSettlement)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		runID = charge.Realizations.CurrentRun.ID
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		s.Require().NotNil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Nil(charge.Realizations.CurrentRun.Payment)

		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal]()), "approved invoice should accrue usage")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-5), s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "approved invoice should create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "payment should not be authorized yet")
	})

	s.Run("when shrink detaches the immutable run before payment arrives", func() {
		// given:
		// - the current run is backed by an immutable invoice line
		// when:
		// - the charge is shrunk to a smaller amount
		// then:
		// - the old run remains current and no replacement gathering line is created
		patch, err := meta.NewPatchShrink(meta.NewPatchShrinkInput{
			ChangeSource:           billing.ChangeSourceSystem,
			NewServicePeriodTo:     shrunkServicePeriodTo,
			NewFullServicePeriodTo: servicePeriod.To,
			NewBillingPeriodTo:     shrunkServicePeriodTo,
			NewInvoiceAt:           servicePeriod.From,
		})
		s.NoError(err)
		s.NoError(s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
			CustomerID: cust.GetID(),
			PatchesByChargeID: map[string]charges.Patch{
				flatFeeChargeID.ID: patch,
			},
		}))

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveAwaitingPaymentSettlement)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Equal(runID, charge.Realizations.CurrentRun.ID)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		s.Equal(flatfee.RealizationRunTypeInvalidDueToUnsupportedCreditNote, charge.Realizations.CurrentRun.Type)
		run, err := charge.Realizations.GetByLineID(lineID.ID)
		s.NoError(err)
		s.Equal(runID, run.ID)
		s.Require().NotNil(run.AccruedUsage)
		s.Nil(run.Payment)
		s.Empty(s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false))
	})

	s.Run("when billing looks for replacement lines", func() {
		// given:
		// - the current invoice line could not be corrected with a credit note
		// when:
		// - billing collects pending lines
		// then:
		// - no replacement invoice is created
		clock.FreezeTime(servicePeriod.From)
		replacementInvoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.ErrorIs(err, billing.ErrInvoiceCreateNoLines)
		s.Len(replacementInvoices, 0)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveAwaitingPaymentSettlement)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		run, err := charge.Realizations.GetByLineID(lineID.ID)
		s.NoError(err)
		s.Equal(runID, run.ID)
		s.Nil(run.Payment)
	})

	s.Run("when payment is authorized and settled for the detached invoice line", func() {
		// given:
		// - the invoice could not be corrected, but still needs its payment lifecycle completed
		// when:
		// - payment authorization and settlement callbacks arrive
		// then:
		// - payment is booked on the current run and the charge reaches final
		var err error
		invoice, err = s.BillingService.PaymentAuthorized(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingAuthorized, invoice.Status)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveAwaitingPaymentSettlement)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		run, err := charge.Realizations.GetByLineID(lineID.ID)
		s.NoError(err)
		s.Require().NotNil(run.Payment)
		s.Equal(payment.StatusAuthorized, run.Payment.Status)
		s.NotNil(run.Payment.Authorized)
		s.Nil(run.Payment.Settled)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "authorization should clear open receivable")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-5), s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "authorization should move receivable to authorized")

		invoice, err = s.CustomInvoicingService.HandlePaymentTrigger(ctx, appcustominvoicing.HandlePaymentTriggerInput{
			InvoiceID: invoice.GetInvoiceID(),
			Trigger:   billing.TriggerPaid,
		})
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaid, invoice.Status)

		charge = s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		run, err = charge.Realizations.GetByLineID(lineID.ID)
		s.NoError(err)
		s.Require().NotNil(run.Payment)
		s.Equal(payment.StatusSettled, run.Payment.Status)
		s.NotNil(run.Payment.Authorized)
		s.NotNil(run.Payment.Settled)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "settlement should keep open receivable cleared")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "settlement should clear authorized receivable")
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceInArrearsActivatesAndInvoicesAtInvoiceAt() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-in-arrears")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.None[*alpacadecimal.Decimal](),
	}
	startLedger := s.CreateLedgerSnapshot(ledgerSnapshotInput)

	var flatFeeChargeID meta.ChargeID

	s.Run("given an in-arrears flat fee charge", func() {
		// given:
		// - a future service period flat fee uses in-arrears payment term
		// when:
		// - the charge is created
		// then:
		// - it starts as created and the pending gathering line invoices at service period end
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(5),
						PaymentTerm: productcatalog.InArrearsPaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-in-arrears",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-in-arrears",
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()
		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusCreated)

		gatheringLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, flatFeeChargeID.ID)
		s.Equal(servicePeriod.To, gatheringLine.InvoiceAt)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when charges advance before the service period starts", func() {
		// given:
		// - the service period has not started
		// when:
		// - charges are advanced
		// then:
		// - the flat fee remains created
		clock.FreezeTime(servicePeriod.From.Add(-time.Second))
		advancedCharges, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{
			Customer: cust.GetID(),
		})
		s.NoError(err)
		s.Empty(advancedCharges)
		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusCreated)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when the service period starts", func() {
		// given:
		// - the clock is at service period start
		// when:
		// - charges are advanced
		// then:
		// - the flat fee remains created because invoice_at is at service period end
		clock.FreezeTime(servicePeriod.From)
		advancedCharges, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{
			Customer: cust.GetID(),
		})
		s.NoError(err)
		s.Empty(advancedCharges)
		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusCreated)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when billing tries to invoice at service period start", func() {
		// given:
		// - the in-arrears line is not due until service period end
		// when:
		// - billing invoices pending lines at service period start
		// then:
		// - no invoice is produced
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.Error(err)
		s.Empty(invoices)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when billing invoices at invoice_at", func() {
		// given:
		// - the clock is at service period end
		// when:
		// - charges advance and billing invoices pending lines
		// then:
		// - the in-arrears flat fee is collected into a standard invoice
		clock.FreezeTime(servicePeriod.To)
		advancedCharges, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{
			Customer: cust.GetID(),
		})
		s.NoError(err)
		s.Len(advancedCharges, 1)
		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusActive)

		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoices[0].Status)
		s.Require().Len(invoices[0].Lines.OrEmpty(), 1)
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount: 5,
			Total:  5,
		}, invoices[0].Lines.OrEmpty()[0].Totals)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceDueAtCreateBooksCreditsOnlyWhenInvoiced() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-due-at-create")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	grantedAt := servicePeriod.From.Add(-24 * time.Hour)
	createdAt := servicePeriod.From.Add(time.Hour)

	clock.FreezeTime(grantedAt)
	defer clock.UnFreeze()

	s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Amount:    alpacadecimal.NewFromInt(30),
		At:        grantedAt,
		CostBasis: alpacadecimal.Zero,
	})

	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.None[*alpacadecimal.Decimal](),
	}
	startLedger := s.CreateLedgerSnapshot(ledgerSnapshotInput)
	s.AssertDecimalEqual(alpacadecimal.NewFromInt(30), startLedger.FBO, "granted credits")

	clock.FreezeTime(createdAt)

	var flatFeeChargeID meta.ChargeID
	s.Run("given a flat fee charge created with invoice_at already due", func() {
		// given:
		// - the customer holds 30 promotional credits and the service period has started
		// when:
		// - an in-advance credit-then-invoice flat fee is created
		// then:
		// - the charge is scheduled for the advance job, its gathering line is not invoiced yet and the ledger is untouched
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(100),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-due-at-create",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-due-at-create",
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()
		s.Equal(flatfee.StatusCreated, flatFeeCharge.Status)
		s.Require().NotNil(flatFeeCharge.State.AdvanceAfter)
		s.Equal(servicePeriod.From, *flatFeeCharge.State.AdvanceAfter)

		gatheringLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, flatFeeChargeID.ID)
		s.Equal(servicePeriod.From, gatheringLine.InvoiceAt)

		invoices, err := s.BillingService.ListInvoices(ctx, billing.ListInvoicesInput{
			Namespace:  ns,
			CustomerID: &filter.FilterULID{FilterString: filter.FilterString{Eq: &cust.ID}},
			Statuses:   []string{"draft"},
		})
		s.NoError(err)
		s.Empty(invoices.Items)

		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when the advance job activates the charge", func() {
		// given:
		// - the created charge is due for advancement
		// when:
		// - the advance job runs for the customer
		// then:
		// - the charge is active, still has no standard invoice and the ledger is untouched
		advancedCharges, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{
			Customer: cust.GetID(),
		})
		s.NoError(err)
		s.Require().Len(advancedCharges, 1)
		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusActive)

		s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, flatFeeChargeID.ID)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when billing invoices the pending line", func() {
		// given:
		// - the active charge has a due gathering line and no standard invoice
		// when:
		// - billing collects the pending lines
		// then:
		// - the invoice line is credited with the 30 promotional credits and the ledger books that allocation
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(createdAt),
		})
		s.NoError(err)
		s.Require().Len(invoices, 1)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoices[0].Status)
		s.Require().Len(invoices[0].Lines.OrEmpty(), 1)
		line := invoices[0].Lines.OrEmpty()[0]
		s.Equal(flatFeeChargeID.ID, lo.FromPtr(line.ChargeID))
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       100,
			CreditsTotal: 30,
			Total:        70,
		}, line.Totals)
		s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveRealizationProcessing)

		expected := startLedger
		expected.FBO = startLedger.FBO.Sub(alpacadecimal.NewFromInt(30))
		expected.Accrued = startLedger.Accrued.Add(alpacadecimal.NewFromInt(30))
		s.AssertLedgerSnapshotEqual(expected, s.CreateLedgerSnapshot(ledgerSnapshotInput))
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceDeleteActiveChargeBeforeStandardInvoiceDeletesGatheringLine() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-delete-active")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.None[*alpacadecimal.Decimal](),
	}
	startLedger := s.CreateLedgerSnapshot(ledgerSnapshotInput)

	var flatFeeChargeID meta.ChargeID

	s.Run("given an active flat fee charge before standard invoice creation", func() {
		// given:
		// - an in-arrears flat fee has a pending gathering line
		// when:
		// - invoice_at arrives and charges advance
		// then:
		// - the charge becomes active but no standard invoice exists yet
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(5),
						PaymentTerm: productcatalog.InArrearsPaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-delete-active",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-delete-active",
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()

		clock.FreezeTime(servicePeriod.To)
		_, err = s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{
			Customer: cust.GetID(),
		})
		s.NoError(err)
		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusActive)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when the active charge is deleted before standard invoice creation", func() {
		// given:
		// - the only billing artifact is still the gathering line
		// when:
		// - the charge is deleted through the patch flow
		// then:
		// - the gathering line is soft-deleted and no ledger bookings are created
		s.MustRefundCharge(ctx, cust.GetID(), flatFeeChargeID)

		activeLines := s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false)
		s.Empty(activeLines)

		allLines := s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, true)
		s.Len(allLines, 1)
		s.Equal(flatFeeChargeID.ID, lo.FromPtr(allLines[0].ChargeID))
		s.NotNil(allLines[0].DeletedAt)
		s.RequireChargeStatus(flatFeeChargeID, flatfee.StatusDeleted)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceShrinkExtendPatchReplacesPendingGatheringLineWithProratedAmount() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-shrink-extend-gathering")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-03-01T00:00:00Z", time.UTC).AsTime(),
	}
	shrunkServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime()
	extendedServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-04-01T00:00:00Z", time.UTC).AsTime()
	extendedInvoiceAt := datetime.MustParseTimeInLocation(t, "2025-12-15T00:00:00Z", time.UTC).AsTime()

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		flatFeeChargeID     meta.ChargeID
		firstGatheringLine  string
		ledgerSnapshotInput = LedgerSnapshotInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Currency:  USD,
			CostBasis: mo.None[*alpacadecimal.Decimal](),
		}
		startLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
	)

	s.Run("given a credit-then-invoice flat fee charge with a pending gathering line", func() {
		// given:
		// - a ledger-backed customer has no credit allocations or invoice bookings
		// when:
		// - a prorated credit-then-invoice flat fee charge is created for a future service period
		// then:
		// - billing has one active gathering line for the charge and the ledger remains unchanged
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(120),
						PaymentTerm: productcatalog.InArrearsPaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-shrink-extend-gathering",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-shrink-extend-gathering",
					ProRating: productcatalog.ProRatingConfig{
						Enabled: true,
						Mode:    productcatalog.ProRatingModeProratePrices,
					},
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()
		s.Equal(alpacadecimal.NewFromInt(120), flatFeeCharge.State.AmountAfterProration)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, flatFeeChargeID.ID)
		firstGatheringLine = activeLine.ID
		s.Equal(servicePeriod, activeLine.ServicePeriod)
		s.Equal(servicePeriod.To, activeLine.InvoiceAt)
		flatPrice, err := activeLine.Price.AsFlat()
		s.NoError(err)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(120), flatPrice.Amount, "full period flat fee amount should be preserved")
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when the charge is shrunk before collection", func() {
		// given:
		// - the charge is still represented only by a pending gathering line
		// when:
		// - the charge is shrunk to half of the original service period
		// then:
		// - the pending gathering line is updated in place with a prorated half amount
		patch, err := meta.NewPatchShrink(meta.NewPatchShrinkInput{
			ChangeSource:           billing.ChangeSourceSystem,
			NewServicePeriodTo:     shrunkServicePeriodTo,
			NewFullServicePeriodTo: servicePeriod.To,
			NewBillingPeriodTo:     shrunkServicePeriodTo,
			NewInvoiceAt:           shrunkServicePeriodTo,
		})
		s.NoError(err)
		s.NoError(s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
			CustomerID: cust.GetID(),
			PatchesByChargeID: map[string]charges.Patch{
				flatFeeChargeID.ID: patch,
			},
		}))

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusCreated)
		s.Equal(shrunkServicePeriodTo, charge.Intent.GetEffectiveServicePeriod().To)
		s.Require().NotNil(charge.State.AdvanceAfter)
		s.True(shrunkServicePeriodTo.Equal(*charge.State.AdvanceAfter))
		shrunkAmount, err := alpacadecimal.NewFromString("63.05")
		s.NoError(err)
		s.AssertDecimalEqual(shrunkAmount, charge.State.AmountAfterProration, "charge state amount should be prorated for the shrunk period")

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, flatFeeChargeID.ID)
		s.Equal(firstGatheringLine, activeLine.ID)
		s.Equal(servicePeriod.From, activeLine.ServicePeriod.From)
		s.Equal(shrunkServicePeriodTo, activeLine.ServicePeriod.To)
		s.Equal(shrunkServicePeriodTo, activeLine.InvoiceAt)
		flatPrice, err := activeLine.Price.AsFlat()
		s.NoError(err)
		s.AssertDecimalEqual(shrunkAmount, flatPrice.Amount, "shrunk gathering line should carry the prorated amount")
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when the charge is extended before collection", func() {
		// given:
		// - the charge is still represented only by a pending gathering line
		// when:
		// - the charge is extended beyond the original full service period
		// then:
		// - the pending gathering line is replaced and capped at the full flat fee amount
		s.mustExtendChargeWithInvoiceAt(ctx, cust.GetID(), flatFeeChargeID, extendedServicePeriodTo, extendedInvoiceAt)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusCreated)
		s.Equal(extendedServicePeriodTo, charge.Intent.GetEffectiveServicePeriod().To)
		s.Require().NotNil(charge.State.AdvanceAfter)
		s.True(extendedInvoiceAt.Equal(*charge.State.AdvanceAfter))
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(120), charge.State.AmountAfterProration, "extension past full period should not exceed the full flat fee amount")

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, flatFeeChargeID.ID)
		s.Equal(servicePeriod.From, activeLine.ServicePeriod.From)
		s.Equal(extendedServicePeriodTo, activeLine.ServicePeriod.To)
		s.Equal(extendedInvoiceAt, activeLine.InvoiceAt)
		flatPrice, err := activeLine.Price.AsFlat()
		s.NoError(err)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(120), flatPrice.Amount, "extended gathering line should carry the capped full amount")
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceShrinkPatchUpdatesMutableStandardLineInPlace() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-shrink-mutable-standard")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	shrunkServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-01-16T00:00:00Z", time.UTC).AsTime()

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		flatFeeChargeID meta.ChargeID
		invoice         billing.StandardInvoice
		lineID          billing.LineID
		runID           flatfee.RealizationRunID
	)

	s.Run("given a mutable standard invoice line", func() {
		// given:
		// - a credit-then-invoice flat fee charge has no credits or invoice accrual
		// when:
		// - billing collects the pending line into a draft invoice
		// then:
		// - the current run is mutable and attached to the draft standard line
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(31),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-shrink-mutable-standard",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-shrink-mutable-standard",
					ProRating: productcatalog.ProRatingConfig{
						Enabled: true,
						Mode:    productcatalog.ProRatingModeProratePrices,
					},
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()

		clock.FreezeTime(servicePeriod.From)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]
		s.Require().Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.Equal(servicePeriod, line.Period)
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount: 31,
			Total:  31,
		}, line.Totals)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveRealizationProcessing)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		runID = charge.Realizations.CurrentRun.ID
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		s.False(charge.Realizations.CurrentRun.Immutable)
		s.Nil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Nil(charge.Realizations.CurrentRun.Payment)
	})

	s.Run("when the charge is shrunk while the standard line is still mutable", func() {
		// given:
		// - the current run is backed by a mutable draft standard line
		// when:
		// - the charge is shrunk to an earlier service-period end
		// then:
		// - the invoice updater updates the same standard line in place
		patch, err := meta.NewPatchShrink(meta.NewPatchShrinkInput{
			ChangeSource:           billing.ChangeSourceSystem,
			NewServicePeriodTo:     shrunkServicePeriodTo,
			NewFullServicePeriodTo: servicePeriod.To,
			NewBillingPeriodTo:     shrunkServicePeriodTo,
			NewInvoiceAt:           servicePeriod.From,
		})
		s.NoError(err)
		s.NoError(s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
			CustomerID: cust.GetID(),
			PatchesByChargeID: map[string]charges.Patch{
				flatFeeChargeID.ID: patch,
			},
		}))

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
				billing.InvoiceExpandDeletedLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		s.Len(standardInvoice.Lines.OrEmpty(), 1)

		line := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(line)
		s.Nil(line.DeletedAt)
		s.Equal(servicePeriod.From, line.Period.From)
		s.Equal(shrunkServicePeriodTo, line.Period.To)
		s.Equal(servicePeriod.From, line.InvoiceAt)
		flatPrice, err := line.UsageBased.Price.AsFlat()
		s.NoError(err)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusActiveRealizationProcessing)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Equal(runID, charge.Realizations.CurrentRun.ID)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		s.False(charge.Realizations.CurrentRun.Immutable)
		s.Nil(charge.Realizations.CurrentRun.AccruedUsage)
		s.Nil(charge.Realizations.CurrentRun.Payment)
		s.AssertDecimalEqual(charge.State.AmountAfterProration, flatPrice.Amount, "mutable standard line amount should match charge state")
		s.Empty(s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false))
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceShrinkPatchCorrectsCreditsOnMutableLine() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-cti-shrink-mutable-with-credits")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	shrunkTo := datetime.MustParseTimeInLocation(t, "2026-01-16T00:00:00Z", time.UTC).AsTime()
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		chargeID            meta.ChargeID
		invoice             billing.StandardInvoice
		lineID              billing.LineID
		runID               flatfee.RealizationRunID
		ledgerSnapshotInput = LedgerSnapshotInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Currency:  USD,
			CostBasis: mo.Some(&zeroCostBasis),
		}
	)

	s.Run("given a mutable standard line with full credit allocation", func() {
		// given:
		// - promotional credits can fully cover the original flat fee
		// when:
		// - billing collects the pending flat fee into a mutable draft invoice
		// then:
		// - the run has credit allocations larger than the later shrunk amount
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(50),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(31),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-cti-shrink-mutable-credits",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-cti-shrink-mutable-credits",
					ProRating: productcatalog.ProRatingConfig{
						Enabled: true,
						Mode:    productcatalog.ProRatingModeProratePrices,
					},
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		ff, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		chargeID = ff.GetChargeID()

		clock.FreezeTime(servicePeriod.From)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]
		s.Require().Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       31,
			CreditsTotal: 31,
			Total:        0,
		}, line.Totals)
		ledgerSnapshot := s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(19), ledgerSnapshot.FBO, "unused credits should remain after the original allocation")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(31), ledgerSnapshot.Accrued, "original credit allocation should be accrued")
		s.AssertDecimalEqual(alpacadecimal.Zero, ledgerSnapshot.OpenReceivable, "fully credited invoice should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, ledgerSnapshot.AuthorizedReceivable, "fully credited invoice should not create authorized receivable")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-50), ledgerSnapshot.Wash, "draft invoice should not change the funded wash balance")
		s.AssertDecimalEqual(alpacadecimal.Zero, ledgerSnapshot.Earnings, "draft invoice should not recognize earnings")

		charge := s.RequireFlatFeeChargeStatus(chargeID, flatfee.StatusActiveRealizationProcessing)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		runID = charge.Realizations.CurrentRun.ID
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		s.False(charge.Realizations.CurrentRun.Immutable)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(31), charge.Realizations.CurrentRun.CreditRealizations.Sum(), "line should be fully credit-allocated")
	})

	s.Run("when the charge is shrunk and credit allocation exceeds the new amount", func() {
		// given:
		// - the current mutable run has 31 USD of credit allocations
		// when:
		// - shrinking prorates the flat fee to 15 USD
		// then:
		// - ReconcileCredits corrects the allocation down to the new amount
		patch, err := meta.NewPatchShrink(meta.NewPatchShrinkInput{
			ChangeSource:           billing.ChangeSourceSystem,
			NewServicePeriodTo:     shrunkTo,
			NewFullServicePeriodTo: servicePeriod.To,
			NewBillingPeriodTo:     shrunkTo,
			NewInvoiceAt:           servicePeriod.From,
		})
		s.NoError(err)
		s.NoError(s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
			CustomerID: cust.GetID(),
			PatchesByChargeID: map[string]charges.Patch{
				chargeID.ID: patch,
			},
		}))

		charge := s.RequireFlatFeeChargeStatus(chargeID, flatfee.StatusActiveRealizationProcessing)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Equal(runID, charge.Realizations.CurrentRun.ID)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(15), charge.Realizations.CurrentRun.CreditRealizations.Sum(), "credits should be corrected down to shrunk amount")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(15), charge.State.AmountAfterProration, "charge amount should be prorated")

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
			},
		})
		s.NoError(err)
		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		line := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(line)
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       15,
			CreditsTotal: 15,
			Total:        0,
		}, line.Totals)
		ledgerSnapshot := s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(35), ledgerSnapshot.FBO, "credit correction should release the over-allocation")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(15), ledgerSnapshot.Accrued, "accrued credits should match the shrunk amount")
		s.AssertDecimalEqual(alpacadecimal.Zero, ledgerSnapshot.OpenReceivable, "fully credited shrunk invoice should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, ledgerSnapshot.AuthorizedReceivable, "fully credited shrunk invoice should not create authorized receivable")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(-50), ledgerSnapshot.Wash, "shrink correction should not change the funded wash balance")
		s.AssertDecimalEqual(alpacadecimal.Zero, ledgerSnapshot.Earnings, "draft invoice should not recognize earnings")
	})
}

func (s *CreditThenInvoiceTestSuite) TestFlatFeeCreditThenInvoiceImmutableShrinkExtendShrinkSkipsReplacementGatheringLines() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-flatfee-credit-then-invoice-immutable-shrink-extend-shrink")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	firstShrinkTo := datetime.MustParseTimeInLocation(t, "2026-01-16T00:00:00Z", time.UTC).AsTime()
	secondShrinkTo := datetime.MustParseTimeInLocation(t, "2026-01-20T00:00:00Z", time.UTC).AsTime()
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		flatFeeChargeID meta.ChargeID
		invoice         billing.StandardInvoice
		lineID          billing.LineID
		runID           flatfee.RealizationRunID
		immutableLedger LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given a fully credited immutable invoice", func() {
		// given:
		// - a ledger-backed customer has enough credits for the original flat fee
		// when:
		// - the invoice is approved
		// then:
		// - the invoice line is immutable and its run is current
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(31),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
						Amount:      alpacadecimal.NewFromInt(31),
						PaymentTerm: productcatalog.InAdvancePaymentTerm,
					}),
					Name:              "flatfee-credit-then-invoice-immutable-shrink-extend-shrink",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "flatfee-credit-then-invoice-immutable-shrink-extend-shrink",
					ProRating: productcatalog.ProRatingConfig{
						Enabled: true,
						Mode:    productcatalog.ProRatingModeProratePrices,
					},
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		flatFeeCharge, err := res[0].AsFlatFeeCharge()
		s.NoError(err)
		flatFeeChargeID = flatFeeCharge.GetChargeID()

		clock.FreezeTime(servicePeriod.From)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.From),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]
		s.Require().Len(invoice.Lines.OrEmpty(), 1)
		lineID = invoice.Lines.OrEmpty()[0].GetLineID()

		invoice, err = s.BillingService.ApproveInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		runID = charge.Realizations.CurrentRun.ID
		s.True(charge.Realizations.CurrentRun.Immutable)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		immutableLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
	})

	s.Run("when the immutable invoice is shrunk", func() {
		// given:
		// - the current run is backed by an immutable invoice line
		// when:
		// - the charge is shrunk to a smaller amount
		// then:
		// - the prior invoice remains, the run stays current, and no replacement gathering line is created
		patch, err := meta.NewPatchShrink(meta.NewPatchShrinkInput{
			ChangeSource:           billing.ChangeSourceSystem,
			NewServicePeriodTo:     firstShrinkTo,
			NewFullServicePeriodTo: servicePeriod.To,
			NewBillingPeriodTo:     firstShrinkTo,
			NewInvoiceAt:           servicePeriod.From,
		})
		s.NoError(err)
		s.NoError(s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
			CustomerID: cust.GetID(),
			PatchesByChargeID: map[string]charges.Patch{
				flatFeeChargeID.ID: patch,
			},
		}))

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
			},
		})
		s.NoError(err)
		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		line := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(line)
		s.Nil(line.DeletedAt)
		s.Require().Len(standardInvoice.ValidationIssues, 1)
		s.Equal(billing.ImmutableInvoiceHandlingNotSupportedErrorCode, standardInvoice.ValidationIssues[0].Code)

		charge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Require().NotNil(charge.Realizations.CurrentRun)
		s.Equal(runID, charge.Realizations.CurrentRun.ID)
		s.Equal(lineID.ID, lo.FromPtr(charge.Realizations.CurrentRun.LineID))
		s.Equal(flatfee.RealizationRunTypeInvalidDueToUnsupportedCreditNote, charge.Realizations.CurrentRun.Type)
		s.Equal(firstShrinkTo, charge.Intent.GetEffectiveServicePeriod().To)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(15), charge.State.AmountAfterProration, "amount after proration")
		run, err := charge.Realizations.GetByLineID(lineID.ID)
		s.NoError(err)
		s.Equal(runID, run.ID)
		s.True(run.Immutable)
		s.Empty(s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false))
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, immutableLedger)
	})

	s.Run("when the replacement gathering line is extended and shrunk again", func() {
		// given:
		// - the immutable invoice history could not be corrected with a credit note
		// when:
		// - the charge is extended back to the full period and then shrunk again
		// then:
		// - only the charge intent changes, while immutable ledger history stays unchanged
		extendPatch, err := meta.NewPatchExtend(meta.NewPatchExtendInput{
			ChangeSource:           billing.ChangeSourceSystem,
			NewServicePeriodTo:     servicePeriod.To,
			NewFullServicePeriodTo: servicePeriod.To,
			NewBillingPeriodTo:     servicePeriod.To,
			NewInvoiceAt:           servicePeriod.From,
		})
		s.NoError(err)
		s.NoError(s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
			CustomerID: cust.GetID(),
			PatchesByChargeID: map[string]charges.Patch{
				flatFeeChargeID.ID: extendPatch,
			},
		}))

		extendedCharge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Require().NotNil(extendedCharge.Realizations.CurrentRun)
		s.Equal(runID, extendedCharge.Realizations.CurrentRun.ID)
		s.Equal(servicePeriod, extendedCharge.Intent.GetEffectiveServicePeriod())
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(31), extendedCharge.State.AmountAfterProration, "extended amount after proration")
		s.Empty(s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false))

		shrinkPatch, err := meta.NewPatchShrink(meta.NewPatchShrinkInput{
			ChangeSource:           billing.ChangeSourceSystem,
			NewServicePeriodTo:     secondShrinkTo,
			NewFullServicePeriodTo: servicePeriod.To,
			NewBillingPeriodTo:     secondShrinkTo,
			NewInvoiceAt:           servicePeriod.From,
		})
		s.NoError(err)
		s.NoError(s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
			CustomerID: cust.GetID(),
			PatchesByChargeID: map[string]charges.Patch{
				flatFeeChargeID.ID: shrinkPatch,
			},
		}))

		shrunkCharge := s.RequireFlatFeeChargeStatus(flatFeeChargeID, flatfee.StatusFinal)
		s.Require().NotNil(shrunkCharge.Realizations.CurrentRun)
		s.Equal(runID, shrunkCharge.Realizations.CurrentRun.ID)
		s.Equal(secondShrinkTo, shrunkCharge.Intent.GetEffectiveServicePeriod().To)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(19), shrunkCharge.State.AmountAfterProration, "shrunk amount after proration")
		run, err := shrunkCharge.Realizations.GetByLineID(lineID.ID)
		s.NoError(err)
		s.Equal(runID, run.ID)
		s.Empty(s.mustGatheringLinesForCharge(ns, cust.ID, flatFeeChargeID.ID, false))
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, immutableLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceExtendPatchUpdatesPendingGatheringLine() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-extend-gathering")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	extendedServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-03-01T00:00:00Z", time.UTC).AsTime()
	extendedInvoiceAt := datetime.MustParseTimeInLocation(t, "2026-03-03T00:00:00Z", time.UTC).AsTime()

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID  meta.ChargeID
		gatheringLineID     string
		ledgerSnapshotInput = LedgerSnapshotInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Currency:  USD,
			CostBasis: mo.None[*alpacadecimal.Decimal](),
		}
		startLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
	)

	s.Run("given a credit-then-invoice usage charge with a pending gathering line", func() {
		// given:
		// - a ledger-backed customer has no credit allocations or invoice bookings
		// when:
		// - a credit-then-invoice usage charge is created for a future service period
		// then:
		// - billing has one active gathering line for the charge and the ledger remains unchanged
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-extend-gathering",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-extend-gathering",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusCreated)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		gatheringLineID = activeLine.ID
		s.Equal(servicePeriod, activeLine.ServicePeriod)
		s.Equal(servicePeriod.To, activeLine.InvoiceAt)

		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when the charge extend patch is applied before collection", func() {
		// given:
		// - the charge is still represented only by a pending gathering line
		// when:
		// - the charge is extended to the later service-period end
		// then:
		// - the same charge and gathering line are kept, with the gathering line extended in place
		s.mustExtendChargeWithInvoiceAt(ctx, cust.GetID(), usageBasedChargeID, extendedServicePeriodTo, extendedInvoiceAt)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusCreated)
		s.Equal(usageBasedChargeID.ID, charge.ID)
		s.Equal(extendedServicePeriodTo, charge.Intent.GetEffectiveServicePeriod().To)
		s.Equal(extendedServicePeriodTo, charge.Intent.GetEffectiveIntent().FullServicePeriod.To)
		s.Equal(extendedServicePeriodTo, charge.Intent.GetEffectiveIntent().BillingPeriod.To)
		s.Equal(extendedInvoiceAt, charge.Intent.GetEffectiveIntent().InvoiceAt)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		s.Equal(gatheringLineID, activeLine.ID)
		s.Equal(servicePeriod.From, activeLine.ServicePeriod.From)
		s.Equal(extendedServicePeriodTo, activeLine.ServicePeriod.To)
		s.Equal(extendedInvoiceAt, activeLine.InvoiceAt)
	})

	s.Run("then extending a gathering-line-only charge does not change ledger balances", func() {
		// given:
		// - gathering lines do not have credit allocations, invoice accrual, or payment bookings
		// when:
		// - the ledger is inspected after the extend patch
		// then:
		// - every ledger balance is still identical to the pre-extend snapshot
		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusCreated)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceShrinkPatchUpdatesPendingGatheringLine() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-shrink-gathering")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	shrunkServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-01-20T00:00:00Z", time.UTC).AsTime()

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID  meta.ChargeID
		gatheringLineID     string
		ledgerSnapshotInput = LedgerSnapshotInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Currency:  USD,
			CostBasis: mo.None[*alpacadecimal.Decimal](),
		}
		startLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
	)

	s.Run("given a credit-then-invoice usage charge with a pending gathering line", func() {
		// given:
		// - a ledger-backed customer has no credit allocations or invoice bookings
		// when:
		// - a credit-then-invoice usage charge is created for a future service period
		// then:
		// - billing has one active gathering line for the charge and the ledger remains unchanged
		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-shrink-gathering",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-shrink-gathering",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusCreated)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		gatheringLineID = activeLine.ID
		s.Equal(servicePeriod, activeLine.ServicePeriod)
		s.Equal(servicePeriod.To, activeLine.InvoiceAt)

		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})

	s.Run("when the charge shrink patch is applied before collection", func() {
		// given:
		// - the charge is still represented only by a pending gathering line
		// when:
		// - the charge is shrunk to the earlier service-period end
		// then:
		// - the same charge and gathering line are kept, with the gathering line shrunk in place
		s.mustShrinkCharge(ctx, cust.GetID(), usageBasedChargeID, shrunkServicePeriodTo)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusCreated)
		s.Equal(usageBasedChargeID.ID, charge.ID)
		s.Equal(shrunkServicePeriodTo, charge.Intent.GetEffectiveServicePeriod().To)
		s.Equal(shrunkServicePeriodTo, charge.Intent.GetEffectiveIntent().FullServicePeriod.To)
		s.Equal(shrunkServicePeriodTo, charge.Intent.GetEffectiveIntent().BillingPeriod.To)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		s.Equal(gatheringLineID, activeLine.ID)
		s.Equal(servicePeriod.From, activeLine.ServicePeriod.From)
		s.Equal(shrunkServicePeriodTo, activeLine.ServicePeriod.To)
		s.Equal(shrunkServicePeriodTo, activeLine.InvoiceAt)
	})

	s.Run("then shrinking a gathering-line-only charge does not change ledger balances", func() {
		// given:
		// - gathering lines do not have credit allocations, invoice accrual, or payment bookings
		// when:
		// - the ledger is inspected after the shrink patch
		// then:
		// - every ledger balance is still identical to the pre-shrink snapshot
		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusCreated)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceExtendPatchDeletesMutableStandardLineAndCorrectsCredits() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-extend-mutable-standard")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	extendedServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-03-01T00:00:00Z", time.UTC).AsTime()
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID meta.ChargeID
		invoice            billing.StandardInvoice
		lineID             billing.LineID
		runID              usagebased.RealizationRunID
		startLedger        LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given a mutable standard invoice line with credit allocations", func() {
		// given:
		// - a ledger-backed customer has enough promotional credits to cover usage
		// - usage is visible inside the original service period
		// when:
		// - the pending line is collected into a draft standard invoice
		// then:
		// - the current final run is backed by a mutable standard line with credit allocations only
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(5),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			5,
			datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		)

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-extend-mutable-standard",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-extend-mutable-standard",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		startLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), startLedger.FBO, "promotional credits should be available before invoicing")

		clock.FreezeTime(servicePeriod.To.Add(time.Second))
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]

		clock.FreezeTime(invoice.DefaultCollectionAtForStandardInvoice())
		invoice, err = s.BillingService.AdvanceInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
		s.Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 5,
			Total:        0,
		}, line.Totals)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationProcessing)
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		runID = currentRun.ID
		s.Equal(usagebased.RealizationRunTypeFinalRealization, currentRun.Type)
		s.Equal(lineID.ID, lo.FromPtr(currentRun.LineID))
		s.Equal(invoice.ID, lo.FromPtr(currentRun.InvoiceID))
		currentRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(currentRun)
		s.NoError(err)
		s.Equal(alpacadecimal.NewFromInt(5), currentRevenue.CreditsAllocated.Sum())
		s.Nil(currentRevenue.InvoiceUsage)
		s.Nil(currentRun.Payment)
	})

	s.Run("when the charge is extended while the final run is backed by a mutable line", func() {
		// given:
		// - the current final realization run is backed by a mutable standard invoice line
		// when:
		// - the charge is extended to a later service-period end
		// then:
		// - the mutable standard line is soft-deleted and the run is marked deleted
		s.mustExtendCharge(ctx, cust.GetID(), usageBasedChargeID, extendedServicePeriodTo)

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
				billing.InvoiceExpandDeletedLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		deletedLine := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(deletedLine)
		s.NotNil(deletedLine.DeletedAt)
		s.Zero(standardInvoice.Lines.NonDeletedLineCount())

		charge := s.mustGetUsageBasedChargeByIDWithExpands(usageBasedChargeID, meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDeletedRealizations,
		})
		run, err := charge.Realizations.GetByID(runID.ID)
		s.NoError(err)
		s.NotNil(run.DeletedAt)

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusActive)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		s.Equal(servicePeriod.From, activeLine.ServicePeriod.From)
		s.Equal(extendedServicePeriodTo, activeLine.ServicePeriod.To)
		s.Equal(extendedServicePeriodTo, activeLine.InvoiceAt)
	})

	s.Run("then the charge returns to active and only credit allocations are reversed", func() {
		// given:
		// - the deleted draft line had only credit allocations
		// when:
		// - the line-engine cleanup has completed
		// then:
		// - credits are returned to FBO, accrued is cleared, and the charge waits for the extended end
		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActive)
		s.Nil(charge.State.CurrentRealizationRunID)
		s.Require().NotNil(charge.State.AdvanceAfter)
		s.True(charge.State.AdvanceAfter.Equal(extendedServicePeriodTo), "advance after should match the extended service-period end")
		s.True(charge.Intent.GetEffectiveServicePeriod().To.Equal(extendedServicePeriodTo), "service-period end should match the extension")

		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should stay empty")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should stay empty")
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceShrinkPatchDeletesMutableStandardLineAndCorrectsCredits() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-shrink-mutable-standard")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	shrunkServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-01-20T00:00:00Z", time.UTC).AsTime()
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID meta.ChargeID
		invoice            billing.StandardInvoice
		lineID             billing.LineID
		runID              usagebased.RealizationRunID
		startLedger        LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given a mutable standard invoice line with credit allocations", func() {
		// given:
		// - a ledger-backed customer has enough promotional credits to cover usage
		// - usage is visible before the future shrink boundary
		// when:
		// - the original pending line is collected into a draft standard invoice
		// then:
		// - the current final run is backed by a mutable standard line with credit allocations only
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(5),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			5,
			datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		)

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-shrink-mutable-standard",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-shrink-mutable-standard",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		startLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), startLedger.FBO, "promotional credits should be available before invoicing")

		clock.FreezeTime(servicePeriod.To.Add(time.Second))
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]

		clock.FreezeTime(invoice.DefaultCollectionAtForStandardInvoice())
		invoice, err = s.BillingService.AdvanceInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
		s.Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 5,
			Total:        0,
		}, line.Totals)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationProcessing)
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		runID = currentRun.ID
		s.Equal(usagebased.RealizationRunTypeFinalRealization, currentRun.Type)
		s.Equal(lineID.ID, lo.FromPtr(currentRun.LineID))
		s.Equal(invoice.ID, lo.FromPtr(currentRun.InvoiceID))
		s.Equal(servicePeriod.To, currentRun.ServicePeriodTo)
		currentRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(currentRun)
		s.NoError(err)
		s.Equal(alpacadecimal.NewFromInt(5), currentRevenue.CreditsAllocated.Sum())
		s.Nil(currentRevenue.InvoiceUsage)
		s.Nil(currentRun.Payment)
	})

	s.Run("when the charge is shrunk while the final run is backed by a mutable line", func() {
		// given:
		// - the current final realization run extends beyond the new charge end
		// when:
		// - the charge is shrunk to an earlier service-period end
		// then:
		// - the mutable standard line is soft-deleted, the run is marked deleted, and a replacement gathering line is created
		s.mustShrinkCharge(ctx, cust.GetID(), usageBasedChargeID, shrunkServicePeriodTo)

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
				billing.InvoiceExpandDeletedLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		deletedLine := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(deletedLine)
		s.NotNil(deletedLine.DeletedAt)
		s.Zero(standardInvoice.Lines.NonDeletedLineCount())

		charge := s.mustGetUsageBasedChargeByIDWithExpands(usageBasedChargeID, meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDeletedRealizations,
		})
		run, err := charge.Realizations.GetByID(runID.ID)
		s.NoError(err)
		s.NotNil(run.DeletedAt)

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusActive)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		s.Equal(servicePeriod.From, activeLine.ServicePeriod.From)
		s.Equal(shrunkServicePeriodTo, activeLine.ServicePeriod.To)
		s.Equal(shrunkServicePeriodTo, activeLine.InvoiceAt)
	})

	s.Run("then the charge returns to active and only credit allocations are reversed", func() {
		// given:
		// - the deleted draft line had only credit allocations
		// when:
		// - the line-engine cleanup has completed
		// then:
		// - credits are returned to FBO, accrued is cleared, and the charge waits for the shrunk end
		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActive)
		s.Nil(charge.State.CurrentRealizationRunID)
		s.Require().NotNil(charge.State.AdvanceAfter)
		s.True(charge.State.AdvanceAfter.Equal(shrunkServicePeriodTo), "advance after should match the shrunk service-period end")
		s.True(charge.Intent.GetEffectiveServicePeriod().To.Equal(shrunkServicePeriodTo), "service-period end should match the shrink")

		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, startLedger)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should stay empty")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should stay empty")
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceShrinkPatchAfterNoFiatFinalInvoiceCreatesReplacementFinalRun() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-shrink-immutable")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	shrunkServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-01-20T00:00:00Z", time.UTC).AsTime()
	shrunkInvoiceAt := datetime.MustParseTimeInLocation(t, "2026-01-22T00:00:00Z", time.UTC).AsTime()
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID meta.ChargeID
		invoice            billing.StandardInvoice
		lineID             billing.LineID
		runID              usagebased.RealizationRunID
		immutableLedger    LedgerSnapshot
		replacementInvoice billing.StandardInvoice
		replacementLineID  billing.LineID
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given a credit-then-invoice usage charge with an immutable invoice", func() {
		// given:
		// - a ledger-backed customer has enough credits to cover both the old immutable invoice and the replacement invoice
		// - usage is visible before the future shrink boundary
		// when:
		// - the standard invoice is collected and approved
		// then:
		// - the invoice line is immutable and its credit/invoice-usage ledger bookings exist
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(10),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			5,
			datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		)

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-shrink-immutable",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-shrink-immutable",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		clock.FreezeTime(servicePeriod.To.Add(time.Second))
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]

		clock.FreezeTime(invoice.DefaultCollectionAtForStandardInvoice())
		invoice, err = s.BillingService.AdvanceInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
		s.Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 5,
			Total:        0,
		}, line.Totals)

		invoice, err = s.BillingService.ApproveInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)
		s.True(invoice.StatusDetails.Immutable)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusFinal)
		s.Len(charge.Realizations, 1)
		currentRun := charge.Realizations[0]
		runID = currentRun.ID
		s.Equal(lineID.ID, lo.FromPtr(currentRun.LineID))
		s.Equal(invoice.ID, lo.FromPtr(currentRun.InvoiceID))
		currentRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(currentRun)
		s.NoError(err)
		s.Equal(alpacadecimal.NewFromInt(5), currentRevenue.CreditsAllocated.Sum())
		s.NotNil(currentRevenue.InvoiceUsage)
		s.Nil(currentRun.Payment)

		immutableLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), immutableLedger.FBO, "half of the credits should remain available for the replacement invoice")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), immutableLedger.Accrued, "old immutable invoice should keep accrued credit booking")
	})

	s.Run("when the charge shrink patch targets the immutable invoice period", func() {
		// given:
		// - the invoice line is immutable and the charge is awaiting payment settlement
		// when:
		// - the charge is shrunk to a date before the immutable run end
		// then:
		// - the immutable invoice receives the prorating warning and a replacement gathering line is created
		err := s.shrinkCharge(ctx, cust.GetID(), usageBasedChargeID, shrunkServicePeriodTo, shrunkInvoiceAt)
		s.NoError(err)

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, standardInvoice.Status)
		line := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(line)
		s.Nil(line.DeletedAt)
		s.Equal(1, standardInvoice.Lines.NonDeletedLineCount())

		s.Require().Len(standardInvoice.ValidationIssues, 1)
		issue := standardInvoice.ValidationIssues[0]
		s.Equal(billing.ValidationIssueSeverityWarning, issue.Severity)
		s.Equal(billing.ImmutableInvoiceHandlingNotSupportedErrorCode, issue.Code)
		s.Equal(billing.ComponentName("charges.invoiceupdater"), issue.Component)
		s.Equal("line should be deleted, but the invoice is immutable", issue.Message)
		s.Equal("lines/"+lineID.ID, issue.Path)

		charge := s.mustGetUsageBasedChargeByIDWithExpands(usageBasedChargeID, meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDeletedRealizations,
		})
		run, err := charge.Realizations.GetByID(runID.ID)
		s.NoError(err)
		s.Nil(run.DeletedAt)
		s.Equal(usagebased.RealizationRunTypeInvalidDueToUnsupportedCreditNote, run.Type)
		s.Equal(usagebased.RealizationRunTypeFinalRealization, run.InitialType)
		s.True(run.IsVoidedBillingHistory())

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusActive)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		s.Equal(servicePeriod.From, activeLine.ServicePeriod.From)
		s.Equal(shrunkServicePeriodTo, activeLine.ServicePeriod.To)
		s.Equal(shrunkInvoiceAt, activeLine.InvoiceAt)
	})

	s.Run("then immutable invoice shrink does not immediately reverse ledger bookings", func() {
		// given:
		// - the shrink request only produced an immutable-invoice warning for the old invoice
		// when:
		// - the ledger is inspected after the shrink patch
		// then:
		// - the already-issued invoice credit and accrual bookings remain unchanged
		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusActive)
		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, immutableLedger)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should stay empty")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should stay empty")
	})

	s.Run("then billing creates a new final realization run for the shrunk period", func() {
		// given:
		// - the replacement gathering line is due at the invoice-at from the shrink patch
		// when:
		// - billing invoices and collects the replacement gathering line
		// then:
		// - a new final run is started for the shrunk service-period end
		clock.FreezeTime(shrunkInvoiceAt)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(shrunkInvoiceAt),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		replacementInvoice = invoices[0]
		s.NotEqual(invoice.ID, replacementInvoice.ID)
		s.Len(replacementInvoice.Lines.OrEmpty(), 1)

		replacementLine := replacementInvoice.Lines.OrEmpty()[0]
		replacementLineID = replacementLine.GetLineID()
		s.Equal(servicePeriod.From, replacementLine.Period.From)
		s.Equal(shrunkServicePeriodTo, replacementLine.Period.To)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationWaitingForCollection)
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		s.Equal(usagebased.RealizationRunTypeFinalRealization, currentRun.Type)
		s.Equal(shrunkServicePeriodTo, currentRun.ServicePeriodTo)
		s.Equal(replacementLineID.ID, lo.FromPtr(currentRun.LineID))
		s.Equal(replacementInvoice.ID, lo.FromPtr(currentRun.InvoiceID))
		s.NotEqual(runID.ID, currentRun.ID.ID)
	})

	s.Run("then collecting the replacement invoice rates the shrunk period", func() {
		// given:
		// - the replacement final run is waiting for collection
		// when:
		// - the replacement invoice reaches collection
		// then:
		// - usage before the shrunk end is rated on the new invoice
		clock.FreezeTime(replacementInvoice.DefaultCollectionAtForStandardInvoice())
		collectedInvoice, err := s.BillingService.AdvanceInvoice(ctx, replacementInvoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, collectedInvoice.Status)
		s.Len(collectedInvoice.Lines.OrEmpty(), 1)
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 5,
			Total:        0,
		}, collectedInvoice.Lines.OrEmpty()[0].Totals)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationProcessing)
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		s.Equal(shrunkServicePeriodTo, currentRun.ServicePeriodTo)
		s.Equal(alpacadecimal.NewFromInt(5), currentRun.MeteredQuantity)
		currentRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(currentRun)
		s.NoError(err)
		s.Equal(alpacadecimal.NewFromInt(5), currentRevenue.CreditsAllocated.Sum())
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceExtendPatchDuringFinalRunCollectionKeepsAdvanceNoop() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-extend-final-collection")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	collectionInterval := datetime.MustParseDuration(t, "P2D")
	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(collectionInterval),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	extendAt := datetime.MustParseTimeInLocation(t, "2026-02-02T00:00:00Z", time.UTC).AsTime()
	extendedServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-03-01T00:00:00Z", time.UTC).AsTime()
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID meta.ChargeID
		invoice            billing.StandardInvoice
		lineID             billing.LineID
		deletedRunID       usagebased.RealizationRunID
	)

	s.Run("given a final run is ongoing inside the invoice collection interval", func() {
		// given:
		// - a ledger-backed customer has enough credits for original and tail usage
		// - usage is visible in both the original service period and the extension tail
		// when:
		// - billing creates the final standard invoice and enters the collection interval
		// then:
		// - the charge has an ongoing final realization run driven by the invoice lifecycle
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(8),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			5,
			datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		)
		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			3,
			datetime.MustParseTimeInLocation(t, "2026-02-15T00:00:00Z", time.UTC).AsTime(),
		)

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-extend-final-collection",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-extend-final-collection",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		clock.FreezeTime(servicePeriod.To)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]
		s.Len(invoice.Lines.OrEmpty(), 1)
		lineID = invoice.Lines.OrEmpty()[0].GetLineID()

		clock.FreezeTime(extendAt)
		s.True(clock.Now().After(servicePeriod.To), "test must run after original service-period end")
		s.True(clock.Now().Before(invoice.DefaultCollectionAtForStandardInvoice()), "test must run inside the invoice collection interval")

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationWaitingForCollection)
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		deletedRunID = currentRun.ID
		s.Equal(usagebased.RealizationRunTypeFinalRealization, currentRun.Type)
		s.Equal(lineID.ID, lo.FromPtr(currentRun.LineID))
		s.Equal(invoice.ID, lo.FromPtr(currentRun.InvoiceID))
	})

	s.Run("when the charge is extended and charge advancement runs before the extended end", func() {
		// given:
		// - the original final realization is still controlled by the mutable invoice
		// when:
		// - the charge is extended and the charge advancer runs inside the old collection interval
		// then:
		// - the original line/run cleanup happens, but charge advancement itself is a no-op
		s.mustExtendCharge(ctx, cust.GetID(), usageBasedChargeID, extendedServicePeriodTo)

		advancedCharges, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{
			Customer: cust.GetID(),
		})
		s.NoError(err)
		s.Empty(advancedCharges)

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
				billing.InvoiceExpandDeletedLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		deletedLine := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(deletedLine)
		s.NotNil(deletedLine.DeletedAt)
		s.Zero(standardInvoice.Lines.NonDeletedLineCount())

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusActive)

		charge := s.mustGetUsageBasedChargeByIDWithExpands(usageBasedChargeID, meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDeletedRealizations,
		})
		deletedRun, err := charge.Realizations.GetByID(deletedRunID.ID)
		s.NoError(err)
		s.NotNil(deletedRun.DeletedAt)
		s.Nil(charge.State.CurrentRealizationRunID)
		s.Require().NotNil(charge.State.AdvanceAfter)
		s.True(charge.State.AdvanceAfter.Equal(extendedServicePeriodTo), "advance after should match the extended service-period end")

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		s.Equal(servicePeriod.From, activeLine.ServicePeriod.From)
		s.Equal(extendedServicePeriodTo, activeLine.ServicePeriod.To)
		s.Equal(extendedServicePeriodTo, activeLine.InvoiceAt)
	})

	s.Run("then billing can create and collect one replacement final run for the extended period", func() {
		// given:
		// - charge advancement did not create a run while the replacement line was not due
		// when:
		// - billing invoices the replacement gathering line and reaches collection completion
		// then:
		// - one new final realization run is created for the full extended service period
		clock.FreezeTime(extendedServicePeriodTo)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(extendedServicePeriodTo),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		replacementInvoice := invoices[0]
		s.Len(replacementInvoice.Lines.OrEmpty(), 1)
		s.Equal(servicePeriod.From, replacementInvoice.Lines.OrEmpty()[0].Period.From)
		s.Equal(extendedServicePeriodTo, replacementInvoice.Lines.OrEmpty()[0].Period.To)

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationWaitingForCollection)

		charge := s.mustGetUsageBasedChargeByIDWithExpands(usageBasedChargeID, meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDeletedRealizations,
		})
		currentRun, err := charge.GetCurrentRealizationRun()
		s.NoError(err)
		s.Equal(usagebased.RealizationRunTypeFinalRealization, currentRun.Type)
		s.Nil(currentRun.DeletedAt)
		s.Equal(extendedServicePeriodTo, currentRun.ServicePeriodTo)

		clock.FreezeTime(replacementInvoice.DefaultCollectionAtForStandardInvoice())
		replacementInvoice, err = s.BillingService.AdvanceInvoice(ctx, replacementInvoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, replacementInvoice.Status)
		s.Len(replacementInvoice.Lines.OrEmpty(), 1)
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       8,
			CreditsTotal: 8,
			Total:        0,
		}, replacementInvoice.Lines.OrEmpty()[0].Totals)

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationProcessing)

		charge = s.mustGetUsageBasedChargeByIDWithExpands(usageBasedChargeID, meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDeletedRealizations,
		})
		currentRun, err = charge.GetCurrentRealizationRun()
		s.NoError(err)
		s.Equal(alpacadecimal.NewFromInt(8), currentRun.MeteredQuantity)
		currentRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(currentRun)
		s.NoError(err)
		s.Equal(alpacadecimal.NewFromInt(8), currentRevenue.CreditsAllocated.Sum())

		nonDeletedFinalRuns := lo.Filter(charge.Realizations, func(run usagebased.CreditThenInvoiceRealizationRun, _ int) bool {
			return run.DeletedAt == nil && run.Type == usagebased.RealizationRunTypeFinalRealization
		})
		s.Len(nonDeletedFinalRuns, 1)
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceExtendPatchAfterNoFiatFinalInvoiceReclassifiesFinalRunAndKeepsLedgerBookings() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-extend-immutable")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	extendedServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-03-01T00:00:00Z", time.UTC).AsTime()
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID meta.ChargeID
		invoice            billing.StandardInvoice
		lineID             billing.LineID
		runID              usagebased.RealizationRunID
		immutableLedger    LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given a final standard invoice line awaiting payment settlement", func() {
		// given:
		// - a ledger-backed customer has enough credits to cover usage
		// - usage is visible inside the original service period
		// when:
		// - the standard invoice is collected and approved
		// then:
		// - the final run has invoice usage booked and the charge is waiting for payment settlement
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(5),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			5,
			datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		)

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-extend-immutable",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-extend-immutable",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		clock.FreezeTime(servicePeriod.To.Add(time.Second))
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(servicePeriod.To),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]

		clock.FreezeTime(invoice.DefaultCollectionAtForStandardInvoice())
		invoice, err = s.BillingService.AdvanceInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
		s.Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		lineID = line.GetLineID()
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 5,
			Total:        0,
		}, line.Totals)

		invoice, err = s.BillingService.ApproveInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)
		s.True(invoice.StatusDetails.Immutable)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusFinal)
		s.Len(charge.Realizations, 1)
		run := charge.Realizations[0]
		runID = run.ID
		s.Equal(usagebased.RealizationRunTypeFinalRealization, run.Type)
		s.Equal(lineID.ID, lo.FromPtr(run.LineID))
		s.Equal(invoice.ID, lo.FromPtr(run.InvoiceID))
		revenue, err := charge.RevenueRecognitions.GetByRealizationRun(run)
		s.NoError(err)
		s.Equal(alpacadecimal.NewFromInt(5), revenue.CreditsAllocated.Sum())
		s.NotNil(revenue.InvoiceUsage)
		s.Nil(run.Payment)

		immutableLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.Zero, immutableLedger.FBO, "immutable invoice credit allocation should keep FBO consumed")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), immutableLedger.Accrued, "immutable invoice should keep accrued credit booking")
	})

	s.Run("when the charge is extended after the no-fiat final invoice", func() {
		// given:
		// - the original final run is no longer current and the invoice lifecycle callbacks have completed
		// when:
		// - the charge is extended to a later service-period end
		// then:
		// - the standard invoice line is left untouched and the final run is reclassified as partial
		s.mustExtendCharge(ctx, cust.GetID(), usageBasedChargeID, extendedServicePeriodTo)

		fetchedInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: invoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
			},
		})
		s.NoError(err)

		standardInvoice, err := fetchedInvoice.AsStandardInvoice()
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, standardInvoice.Status)
		line := standardInvoice.Lines.GetByID(lineID.ID)
		s.Require().NotNil(line)
		s.Nil(line.DeletedAt)
		s.Equal(1, standardInvoice.Lines.NonDeletedLineCount())

		charge := s.mustGetUsageBasedChargeByIDWithExpands(usageBasedChargeID, meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDeletedRealizations,
		})
		run, err := charge.Realizations.GetByID(runID.ID)
		s.NoError(err)
		s.Nil(run.DeletedAt)
		s.Equal(usagebased.RealizationRunTypePartialInvoice, run.Type)

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusActive)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		s.Equal(servicePeriod.To, activeLine.ServicePeriod.From)
		s.Equal(extendedServicePeriodTo, activeLine.ServicePeriod.To)
		s.Equal(extendedServicePeriodTo, activeLine.InvoiceAt)
	})

	s.Run("then immutable invoice extension keeps ledger bookings and waits for the extended tail", func() {
		// given:
		// - the immutable invoice line was preserved
		// when:
		// - the charge and ledger are inspected after the extend patch
		// then:
		// - the old invoice ledger bookings remain unchanged and the charge waits for the new end
		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActive)
		s.Nil(charge.State.CurrentRealizationRunID)
		s.Require().NotNil(charge.State.AdvanceAfter)
		s.True(charge.State.AdvanceAfter.Equal(extendedServicePeriodTo), "advance after should match the extended service-period end")
		s.True(charge.Intent.GetEffectiveServicePeriod().To.Equal(extendedServicePeriodTo), "service-period end should match the extension")
		s.Len(charge.Realizations, 1)
		s.Equal(usagebased.RealizationRunTypePartialInvoice, charge.Realizations[0].Type)

		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, immutableLedger)
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should stay empty")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should stay empty")
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceShrinkExtendShrinkPreservesImmutableRunsAndLedger() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-shrink-extend-shrink")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-04-01T00:00:00Z", time.UTC).AsTime(),
	}
	firstShrinkTo := datetime.MustParseTimeInLocation(t, "2026-03-01T00:00:00Z", time.UTC).AsTime()
	extendedServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-05-01T00:00:00Z", time.UTC).AsTime()
	secondShrinkTo := datetime.MustParseTimeInLocation(t, "2026-04-01T00:00:00Z", time.UTC).AsTime()
	secondShrinkInvoiceAt := datetime.MustParseTimeInLocation(t, "2026-04-02T00:00:00Z", time.UTC).AsTime()
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID  meta.ChargeID
		firstInvoice        billing.StandardInvoice
		firstLineID         billing.LineID
		firstRunID          usagebased.RealizationRunID
		secondInvoice       billing.StandardInvoice
		secondLineID        billing.LineID
		secondRunID         usagebased.RealizationRunID
		thirdInvoice        billing.StandardInvoice
		thirdLineID         billing.LineID
		firstLedgerSnapshot LedgerSnapshot
		secondLedger        LedgerSnapshot
		secondShrinkLedger  LedgerSnapshot
		thirdLedger         LedgerSnapshot
	)
	ledgerSnapshotInput := LedgerSnapshotInput{
		Namespace: ns,
		Customer:  cust.GetID(),
		Currency:  USD,
		CostBasis: mo.Some(&zeroCostBasis),
	}

	s.Run("given a credit-then-invoice charge that is shrunk before the first invoice", func() {
		// given:
		// - a ledger-backed customer has enough credits for the whole scenario
		// - usage exists before the first shrink, after the extend, and inside the second shrink replacement period
		// when:
		// - the charge is created and shrunk before billing invoices it
		// then:
		// - the active gathering line covers the first shrunk period
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(15),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			5,
			datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		)
		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			3,
			datetime.MustParseTimeInLocation(t, "2026-03-15T00:00:00Z", time.UTC).AsTime(),
		)
		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			4,
			datetime.MustParseTimeInLocation(t, "2026-04-15T00:00:00Z", time.UTC).AsTime(),
		)

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-shrink-extend-shrink",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-shrink-extend-shrink",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		s.mustShrinkCharge(ctx, cust.GetID(), usageBasedChargeID, firstShrinkTo)

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusCreated)
		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		s.Equal(servicePeriod.From, activeLine.ServicePeriod.From)
		s.Equal(firstShrinkTo, activeLine.ServicePeriod.To)
		s.Equal(firstShrinkTo, activeLine.InvoiceAt)

		startLedger := s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(15), startLedger.FBO, "all credits should be available before invoicing")
		s.AssertDecimalEqual(alpacadecimal.Zero, startLedger.Accrued, "no usage should be accrued before invoicing")
	})

	s.Run("when billing finalizes the first shrunk period", func() {
		// given:
		// - the charge was shrunk to the first invoice boundary
		// when:
		// - billing invoices, collects, and approves that period
		// then:
		// - immutable final realization invoice #1 is created and ledger bookings are posted once
		clock.FreezeTime(firstShrinkTo.Add(time.Second))
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(firstShrinkTo),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		firstInvoice = invoices[0]
		s.Len(firstInvoice.Lines.OrEmpty(), 1)

		clock.FreezeTime(firstInvoice.DefaultCollectionAtForStandardInvoice())
		firstInvoice, err = s.BillingService.AdvanceInvoice(ctx, firstInvoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, firstInvoice.Status)
		s.Len(firstInvoice.Lines.OrEmpty(), 1)

		firstLine := firstInvoice.Lines.OrEmpty()[0]
		firstLineID = firstLine.GetLineID()
		s.Equal(servicePeriod.From, firstLine.Period.From)
		s.Equal(firstShrinkTo, firstLine.Period.To)
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       5,
			CreditsTotal: 5,
			Total:        0,
		}, firstLine.Totals)

		firstInvoice, err = s.BillingService.ApproveInvoice(ctx, firstInvoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, firstInvoice.Status)
		s.True(firstInvoice.StatusDetails.Immutable)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusFinal)
		s.Len(charge.Realizations, 1)
		firstRun := charge.Realizations[0]
		firstRunID = firstRun.ID
		s.Equal(usagebased.RealizationRunTypeFinalRealization, firstRun.Type)
		s.Equal(firstShrinkTo, firstRun.ServicePeriodTo)
		s.Equal(firstLineID.ID, lo.FromPtr(firstRun.LineID))
		s.Equal(firstInvoice.ID, lo.FromPtr(firstRun.InvoiceID))
		s.Nil(firstRun.DeletedAt)
		firstRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(firstRun)
		s.NoError(err)
		s.NotNil(firstRevenue.InvoiceUsage)
		s.RequireAllRunsNonDeleted(charge.Realizations)

		firstLedgerSnapshot = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(10), firstLedgerSnapshot.FBO, "unused credits should remain after the first immutable invoice")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(5), firstLedgerSnapshot.Accrued, "first immutable invoice should keep accrued credit booking")
		s.AssertDecimalEqual(alpacadecimal.Zero, firstLedgerSnapshot.OpenReceivable, "fully credited invoice should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, firstLedgerSnapshot.AuthorizedReceivable, "fully credited invoice should not create authorized receivable")
	})

	s.Run("when the charge is extended after the first immutable final invoice", func() {
		// given:
		// - immutable final realization invoice #1 exists
		// when:
		// - the charge is extended to a later service-period end
		// then:
		// - invoice #1 remains immutable history and the open tail starts at the first final run end
		s.mustExtendCharge(ctx, cust.GetID(), usageBasedChargeID, extendedServicePeriodTo)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusActive)
		s.Len(charge.Realizations, 1)
		s.Equal(firstRunID.ID, charge.Realizations[0].ID.ID)
		s.Nil(charge.Realizations[0].DeletedAt)
		s.Equal(usagebased.RealizationRunTypePartialInvoice, charge.Realizations[0].Type)
		s.RequireAllRunsNonDeleted(charge.Realizations)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		s.Equal(firstShrinkTo, activeLine.ServicePeriod.From)
		s.Equal(extendedServicePeriodTo, activeLine.ServicePeriod.To)
		s.Equal(extendedServicePeriodTo, activeLine.InvoiceAt)

		s.AssertLedgerSnapshotUnchanged(ledgerSnapshotInput, firstLedgerSnapshot)
	})

	s.Run("when billing finalizes the extended tail", func() {
		// given:
		// - the extended tail gathering line is due
		// when:
		// - billing invoices, collects, and approves the tail
		// then:
		// - immutable final realization invoice #2 is created and ledger bookings include invoice #1 and #2
		clock.FreezeTime(extendedServicePeriodTo.Add(time.Second))
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(extendedServicePeriodTo),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		secondInvoice = invoices[0]
		s.NotEqual(firstInvoice.ID, secondInvoice.ID)
		s.Len(secondInvoice.Lines.OrEmpty(), 1)

		clock.FreezeTime(secondInvoice.DefaultCollectionAtForStandardInvoice())
		secondInvoice, err = s.BillingService.AdvanceInvoice(ctx, secondInvoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, secondInvoice.Status)
		s.Len(secondInvoice.Lines.OrEmpty(), 1)

		secondLine := secondInvoice.Lines.OrEmpty()[0]
		secondLineID = secondLine.GetLineID()
		s.Equal(firstShrinkTo, secondLine.Period.From)
		s.Equal(extendedServicePeriodTo, secondLine.Period.To)
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       7,
			CreditsTotal: 7,
			Total:        0,
		}, secondLine.Totals)

		secondInvoice, err = s.BillingService.ApproveInvoice(ctx, secondInvoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, secondInvoice.Status)
		s.True(secondInvoice.StatusDetails.Immutable)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusFinal)
		s.Len(charge.Realizations, 2)
		secondRun := lo.MaxBy(charge.Realizations, func(run usagebased.CreditThenInvoiceRealizationRun, latest usagebased.CreditThenInvoiceRealizationRun) bool {
			return run.ServicePeriodTo.After(latest.ServicePeriodTo)
		})
		secondRunID = secondRun.ID
		s.Equal(usagebased.RealizationRunTypeFinalRealization, secondRun.Type)
		s.Equal(extendedServicePeriodTo, secondRun.ServicePeriodTo)
		s.Equal(secondLineID.ID, lo.FromPtr(secondRun.LineID))
		s.Equal(secondInvoice.ID, lo.FromPtr(secondRun.InvoiceID))
		s.Nil(secondRun.DeletedAt)
		secondRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(secondRun)
		s.NoError(err)
		s.NotNil(secondRevenue.InvoiceUsage)
		s.RequireAllRunsNonDeleted(charge.Realizations)

		secondLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(3), secondLedger.FBO, "remaining credits should exclude immutable invoices #1 and #2")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(12), secondLedger.Accrued, "immutable invoices #1 and #2 should keep accrued credit bookings")
		s.AssertDecimalEqual(alpacadecimal.Zero, secondLedger.OpenReceivable, "fully credited invoices should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, secondLedger.AuthorizedReceivable, "fully credited invoices should not create authorized receivable")
	})

	s.Run("when the charge is shrunk across immutable final realization invoice #2", func() {
		// given:
		// - immutable invoice #2 overlaps the new shrink boundary
		// when:
		// - the charge is shrunk back into invoice #2's period
		// then:
		// - invoice #2 receives a warning, invoice and ledger history stay unchanged, and a replacement gathering line is created
		err := s.shrinkCharge(ctx, cust.GetID(), usageBasedChargeID, secondShrinkTo, secondShrinkInvoiceAt)
		s.NoError(err)

		charge := s.mustGetUsageBasedChargeByIDWithExpands(usageBasedChargeID, meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDeletedRealizations,
		})
		s.Equal(usagebased.StatusActive, charge.Status)
		s.Equal(secondShrinkTo, charge.Intent.GetEffectiveServicePeriod().To)
		s.Len(charge.Realizations, 2)

		firstRun, err := charge.Realizations.GetByID(firstRunID.ID)
		s.NoError(err)
		s.Nil(firstRun.DeletedAt)
		s.Equal(firstShrinkTo, firstRun.ServicePeriodTo)

		secondRun, err := charge.Realizations.GetByID(secondRunID.ID)
		s.NoError(err)
		s.Nil(secondRun.DeletedAt)
		s.Equal(usagebased.RealizationRunTypeInvalidDueToUnsupportedCreditNote, secondRun.Type)
		s.Equal(usagebased.RealizationRunTypeFinalRealization, secondRun.InitialType)
		s.True(secondRun.IsVoidedBillingHistory())
		s.Equal(extendedServicePeriodTo, secondRun.ServicePeriodTo)
		s.RequireAllRunsNonDeleted(charge.Realizations)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		s.Equal(firstShrinkTo, activeLine.ServicePeriod.From)
		s.Equal(secondShrinkTo, activeLine.ServicePeriod.To)
		s.Equal(secondShrinkInvoiceAt, activeLine.InvoiceAt)

		fetchedSecondInvoice, err := s.BillingService.GetInvoiceById(ctx, billing.GetInvoiceByIdInput{
			Invoice: secondInvoice.GetInvoiceID(),
			Expand: billing.InvoiceExpands{
				billing.InvoiceExpandLines,
			},
		})
		s.NoError(err)

		standardSecondInvoice, err := fetchedSecondInvoice.AsStandardInvoice()
		s.NoError(err)
		secondLine := standardSecondInvoice.Lines.GetByID(secondLineID.ID)
		s.Require().NotNil(secondLine)
		s.Nil(secondLine.DeletedAt)
		s.Equal(1, standardSecondInvoice.Lines.NonDeletedLineCount())
		s.Require().Len(standardSecondInvoice.ValidationIssues, 1)
		issue := standardSecondInvoice.ValidationIssues[0]
		s.Equal(billing.ValidationIssueSeverityWarning, issue.Severity)
		s.Equal(billing.ImmutableInvoiceHandlingNotSupportedErrorCode, issue.Code)
		s.Equal(billing.ComponentName("charges.invoiceupdater"), issue.Component)
		s.Equal("line should be deleted, but the invoice is immutable", issue.Message)
		s.Equal("lines/"+secondLineID.ID, issue.Path)

		secondShrinkLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertLedgerSnapshotEqual(secondLedger, secondShrinkLedger)
	})

	s.Run("when billing finalizes the replacement period after the second shrink", func() {
		// given:
		// - the replacement gathering line covers the shrunk period inside immutable invoice #2
		// when:
		// - billing invoices, collects, and approves the replacement
		// then:
		// - immutable final realization invoice #3 is created and ledger bookings include all three invoices
		clock.FreezeTime(secondShrinkInvoiceAt)
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(secondShrinkInvoiceAt),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		thirdInvoice = invoices[0]
		s.NotEqual(firstInvoice.ID, thirdInvoice.ID)
		s.NotEqual(secondInvoice.ID, thirdInvoice.ID)
		s.Len(thirdInvoice.Lines.OrEmpty(), 1)

		clock.FreezeTime(thirdInvoice.DefaultCollectionAtForStandardInvoice())
		thirdInvoice, err = s.BillingService.AdvanceInvoice(ctx, thirdInvoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, thirdInvoice.Status)
		s.Len(thirdInvoice.Lines.OrEmpty(), 1)

		thirdLine := thirdInvoice.Lines.OrEmpty()[0]
		thirdLineID = thirdLine.GetLineID()
		s.Equal(firstShrinkTo, thirdLine.Period.From)
		s.Equal(secondShrinkTo, thirdLine.Period.To)
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       3,
			CreditsTotal: 3,
			Total:        0,
		}, thirdLine.Totals)

		thirdInvoice, err = s.BillingService.ApproveInvoice(ctx, thirdInvoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, thirdInvoice.Status)
		s.True(thirdInvoice.StatusDetails.Immutable)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusFinal)
		s.Len(charge.Realizations, 3)
		thirdRun, err := charge.Realizations.GetByLineID(thirdLineID.ID)
		s.NoError(err)
		s.Equal(usagebased.RealizationRunTypeFinalRealization, thirdRun.Type)
		s.Equal(secondShrinkTo, thirdRun.ServicePeriodTo)
		s.Equal(thirdLineID.ID, lo.FromPtr(thirdRun.LineID))
		s.Equal(thirdInvoice.ID, lo.FromPtr(thirdRun.InvoiceID))
		s.Nil(thirdRun.DeletedAt)
		thirdRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(thirdRun)
		s.NoError(err)
		s.NotNil(thirdRevenue.InvoiceUsage)
		s.RequireAllRunsNonDeleted(charge.Realizations)

		thirdLedger = s.CreateLedgerSnapshot(ledgerSnapshotInput)
		s.AssertDecimalEqual(alpacadecimal.Zero, thirdLedger.FBO, "all credits should be consumed by the three immutable invoices")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(15), thirdLedger.Accrued, "all three immutable invoices should keep accrued credit bookings")
		s.AssertDecimalEqual(alpacadecimal.Zero, thirdLedger.OpenReceivable, "fully credited invoices should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, thirdLedger.AuthorizedReceivable, "fully credited invoices should not create authorized receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "aggregate open receivable should stay empty")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "aggregate authorized receivable should stay empty")
	})
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedCreditThenInvoiceExtendPatchFinalizesExtendedPeriodWithTailUsage() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-credits-usagebased-credit-then-invoice-extend-tail")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(t, "P2D")),
		billingtest.WithManualApproval(),
	)

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	setupAt := datetime.MustParseTimeInLocation(t, "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(t, "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(t, "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	extendedServicePeriodTo := datetime.MustParseTimeInLocation(t, "2026-03-01T00:00:00Z", time.UTC).AsTime()
	zeroCostBasis := alpacadecimal.Zero

	clock.FreezeTime(setupAt)
	defer clock.UnFreeze()

	var (
		usageBasedChargeID meta.ChargeID
		invoice            billing.StandardInvoice
	)

	s.Run("given a charge extended before collection with usage in the original period and tail", func() {
		// given:
		// - a ledger-backed customer has enough promotional credits to cover all usage
		// - usage exists in both the original period and the extended tail
		// when:
		// - the charge is extended before billing collection
		// then:
		// - the pending gathering line covers the full extended service period
		s.CreatePromotionalCreditFunding(ctx, CreatePromotionalCreditFundingInput{
			Namespace: ns,
			Customer:  cust.GetID(),
			Amount:    alpacadecimal.NewFromInt(8),
			At:        setupAt,
			CostBasis: zeroCostBasis,
		})

		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			5,
			datetime.MustParseTimeInLocation(t, "2026-01-15T00:00:00Z", time.UTC).AsTime(),
		)
		s.MockStreamingConnector.AddSimpleEvent(
			apiRequestsTotal.Feature.Key,
			3,
			datetime.MustParseTimeInLocation(t, "2026-02-15T00:00:00Z", time.UTC).AsTime(),
		)

		res, err := s.Charges.Create(ctx, charges.CreateInput{
			ChangeSource: billing.ChangeSourceSystem,
			Namespace:    ns,
			Intents: charges.NewCreateChargeIntents(
				s.CreateMockChargeIntent(CreateMockChargeIntentInput{
					Customer:       cust.GetID(),
					Currency:       USD,
					ServicePeriod:  servicePeriod,
					SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					Price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
						Amount: alpacadecimal.NewFromInt(1),
					}),
					Name:              "usage-based-credit-then-invoice-extend-tail",
					ManagedBy:         billing.SubscriptionManagedLine,
					UniqueReferenceID: "usage-based-credit-then-invoice-extend-tail",
					FeatureKey:        apiRequestsTotal.Feature.Key,
				}),
			),
		})
		s.NoError(err)
		s.Len(res, 1)

		usageBasedChargeUnion, err := res[0].AsUsageBasedCharge()
		s.NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.NoError(err)
		usageBasedChargeID = usageBasedCharge.GetChargeID()

		s.mustExtendCharge(ctx, cust.GetID(), usageBasedChargeID, extendedServicePeriodTo)

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusCreated)

		activeLine := s.mustSingleActiveGatheringLineForCharge(ns, cust.ID, usageBasedChargeID.ID)
		s.Equal(servicePeriod.From, activeLine.ServicePeriod.From)
		s.Equal(extendedServicePeriodTo, activeLine.ServicePeriod.To)
		s.Equal(extendedServicePeriodTo, activeLine.InvoiceAt)
	})

	s.Run("when the extended period is collected into a standard invoice", func() {
		// given:
		// - the pending line covers the original period plus the extended tail
		// when:
		// - billing creates and collects the standard invoice at the extended end
		// then:
		// - the single standard line includes both original-period and tail usage exactly once
		clock.FreezeTime(extendedServicePeriodTo.Add(time.Second))
		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     lo.ToPtr(extendedServicePeriodTo),
		})
		s.NoError(err)
		s.Len(invoices, 1)
		invoice = invoices[0]

		clock.FreezeTime(invoice.DefaultCollectionAtForStandardInvoice())
		invoice, err = s.BillingService.AdvanceInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoice.Status)
		s.Len(invoice.Lines.OrEmpty(), 1)

		line := invoice.Lines.OrEmpty()[0]
		s.Equal(servicePeriod.From, line.Period.From)
		s.Equal(extendedServicePeriodTo, line.Period.To)
		s.RequireTotals(billingtest.ExpectedTotals{
			Amount:       8,
			CreditsTotal: 8,
			Total:        0,
		}, line.Totals)

		s.RequireChargeStatus(usageBasedChargeID, usagebased.StatusActiveRealizationProcessing)
	})

	s.Run("then finalizing the extended period records one final run for all visible usage", func() {
		// given:
		// - the extended standard line is fully covered by credits
		// when:
		// - the invoice is approved and issued
		// then:
		// - the charge has one final run for the extended period and ledger balances reflect one booking
		invoice, err := s.BillingService.ApproveInvoice(ctx, invoice.GetInvoiceID())
		s.NoError(err)
		s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)

		charge := s.RequireCreditThenInvoiceChargeStatus(usageBasedChargeID, usagebased.StatusFinal)
		s.Len(charge.Realizations, 1)

		run := charge.Realizations[0]
		s.Equal(usagebased.RealizationRunTypeFinalRealization, run.Type)
		s.Equal(extendedServicePeriodTo, run.ServicePeriodTo)
		revenue, err := charge.RevenueRecognitions.GetByRealizationRun(run)
		s.NoError(err)
		s.Equal(alpacadecimal.NewFromInt(8), revenue.CreditsAllocated.Sum())
		s.NotNil(revenue.InvoiceUsage)
		s.Nil(run.Payment)

		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerFBOBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "all credits should be consumed once")
		s.AssertDecimalEqual(alpacadecimal.NewFromInt(8), s.MustCustomerAccruedBalance(cust.GetID(), USD, mo.Some(&zeroCostBasis)), "all credited usage should be accrued once")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusOpen), "fully credited invoice should not create open receivable")
		s.AssertDecimalEqual(alpacadecimal.Zero, s.MustCustomerReceivableBalance(cust.GetID(), USD, mo.None[*alpacadecimal.Decimal](), ledger.TransactionAuthorizationStatusAuthorized), "fully credited invoice should not create authorized receivable")
	})
}

func (s *CreditThenInvoiceTestSuite) mustGatheringLinesForCharge(namespace, customerID, chargeID string, includeDeletedLines bool) []billing.GatheringLine {
	s.T().Helper()

	expand := billing.GatheringInvoiceExpands{billing.GatheringInvoiceExpandLines}
	if includeDeletedLines {
		expand = append(expand, billing.GatheringInvoiceExpandDeletedLines)
	}

	gatheringInvoices, err := s.BillingService.ListGatheringInvoices(s.T().Context(), billing.ListGatheringInvoicesInput{
		Namespace:      namespace,
		Customers:      []string{customerID},
		Currencies:     []currencyx.FiatCode{currencyx.FiatCode(USD)},
		IncludeDeleted: includeDeletedLines,
		Expand:         expand,
	})
	s.NoError(err)

	var lines []billing.GatheringLine
	for _, invoice := range gatheringInvoices.Items {
		for _, line := range invoice.Lines.OrEmpty() {
			if line.ChargeID == nil || *line.ChargeID != chargeID {
				continue
			}

			lines = append(lines, line)
		}
	}

	return lines
}

func (s *CreditThenInvoiceTestSuite) mustSingleActiveGatheringLineForCharge(namespace, customerID, chargeID string) billing.GatheringLine {
	s.T().Helper()

	activeLines := s.mustGatheringLinesForCharge(namespace, customerID, chargeID, false)
	s.Len(activeLines, 1)

	return activeLines[0]
}

func (s *CreditThenInvoiceTestSuite) RequireAllRunsNonDeleted(runs usagebased.CreditThenInvoiceRealizationRuns) {
	s.T().Helper()

	for _, run := range runs {
		s.Nil(run.DeletedAt, "run %s should not be deleted", run.ID.ID)
	}
}

func (s *CreditThenInvoiceTestSuite) mustExtendCharge(ctx context.Context, customerID customer.CustomerID, chargeID meta.ChargeID, servicePeriodTo time.Time) {
	s.T().Helper()

	s.mustExtendChargeWithInvoiceAt(ctx, customerID, chargeID, servicePeriodTo, servicePeriodTo)
}

func (s *CreditThenInvoiceTestSuite) mustExtendChargeWithInvoiceAt(ctx context.Context, customerID customer.CustomerID, chargeID meta.ChargeID, servicePeriodTo time.Time, invoiceAt time.Time) {
	s.T().Helper()

	patch, err := meta.NewPatchExtend(meta.NewPatchExtendInput{
		ChangeSource:           billing.ChangeSourceSystem,
		NewServicePeriodTo:     servicePeriodTo,
		NewFullServicePeriodTo: servicePeriodTo,
		NewBillingPeriodTo:     servicePeriodTo,
		NewInvoiceAt:           invoiceAt,
	})
	s.NoError(err)

	err = s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
		CustomerID: customerID,
		PatchesByChargeID: map[string]charges.Patch{
			chargeID.ID: patch,
		},
	})
	s.NoError(err)
}

func (s *CreditThenInvoiceTestSuite) mustShrinkCharge(ctx context.Context, customerID customer.CustomerID, chargeID meta.ChargeID, servicePeriodTo time.Time) {
	s.T().Helper()

	s.NoError(s.shrinkCharge(ctx, customerID, chargeID, servicePeriodTo, servicePeriodTo))
}

func (s *CreditThenInvoiceTestSuite) shrinkCharge(ctx context.Context, customerID customer.CustomerID, chargeID meta.ChargeID, servicePeriodTo time.Time, invoiceAt time.Time) error {
	s.T().Helper()

	patch, err := meta.NewPatchShrink(meta.NewPatchShrinkInput{
		ChangeSource:           billing.ChangeSourceSystem,
		NewServicePeriodTo:     servicePeriodTo,
		NewFullServicePeriodTo: servicePeriodTo,
		NewBillingPeriodTo:     servicePeriodTo,
		NewInvoiceAt:           invoiceAt,
	})
	s.NoError(err)

	return s.Charges.ApplyPatches(ctx, charges.ApplyPatchesInput{
		CustomerID: customerID,
		PatchesByChargeID: map[string]charges.Patch{
			chargeID.ID: patch,
		},
	})
}

func (s *CreditThenInvoiceTestSuite) mustGetUsageBasedChargeByIDWithExpands(chargeID meta.ChargeID, expands meta.Expands) usagebased.CreditThenInvoiceCharge {
	s.T().Helper()

	charge, err := s.Charges.GetByID(s.T().Context(), charges.GetByIDInput{
		ChargeID: chargeID,
		Expands:  expands,
	})
	s.NoError(err)

	usageBasedCharge, err := charge.AsUsageBasedCharge()
	s.NoError(err)

	creditThenInvoiceCharge, err := usageBasedCharge.AsCreditThenInvoice()
	s.NoError(err)

	return creditThenInvoiceCharge
}

func (s *CreditThenInvoiceTestSuite) mustGetFlatFeeChargeByIDWithExpands(chargeID meta.ChargeID, expands meta.Expands) flatfee.Charge {
	s.T().Helper()

	charge, err := s.Charges.GetByID(s.T().Context(), charges.GetByIDInput{
		ChargeID: chargeID,
		Expands:  expands,
	})
	s.NoError(err)

	flatFeeCharge, err := charge.AsFlatFeeCharge()
	s.NoError(err)

	return flatFeeCharge
}

const (
	deletedLineIssuanceDeletedLineName  = "deleted charge"
	deletedLineIssuanceRetainedLineName = "retained charge"
)

func (s *CreditThenInvoiceTestSuite) TestFlatFeeIssuingSkipsDeletedChargeLine() {
	t := s.T()
	ctx := t.Context()
	clock.FreezeTime(time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC))
	defer clock.UnFreeze()

	// given a two-charge draft whose automatic approval deadline has passed
	fixture := s.setupDeletedLineIssuanceInvoice(meta.ChargeTypeFlatFee)
	clock.FreezeTime(fixture.Invoice.DraftUntil.Add(time.Second))
	defer clock.UnFreeze()

	// when deleting one charge causes the remaining invoice to issue
	deletedChargeID, ok := fixture.ChargesByLineName[deletedLineIssuanceDeletedLineName]
	require.True(t, ok)
	deletedLine := fixture.LinesByName[deletedLineIssuanceDeletedLineName]
	require.NotNil(t, deletedLine)
	retainedChargeID, ok := fixture.ChargesByLineName[deletedLineIssuanceRetainedLineName]
	require.True(t, ok)
	retainedLine := fixture.LinesByName[deletedLineIssuanceRetainedLineName]
	require.NotNil(t, retainedLine)
	s.MustRefundCharge(ctx, fixture.Customer, deletedChargeID)
	invoice, err := s.BillingService.GetStandardInvoiceById(ctx, billing.GetStandardInvoiceByIdInput{
		Invoice: fixture.Invoice.GetInvoiceID(),
		Expand: billing.StandardInvoiceExpands{
			billing.StandardInvoiceExpandLines,
			billing.StandardInvoiceExpandDeletedLines,
		},
	})
	require.NoError(t, err)
	require.Len(t, invoice.Lines.OrEmpty(), 2)
	deletedLine = invoice.Lines.GetByID(deletedLine.ID)
	require.NotNil(t, deletedLine)
	require.NotNil(t, deletedLine.DeletedAt)
	s.RequireChargeStatus(deletedChargeID, meta.ChargeStatusDeleted)

	// then the deleted charge does not block booking the retained line
	s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)
	s.False(invoice.StatusDetails.Failed)
	s.False(invoice.HasCriticalValidationIssues())
	s.RequireTotals(billingtest.ExpectedTotals{Amount: 10, Total: 10}, invoice.Totals)
	retainedCharge := s.RequireFlatFeeChargeStatus(retainedChargeID, flatfee.StatusActiveAwaitingPaymentSettlement)
	retainedRun, err := retainedCharge.Realizations.GetByLineID(retainedLine.ID)
	require.NoError(t, err)
	require.True(t, retainedRun.Immutable)
	require.Nil(t, retainedRun.DeletedAt)
	require.Equal(t, invoice.ID, lo.FromPtr(retainedRun.InvoiceID))
	require.Equal(t, retainedLine.ID, lo.FromPtr(retainedRun.LineID))
	require.NotNil(t, retainedRun.AccruedUsage)
	require.NotNil(t, retainedRun.AccruedUsage.LedgerTransaction)
	require.Equal(t, float64(10), retainedRun.AccruedUsage.Totals.Total.InexactFloat64())
}

func (s *CreditThenInvoiceTestSuite) TestUsageBasedIssuingSkipsDeletedChargeLine() {
	t := s.T()
	ctx := t.Context()
	clock.FreezeTime(time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC))
	defer clock.UnFreeze()
	defer s.MockStreamingConnector.Reset()

	// given a two-charge draft whose automatic approval deadline has passed
	fixture := s.setupDeletedLineIssuanceInvoice(meta.ChargeTypeUsageBased)
	clock.FreezeTime(fixture.Invoice.DraftUntil.Add(time.Second))
	defer clock.UnFreeze()

	// when deleting one charge causes the remaining invoice to issue
	deletedChargeID, ok := fixture.ChargesByLineName[deletedLineIssuanceDeletedLineName]
	require.True(t, ok)
	deletedLine := fixture.LinesByName[deletedLineIssuanceDeletedLineName]
	require.NotNil(t, deletedLine)
	retainedChargeID, ok := fixture.ChargesByLineName[deletedLineIssuanceRetainedLineName]
	require.True(t, ok)
	retainedLine := fixture.LinesByName[deletedLineIssuanceRetainedLineName]
	require.NotNil(t, retainedLine)
	s.MustRefundCharge(ctx, fixture.Customer, deletedChargeID)
	invoice, err := s.BillingService.GetStandardInvoiceById(ctx, billing.GetStandardInvoiceByIdInput{
		Invoice: fixture.Invoice.GetInvoiceID(),
		Expand: billing.StandardInvoiceExpands{
			billing.StandardInvoiceExpandLines,
			billing.StandardInvoiceExpandDeletedLines,
		},
	})
	require.NoError(t, err)
	require.Len(t, invoice.Lines.OrEmpty(), 2)
	deletedLine = invoice.Lines.GetByID(deletedLine.ID)
	require.NotNil(t, deletedLine)
	require.NotNil(t, deletedLine.DeletedAt)
	s.RequireChargeStatus(deletedChargeID, meta.ChargeStatusDeleted)

	// then the deleted charge does not block booking the retained line
	s.Equal(billing.StandardInvoiceStatusPaymentProcessingPending, invoice.Status)
	s.False(invoice.StatusDetails.Failed)
	s.False(invoice.HasCriticalValidationIssues())
	s.RequireTotals(billingtest.ExpectedTotals{Amount: 10, Total: 10}, invoice.Totals)
	retainedCharge := s.RequireCreditThenInvoiceChargeStatus(retainedChargeID, usagebased.StatusActiveAwaitingPaymentSettlement)
	retainedRun, err := retainedCharge.Realizations.GetByLineID(retainedLine.ID)
	require.NoError(t, err)
	require.True(t, retainedRun.Immutable)
	require.Nil(t, retainedRun.DeletedAt)
	require.Equal(t, invoice.ID, lo.FromPtr(retainedRun.InvoiceID))
	require.Equal(t, retainedLine.ID, lo.FromPtr(retainedRun.LineID))
	retainedRevenue, err := retainedCharge.RevenueRecognitions.GetByRealizationRun(retainedRun)
	require.NoError(t, err)
	require.NotNil(t, retainedRevenue.InvoiceUsage)
	require.NotNil(t, retainedRevenue.InvoiceUsage.LedgerTransaction)
	require.Equal(t, float64(10), retainedRevenue.InvoiceUsage.Totals.Total.InexactFloat64())
}

type deletedLineIssuanceInvoice struct {
	Customer          customer.CustomerID
	Invoice           billing.StandardInvoice
	LinesByName       map[string]*billing.StandardLine
	ChargesByLineName map[string]meta.ChargeID
}

func (s *CreditThenInvoiceTestSuite) setupDeletedLineIssuanceInvoice(chargeType meta.ChargeType) deletedLineIssuanceInvoice {
	t := s.T()
	t.Helper()
	ctx := t.Context()

	ns := s.GetUniqueNamespace("deleted-line-issuance-" + string(chargeType))
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)
	invoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")
	s.ProvisionBillingProfile(ctx, ns, invoicing.App.GetID())
	period := timeutil.ClosedPeriod{From: clock.Now(), To: clock.Now().AddDate(0, 1, 0)}
	var featureKey string
	var processingStatus any = flatfee.StatusActiveRealizationProcessing
	if chargeType == meta.ChargeTypeUsageBased {
		processingStatus = usagebased.StatusActiveRealizationProcessing
		feature := s.SetupApiRequestsTotalFeature(ctx, ns)
		featureKey = feature.Feature.Key
		period = timeutil.ClosedPeriod{From: clock.Now().AddDate(0, -1, 0), To: clock.Now()}
		s.MockStreamingConnector.AddSimpleEvent(featureKey, 5, period.From.Add(15*24*time.Hour))
	}

	chargeInputs := []struct {
		Name   string
		Amount int64
	}{
		{Name: deletedLineIssuanceDeletedLineName, Amount: 5},
		{Name: deletedLineIssuanceRetainedLineName, Amount: 10},
	}
	intents := make([]charges.ChargeIntent, 0, len(chargeInputs))
	for _, chargeInput := range chargeInputs {
		price := productcatalog.NewPriceFrom(productcatalog.FlatPrice{
			Amount:      alpacadecimal.NewFromInt(chargeInput.Amount),
			PaymentTerm: productcatalog.InAdvancePaymentTerm,
		})
		if chargeType == meta.ChargeTypeUsageBased {
			price = productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: alpacadecimal.NewFromInt(chargeInput.Amount / 5)})
		}

		intents = append(intents, s.CreateMockChargeIntent(CreateMockChargeIntentInput{
			Customer:       cust.GetID(),
			Currency:       USD,
			ServicePeriod:  period,
			SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
			Price:          price,
			ProRating: productcatalog.ProRatingConfig{
				Enabled: true,
				Mode:    productcatalog.ProRatingModeProratePrices,
			},
			FeatureKey:        featureKey,
			Name:              chargeInput.Name,
			ManagedBy:         billing.SubscriptionManagedLine,
			UniqueReferenceID: chargeInput.Name,
		}))
	}

	created, err := s.Charges.Create(ctx, charges.CreateInput{Namespace: ns, Intents: charges.NewCreateChargeIntents(intents...), ChangeSource: billing.ChangeSourceSystem})
	require.NoError(t, err)
	require.Len(t, created, 2)
	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     lo.ToPtr(clock.Now()),
	})
	require.NoError(t, err)
	require.Len(t, invoices, 1)
	invoice := invoices[0]
	if chargeType == meta.ChargeTypeUsageBased {
		require.Equal(t, billing.StandardInvoiceStatusDraftWaitingForCollection, invoice.Status)
		clock.FreezeTime(invoice.DefaultCollectionAtForStandardInvoice())
		defer clock.UnFreeze()
		invoice, err = s.BillingService.AdvanceInvoice(ctx, invoice.GetInvoiceID())
		require.NoError(t, err)
	}

	require.Equal(t, billing.StandardInvoiceStatusDraftWaitingAutoApproval, invoice.Status)
	require.NotNil(t, invoice.DraftUntil)
	require.Len(t, invoice.Lines.OrEmpty(), 2)
	fixture := deletedLineIssuanceInvoice{
		Customer: cust.GetID(),
		Invoice:  invoice,
		LinesByName: lo.KeyBy(invoice.Lines.OrEmpty(), func(line *billing.StandardLine) string {
			return line.Name
		}),
		ChargesByLineName: make(map[string]meta.ChargeID, 2),
	}
	require.Len(t, fixture.LinesByName, 2)
	for lineName, expectedAmount := range map[string]float64{
		deletedLineIssuanceDeletedLineName:  5,
		deletedLineIssuanceRetainedLineName: 10,
	} {
		line := fixture.LinesByName[lineName]
		require.NotNil(t, line)
		require.NotNil(t, line.ChargeID)
		chargeID := meta.ChargeID{Namespace: ns, ID: *line.ChargeID}
		fixture.ChargesByLineName[lineName] = chargeID
		s.RequireChargeStatus(chargeID, processingStatus)
		s.RequireTotals(billingtest.ExpectedTotals{Amount: expectedAmount, Total: expectedAmount}, line.Totals)
	}

	return fixture
}

// Reproduces: a custom-currency credit_then_invoice usage charge whose service
// period has already started stays in `created` with no advance_after and no
// resolved cost basis, because nothing schedules the customer for the advance
// job. credit_only charges are auto-advanced on create; credit_then_invoice
// ones are not, and the advance job only lists customers with a non-null
// advance_after <= now.
func (s *CreditThenInvoiceTestSuite) TestUsageBasedChargeInsideServicePeriodIsScheduledForAdvancing() {
	t := s.T()
	ctx := t.Context()
	ns := s.GetUniqueNamespace("charges-cti-usage-stuck-created")
	defaults := s.TaxCodeEnv.ProvisionDefaultTaxCodes(t, ns)

	sandboxApp := s.InstallSandboxApp(t, ns)
	_ = s.ProvisionBillingProfile(ctx, ns, sandboxApp.GetID(), billingtest.WithManualApproval())
	cust := s.CreateLedgerBackedCustomer(ns, "pixelforge-invoice")
	feature := s.SetupApiRequestsTotalFeature(ctx, ns)
	t.Cleanup(feature.Cleanup)

	servicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC),
	}

	clock.FreezeTime(servicePeriod.From.Add(-time.Hour))
	defer clock.UnFreeze()

	// given:
	// - a custom currency with a dynamic USD cost basis
	// - a subscription-managed credit_then_invoice usage charge created at its service period start
	uicr := s.CreateCustomCurrency(ns, "UICR")
	_, err := s.CurrencyService.CreateCostBasis(ctx, currencies.CreateCostBasisInput{
		Namespace:  ns,
		CurrencyID: uicr.ID,
		FiatCode:   USD,
		Rate:       alpacadecimal.NewFromFloat(0.01),
	})
	s.Require().NoError(err)

	usd, err := currencyx.NewFiatCurrency(USD)
	s.Require().NoError(err)

	clock.FreezeTime(servicePeriod.From)

	created, err := s.Charges.Create(ctx, charges.CreateInput{
		ChangeSource: billing.ChangeSourceSystem,
		Namespace:    ns,
		Intents: charges.NewCreateChargeIntents(usagebased.Intent{
			Intent: meta.Intent{
				ManagedBy:         billing.SubscriptionManagedLine,
				UniqueReferenceID: lo.ToPtr("stuck-created-generations"),
				CustomerID:        cust.ID,
				Currency:          uicr,
				TaxConfig: productcatalog.TaxCodeConfig{
					TaxCodeID: defaults.InvoicingTaxCodeID,
				},
			},
			IntentMutableFields: usagebased.IntentMutableFields{
				IntentMutableFields: meta.IntentMutableFields{
					Name:              "generations",
					ServicePeriod:     servicePeriod,
					FullServicePeriod: servicePeriod,
					BillingPeriod:     servicePeriod,
				},
				InvoiceAt: servicePeriod.To,
				Price: *productcatalog.NewPriceFrom(productcatalog.UnitPrice{
					Amount: alpacadecimal.NewFromInt(2),
				}),
			},
			SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
			FeatureKey:     feature.Feature.Key,
			CostBasis:      lo.ToPtr(costbasis.NewIntent(costbasis.DynamicIntent{FiatCurrency: usd})),
		}),
	})
	s.Require().NoError(err)
	s.Require().Len(created, 1)

	usageBasedCharge, err := created[0].AsUsageBasedCharge()
	s.Require().NoError(err)
	charge, err := usageBasedCharge.AsCreditThenInvoice()
	s.Require().NoError(err)
	t.Logf("after create: status=%s advanceAfter=%v resolvedCostBasis=%v", charge.Status, charge.State.AdvanceAfter, charge.State.ResolvedCostBasis)

	// when:
	// - a few minutes pass inside the service period
	// - the advance job runs: list customers with advance_after <= now, advance each of them
	clock.FreezeTime(servicePeriod.From.Add(7 * time.Minute))

	customersToAdvance, err := s.Charges.ListCustomersToAdvance(ctx, charges.ListCustomersToAdvanceInput{
		Namespaces:      []string{ns},
		AdvanceAfterLTE: clock.Now(),
	})
	s.Require().NoError(err)
	t.Logf("advance job sees customers: %v", customersToAdvance.Items)

	for _, customerID := range customersToAdvance.Items {
		_, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{Customer: customerID})
		s.Require().NoError(err)
	}

	// then:
	// - the charge is active with its cost basis resolved and the next advance scheduled at period end
	afterJob := s.MustGetChargeByID(charge.GetChargeID())
	usageBasedAfterJobUsage, err := afterJob.AsUsageBasedCharge()
	s.Require().NoError(err)
	afterJobUsage, err := usageBasedAfterJobUsage.AsCreditThenInvoice()
	s.Require().NoError(err)
	s.Equal(usagebased.StatusActive, afterJobUsage.Status, "advance job never schedules a credit_then_invoice usage charge sitting in created")
	s.NotNil(afterJobUsage.State.ResolvedCostBasis)
	if s.NotNil(afterJobUsage.State.AdvanceAfter) {
		s.True(servicePeriod.To.Equal(*afterJobUsage.State.AdvanceAfter))
	}

	// - the state machine itself is able to activate the charge once anything advances the customer
	s.Run("advancing the customer directly activates the charge", func() {
		_, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{Customer: cust.GetID()})
		s.Require().NoError(err)

		active := s.RequireCreditThenInvoiceChargeStatus(charge.GetChargeID(), usagebased.StatusActive)
		s.Require().NotNil(active.State.AdvanceAfter)
		s.True(servicePeriod.To.Equal(*active.State.AdvanceAfter))
		s.NotNil(active.State.ResolvedCostBasis)
	})
}

// A seat-based subscription is moved from another billing system in the middle of a period that
// was already paid there. The plan fee covers the first seat and a seat add-on carries the rest,
// so every invoice has two lines.
func (s *CreditThenInvoiceTestSuite) TestSubscriptionBillingStartProratesSeats() {
	// Given a Team subscription at $16 per seat per month, billed in advance, with 10 seats: the
	// plan fee and 9 add-on seats. It starts on November 25 and bills on the 1st of each month.
	// The service until December 17 was paid elsewhere, so billing starts there, inside a billing
	// period. The seat count changes while the service is still unbilled.
	ctx := s.T().Context()
	ns := s.GetUniqueNamespace("subscription-billing-start-seats")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)
	customInvoicing := s.SetupCustomInvoicing(ns)
	s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(), billingtest.WithManualApproval())
	cust := s.CreateLedgerBackedCustomer(ns, "test-subject")

	start := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	billingAnchor := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	billingStartsAt := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	january := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	february := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)

	// The catalog exists before the subscription: an add-on can only be attached once it is active.
	catalogPublishedAt := start.Add(-time.Hour)
	clock.FreezeTime(catalogPublishedAt)
	defer clock.UnFreeze()

	monthly := datetime.MustParseDuration(s.T(), "P1M")
	seatPrice := productcatalog.NewPriceFrom(productcatalog.FlatPrice{
		Amount:      alpacadecimal.NewFromInt(16),
		PaymentTerm: productcatalog.InAdvancePaymentTerm,
	})

	seats, err := s.AddonService.CreateAddon(ctx, addon.CreateAddonInput{
		NamespacedModel: models.NamespacedModel{Namespace: ns},
		Addon: productcatalog.Addon{
			AddonMeta: productcatalog.AddonMeta{
				Name:         "Seats",
				Key:          "seats",
				Version:      1,
				Currency:     currencies.NewCurrencyReference(USD),
				InstanceType: productcatalog.AddonInstanceTypeMultiple,
			},
			RateCards: productcatalog.RateCards{&productcatalog.FlatFeeRateCard{
				RateCardMeta:   productcatalog.RateCardMeta{Key: "seat", Name: "Seats", Price: seatPrice},
				BillingCadence: &monthly,
			}},
		},
	})
	s.Require().NoError(err)

	seats, err = s.AddonService.PublishAddon(ctx, addon.PublishAddonInput{
		NamespacedID:    seats.NamespacedID,
		EffectivePeriod: productcatalog.EffectivePeriod{EffectiveFrom: &catalogPublishedAt},
	})
	s.Require().NoError(err)

	clock.FreezeTime(start)
	defer clock.UnFreeze()

	team, err := s.PlanService.CreatePlan(ctx, plan.CreatePlanInput{
		NamespacedModel: models.NamespacedModel{Namespace: ns},
		Plan: productcatalog.Plan{
			PlanMeta: productcatalog.PlanMeta{
				Name:           "Team",
				Key:            "team",
				Version:        1,
				Currency:       currencies.NewCurrencyReference(USD),
				BillingCadence: monthly,
				SettlementMode: productcatalog.CreditThenInvoiceSettlementMode,
				ProRatingConfig: productcatalog.ProRatingConfig{
					Enabled: true,
					Mode:    productcatalog.ProRatingModeProratePrices,
				},
			},
			Phases: []productcatalog.Phase{{
				PhaseMeta: productcatalog.PhaseMeta{Key: "paid", Name: "Paid"},
				RateCards: productcatalog.RateCards{&productcatalog.FlatFeeRateCard{
					RateCardMeta:   productcatalog.RateCardMeta{Key: "team-plan-fee", Name: "Team plan fee", Price: seatPrice},
					BillingCadence: &monthly,
				}},
			}},
		},
	})
	s.Require().NoError(err)

	_, err = s.PlanAddonService.CreatePlanAddon(ctx, planaddon.CreatePlanAddonInput{
		NamespacedModel: models.NamespacedModel{Namespace: ns},
		PlanID:          team.ID,
		AddonID:         seats.ID,
		FromPlanPhase:   "paid",
	})
	s.Require().NoError(err)

	subscriptionPlan, err := s.SubscriptionPlanAdapter.GetVersion(ctx, ns, productcatalogsubscription.PlanRefInput{
		Key:     team.Key,
		Version: lo.ToPtr(1),
	})
	s.Require().NoError(err)

	view, err := s.SubscriptionWorkflowService.CreateFromPlan(ctx, subscriptionworkflow.CreateSubscriptionWorkflowInput{
		ChangeSubscriptionWorkflowInput: subscriptionworkflow.ChangeSubscriptionWorkflowInput{
			Timing: subscription.Timing{Custom: &start},
			Name:   "Team",
		},
		Namespace:       ns,
		CustomerID:      cust.ID,
		BillingAnchor:   &billingAnchor,
		BillingStartsAt: &billingStartsAt,
	}, subscriptionPlan)
	s.Require().NoError(err)

	_, seatAddon, err := s.SubscriptionWorkflowService.AddAddon(ctx, view.Subscription.NamespacedID, subscriptionworkflow.AddAddonWorkflowInput{
		AddonID:         seats.ID,
		InitialQuantity: 9,
		Timing:          subscription.Timing{Enum: lo.ToPtr(subscription.TimingImmediate)},
	})
	s.Require().NoError(err)

	type billedFee struct {
		Name          string
		ServicePeriod timeutil.ClosedPeriod
		InvoiceAt     time.Time
		Amount        float64
	}

	restOfDecember := timeutil.ClosedPeriod{From: billingStartsAt, To: january}
	fullJanuary := timeutil.ClosedPeriod{From: january, To: february}

	// provisionedFees returns the fees the subscription has charges for.
	provisionedFees := func() []billedFee {
		result, err := s.Charges.ListCharges(ctx, charges.ListChargesInput{
			Namespace:      ns,
			SubscriptionID: filter.NewULIDIn(view.Subscription.ID),
		})
		s.Require().NoError(err)

		fees := make([]billedFee, 0, len(result.Items))
		for _, item := range result.Items {
			charge, err := item.AsFlatFeeCharge()
			s.Require().NoError(err)

			intent := charge.Intent.GetBaseIntent()
			fees = append(fees, billedFee{
				Name:          intent.Name,
				ServicePeriod: intent.ServicePeriod,
				InvoiceAt:     intent.InvoiceAt,
				Amount:        charge.State.AmountAfterProration.InexactFloat64(),
			})
		}

		return fees
	}

	// When the subscription is synced at its start.
	s.Require().NoError(s.SubscriptionSync.SyncByID(ctx, view.Subscription.NamespacedID, clock.Now()))

	// Then nothing exists for the service paid elsewhere. December is billed from the billing
	// start only, 15 of its 31 days, and January in full.
	s.ElementsMatch([]billedFee{
		{Name: "Team plan fee", ServicePeriod: restOfDecember, InvoiceAt: billingStartsAt, Amount: 7.74},
		{Name: "Seats", ServicePeriod: restOfDecember, InvoiceAt: billingStartsAt, Amount: 69.68},
		{Name: "Team plan fee", ServicePeriod: fullJanuary, InvoiceAt: january, Amount: 16},
		{Name: "Seats", ServicePeriod: fullJanuary, InvoiceAt: january, Amount: 144},
	}, provisionedFees())

	// changeSeats sets the number of add-on seats at the given time and syncs the subscription.
	changeSeats := func(at time.Time, quantity int) {
		clock.FreezeTime(at)
		defer clock.UnFreeze()

		_, _, err := s.SubscriptionWorkflowService.ChangeAddonQuantity(ctx, view.Subscription.NamespacedID, subscriptionworkflow.ChangeAddonQuantityWorkflowInput{
			SubscriptionAddonID: seatAddon.NamespacedID,
			Quantity:            quantity,
			Timing:              subscription.Timing{Enum: lo.ToPtr(subscription.TimingImmediate)},
		})
		s.Require().NoError(err)

		s.Require().NoError(s.SubscriptionSync.SyncByID(ctx, view.Subscription.NamespacedID, clock.Now()))
	}

	// When 2 seats are removed in the short first billing period, before billing starts.
	changeSeats(time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), 7)

	// Then the change adds no fee for the time before the billing start, and the seat fees from
	// the billing start follow the 7 add-on seats.
	s.ElementsMatch([]billedFee{
		{Name: "Team plan fee", ServicePeriod: restOfDecember, InvoiceAt: billingStartsAt, Amount: 7.74},
		{Name: "Seats", ServicePeriod: restOfDecember, InvoiceAt: billingStartsAt, Amount: 54.19},
		{Name: "Team plan fee", ServicePeriod: fullJanuary, InvoiceAt: january, Amount: 16},
		{Name: "Seats", ServicePeriod: fullJanuary, InvoiceAt: january, Amount: 112},
	}, provisionedFees())

	// When 7 seats are added in December, still before billing starts.
	changeSeats(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), 14)

	// Then there is still no fee for the time before the billing start. The seat fees follow the
	// 14 add-on seats in effect at the billing start, and December is prorated to 15 of 31 days.
	decemberFees := []billedFee{
		{Name: "Team plan fee", ServicePeriod: restOfDecember, InvoiceAt: billingStartsAt, Amount: 7.74},
		{Name: "Seats", ServicePeriod: restOfDecember, InvoiceAt: billingStartsAt, Amount: 108.39},
	}
	januaryFees := []billedFee{
		{Name: "Team plan fee", ServicePeriod: fullJanuary, InvoiceAt: january, Amount: 16},
		{Name: "Seats", ServicePeriod: fullJanuary, InvoiceAt: january, Amount: 224},
	}
	s.ElementsMatch(slices.Concat(decemberFees, januaryFees), provisionedFees())

	// invoiceDueFees invoices what is due at the given time and returns the fees on the invoice.
	invoiceDueFees := func(at time.Time) (billing.StandardInvoice, []billedFee) {
		clock.FreezeTime(at)
		defer clock.UnFreeze()

		invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
			Customer: cust.GetID(),
			AsOf:     &at,
		})
		s.Require().NoError(err)
		s.Require().Len(invoices, 1)

		fees := lo.Map(invoices[0].Lines.OrEmpty(), func(line *billing.StandardLine, _ int) billedFee {
			return billedFee{
				Name:          line.Name,
				ServicePeriod: line.Period,
				InvoiceAt:     line.InvoiceAt,
				Amount:        line.Totals.Total.InexactFloat64(),
			}
		})

		return invoices[0], fees
	}

	// When invoicing is attempted a second before the billing start.
	justBeforeBillingStart := billingStartsAt.Add(-time.Second)
	clock.FreezeTime(justBeforeBillingStart)
	defer clock.UnFreeze()

	_, err = s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     &justBeforeBillingStart,
	})

	// Then there is nothing to invoice yet.
	s.Require().ErrorIs(err, billing.ErrInvoiceCreateNoLines)

	// When the billing start arrives.
	firstInvoice, firstFees := invoiceDueFees(billingStartsAt)

	// Then the first invoice has the two fees for the rest of December and nothing for the seats
	// held before the billing start.
	s.ElementsMatch(decemberFees, firstFees)
	s.RequireTotals(billingtest.ExpectedTotals{Amount: 116.13, Total: 116.13}, firstInvoice.Totals)

	// When January starts.
	secondInvoice, secondFees := invoiceDueFees(january)

	// Then the full month is invoiced for all 15 seats.
	s.ElementsMatch(januaryFees, secondFees)
	s.RequireTotals(billingtest.ExpectedTotals{Amount: 240, Total: 240}, secondInvoice.Totals)
}
