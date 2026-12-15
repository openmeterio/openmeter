package service

import (
	"context"
	"database/sql"
	"log/slog"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/invopop/gobl/currency"
	"github.com/lib/pq"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage"
	legacylineageadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage/adapter"
	legacylineageservice "github.com/openmeterio/openmeter/openmeter/billing/charges/legacylineage/service"
	chargesmeta "github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditrealization"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	currenciestestutils "github.com/openmeterio/openmeter/openmeter/currencies/testutils"
	"github.com/openmeterio/openmeter/openmeter/customer"
	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/ent/db/creditrealizationlineage"
	"github.com/openmeterio/openmeter/openmeter/ent/db/creditrealizationlineagesegment"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	ledgertestutils "github.com/openmeterio/openmeter/openmeter/ledger/testutils"
	"github.com/openmeterio/openmeter/openmeter/ledger/transactions"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/timeutil"
	billingtest "github.com/openmeterio/openmeter/test/billing"
)

type CreditRealizationLineageTestSuite struct {
	BaseSuite
}

func TestCreditRealizationLineage(t *testing.T) {
	suite.Run(t, new(CreditRealizationLineageTestSuite))
}

func (s *CreditRealizationLineageTestSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
}

func (s *CreditRealizationLineageTestSuite) TearDownTest() {
	s.BaseSuite.TearDownTest()
}

func (s *CreditRealizationLineageTestSuite) TestCustomCurrencyLineagesUseManagedCurrencyIdentity() {
	ctx := s.T().Context()
	ns := s.GetUniqueNamespace("charges-service-custom-currency-lineage-identity")
	customerID := ulid.Make().String()
	code := currencyx.Code("TOKENS")
	servicePeriod := timeutil.ClosedPeriod{
		From: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC),
	}

	// given: two managed custom currencies reuse the same display code
	currencyA := currenciestestutils.NewManagedCurrency(s.T(), ns, ulid.Make().String(), code)
	currencyB := currenciestestutils.NewManagedCurrency(s.T(), ns, ulid.Make().String(), code)
	realizationIDA := ulid.Make().String()
	realizationIDB := ulid.Make().String()
	fixtures := []struct {
		currency      currencies.Currency
		realizationID string
	}{
		{
			currency:      currencyA,
			realizationID: realizationIDA,
		},
		{
			currency:      currencyB,
			realizationID: realizationIDB,
		},
	}

	for _, fixture := range fixtures {
		chargeID := ulid.Make().String()
		_, err := s.DBClient.Charge.Create().
			SetID(chargeID).
			SetNamespace(ns).
			SetType(chargesmeta.ChargeTypeFlatFee).
			Save(ctx)
		s.Require().NoError(err)

		s.Require().NoError(s.LineageService.CreateInitialLineages(ctx, legacylineage.CreateInitialLineagesInput{
			Namespace:  ns,
			ChargeID:   chargeID,
			CustomerID: customerID,
			Currency:   fixture.currency,
			Realizations: creditrealization.Realizations{
				{
					CreateInput: creditrealization.CreateInput{
						ID:            fixture.realizationID,
						Annotations:   creditrealization.LineageAnnotations(creditrealization.LineageOriginKindRealCredit),
						ServicePeriod: servicePeriod,
						LedgerTransaction: ledgertransaction.GroupReference{
							TransactionGroupID: ulid.Make().String(),
						},
						Amount: alpacadecimal.NewFromInt(1),
						Type:   creditrealization.TypeAllocation,
					},
				},
			},
		}))
	}

	// when: each currency's customer lineages are loaded by persisted identity
	lineagesA, err := s.LineageService.LoadLineagesByCustomer(ctx, legacylineage.LoadLineagesByCustomerInput{
		Namespace:  ns,
		CustomerID: customerID,
		Currency:   currencyA.Reference(),
	})
	s.Require().NoError(err)

	lineagesB, err := s.LineageService.LoadLineagesByCustomer(ctx, legacylineage.LoadLineagesByCustomerInput{
		Namespace:  ns,
		CustomerID: customerID,
		Currency:   currencyB.Reference(),
	})
	s.Require().NoError(err)

	// then: matching display codes do not merge the two managed currencies
	s.Require().Len(lineagesA, 1)

	s.Equal(realizationIDA, lineagesA[0].RootRealizationID)
	s.True(currencyA.Reference().Equal(lineagesA[0].Currency))
	s.Require().Len(lineagesB, 1)

	s.Equal(realizationIDB, lineagesB[0].RootRealizationID)
	s.True(currencyB.Reference().Equal(lineagesB[0].Currency))
}

