package service

import (
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/app"
	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/taxcode"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
	billingtest "github.com/openmeterio/openmeter/test/billing"
)

type taxCodeDefaultingChargeType struct {
	name  string
	price *productcatalog.Price
}

func taxCodeDefaultingChargeTypes() []taxCodeDefaultingChargeType {
	return []taxCodeDefaultingChargeType{
		{
			name: "flat fee",
			price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
				Amount:      alpacadecimal.NewFromInt(10),
				PaymentTerm: productcatalog.InArrearsPaymentTerm,
			}),
		},
		{
			name: "usage based",
			price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
				Amount: alpacadecimal.NewFromInt(1),
			}),
		},
	}
}

func (s *TaxCodePersistenceTestSuite) TestChargeTaxCodeDefaultPriority() {
	for _, chargeType := range taxCodeDefaultingChargeTypes() {
		s.Run(chargeType.name, func() {
			for _, testCase := range []struct {
				name               string
				withChargeTaxCode  bool
				withProfileTaxCode bool
				chargeBehavior     *productcatalog.TaxBehavior
				wantTaxCode        string
			}{
				{
					name:               "explicit charge code wins over profile and organization",
					withChargeTaxCode:  true,
					withProfileTaxCode: true,
					chargeBehavior:     lo.ToPtr(productcatalog.ExclusiveTaxBehavior),
					wantTaxCode:        "charge",
				},
				{
					name:               "profile code wins over organization",
					withProfileTaxCode: true,
					wantTaxCode:        "profile",
				},
				{
					name:        "organization code is used when profile has no code",
					wantTaxCode: "organization",
				},
				{
					name:               "behavior-only charge inherits profile code",
					withProfileTaxCode: true,
					chargeBehavior:     lo.ToPtr(productcatalog.ExclusiveTaxBehavior),
					wantTaxCode:        "profile",
				},
				{
					name:           "behavior-only charge inherits organization code",
					chargeBehavior: lo.ToPtr(productcatalog.ExclusiveTaxBehavior),
					wantTaxCode:    "organization",
				},
			} {
				s.Run(testCase.name, func() {
					// given: distinct charge, profile, and organization tax identities
					ctx := s.T().Context()
					ns := s.GetUniqueNamespace("tax-code-default-priority")
					defaults := s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)
					sandboxApp := s.InstallSandboxApp(s.T(), ns)
					profile := s.ProvisionBillingProfile(ctx, ns, sandboxApp.GetID())
					cust := s.CreateTestCustomer(ns, "test-subject")
					profileTaxCode := s.TaxCodeEnv.CreateTaxCode(s.T(), ns, taxcode.CreateTaxCodeInput{
						Key: "profile-tax",
						AppMappings: taxcode.TaxCodeAppMappings{
							{AppType: app.AppTypeStripe, TaxCode: "txcd_10000000"},
						},
					})
					chargeTaxCode := s.TaxCodeEnv.CreateTaxCode(s.T(), ns, taxcode.CreateTaxCodeInput{
						Key: "charge-tax",
						AppMappings: taxcode.TaxCodeAppMappings{
							{AppType: app.AppTypeStripe, TaxCode: "txcd_20000000"},
						},
					})
					if testCase.withProfileTaxCode {
						s.SeedProfileDefaultTaxConfigViaAdapter(ctx, profile.ProfileID(), &productcatalog.TaxCodeConfig{
							Behavior:  lo.ToPtr(productcatalog.InclusiveTaxBehavior),
							TaxCodeID: profileTaxCode.ID,
						})
					}

					var featureKey string
					if chargeType.price.Type() != productcatalog.FlatPriceType {
						usageFeature := s.SetupApiRequestsTotalFeature(ctx, ns)
						defer usageFeature.Cleanup()
						featureKey = usageFeature.Feature.Key
					}

					chargeTaxConfig := productcatalog.TaxCodeConfig{Behavior: testCase.chargeBehavior}
					if testCase.withChargeTaxCode {
						chargeTaxConfig.TaxCodeID = chargeTaxCode.ID
					}

					servicePeriod := timeutil.ClosedPeriod{
						From: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
						To:   time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
					}
					clock.FreezeTime(servicePeriod.From.Add(-time.Hour))
					defer clock.UnFreeze()

					// when: a charge is created through the production defaulting and persistence path
					created, err := s.Charges.Create(ctx, charges.CreateInput{
						ChangeSource: billing.ChangeSourceSystem,
						Namespace:    ns,
						Intents: charges.NewCreateChargeIntents(s.createMockChargeIntent(createMockChargeIntentInput{
							customer:       cust.GetID(),
							currency:       USD,
							servicePeriod:  servicePeriod,
							settlementMode: productcatalog.CreditThenInvoiceSettlementMode,
							price:          chargeType.price,
							featureKey:     featureKey,
							name:           "tax default priority",
							managedBy:      billing.ManuallyManagedLine,
							taxConfig:      chargeTaxConfig,
						})),
					})
					s.Require().NoError(err)
					s.Require().Len(created, 1)
					chargeID, err := created[0].GetChargeID()
					s.Require().NoError(err)

					// then: the selected identity survives reload and explicit behavior is preserved
					expectedTaxCodeIDs := map[string]string{
						"charge":       chargeTaxCode.ID,
						"profile":      profileTaxCode.ID,
						"organization": defaults.InvoicingTaxCodeID,
					}
					s.requirePersistedChargeTaxCodeConfig(chargeID, productcatalog.TaxCodeConfig{
						TaxCodeID: expectedTaxCodeIDs[testCase.wantTaxCode],
						Behavior:  testCase.chargeBehavior,
					})
				})
			}
		})
	}
}

