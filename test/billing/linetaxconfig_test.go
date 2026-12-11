package billing

import (
	"slices"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/invopop/gobl/currency"
	"github.com/samber/lo"
	"github.com/stretchr/testify/suite"

	"github.com/openmeterio/openmeter/openmeter/app"
	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/ent/db"
	billinginvoicelinedb "github.com/openmeterio/openmeter/openmeter/ent/db/billinginvoiceline"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/taxcode"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// LineTaxConfigTestSuite covers how invoice lines store their tax identity: the domain only
// carries the Tax Code ID and behavior (tax_code_id/tax_behavior columns) and the invoicing app
// tax code stamp.
type LineTaxConfigTestSuite struct {
	BaseSuite
}

func TestLineTaxConfig(t *testing.T) {
	suite.Run(t, new(LineTaxConfigTestSuite))
}

// createPendingLines creates one flat fee pending line per entry, named by the map key and
// carrying the given tax config.
func (s *LineTaxConfigTestSuite) createPendingLines(namespace string, cust *customer.Customer, now time.Time, lines map[string]*productcatalog.TaxCodeConfig) *billing.CreatePendingInvoiceLinesResult {
	s.T().Helper()

	gatheringLines := make([]billing.GatheringLine, 0, len(lines))
	for name, taxConfig := range lines {
		line := billing.NewFlatFeeGatheringLine(billing.NewFlatFeeLineInput{
			Namespace:     namespace,
			Period:        timeutil.ClosedPeriod{From: now, To: now.Add(24 * time.Hour)},
			InvoiceAt:     now,
			ManagedBy:     billing.ManuallyManagedLine,
			Name:          name,
			PerUnitAmount: alpacadecimal.NewFromFloat(100),
			PaymentTerm:   productcatalog.InAdvancePaymentTerm,
		})
		line.TaxConfig = taxConfig

		gatheringLines = append(gatheringLines, line)
	}

	res, err := s.BillingService.CreatePendingInvoiceLines(s.T().Context(), billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     cust.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines:        billing.NewCreatePendingInvoiceLines(gatheringLines),
	})
	s.Require().NoError(err)
	s.Require().Len(res.Lines, len(lines))

	return res
}

// storedLine reads the persisted invoice line row.
func (s *LineTaxConfigTestSuite) storedLine(lineID string) *db.BillingInvoiceLine {
	s.T().Helper()

	row, err := s.DBClient.BillingInvoiceLine.Query().Where(billinginvoicelinedb.ID(lineID)).Only(s.T().Context())
	s.Require().NoError(err)

	return row
}

// TestNewLinesStoreTaxIdentityInColumns checks that new gathering and standard lines keep the
// tax identity in the tax_code_id/tax_behavior columns.
func (s *LineTaxConfigTestSuite) TestNewLinesStoreTaxIdentityInColumns() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("ns-line-tax-identity-columns")
	now := time.Now().Truncate(time.Microsecond).In(time.UTC)

	// given: a customer, a Tax Code with a Stripe mapping and one without
	sandboxApp := s.InstallSandboxApp(s.T(), namespace)
	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID())
	cust := s.CreateTestCustomer(namespace, "test")
	mappedTaxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_10000000")
	unmappedTaxCode := s.TaxCodeEnv.CreateTaxCode(s.T(), namespace)

	// when: pending lines are created
	pending := s.createPendingLines(namespace, cust, now, map[string]*productcatalog.TaxCodeConfig{
		"mapped":        {Behavior: lo.ToPtr(productcatalog.ExclusiveTaxBehavior), TaxCodeID: mappedTaxCode.ID},
		"unmapped":      {TaxCodeID: unmappedTaxCode.ID},
		"behavior-only": {Behavior: lo.ToPtr(productcatalog.InclusiveTaxBehavior)},
	})

	// then: gathering lines have the columns set
	gatheringByName := lo.KeyBy(pending.Lines, func(line billing.GatheringLine) string { return line.Name })

	gatheringMapped := s.storedLine(gatheringByName["mapped"].ID)
	s.Equal(mappedTaxCode.ID, lo.FromPtr(gatheringMapped.TaxCodeID))
	s.Equal(productcatalog.ExclusiveTaxBehavior, lo.FromPtr(gatheringMapped.TaxBehavior))

	gatheringUnmapped := s.storedLine(gatheringByName["unmapped"].ID)
	s.Equal(unmappedTaxCode.ID, lo.FromPtr(gatheringUnmapped.TaxCodeID))
	s.Nil(gatheringUnmapped.TaxBehavior)

	gatheringBehaviorOnly := s.storedLine(gatheringByName["behavior-only"].ID)
	s.Nil(gatheringBehaviorOnly.TaxCodeID)
	s.Equal(productcatalog.InclusiveTaxBehavior, lo.FromPtr(gatheringBehaviorOnly.TaxBehavior))

	// when: the pending lines are collected into a draft invoice
	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     &now,
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)

	// then: standard lines have the columns set
	standardByName := lo.KeyBy(invoices[0].Lines.OrEmpty(), func(line *billing.StandardLine) string { return line.Name })
	s.Require().Len(standardByName, 3)

	standardMapped := s.storedLine(standardByName["mapped"].ID)
	s.Equal(mappedTaxCode.ID, lo.FromPtr(standardMapped.TaxCodeID))
	s.Equal(productcatalog.ExclusiveTaxBehavior, lo.FromPtr(standardMapped.TaxBehavior))

	standardUnmapped := s.storedLine(standardByName["unmapped"].ID)
	s.Equal(unmappedTaxCode.ID, lo.FromPtr(standardUnmapped.TaxCodeID))
	s.Nil(standardUnmapped.TaxBehavior)

	standardBehaviorOnly := s.storedLine(standardByName["behavior-only"].ID)
	s.Nil(standardBehaviorOnly.TaxCodeID)
	s.Equal(productcatalog.InclusiveTaxBehavior, lo.FromPtr(standardBehaviorOnly.TaxBehavior))
}