func (s *CreditRealizationLineageTestSuite) TestFlatFeeCreditOnlyAllocationCreatesInitialLineages() {
	defer s.FlatFeeTestHandler.Reset()

	ctx := context.Background()
	ns := s.GetUniqueNamespace("charges-service-flatfee-credit-realization-lineage")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)
	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateTestCustomer(ns, "test-subject")
	s.NotEmpty(cust.ID)

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithProgressiveBilling(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(s.T(), "PT1H")),
		billingtest.WithManualApproval(),
	)

	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(s.T(), "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(s.T(), "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}

	s.FlatFeeTestHandler.onAllocateCredits = func(ctx context.Context, input flatfee.OnAllocateCreditsInput) (creditrealization.CreateAllocationInputs, error) {
		return creditrealization.CreateAllocationInputs{
			{
				ServicePeriod: input.Charge.Intent.GetEffectiveServicePeriod(),
				Amount:        alpacadecimal.NewFromInt(20),
				Annotations:   creditrealization.LineageAnnotations(creditrealization.LineageOriginKindRealCredit),
				LedgerTransaction: ledgertransaction.GroupReference{
					TransactionGroupID: ulid.Make().String(),
				},
			},
			{
				ServicePeriod: input.Charge.Intent.GetEffectiveServicePeriod(),
				Amount:        alpacadecimal.NewFromInt(30),
				Annotations:   creditrealization.LineageAnnotations(creditrealization.LineageOriginKindAdvance),
				LedgerTransaction: ledgertransaction.GroupReference{
					TransactionGroupID: ulid.Make().String(),
				},
			},
		}, nil
	}

	clock.FreezeTime(servicePeriod.From)
	defer clock.UnFreeze()

	res, err := s.Charges.Create(ctx, charges.CreateInput{
		ChangeSource: billing.ChangeSourceSystem,
		Namespace:    ns,
		Intents: charges.NewCreateChargeIntents(
			s.createMockChargeIntent(createMockChargeIntentInput{
				customer:       cust.GetID(),
				currency:       currencyx.Code(currency.USD),
				servicePeriod:  servicePeriod,
				settlementMode: productcatalog.CreditOnlySettlementMode,
				price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
					Amount:      alpacadecimal.NewFromInt(50),
					PaymentTerm: productcatalog.InAdvancePaymentTerm,
				}),
				name:      "flat-fee-lineage",
				managedBy: billing.ManuallyManagedLine,
			}),
		),
	})
	s.NoError(err)
	s.Len(res, 1)

	chargeID, err := res[0].GetChargeID()
	s.NoError(err)

	charge, err := s.mustGetChargeByID(chargeID).AsFlatFeeCharge()
	s.NoError(err)
	s.Require().NotNil(charge.Realizations.CurrentRun)
	s.Len(charge.Realizations.CurrentRun.CreditRealizations, 2)

	lineages := s.mustListLineages(ns, realizationIDs(charge.Realizations.CurrentRun.CreditRealizations))
	s.Require().Len(lineages, 2)

	s.assertInitialLineage(lineages[charge.Realizations.CurrentRun.CreditRealizations[0].ID], chargeID.ID, charge.Realizations.CurrentRun.CreditRealizations[0].Amount, creditrealization.LineageOriginKindRealCredit, creditrealization.LineageSegmentStateRealCredit)
	s.assertInitialLineage(lineages[charge.Realizations.CurrentRun.CreditRealizations[1].ID], chargeID.ID, charge.Realizations.CurrentRun.CreditRealizations[1].Amount, creditrealization.LineageOriginKindAdvance, creditrealization.LineageSegmentStateAdvanceUncovered)
}