func (s *TaxCodePersistenceTestSuite) TestChargeTaxCodeDefaultsAreCustomerScopedInBatch() {
	for _, chargeType := range taxCodeDefaultingChargeTypes() {
		s.Run(chargeType.name, func() {
			// given: two customers with different effective billing-profile tax codes
			ctx := s.T().Context()
			ns := s.GetUniqueNamespace("tax-code-default-batch")
			s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)
			sandboxApp := s.InstallSandboxApp(s.T(), ns)
			firstProfile := s.ProvisionBillingProfile(ctx, ns, sandboxApp.GetID())
			firstTaxCode := s.TaxCodeEnv.CreateTaxCode(s.T(), ns, taxcode.CreateTaxCodeInput{
				Key: "first-profile-tax",
				AppMappings: taxcode.TaxCodeAppMappings{
					{AppType: app.AppTypeStripe, TaxCode: "txcd_10000000"},
				},
			})
			secondTaxCode := s.TaxCodeEnv.CreateTaxCode(s.T(), ns, taxcode.CreateTaxCodeInput{
				Key: "second-profile-tax",
				AppMappings: taxcode.TaxCodeAppMappings{
					{AppType: app.AppTypeStripe, TaxCode: "txcd_20000000"},
				},
			})
			s.SeedProfileDefaultTaxConfigViaAdapter(ctx, firstProfile.ProfileID(), &productcatalog.TaxCodeConfig{
				TaxCodeID: firstTaxCode.ID,
			})
			secondProfileInput := billingtest.MinimalCreateProfileInputTemplate(sandboxApp.GetID())
			secondProfileInput.Namespace = ns
			secondProfileInput.Default = false
			secondProfileInput.Name = "Second customer profile"
			secondProfile, err := s.BillingService.CreateProfile(ctx, secondProfileInput)
			s.Require().NoError(err)
			s.SeedProfileDefaultTaxConfigViaAdapter(ctx, secondProfile.ProfileID(), &productcatalog.TaxCodeConfig{
				TaxCodeID: secondTaxCode.ID,
			})
			firstCustomer := s.CreateTestCustomer(ns, "first-subject")
			secondCustomer := s.CreateTestCustomer(ns, "second-subject")
			_, err = s.BillingService.SetCustomerBillingProfile(ctx, billing.SetCustomerBillingProfileInput{
				Customer:  customer.CustomerID{Namespace: ns, ID: secondCustomer.ID},
				ProfileID: secondProfile.ID,
			})
			s.Require().NoError(err)

			var featureKey string
			if chargeType.price.Type() != productcatalog.FlatPriceType {
				usageFeature := s.SetupApiRequestsTotalFeature(ctx, ns)
				defer usageFeature.Cleanup()
				featureKey = usageFeature.Feature.Key
			}

			servicePeriod := timeutil.ClosedPeriod{
				From: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
				To:   time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
			}
			clock.FreezeTime(servicePeriod.From.Add(-time.Hour))
			defer clock.UnFreeze()

			intents := charges.ChargeIntents{}
			for _, cust := range []*customer.Customer{firstCustomer, secondCustomer, firstCustomer} {
				intents = append(intents, s.createMockChargeIntent(createMockChargeIntentInput{
					customer:       cust.GetID(),
					currency:       USD,
					servicePeriod:  servicePeriod,
					settlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					price:          chargeType.price,
					featureKey:     featureKey,
					name:           "customer-scoped tax default",
					managedBy:      billing.ManuallyManagedLine,
				}))
			}

			// when: the customers' charges are interleaved in a single create request
			created, err := s.Charges.Create(ctx, charges.CreateInput{
				ChangeSource: billing.ChangeSourceSystem,
				Namespace:    ns,
				Intents:      charges.NewCreateChargeIntents(intents...),
			})
			s.Require().NoError(err)
			s.Require().Len(created, 3)

			// then: repeated customer lookups cannot reuse the other customer's default
			for idx, expectedTaxCodeID := range []string{firstTaxCode.ID, secondTaxCode.ID, firstTaxCode.ID} {
				chargeID, err := created[idx].GetChargeID()
				s.Require().NoError(err)
				s.requirePersistedChargeTaxCodeConfig(chargeID, productcatalog.TaxCodeConfig{TaxCodeID: expectedTaxCodeID})
			}
		})
	}
}

