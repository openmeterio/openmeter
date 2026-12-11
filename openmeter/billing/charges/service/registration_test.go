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
	"github.com/openmeterio/openmeter/pkg/models"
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

// TestCreateWithReferenceOfAnotherCustomer verifies that unique_reference_id is scoped to the
// customer: two customers of a namespace can each have a charge with the same reference.
func (s *ChargeRegistrationTestSuite) TestCreateWithReferenceOfAnotherCustomer() {
	ctx := s.T().Context()
	ns := s.GetUniqueNamespace("charges-service-registration-reference-other-customer")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)

	sandboxApp := s.InstallSandboxApp(s.T(), ns)
	_ = s.ProvisionBillingProfile(ctx, ns, sandboxApp.GetID())
	firstCustomer := s.CreateTestCustomer(ns, "first-subject")
	secondCustomer := s.CreateTestCustomer(ns, "second-subject")

	servicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}
	clock.SetTime(servicePeriod.From)
	defer clock.UnFreeze()

	// given: a charge of the first customer persisted with a unique_reference_id.
	_, err := s.Charges.Create(ctx, charges.CreateInput{
		ChangeSource: billing.ChangeSourceSystem,
		Namespace:    ns,
		Intents: charges.NewCreateChargeIntents(s.createMockChargeIntent(createMockChargeIntentInput{
			customer:       firstCustomer.GetID(),
			currency:       USD,
			servicePeriod:  servicePeriod,
			settlementMode: productcatalog.CreditThenInvoiceSettlementMode,
			price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
				Amount:      alpacadecimal.NewFromFloat(100),
				PaymentTerm: productcatalog.InAdvancePaymentTerm,
			}),
			name:              "shared-reference",
			managedBy:         billing.ManuallyManagedLine,
			uniqueReferenceID: "shared-reference",
		})),
	})
	s.Require().NoError(err)

	// when: creating a charge with the same reference for the second customer.
	_, err = s.Charges.Create(ctx, charges.CreateInput{
		ChangeSource: billing.ChangeSourceSystem,
		Namespace:    ns,
		Intents: charges.NewCreateChargeIntents(s.createMockChargeIntent(createMockChargeIntentInput{
			customer:       secondCustomer.GetID(),
			currency:       USD,
			servicePeriod:  servicePeriod,
			settlementMode: productcatalog.CreditThenInvoiceSettlementMode,
			price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
				Amount:      alpacadecimal.NewFromFloat(100),
				PaymentTerm: productcatalog.InAdvancePaymentTerm,
			}),
			name:              "shared-reference",
			managedBy:         billing.ManuallyManagedLine,
			uniqueReferenceID: "shared-reference",
		})),
	})

	// then: the reference of another customer does not collide.
	s.Require().NoError(err)
}

// TestCreateWithDuplicateReferenceAcrossTypesIsConflict covers the collision that only the charges
// table rejects: the per-type tables cannot see each other's references, the charges table holds
// them for all types of a customer. It must surface as a conflict error (409), not a raw DB error
// (500).
func (s *ChargeRegistrationTestSuite) TestCreateWithDuplicateReferenceAcrossTypesIsConflict() {
	ctx := s.T().Context()
	ns := s.GetUniqueNamespace("charges-service-registration-reference-across-types")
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

	// given: a flat fee charge persisted with a unique_reference_id.
	_, err := s.Charges.Create(ctx, charges.CreateInput{
		ChangeSource: billing.ChangeSourceSystem,
		Namespace:    ns,
		Intents: charges.NewCreateChargeIntents(s.createMockChargeIntent(createMockChargeIntentInput{
			customer:       cust.GetID(),
			currency:       USD,
			servicePeriod:  servicePeriod,
			settlementMode: productcatalog.CreditThenInvoiceSettlementMode,
			price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
				Amount:      alpacadecimal.NewFromFloat(100),
				PaymentTerm: productcatalog.InAdvancePaymentTerm,
			}),
			name:              "shared-reference",
			managedBy:         billing.ManuallyManagedLine,
			uniqueReferenceID: "shared-reference",
		})),
	})
	s.Require().NoError(err)

	// when: creating a usage based charge with the same reference for the same customer.
	_, err = s.Charges.Create(ctx, charges.CreateInput{
		ChangeSource: billing.ChangeSourceSystem,
		Namespace:    ns,
		Intents: charges.NewCreateChargeIntents(s.createMockChargeIntent(createMockChargeIntentInput{
			customer:       cust.GetID(),
			currency:       USD,
			servicePeriod:  servicePeriod,
			settlementMode: productcatalog.CreditOnlySettlementMode,
			price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
				Amount: alpacadecimal.NewFromFloat(1),
			}),
			featureKey:        apiRequestsTotal.Feature.Key,
			name:              "shared-reference",
			managedBy:         billing.ManuallyManagedLine,
			uniqueReferenceID: "shared-reference",
		})),
	})

	// then: the collision on the charges table surfaces as a conflict.
	s.Require().Error(err)
	s.True(models.IsGenericConflictError(err), "a charge reference used by another charge type of the customer must be a conflict error, got: %v", err)
}