// TestDraftLineWithDeletedTaxCodeCanBeResaved checks that a draft line inheriting a soft-deleted
// Tax Code still passes calculation and upsert and keeps referencing it.
func (s *LineTaxConfigTestSuite) TestDraftLineWithDeletedTaxCodeCanBeResaved() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("ns-line-tax-deleted-resave")
	now := time.Now().Truncate(time.Microsecond).In(time.UTC)

	// given: a pending line referencing a Tax Code that is deleted before the line is collected
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), namespace)
	sandboxApp := s.InstallSandboxApp(s.T(), namespace)
	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID())
	cust := s.CreateTestCustomer(namespace, "test")
	taxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_10000000")

	s.createPendingLines(namespace, cust, now, map[string]*productcatalog.TaxCodeConfig{
		"taxed": {Behavior: lo.ToPtr(productcatalog.InclusiveTaxBehavior), TaxCodeID: taxCode.ID},
	})
	s.Require().NoError(s.TaxCodeEnv.Service.DeleteTaxCode(ctx, taxcode.DeleteTaxCodeInput{NamespacedID: taxCode.NamespacedID}))

	// when: the line is collected into a draft invoice
	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     &now,
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)
	invoice := invoices[0]

	// then: the line row references the deleted Tax Code
	collectedRow := s.storedLine(invoice.Lines.OrEmpty()[0].ID)
	s.Equal(taxCode.ID, lo.FromPtr(collectedRow.TaxCodeID))

	// when: the draft line is edited and re-saved
	edited, err := s.BillingService.UpdateStandardInvoice(ctx, billing.UpdateStandardInvoiceInput{
		Invoice:      invoice.GetInvoiceID(),
		ChangeSource: billing.ChangeSourceSystem,
		EditFn: func(invoice *billing.StandardInvoice) error {
			for _, line := range invoice.Lines.OrEmpty() {
				line.Name = "edited name"
			}

			return nil
		},
	})

	// then: calculation and upsert succeed and the line still references the deleted Tax Code
	s.Require().NoError(err)
	s.Require().Len(edited.Lines.OrEmpty(), 1)
	s.Equal("edited name", edited.Lines.OrEmpty()[0].Name)
	s.Equal(taxCode.ID, edited.Lines.OrEmpty()[0].TaxConfig.TaxCodeID)

	editedRow := s.storedLine(edited.Lines.OrEmpty()[0].ID)
	s.Equal(taxCode.ID, lo.FromPtr(editedRow.TaxCodeID))
}