func (s *CreditRealizationLineageTestSuite) TestUsageBasedCreditOnlyAllocationCreatesInitialLineage() {
	defer s.UsageBasedTestHandler.Reset()

	ctx := context.Background()
	ns := s.GetUniqueNamespace("charges-service-usagebased-credit-realization-lineage")
	s.TaxCodeEnv.ProvisionDefaultTaxCodes(s.T(), ns)
	customInvoicing := s.SetupCustomInvoicing(ns)
	cust := s.CreateTestCustomer(ns, "test-subject")
	s.NotEmpty(cust.ID)

	_ = s.ProvisionBillingProfile(ctx, ns, customInvoicing.App.GetID(),
		billingtest.WithProgressiveBilling(),
		billingtest.WithCollectionInterval(datetime.MustParseDuration(s.T(), "P2D")),
		billingtest.WithManualApproval(),
	)

	createAt := datetime.MustParseTimeInLocation(s.T(), "2025-12-01T00:00:00Z", time.UTC).AsTime()
	servicePeriod := timeutil.ClosedPeriod{
		From: datetime.MustParseTimeInLocation(s.T(), "2026-01-01T00:00:00Z", time.UTC).AsTime(),
		To:   datetime.MustParseTimeInLocation(s.T(), "2026-02-01T00:00:00Z", time.UTC).AsTime(),
	}
	firstCollectionAdvanceAt := datetime.MustParseTimeInLocation(s.T(), "2026-02-01T12:00:00Z", time.UTC).AsTime()

	apiRequestsTotal := s.SetupApiRequestsTotalFeature(ctx, ns)
	meterSlug := apiRequestsTotal.Feature.Key

	s.UsageBasedTestHandler.onCreditsOnlyUsageAccrued = func(ctx context.Context, input usagebased.CreditsOnlyUsageAccruedInput) (creditrealization.CreateAllocationInputs, error) {
		return creditrealization.CreateAllocationInputs{
			{
				ServicePeriod: input.Charge.GetIntent().GetEffectiveServicePeriod(),
				Amount:        input.AmountToAllocate,
				Annotations:   creditrealization.LineageAnnotations(creditrealization.LineageOriginKindAdvance),
				LedgerTransaction: ledgertransaction.GroupReference{
					TransactionGroupID: ulid.Make().String(),
				},
			},
		}, nil
	}

	clock.FreezeTime(createAt)
	defer clock.UnFreeze()

	res, err := s.Charges.Create(ctx, charges.CreateInput{
		ChangeSource: billing.ChangeSourceSystem,
		Namespace:    ns,
		Intents: charges.NewCreateChargeIntents(
			s.createMockChargeIntent(createMockChargeIntentInput{
				customer:       cust.GetID(),
				currency:       currencyx.Code(currency.USD),
				servicePeriod:  servicePeriod,
				settlementMode: productcatalog.CreditOnlySettlementMode,
				price: productcatalog.NewPriceFrom(productcatalog.UnitPrice{
					Amount: alpacadecimal.NewFromInt(1),
				}),
				name:       "usage-based-lineage",
				managedBy:  billing.ManuallyManagedLine,
				featureKey: meterSlug,
			}),
		),
	})
	s.NoError(err)
	s.Len(res, 1)

	usageChargeUnion, err := res[0].AsUsageBasedCharge()
	s.NoError(err)
	usageCharge, err := usageChargeUnion.AsCreditsOnly()
	s.NoError(err)

	clock.FreezeTime(firstCollectionAdvanceAt)
	s.MockStreamingConnector.AddSimpleEvent(
		meterSlug,
		3,
		datetime.MustParseTimeInLocation(s.T(), "2026-01-15T00:00:00Z", time.UTC).AsTime(),
	)

	advancedCharge := s.mustAdvanceSingleUsageBasedCharge(ctx, cust.GetID())
	s.Require().NotNil(advancedCharge)

	chargeUnion, err := s.mustGetChargeByID(usageCharge.GetChargeID()).AsUsageBasedCharge()
	s.NoError(err)
	charge, err := chargeUnion.AsCreditsOnly()
	s.NoError(err)
	s.Require().NotNil(charge.State.CurrentRealizationRunID)

	currentRun, err := charge.Realizations.GetByID(*charge.State.CurrentRealizationRunID)
	s.NoError(err)
	currentRevenue, err := charge.GetRevenueRecognitionBases().GetByRealizationRun(currentRun)
	s.NoError(err)
	s.Len(currentRevenue.CreditsAllocated, 1)

	lineages := s.mustListLineages(ns, realizationIDs(currentRevenue.CreditsAllocated))
	s.Require().Len(lineages, 1)

	s.assertInitialLineage(lineages[currentRevenue.CreditsAllocated[0].ID], usageCharge.ID, currentRevenue.CreditsAllocated[0].Amount, creditrealization.LineageOriginKindAdvance, creditrealization.LineageSegmentStateAdvanceUncovered)
	s.Equal([]string{meterSlug}, []string(lineages[currentRevenue.CreditsAllocated[0].ID].AdvanceFeatures))
}