func (s *TaxCodePersistenceTestSuite) TestChargeTaxCodeDefaultsHandleMissingProfileAndLookupFailures() {
	for _, chargeType := range taxCodeDefaultingChargeTypes() {
		s.Run(chargeType.name, func() {
			// given: organization defaults exist, but no billing profile has been provisioned
			ctx := s.T().Context()
			ns := s.GetUniqueNamespace("tax-code-default-no-profile")
			s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)
			cust := s.CreateTestCustomer(ns, "test-subject")
			intent := s.createMockChargeIntent(createMockChargeIntentInput{
				customer: cust.GetID(),
				currency: USD,
				servicePeriod: timeutil.ClosedPeriod{
					From: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
					To:   time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
				},
				price:          chargeType.price,
				settlementMode: productcatalog.CreditThenInvoiceSettlementMode,
				name:           "tax default lookup",
				managedBy:      billing.ManuallyManagedLine,
			})

			s.Run("missing billing profile is propagated", func() {
				// when: defaulting encounters the typed absence of a billing profile
				resolved, err := s.Charges.applyDefaultTaxCodes(ctx, ns, charges.NewCreateChargeIntents(intent))
				s.Require().Error(err)

				// then: the missing profile is reported and no fallback result is returned
				s.ErrorIs(err, billing.ErrDefaultProfileNotFound)
				s.Empty(resolved)
			})

			s.Run("missing customer lookup is propagated", func() {
				missingCustomerIntent := s.createMockChargeIntent(createMockChargeIntentInput{
					customer: customer.CustomerID{Namespace: ns, ID: ulid.Make().String()},
					currency: USD,
					servicePeriod: timeutil.ClosedPeriod{
						From: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
						To:   time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
					},
					price:          chargeType.price,
					settlementMode: productcatalog.CreditThenInvoiceSettlementMode,
					name:           "missing customer tax lookup",
					managedBy:      billing.ManuallyManagedLine,
				})

				// when: the profile lookup fails because the customer does not exist
				resolved, err := s.Charges.applyDefaultTaxCodes(ctx, ns, charges.NewCreateChargeIntents(missingCustomerIntent))
				s.Require().Error(err)

				// then: the cause is retained and no fallback result is returned
				var notFoundErr *models.GenericNotFoundError
				s.ErrorAs(err, &notFoundErr)
				s.Empty(resolved)
			})
		})
	}
}