// TestInvoicingAppTaxCodeRoundTrip checks that a standard line reads back the invoicing app tax code
// stamp as stored (a code, or "" for "stamped, provider default") and that a line that was never
// stamped reads NULL, which bills like the provider default.
func (s *LineTaxConfigTestSuite) TestInvoicingAppTaxCodeRoundTrip() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("ns-line-tax-app-code-roundtrip")
	now := time.Now().Truncate(time.Microsecond).In(time.UTC)

	// given: a draft invoice with a standard line
	sandboxApp := s.InstallSandboxApp(s.T(), namespace)
	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID())
	cust := s.CreateTestCustomer(namespace, "test")
	taxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_10000000")

	s.createPendingLines(namespace, cust, now, map[string]*productcatalog.TaxCodeConfig{
		"taxed": {Behavior: lo.ToPtr(productcatalog.ExclusiveTaxBehavior), TaxCodeID: taxCode.ID},
	})

	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     &now,
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)

	invoiceID := invoices[0].GetInvoiceID()
	s.Require().Len(invoices[0].Lines.OrEmpty(), 1)
	lineID := invoices[0].Lines.OrEmpty()[0].ID

	// given: the line is turned into one from before stamping, with a NULL stamp
	s.setStoredInvoicingAppTaxCode(lineID, nil)

	// then: the unstamped line reads NULL and bills with the provider default
	s.Nil(s.storedLine(lineID).InvoicingAppTaxCode)

	unstamped := s.readStandardLine(invoiceID, lineID)
	s.Nil(unstamped.InvoicingAppTaxCode)
	s.Equal("", unstamped.BilledTaxCode())

	// when: the line is saved with a stamp
	s.setStoredInvoicingAppTaxCode(lineID, lo.ToPtr("txcd_20000000"))

	// then: the stamp is persisted and read back
	s.Equal("txcd_20000000", lo.FromPtr(s.storedLine(lineID).InvoicingAppTaxCode))

	stamped := s.readStandardLine(invoiceID, lineID)
	s.Equal("txcd_20000000", lo.FromPtr(stamped.InvoicingAppTaxCode))
	s.Equal("txcd_20000000", stamped.BilledTaxCode())

	// when: the line is saved with an empty stamp
	s.setStoredInvoicingAppTaxCode(lineID, lo.ToPtr(""))

	// then: the empty stamp is kept apart from NULL
	stored := s.storedLine(lineID).InvoicingAppTaxCode
	s.Require().NotNil(stored)
	s.Equal("", *stored)

	emptyStamped := s.readStandardLine(invoiceID, lineID)
	s.Require().NotNil(emptyStamped.InvoicingAppTaxCode)
	s.Equal("", emptyStamped.BilledTaxCode())
}

// TestGatheringLinesKeepInvoicingAppTaxCodeNull checks that gathering lines, which share the
// billing_invoice_lines table, never get an invoicing app tax code stamp, on insert or on a later
// upsert.
func (s *LineTaxConfigTestSuite) TestGatheringLinesKeepInvoicingAppTaxCodeNull() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("ns-line-tax-app-code-gathering")
	now := time.Now().Truncate(time.Microsecond).In(time.UTC)

	// given: a pending gathering line
	sandboxApp := s.InstallSandboxApp(s.T(), namespace)
	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID())
	cust := s.CreateTestCustomer(namespace, "test")
	taxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_10000000")

	pending := s.createPendingLines(namespace, cust, now, map[string]*productcatalog.TaxCodeConfig{
		"taxed": {TaxCodeID: taxCode.ID},
	})
	line := pending.Lines[0]

	// then: the insert leaves the column NULL
	s.Nil(s.storedLine(line.ID).InvoicingAppTaxCode)

	// when: the gathering line is upserted again
	_, err := s.BillingService.UpdateGatheringInvoice(ctx, billing.UpdateGatheringInvoiceInput{
		Invoice:      billing.InvoiceID{Namespace: namespace, ID: line.InvoiceID},
		ChangeSource: billing.ChangeSourceAPIRequest,
		EditFn: func(invoice *billing.GatheringInvoice) error {
			edited, ok := invoice.Lines.GetByID(line.ID)
			s.Require().True(ok)

			edited.Name = "edited"

			return invoice.Lines.ReplaceByID(edited)
		},
	})
	s.Require().NoError(err)

	// then: the column is still NULL
	row := s.storedLine(line.ID)
	s.Equal("edited", row.Name)
	s.Nil(row.InvoicingAppTaxCode)
}

// readStandardLine loads a standard line through the billing service.
func (s *LineTaxConfigTestSuite) readStandardLine(invoiceID billing.InvoiceID, lineID string) *billing.StandardLine {
	s.T().Helper()

	invoice, err := s.BillingService.GetStandardInvoiceById(s.T().Context(), billing.GetStandardInvoiceByIdInput{
		Invoice: invoiceID,
		Expand:  billing.StandardInvoiceExpands{billing.StandardInvoiceExpandLines},
	})
	s.Require().NoError(err)

	line := invoice.Lines.GetByID(lineID)
	s.Require().NotNil(line)

	return line
}