func (s *CreditRealizationLineageTestSuite) TestBackfillAdvanceLineageSegmentsFiltersByAdvanceFeatures() {
	ctx := s.T().Context()
	adapter, err := legacylineageadapter.New(legacylineageadapter.Config{
		Client: s.DBClient,
	})
	s.Require().NoError(err)

	service, err := legacylineageservice.New(legacylineageservice.Config{
		Adapter: adapter,
	})
	s.Require().NoError(err)

	ns := s.GetUniqueNamespace("charges-service-lineage-feature-backfill")
	cust := s.CreateTestCustomer(ns, "backfill")
	customerID := cust.ID
	apiLineageID := s.createAdvanceLineageForBackfill(ctx, ns, customerID, []string{"api-calls"}, alpacadecimal.NewFromInt(40))
	storageLineageID := s.createAdvanceLineageForBackfill(ctx, ns, customerID, []string{"storage"}, alpacadecimal.NewFromInt(30))

	// Record the real legacy attribution that bounds the compatibility transition.
	deps, err := ledgertestutils.InitDeps(s.DBClient, slog.Default())
	s.Require().NoError(err)

	_, err = deps.ResolversService.CreateCustomerAccounts(ctx, cust.GetID())
	s.Require().NoError(err)

	_, err = deps.ResolversService.EnsureBusinessAccounts(ctx, ns)
	s.Require().NoError(err)

	inputs, err := transactions.ResolveTransactions(
		ctx,
		transactions.ResolverDependencies{
			AccountService: deps.ResolversService,
			AccountCatalog: deps.AccountService,
			BalanceQuerier: deps.HistoricalLedger,
		},
		transactions.ResolutionScope{
			CustomerID: cust.GetID(),
			Namespace:  ns,
		},
		transactions.AttributeCustomerAdvanceReceivableCostBasisTemplate{
			At:                clock.Now(),
			Amount:            alpacadecimal.NewFromInt(40),
			Currency:          currencies.NewCurrencyReference(currencyx.Code(currency.USD)),
			CostBasis:         lo.ToPtr(alpacadecimal.NewFromInt(1)),
			AdvanceFilters:    ledger.CreditFilters{Version: ledger.CreditFiltersVersion1, Features: []string{"api-calls"}},
			AttributedFilters: ledger.CreditFilters{Version: ledger.CreditFiltersVersion1, Features: []string{"api-calls"}},
			SourceChargeID:    lo.ToPtr(ulid.Make().String()),
		},
	)
	s.Require().NoError(err)

	group, err := deps.HistoricalLedger.CommitGroup(ctx, transactions.GroupInputs(ns, nil, inputs...))
	s.Require().NoError(err)

	backingTransactionGroupID := group.ID().ID

	err = service.BackfillAdvanceLineageSegments(ctx, legacylineage.BackfillAdvanceLineageSegmentsInput{
		Namespace: ns,
		Allocations: []legacylineage.AdvanceBackfillAllocation{{
			SegmentID: s.activeLineageSegments(ctx, apiLineageID)[0].ID,
			Amount:    alpacadecimal.NewFromInt(40),
		}},
		CustomerID:                customerID,
		Currency:                  currenciestestutils.NewFiatCurrency(s.T(), currency.USD),
		Amount:                    alpacadecimal.NewFromInt(50),
		BackingTransactionGroupID: backingTransactionGroupID,
		FeatureFilters:            []string{"api-calls"},
	})
	s.Require().NoError(err)

	apiSegments := s.activeLineageSegments(ctx, apiLineageID)
	s.Require().Len(apiSegments, 1)

	s.Equal(creditrealization.LineageSegmentStateAdvanceBackfilled, apiSegments[0].State)
	s.Equal(alpacadecimal.NewFromInt(40), apiSegments[0].Amount)
	s.Equal(backingTransactionGroupID, lo.FromPtr(apiSegments[0].BackingTransactionGroupID))

	storageSegments := s.activeLineageSegments(ctx, storageLineageID)
	s.Require().Len(storageSegments, 1)

	s.Equal(creditrealization.LineageSegmentStateAdvanceUncovered, storageSegments[0].State)
	s.Equal(alpacadecimal.NewFromInt(30), storageSegments[0].Amount)
	s.Nil(storageSegments[0].BackingTransactionGroupID)
}

