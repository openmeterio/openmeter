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
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func (s *ProfileTaxConfigTestSuite) TestUpdateGatheringInvoicePersistsMetadata() {
	ctx := s.T().Context()

	// given: a gathering invoice with one line
	// when: it is replaced through the API with new metadata
	// then: the metadata is persisted and read back

	taxCode := s.TaxCodeEnv.GetOrCreateByAppMapping(s.T(), s.namespace, app.AppTypeStripe, "txcd_50000000")
	s.seedLegacyProfile(taxCode.ID)
	s.TaxCodeEnv.ProvisionProviderDefaultTaxCode(s.T(), s.namespace)
	cust := s.CreateTestCustomer(s.namespace, "gathering-metadata")

	now := time.Now().Truncate(time.Microsecond).UTC()

	res, err := s.BillingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Customer:     cust.GetID(),
		Currency:     currencyx.FiatCode(currency.USD),
		Lines: billing.NewCreatePendingInvoiceLines([]billing.GatheringLine{
			billing.NewFlatFeeGatheringLine(billing.NewFlatFeeLineInput{
				Namespace:     s.namespace,
				Period:        timeutil.ClosedPeriod{From: now, To: now.Add(24 * time.Hour)},
				InvoiceAt:     now.Add(48 * time.Hour),
				ManagedBy:     billing.ManuallyManagedLine,
				Name:          "gathering line",
				PerUnitAmount: alpacadecimal.NewFromFloat(100),
				PaymentTerm:   productcatalog.InAdvancePaymentTerm,
			}),
		}),
	})
	s.Require().NoError(err)

	invoiceID := res.Invoice.GetInvoiceID()

	getRecorder := s.serve(s.handler.GetInvoice().With(GetInvoiceParams{InvoiceID: invoiceID.ID}), http.MethodGet, nil)
	s.Require().Equal(http.StatusOK, getRecorder.Code)

	var invoice apiv1models.Invoice
	s.Require().NoError(json.Unmarshal(getRecorder.Body.Bytes(), &invoice))

	raw, err := json.Marshal(invoice)
	s.Require().NoError(err)

	var body map[string]any
	s.Require().NoError(json.Unmarshal(raw, &body))
	body["metadata"] = map[string]string{"source": "put"}

	recorder := s.serve(s.handler.UpdateInvoice().With(UpdateInvoiceParams{InvoiceID: invoiceID.ID}), http.MethodPut, body)
	s.Require().Equal(http.StatusOK, recorder.Code, recorder.Body.String())

	reloaded, err := s.BillingService.GetGatheringInvoiceById(ctx, billing.GetGatheringInvoiceByIdInput{
		Invoice: invoiceID,
	})
	s.Require().NoError(err)
	s.Equal(models.Metadata{"source": "put"}, reloaded.Metadata)
}