// setStoredInvoicingAppTaxCode writes the invoicing app tax code stamp straight into the line row
// (nil clears it to NULL). Going through the invoice update path would restamp the draft.
func (s *LineTaxConfigTestSuite) setStoredInvoicingAppTaxCode(lineID string, code *string) {
	s.T().Helper()

	update := s.DBClient.BillingInvoiceLine.UpdateOneID(lineID)
	if code == nil {
		update = update.ClearInvoicingAppTaxCode()
	} else {
		update = update.SetInvoicingAppTaxCode(*code)
	}

	s.Require().NoError(update.Exec(s.T().Context()))
}

// requireInvoicingAppTaxCode requires the persisted stamp of a line, and the stamp the billing
// service reads back, to be want (nil meaning NULL).
func (s *LineTaxConfigTestSuite) requireInvoicingAppTaxCode(invoiceID billing.InvoiceID, lineID string, want *string) {
	s.T().Helper()

	s.Equal(want, s.storedLine(lineID).InvoicingAppTaxCode, "stored stamp")
	s.Equal(want, s.readStandardLine(invoiceID, lineID).InvoicingAppTaxCode, "stamp read through the billing service")
}

// linesByName indexes an invoice's lines by name.
func linesByName(invoice billing.StandardInvoice) map[string]*billing.StandardLine {
	return lo.SliceToMap(invoice.Lines.OrEmpty(), func(line *billing.StandardLine) (string, *billing.StandardLine) {
		return line.Name, line
	})
}

// TestDraftInvoiceStampsInvoicingAppTaxCode checks that a draft created from pending lines stamps
// each line with the invoicing app's code for its Tax Code, or "" when there is none.
func (s *LineTaxConfigTestSuite) TestDraftInvoiceStampsInvoicingAppTaxCode() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("ns-line-tax-app-code-stamp")
	now := time.Now().Truncate(time.Microsecond).In(time.UTC)

	// given: a sandbox invoicing app and pending lines with a mapped, an unmapped and no Tax Code
	sandboxApp := s.InstallSandboxApp(s.T(), namespace)
	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID())
	cust := s.CreateTestCustomer(namespace, "test")
	mapped := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeSandbox, "sandbox-code")
	stripeOnly := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_10000000")

	s.createPendingLines(namespace, cust, now, map[string]*productcatalog.TaxCodeConfig{
		"mapped":     {TaxCodeID: mapped.ID},
		"stripeOnly": {TaxCodeID: stripeOnly.ID},
		"none":       nil,
	})

	// when: the pending lines are collected into a draft invoice
	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     &now,
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)
	invoice := invoices[0]

	// then: every line carries the stamp of its Tax Code
	lines := linesByName(invoice)
	s.Require().Len(lines, 3)

	s.requireInvoicingAppTaxCode(invoice.GetInvoiceID(), lines["mapped"].ID, lo.ToPtr("sandbox-code"))
	s.requireInvoicingAppTaxCode(invoice.GetInvoiceID(), lines["stripeOnly"].ID, lo.ToPtr(""))
	s.requireInvoicingAppTaxCode(invoice.GetInvoiceID(), lines["none"].ID, lo.ToPtr(""))

	// then: the invoice returned by the collection already has the stamps
	s.Equal("sandbox-code", lo.FromPtr(lines["mapped"].InvoicingAppTaxCode))
	s.Equal("sandbox-code", lines["mapped"].BilledTaxCode())
}