func (s *CreditRealizationLineageTestSuite) TestLockAdvanceLineagesForBackfillRequiresTransaction() {
	ctx := context.Background()
	ns := s.GetUniqueNamespace("charges-service-lineage-lock-tx")
	adapter, err := legacylineageadapter.New(legacylineageadapter.Config{
		Client: s.DBClient,
	})
	s.Require().NoError(err)

	_, err = adapter.LockAdvanceLineagesForBackfill(ctx, ns, "customer-id", currencies.NewCurrencyReference(currencyx.Code(currency.USD)))
	s.Error(err)
	s.ErrorContains(err, "must be called in a transaction")
}

func (s *CreditRealizationLineageTestSuite) TestLockAdvanceLineagesForBackfillWorksInTransaction() {
	ctx, rawConfig, eDriver, err := s.DBClient.HijackTx(context.Background(), &sql.TxOptions{ReadOnly: false})
	s.Require().NoError(err)

	tx := entutils.NewTxDriver(eDriver, rawConfig)
	ctx, err = transaction.SetDriverOnContext(ctx, tx)
	s.Require().NoError(err)

	s.T().Cleanup(func() {
		_ = tx.Rollback()
	})

	ns := s.GetUniqueNamespace("charges-service-lineage-lock-in-tx")
	adapter, err := legacylineageadapter.New(legacylineageadapter.Config{
		Client: s.DBClient,
	})
	s.Require().NoError(err)

	lineages, err := adapter.LockAdvanceLineagesForBackfill(ctx, ns, "customer-id", currencies.NewCurrencyReference(currencyx.Code(currency.USD)))
	s.NoError(err)
	s.Empty(lineages)
}

