package httpdriver

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/invopop/gobl/currency"

	apiv1models "github.com/openmeterio/openmeter/api/models"
	"github.com/openmeterio/openmeter/openmeter/app"
	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func (s *ProfileTaxConfigTestSuite) TestUpdateStandardInvoiceWithoutLinesIsRejected() {
	ctx := s.T().Context()

	// given: a draft standard invoice with one line
	// when: it is replaced through the API with a body that omits lines
	// then: the request is rejected and the line is kept

	taxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), s.namespace, app.AppTypeStripe, "txcd_40000000")
	s.seedLegacyProfile(taxCode.ID)
	cust := s.CreateTestCustomer(s.namespace, "update-without-lines")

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
				Name:          "kept line",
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

	getRecorder := s.serve(s.handler.GetInvoice().With(GetInvoiceParams{InvoiceID: invoiceID.ID}), http.MethodGet, nil)
	s.Require().Equal(http.StatusOK, getRecorder.Code)

	var invoice apiv1models.Invoice
	s.Require().NoError(json.Unmarshal(getRecorder.Body.Bytes(), &invoice))
	s.Require().NotEmpty(invoice.Lines)

	raw, err := json.Marshal(invoice)
	s.Require().NoError(err)

	var body map[string]any
	s.Require().NoError(json.Unmarshal(raw, &body))
	delete(body, "lines")

	recorder := s.serve(s.handler.UpdateInvoice().With(UpdateInvoiceParams{InvoiceID: invoiceID.ID}), http.MethodPut, body)
	s.Equal(http.StatusBadRequest, recorder.Code, "replacing an invoice without lines must be rejected, not delete its lines")

	reloaded, err := s.BillingService.GetStandardInvoiceById(ctx, billing.GetStandardInvoiceByIdInput{
		Invoice: invoiceID,
		Expand:  billing.StandardInvoiceExpandAll,
	})
	s.Require().NoError(err)
	s.Len(reloaded.Lines.OrEmpty(), 1, "lines must survive a rejected replace")
	s.Nil(reloaded.Lines.OrEmpty()[0].DeletedAt)
}