// TestDraftRecalculationStampsUnstampedLine checks that a draft line from before stamping (NULL in
// the database) is stamped by the next draft calculation.
func (s *LineTaxConfigTestSuite) TestDraftRecalculationStampsUnstampedLine() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("ns-line-tax-app-code-restamp-null")
	now := time.Now().Truncate(time.Microsecond).In(time.UTC)

	// given: a draft invoice whose line is mapped for the invoicing app but has a NULL stamp
	sandboxApp := s.InstallSandboxApp(s.T(), namespace)
	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID())
	cust := s.CreateTestCustomer(namespace, "test")
	mapped := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeSandbox, "sandbox-code")

	s.createPendingLines(namespace, cust, now, map[string]*productcatalog.TaxCodeConfig{
		"mapped": {TaxCodeID: mapped.ID},
	})

	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     &now,
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)

	invoiceID := invoices[0].GetInvoiceID()
	lineID := linesByName(invoices[0])["mapped"].ID

	s.setStoredInvoicingAppTaxCode(lineID, nil)
	s.requireInvoicingAppTaxCode(invoiceID, lineID, nil)

	// when: the draft is edited, which recalculates it
	_, err = s.BillingService.UpdateStandardInvoice(ctx, billing.UpdateStandardInvoiceInput{
		Invoice:      invoiceID,
		ChangeSource: billing.ChangeSourceSystem,
		EditFn: func(invoice *billing.StandardInvoice) error {
			invoice.Description = lo.ToPtr("edited")

			return nil
		},
	})
	s.Require().NoError(err)

	// then: the line is stamped
	s.requireInvoicingAppTaxCode(invoiceID, lineID, lo.ToPtr("sandbox-code"))
}

// TestInvoicingAppTaxCodeRestampedInDraftAndFrozenAfter checks that a mapping added while the
// invoice is a draft reaches the line on the next draft calculation, and that a mapping added
// after the invoice left draft does not.
func (s *LineTaxConfigTestSuite) TestInvoicingAppTaxCodeRestampedInDraftAndFrozenAfter() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("ns-line-tax-app-code-freeze")
	now := time.Now().Truncate(time.Microsecond).In(time.UTC)

	// given: a draft waiting for manual approval, with two lines whose Tax Codes only map Stripe, so both start stamped empty
	sandboxApp := s.InstallSandboxApp(s.T(), namespace)
	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID(), WithBillingProfileEditFn(func(profile *billing.CreateProfileInput) {
		profile.WorkflowConfig.Invoicing.AutoAdvance = false
		profile.WorkflowConfig.Invoicing.DraftPeriod = lo.Must(datetime.ISODurationString("PT0S").Parse())
	}))
	cust := s.CreateTestCustomer(namespace, "test")
	editedInDraft := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_10000000")
	editedAfterDraft := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_20000000")

	s.createPendingLines(namespace, cust, now, map[string]*productcatalog.TaxCodeConfig{
		"editedInDraft":    {TaxCodeID: editedInDraft.ID},
		"editedAfterDraft": {TaxCodeID: editedAfterDraft.ID},
	})

	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     &now,
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)
	s.Require().Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoices[0].Status)

	invoiceID := invoices[0].GetInvoiceID()
	lines := linesByName(invoices[0])
	inDraftLineID := lines["editedInDraft"].ID
	afterDraftLineID := lines["editedAfterDraft"].ID

	s.requireInvoicingAppTaxCode(invoiceID, inDraftLineID, lo.ToPtr(""))
	s.requireInvoicingAppTaxCode(invoiceID, afterDraftLineID, lo.ToPtr(""))

	// when: a sandbox mapping is added and the draft is recalculated
	s.addSandboxMapping(editedInDraft, "sandbox-in-draft")

	_, err = s.BillingService.UpdateStandardInvoice(ctx, billing.UpdateStandardInvoiceInput{
		Invoice:      invoiceID,
		ChangeSource: billing.ChangeSourceSystem,
		EditFn: func(invoice *billing.StandardInvoice) error {
			invoice.Description = lo.ToPtr("edited")

			return nil
		},
	})
	s.Require().NoError(err)

	// then: the line picks the new mapping up, the other stays empty
	s.requireInvoicingAppTaxCode(invoiceID, inDraftLineID, lo.ToPtr("sandbox-in-draft"))
	s.requireInvoicingAppTaxCode(invoiceID, afterDraftLineID, lo.ToPtr(""))

	// when: the invoice leaves draft and a sandbox mapping is added afterwards
	approved, err := s.BillingService.ApproveInvoice(ctx, invoiceID)
	s.Require().NoError(err)
	s.Require().Equal(billing.StandardInvoiceStatusPaid, approved.Status)

	s.addSandboxMapping(editedAfterDraft, "sandbox-after-draft")

	// then: both stamps are frozen, in the database and through the billing service
	s.requireInvoicingAppTaxCode(invoiceID, inDraftLineID, lo.ToPtr("sandbox-in-draft"))
	s.requireInvoicingAppTaxCode(invoiceID, afterDraftLineID, lo.ToPtr(""))

	s.Equal("", s.readStandardLine(invoiceID, afterDraftLineID).BilledTaxCode())
}