func (s *CreditRealizationLineageTestSuite) TestPersistCorrectionLineageSegmentsPersistsExactLedgerSelection() {
	ctx := s.T().Context()
	adapter, err := legacylineageadapter.New(legacylineageadapter.Config{
		Client: s.DBClient,
	})
	s.Require().NoError(err)

	service, err := legacylineageservice.New(legacylineageservice.Config{
		Adapter: adapter,
	})
	s.Require().NoError(err)

	ns := s.GetUniqueNamespace("charges-service-lineage-correction-persist")
	backingTransactionGroupID := ulid.Make().String()
	backfilledSegmentID := ulid.Make().String()
	lineageID := ulid.Make().String()
	chargeID := ulid.Make().String()
	rootRealizationID := ulid.Make().String()

	_, err = s.DBClient.Charge.Create().
		SetID(chargeID).
		SetNamespace(ns).
		SetType(chargesmeta.ChargeTypeFlatFee).
		Save(ctx)
	s.Require().NoError(err)

	_, err = s.DBClient.CreditRealizationLineage.Create().
		SetID(lineageID).
		SetNamespace(ns).
		SetChargeID(chargeID).
		SetRootRealizationID(rootRealizationID).
		SetCustomerID(ulid.Make().String()).
		SetCurrency(currencyx.Code(currency.USD)).
		SetOriginKind(creditrealization.LineageOriginKindAdvance).
		Save(ctx)
	s.Require().NoError(err)

	_, err = s.DBClient.CreditRealizationLineageSegment.CreateBulk(
		s.DBClient.CreditRealizationLineageSegment.Create().
			SetID(backfilledSegmentID).
			SetLineageID(lineageID).
			SetAmount(alpacadecimal.NewFromInt(20)).
			SetState(creditrealization.LineageSegmentStateAdvanceBackfilled).
			SetBackingTransactionGroupID(backingTransactionGroupID),
		s.DBClient.CreditRealizationLineageSegment.Create().
			SetID(ulid.Make().String()).
			SetLineageID(lineageID).
			SetAmount(alpacadecimal.NewFromInt(30)).
			SetState(creditrealization.LineageSegmentStateAdvanceUncovered),
	).Save(ctx)
	s.Require().NoError(err)

	annotations, err := legacylineage.CorrectionAnnotations(map[string]alpacadecimal.Decimal{backfilledSegmentID: alpacadecimal.NewFromInt(15)})
	s.Require().NoError(err)

	err = service.PersistCorrectionLineageSegments(ctx, legacylineage.PersistCorrectionLineageSegmentsInput{
		Namespace: ns,
		Realizations: creditrealization.Realizations{
			{
				CreateInput: creditrealization.CreateInput{
					Type:                  creditrealization.TypeCorrection,
					Annotations:           annotations,
					Amount:                alpacadecimal.NewFromInt(-15),
					CorrectsRealizationID: lo.ToPtr(rootRealizationID),
				},
			},
		},
	})
	s.Require().NoError(err)

	activeSegments, err := s.DBClient.CreditRealizationLineageSegment.Query().
		Where(
			creditrealizationlineagesegment.LineageIDEQ(lineageID),
			creditrealizationlineagesegment.ClosedAtIsNil(),
		).
		Order(creditrealizationlineagesegment.ByCreatedAt()).
		All(ctx)
	s.Require().NoError(err)
	s.Require().Len(activeSegments, 2)

	s.Equal(creditrealization.LineageSegmentStateAdvanceUncovered, activeSegments[0].State)
	s.Equal(alpacadecimal.NewFromInt(30), activeSegments[0].Amount)
	s.Nil(activeSegments[0].BackingTransactionGroupID)

	s.Equal(creditrealization.LineageSegmentStateAdvanceBackfilled, activeSegments[1].State)
	s.Equal(alpacadecimal.NewFromInt(5), activeSegments[1].Amount)
	s.Equal(backingTransactionGroupID, lo.FromPtr(activeSegments[1].BackingTransactionGroupID))
}

func (s *CreditRealizationLineageTestSuite) TestCreateSegmentRejectsInvalidInput() {
	ctx := context.Background()
	adapter, err := legacylineageadapter.New(legacylineageadapter.Config{
		Client: s.DBClient,
	})
	s.Require().NoError(err)

	err = adapter.CreateSegment(ctx, legacylineage.CreateSegmentInput{
		LineageID: ulid.Make().String(),
		Amount:    alpacadecimal.NewFromInt(10),
		State:     creditrealization.LineageSegmentStateAdvanceBackfilled,
	})
	s.Error(err)
	s.ErrorContains(err, "backing transaction group id is required")
}