func (s *TaxCodePersistenceTestSuite) requirePersistedChargeTaxCodeConfig(chargeID meta.ChargeID, expected productcatalog.TaxCodeConfig) {
	s.T().Helper()
	persistedCharge := s.mustGetChargeByID(chargeID)
	var actual productcatalog.TaxCodeConfig
	switch persistedCharge.Type() {
	case meta.ChargeTypeFlatFee:
		flatFeeCharge, err := persistedCharge.AsFlatFeeCharge()
		s.Require().NoError(err)
		actual = flatFeeCharge.Intent.GetTaxConfig()
	case meta.ChargeTypeUsageBased:
		usageBasedChargeUnion, err := persistedCharge.AsUsageBasedCharge()
		s.Require().NoError(err)
		usageBasedCharge, err := usageBasedChargeUnion.AsCreditThenInvoice()
		s.Require().NoError(err)
		actual = usageBasedCharge.Intent.GetTaxConfig()
	default:
		s.FailNow("expected a flat-fee or usage-based charge")
	}

	s.Equal(expected.TaxCodeID, actual.TaxCodeID)
	s.Equal(expected.Behavior, actual.Behavior)
}

// TestChargeDefaultingToDeletedProfileTaxCode covers charge creation without an explicit tax
// code when the customer's billing-profile default was soft-deleted: the default is copied from
// stored data, so creation succeeds and the charge carries the deleted Tax Code ID. API requests
// pass too, because the default is stamped after the request's own Tax Code IDs are checked.
func (s *TaxCodePersistenceTestSuite) TestChargeDefaultingToDeletedProfileTaxCode() {
	for _, chargeType := range taxCodeDefaultingChargeTypes() {
		for _, changeSource := range []billing.ChangeSource{billing.ChangeSourceSystem, billing.ChangeSourceAPIRequest} {
			s.Run(chargeType.name+"/"+string(changeSource), func() {
				// given: a customer whose billing-profile default tax code was deleted after the profile was set up
				ctx := s.T().Context()
				ns := s.GetUniqueNamespace("tax-code-default-deleted-profile")
				s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)
				sandboxApp := s.InstallSandboxApp(s.T(), ns)
				profile := s.ProvisionBillingProfile(ctx, ns, sandboxApp.GetID())
				cust := s.CreateTestCustomer(ns, "test-subject")

				deleted := s.TaxCodeEnv.CreateTaxCode(s.T(), ns, taxcode.CreateTaxCodeInput{
					Key: "deleted-profile-default-tax",
					AppMappings: taxcode.TaxCodeAppMappings{
						{AppType: app.AppTypeStripe, TaxCode: "txcd_10000000"},
					},
				})
				s.SeedProfileDefaultTaxConfigViaAdapter(ctx, profile.ProfileID(), &productcatalog.TaxCodeConfig{
					TaxCodeID: deleted.ID,
				})

				servicePeriod := timeutil.ClosedPeriod{
					From: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
					To:   time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
				}
				// The freeze must precede the deletion: IsDeleted compares DeletedAt against clock.Now().
				clock.FreezeTime(servicePeriod.From.Add(-time.Hour))
				defer clock.UnFreeze()

				s.Require().NoError(s.TaxCodeEnv.Service.DeleteTaxCode(ctx, taxcode.DeleteTaxCodeInput{NamespacedID: deleted.NamespacedID}))

				var featureKey string
				if chargeType.price.Type() != productcatalog.FlatPriceType {
					usageFeature := s.SetupApiRequestsTotalFeature(ctx, ns)
					defer usageFeature.Cleanup()
					featureKey = usageFeature.Feature.Key
				}

				// when: a charge is created without a tax code, so the profile default is stamped
				created, err := s.Charges.Create(ctx, charges.CreateInput{
					ChangeSource: changeSource,
					Namespace:    ns,
					Intents: charges.NewCreateChargeIntents(s.createMockChargeIntent(createMockChargeIntentInput{
						customer:       cust.GetID(),
						currency:       USD,
						servicePeriod:  servicePeriod,
						settlementMode: productcatalog.CreditThenInvoiceSettlementMode,
						price:          chargeType.price,
						featureKey:     featureKey,
						name:           "deleted profile default tax code",
						managedBy:      billing.ManuallyManagedLine,
					})),
				})

				// then: the inherited deleted default passes and the charge carries its ID
				s.Require().NoError(err)
				s.Require().Len(created, 1)
				chargeID, err := created[0].GetChargeID()
				s.Require().NoError(err)
				s.requirePersistedChargeTaxCodeConfig(chargeID, productcatalog.TaxCodeConfig{TaxCodeID: deleted.ID})
			})
		}
	}
}