// TestInvoicingAppTaxCodeFrozenWhenMappedDuringManualApproval checks that a mapping added while
// the invoice waits in draft.manual_approval_needed does not reach the line when the invoice is
// approved without an edit: approval never recalculates the draft.
func (s *LineTaxConfigTestSuite) TestInvoicingAppTaxCodeFrozenWhenMappedDuringManualApproval() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("ns-line-tax-app-code-manual-approval")
	now := time.Now().Truncate(time.Microsecond).In(time.UTC)

	// given: a draft waiting for manual approval, with a line stamped empty
	sandboxApp := s.InstallSandboxApp(s.T(), namespace)
	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID(), WithBillingProfileEditFn(func(profile *billing.CreateProfileInput) {
		profile.WorkflowConfig.Invoicing.AutoAdvance = false
		profile.WorkflowConfig.Invoicing.DraftPeriod = lo.Must(datetime.ISODurationString("PT0S").Parse())
	}))
	cust := s.CreateTestCustomer(namespace, "test")
	stripeOnly := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeStripe, "txcd_10000000")

	s.createPendingLines(namespace, cust, now, map[string]*productcatalog.TaxCodeConfig{
		"line": {TaxCodeID: stripeOnly.ID},
	})

	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     &now,
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)
	s.Require().Equal(billing.StandardInvoiceStatusDraftManualApprovalNeeded, invoices[0].Status)

	invoiceID := invoices[0].GetInvoiceID()
	lineID := linesByName(invoices[0])["line"].ID
	s.requireInvoicingAppTaxCode(invoiceID, lineID, lo.ToPtr(""))

	// when: a sandbox mapping is added while waiting, then the invoice is approved without an edit
	s.addSandboxMapping(stripeOnly, "sandbox-late")

	approved, err := s.BillingService.ApproveInvoice(ctx, invoiceID)
	s.Require().NoError(err)
	s.Require().Equal(billing.StandardInvoiceStatusPaid, approved.Status)

	// then: the line keeps the stamp from the last draft calculation
	s.requireInvoicingAppTaxCode(invoiceID, lineID, lo.ToPtr(""))
	s.Equal("", s.readStandardLine(invoiceID, lineID).BilledTaxCode())
}

// addSandboxMapping adds a sandbox app mapping to a Tax Code; mappings can only be added.
func (s *LineTaxConfigTestSuite) addSandboxMapping(tc taxcode.TaxCode, code string) {
	s.T().Helper()

	_, err := s.TaxCodeEnv.Service.UpdateTaxCode(s.T().Context(), taxcode.UpdateTaxCodeInput{
		NamespacedID: tc.NamespacedID,
		Name:         tc.Name,
		Description:  tc.Description,
		AppMappings:  append(slices.Clone(tc.AppMappings), taxcode.TaxCodeAppMapping{AppType: app.AppTypeSandbox, TaxCode: code}),
		Metadata:     tc.Metadata,
		Annotations:  tc.Annotations,
	})
	s.Require().NoError(err)
}

// TestDeletedTaxCodeStillStamped checks that a line whose Tax Code is soft-deleted after the line
// was created, but before the invoice was calculated, is stamped with that code's mapping.
func (s *LineTaxConfigTestSuite) TestDeletedTaxCodeStillStamped() {
	ctx := s.T().Context()
	namespace := s.GetUniqueNamespace("ns-line-tax-app-code-deleted")
	now := time.Now().Truncate(time.Microsecond).In(time.UTC)

	// given: a pending line with a mapped Tax Code that is deleted before the line is collected
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), namespace)
	sandboxApp := s.InstallSandboxApp(s.T(), namespace)
	s.ProvisionBillingProfile(ctx, namespace, sandboxApp.GetID())
	cust := s.CreateTestCustomer(namespace, "test")
	mapped := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), namespace, app.AppTypeSandbox, "sandbox-code")

	s.createPendingLines(namespace, cust, now, map[string]*productcatalog.TaxCodeConfig{
		"mapped": {TaxCodeID: mapped.ID},
	})
	s.Require().NoError(s.TaxCodeEnv.Service.DeleteTaxCode(ctx, taxcode.DeleteTaxCodeInput{NamespacedID: mapped.NamespacedID}))

	// when: the line is collected into a draft invoice
	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     &now,
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)

	// then: the line carries the deleted Tax Code's mapping
	s.requireInvoicingAppTaxCode(invoices[0].GetInvoiceID(), linesByName(invoices[0])["mapped"].ID, lo.ToPtr("sandbox-code"))
}