func (s *CreditRealizationLineageTestSuite) mustAdvanceSingleUsageBasedCharge(ctx context.Context, customerID customer.CustomerID) *usagebased.CreditsOnlyCharge {
	s.T().Helper()

	advancedCharges, err := s.Charges.AdvanceCharges(ctx, charges.AdvanceChargesInput{
		Customer: customerID,
	})
	s.NoError(err)

	if len(advancedCharges) == 0 {
		return nil
	}

	s.Require().Len(advancedCharges, 1)
	chargeUnion, err := advancedCharges[0].AsUsageBasedCharge()
	s.NoError(err)
	charge, err := chargeUnion.AsCreditsOnly()
	s.NoError(err)

	return &charge
}

func (s *CreditRealizationLineageTestSuite) mustListLineages(namespace string, realizationIDs []string) map[string]*entdb.CreditRealizationLineage {
	s.T().Helper()

	lineages, err := s.DBClient.CreditRealizationLineage.Query().
		Where(
			creditrealizationlineage.Namespace(namespace),
			creditrealizationlineage.RootRealizationIDIn(realizationIDs...),
		).
		WithSegments().
		All(s.T().Context())
	s.NoError(err)

	out := make(map[string]*entdb.CreditRealizationLineage, len(lineages))
	for _, lineage := range lineages {
		out[lineage.RootRealizationID] = lineage
	}

	return out
}

func (s *CreditRealizationLineageTestSuite) createAdvanceLineageForBackfill(ctx context.Context, namespace string, customerID string, advanceFeatures []string, amount alpacadecimal.Decimal) string {
	s.T().Helper()

	chargeID := ulid.Make().String()
	lineageID := ulid.Make().String()

	_, err := s.DBClient.Charge.Create().
		SetID(chargeID).
		SetNamespace(namespace).
		SetType(chargesmeta.ChargeTypeFlatFee).
		Save(ctx)
	s.Require().NoError(err)

	_, err = s.DBClient.CreditRealizationLineage.Create().
		SetID(lineageID).
		SetNamespace(namespace).
		SetChargeID(chargeID).
		SetRootRealizationID(ulid.Make().String()).
		SetCustomerID(customerID).
		SetCurrency(currencyx.Code(currency.USD)).
		SetOriginKind(creditrealization.LineageOriginKindAdvance).
		SetAdvanceFeatures(pq.StringArray(advanceFeatures)).
		Save(ctx)
	s.Require().NoError(err)

	_, err = s.DBClient.CreditRealizationLineageSegment.Create().
		SetID(ulid.Make().String()).
		SetLineageID(lineageID).
		SetAmount(amount).
		SetState(creditrealization.LineageSegmentStateAdvanceUncovered).
		Save(ctx)
	s.Require().NoError(err)

	return lineageID
}

func (s *CreditRealizationLineageTestSuite) activeLineageSegments(ctx context.Context, lineageID string) []*entdb.CreditRealizationLineageSegment {
	s.T().Helper()

	segments, err := s.DBClient.CreditRealizationLineageSegment.Query().
		Where(
			creditrealizationlineagesegment.LineageIDEQ(lineageID),
			creditrealizationlineagesegment.ClosedAtIsNil(),
		).
		Order(creditrealizationlineagesegment.ByCreatedAt()).
		All(ctx)
	s.Require().NoError(err)

	return segments
}

func (s *CreditRealizationLineageTestSuite) assertInitialLineage(lineage *entdb.CreditRealizationLineage, chargeID string, amount alpacadecimal.Decimal, originKind creditrealization.LineageOriginKind, state creditrealization.LineageSegmentState) {
	s.T().Helper()

	require.NotNil(s.T(), lineage)
	s.Equal(chargeID, lineage.ChargeID)
	s.Equal(originKind, lineage.OriginKind)
	s.Require().Len(lineage.Edges.Segments, 1)
	s.Equal(amount, lineage.Edges.Segments[0].Amount)
	s.Equal(state, lineage.Edges.Segments[0].State)
	s.Nil(lineage.Edges.Segments[0].ClosedAt)
	s.Nil(lineage.Edges.Segments[0].BackingTransactionGroupID)
}

func realizationIDs(realizations creditrealization.Realizations) []string {
	return lo.Map(realizations, func(realization creditrealization.Realization, _ int) string {
		return realization.ID
	})
}
