package httpdriver

import (
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/invopop/gobl/currency"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/app"
	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func (s *ProfileTaxConfigTestSuite) TestUpdateStandardInvoicePersistsSupplierTaxCode() {
	ctx := s.T().Context()

	// given: a draft standard invoice
	// when: its supplier tax code is set, then cleared, by an update
	// then: each change is persisted and read back

	taxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), s.namespace, app.AppTypeStripe, "txcd_30000000")
	s.seedLegacyProfile(taxCode.ID)
	cust := s.CreateTestCustomer(s.namespace, "supplier-tax-code")

	now := time.Now().Truncate(time.Microsecond).UTC()

	_, err := s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     cust.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
			billing.NewFlatFeeGatheringLine(billing.NewFlatFeeLineInput{
				Namespace:     s.namespace,
				Period:        timeutil.ClosedPeriod{From: now, To: now.Add(24 * time.Hour)},
				InvoiceAt:     now,
				ManagedBy:     billing.ManuallyManagedLine,
				Name:          "supplier tax code",
				PerUnitAmount: alpacadecimal.NewFromFloat(100),
				PaymentTerm:   productcatalog.InAdvancePaymentTerm,
			}),
		}),
	})
	s.Require().NoError(err)

	invoices, err := s.BillingService.InvoicePendingLines(ctx, billing.InvoicePendingLinesInput{
		Customer: cust.GetID(),
		AsOf:     &now,
	})
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)

	invoiceID := invoices[0].GetInvoiceID()

	setSupplierTaxCode := func(taxCode *string) {
		_, err := s.BillingService.UpdateStandardInvoice(ctx, billing.UpdateStandardInvoiceInput{
			Invoice:      invoiceID,
			ChangeSource: billing.ChangeSourceSystem,
			EditFn: func(invoice *billing.StandardInvoice) error {
				invoice.Supplier.TaxCode = taxCode

				return nil
			},
		})
		s.Require().NoError(err)
	}

	reloadSupplierTaxCode := func() *string {
		reloaded, err := s.BillingService.GetStandardInvoiceById(ctx, billing.GetStandardInvoiceByIdInput{
			Invoice: invoiceID,
		})
		s.Require().NoError(err)

		return reloaded.Supplier.TaxCode
	}

	setSupplierTaxCode(lo.ToPtr("DE123456789"))
	s.Require().Equal(lo.ToPtr("DE123456789"), reloadSupplierTaxCode())

	setSupplierTaxCode(nil)
	s.Require().Nil(reloadSupplierTaxCode())
}
