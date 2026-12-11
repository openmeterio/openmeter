package service

import (
	"context"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/suite"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/ent/db"
	chargedb "github.com/openmeterio/openmeter/openmeter/ent/db/charge"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestChargeRegistration(t *testing.T) {
	suite.Run(t, new(ChargeRegistrationTestSuite))
}

// ChargeRegistrationTestSuite covers the charges table row that every charge gets next to the row
// in its per-type table.
type ChargeRegistrationTestSuite struct {
	BaseSuite
}

func (s *ChargeRegistrationTestSuite) TestCreateRegistersChargeCustomer() {
	ctx := s.T().Context()
	ns := s.GetUniqueNamespace("charges-service-registration-customer")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	sandboxApp := s.InstallSandboxApp(s.T(), ns)
	_ = s.ProvisionBillingProfile(ctx, ns, sandboxApp.GetID())
	cust := s.CreateTestCustomer(ns, "test-subject")
	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)

	servicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}
	clock.SetTime(servicePeriod.From)
	defer clock.UnFreeze()

	// when: one charge of each type is created for the customer.
	_, err := s.Charges.Create(ctx, charges.CreateInput{
		ChangeSource: billing.ChangeSourceSystem,
		Namespace:    ns,
		Intents: charges.NewCreateChargeIntents(
			s.createMockChargeIntent(createMockChargeIntentInput{
				customer:       cust.GetID(),
				currency:       USD,
				servicePeriod:  servicePeriod,
				settlementMode: productcatalog.CreditThenInvoiceSettlementMode,
				price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
					Amount:      alpacadecimal.NewFromFloat(100),
					PaymentTerm: productcatalog.InAdvancePaymentTerm,
				}),
				name:              "flat-fee-registration",
				managedBy:         billing.ManuallyManagedLine,
				uniqueReferenceID: "flat-fee-registration",
			}),
			s.createMockChargeIntent(createMockChargeIntentInput{
				customer:       cust.GetID(),
				currency:       USD,
				servicePeriod:  servicePeriod,
				settlementMode: productcatalog.CreditOnlySettlementMode,
				price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
					Amount: alpacadecimal.NewFromFloat(1),
				}),
				featureKey:        apiRequestsTotal.Feature.Key,
				name:              "usage-based-registration",
				managedBy:         billing.ManuallyManagedLine,
				uniqueReferenceID: "usage-based-registration",
			}),
		),
	})
	s.Require().NoError(err)

	s.CreditPurchaseTestHandler.onPromotionalCreditPurchase = func(_ context.Context, _ creditpurchase.Charge) (ledgertransaction.GroupReference, error) {
		return ledgertransaction.GroupReference{TransactionGroupID: ulid.Make().String()}, nil
	}
	s.grantPromotionalCredits(ctx, cust.GetID(), 100)

	// then: the charges table row of each charge carries the customer.
	registeredCharges, err := s.DBClient.Charge.Query().
		Where(chargedb.Namespace(ns)).
		All(ctx)
	s.Require().NoError(err)

	customerIDByType := lo.SliceToMap(registeredCharges, func(charge *db.Charge) (meta.ChargeType, string) {
		return charge.Type, lo.FromPtr(charge.CustomerID)
	})
	s.Equal(map[meta.ChargeType]string{
		meta.ChargeTypeFlatFee:        cust.ID,
		meta.ChargeTypeUsageBased:     cust.ID,
		meta.ChargeTypeCreditPurchase: cust.ID,
	}, customerIDByType)
}
