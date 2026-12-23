package customerbalance

import (
	"cmp"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/samber/mo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	chargemeta "github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	currenciestestutils "github.com/openmeterio/openmeter/openmeter/currencies/testutils"
	enttx "github.com/openmeterio/openmeter/openmeter/ent/tx"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	ledgerbreakage "github.com/openmeterio/openmeter/openmeter/ledger/breakage"
	"github.com/openmeterio/openmeter/openmeter/ledger/transactions"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestListCreditTransactionsExpiredBreakage(t *testing.T) {
	issuedAt := time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC)

	tests := []struct {
		name            string
		plans           []expiredListingPlanSetup
		expectedExpired []expectedExpiredListingTransaction
	}{
		{
			name: "unused credit lists full expiry",
			plans: []expiredListingPlanSetup{
				{amount: 10, expiresAfter: 10 * time.Hour},
			},
			expectedExpired: []expectedExpiredListingTransaction{
				{expiresAfter: 10 * time.Hour, amount: -10, balanceBefore: 10, balanceAfter: 0},
			},
		},
		{
			name: "partially used credit lists only unused expiry",
			plans: []expiredListingPlanSetup{
				{amount: 10, release: 6, expiresAfter: 10 * time.Hour},
			},
			expectedExpired: []expectedExpiredListingTransaction{
				{expiresAfter: 10 * time.Hour, amount: -4, balanceBefore: 4, balanceAfter: 0},
			},
		},
		{
			name: "fully used credit has no expiry row",
			plans: []expiredListingPlanSetup{
				{amount: 10, release: 10, expiresAfter: 10 * time.Hour},
			},
		},
		{
			name: "reopened breakage increases listed expiry",
			plans: []expiredListingPlanSetup{
				{amount: 10, release: 6, reopen: 2, expiresAfter: 10 * time.Hour},
			},
			expectedExpired: []expectedExpiredListingTransaction{
				{expiresAfter: 10 * time.Hour, amount: -6, balanceBefore: 6, balanceAfter: 0},
			},
		},
		{
			name: "multiple expiries list independently in transaction order",
			plans: []expiredListingPlanSetup{
				{amount: 10, release: 2, expiresAfter: 10 * time.Hour},
				{amount: 7, expiresAfter: 20 * time.Hour},
			},
			expectedExpired: []expectedExpiredListingTransaction{
				{expiresAfter: 20 * time.Hour, amount: -7, balanceBefore: 7, balanceAfter: 0},
				{expiresAfter: 10 * time.Hour, amount: -8, balanceBefore: 15, balanceAfter: 7},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t)
			t.Cleanup(func() {
				clock.UnFreeze()
				clock.ResetTime()
			})

			env.bookExpiredListingState(t, issuedAt, tt.plans)

			firstExpiry := issuedAt.Add(tt.plans[0].expiresAfter)
			lastExpiry := issuedAt.Add(tt.plans[len(tt.plans)-1].expiresAfter)

			expiredType := CreditTransactionTypeExpired
			beforeExpiry := firstExpiry.Add(-time.Nanosecond)
			before, err := env.Service.ListCreditTransactions(t.Context(), ListCreditTransactionsInput{
				CustomerID: env.CustomerID,
				Limit:      20,
				Type:       &expiredType,
				Currency:   &env.Currency,
				AsOf:       &beforeExpiry,
			})
			require.NoError(t, err)
			require.Empty(t, before.Items)

			expired, err := env.Service.ListCreditTransactions(t.Context(), ListCreditTransactionsInput{
				CustomerID: env.CustomerID,
				Limit:      20,
				Type:       &expiredType,
				Currency:   &env.Currency,
				AsOf:       &lastExpiry,
			})
			require.NoError(t, err)
			requireExpiredTransactions(t, issuedAt, expired.Items, tt.expectedExpired)
		})
	}
}

func TestListCreditTransactionsExpiredBreakagePreservesCustomCurrencyIdentity(t *testing.T) {
	env := newTestEnv(t)
	alpha := currenciestestutils.NewCustomCurrency(t, "CREDITS", 2)
	beta := currenciestestutils.NewCustomCurrency(t, "CREDITS", 2)
	env.Currency = alpha.GetCode()

	issuedAt := time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC)
	expiresAt := issuedAt.Add(time.Hour)
	clock.FreezeTime(issuedAt)
	t.Cleanup(clock.UnFreeze)

	for _, grant := range []struct {
		currency currencies.CurrencyReference
		amount   int64
	}{
		{currency: alpha.Reference(), amount: 10},
		{currency: beta.Reference(), amount: 20},
	} {
		amount := alpacadecimal.NewFromInt(grant.amount)
		env.bookFBOBalanceInCurrencyReferenceWithFeatures(t, amount, grant.currency, nil)
		env.fundOpenReceivableInCurrencyReferenceWithFeatures(t, amount, grant.currency, nil)

		env.bookBreakageIssuance(t, ledgerbreakage.PlanIssuanceInput{
			CustomerID: env.CustomerID,
			Amount:     amount,
			Currency:   grant.currency,
			ExpiresAt:  expiresAt,
		})
	}

	expiredType := CreditTransactionTypeExpired
	history, err := env.Service.ListCreditTransactions(t.Context(), ListCreditTransactionsInput{
		CustomerID:    env.CustomerID,
		Limit:         10,
		Type:          &expiredType,
		Currency:      &env.Currency,
		AsOf:          &expiresAt,
		FeatureFilter: AllFeatureFilter(),
	})
	require.NoError(t, err)
	require.Len(t, history.Items, 2)
	expiredByCurrencyID := make(map[string]CreditTransaction, len(history.Items))
	for _, item := range history.Items {
		require.Equal(t, CreditTransactionTypeExpired, item.Type)
		require.NotNil(t, item.CustomCurrencyID)
		expiredByCurrencyID[*item.CustomCurrencyID] = item
	}

	require.Equal(t, float64(-10), expiredByCurrencyID[alpha.ID].Amount.InexactFloat64())
	require.Equal(t, float64(10), expiredByCurrencyID[alpha.ID].Balance.Before.InexactFloat64())
	require.Equal(t, float64(0), expiredByCurrencyID[alpha.ID].Balance.After.InexactFloat64())
	require.Equal(t, float64(-20), expiredByCurrencyID[beta.ID].Amount.InexactFloat64())
	require.Equal(t, float64(20), expiredByCurrencyID[beta.ID].Balance.Before.InexactFloat64())
	require.Equal(t, float64(0), expiredByCurrencyID[beta.ID].Balance.After.InexactFloat64())
}

func TestListCreditTransactionsExpiredBreakageFeatureFilter(t *testing.T) {
	env := newTestEnv(t)
	t.Cleanup(func() {
		clock.UnFreeze()
		clock.ResetTime()
	})

	issuedAt := time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC)
	expiresAt := issuedAt.Add(10 * time.Hour)
	clock.FreezeTime(issuedAt)
	t.Cleanup(clock.UnFreeze)

	for _, spec := range []struct {
		amount   int64
		features []string
	}{
		{amount: 100},
		{amount: 10, features: []string{"feature-a"}},
		{amount: 20, features: []string{"feature-b"}},
	} {
		amount := alpacadecimal.NewFromInt(spec.amount)
		env.bookFBOBalanceWithFeatures(t, amount, spec.features)
		env.fundOpenReceivableInCurrencyWithFeatures(t, amount, env.Currency, spec.features)

		env.bookBreakageIssuance(t, ledgerbreakage.PlanIssuanceInput{
			CustomerID: env.CustomerID,
			Amount:     amount,
			Currency:   env.CurrencyReference(),
			Filters:    ledger.CreditFilters{Version: ledger.CreditFiltersVersion1, Features: spec.features},
			ExpiresAt:  expiresAt,
		})
	}

	expiredType := CreditTransactionTypeExpired
	tests := []struct {
		name          string
		featureFilter creditpurchase.FeatureFilters
		unrestricted  bool
		amount        int64
		balanceBefore int64
	}{
		{
			name:          "all routes",
			amount:        -130,
			balanceBefore: 130,
		},
		{
			name:          "unrestricted routes",
			unrestricted:  true,
			amount:        -100,
			balanceBefore: 100,
		},
		{
			name:          "feature a spendable routes",
			featureFilter: creditpurchase.FeatureFilters{"feature-a"},
			amount:        -110,
			balanceBefore: 110,
		},
		{
			name:          "feature b spendable routes",
			featureFilter: creditpurchase.FeatureFilters{"feature-b"},
			amount:        -120,
			balanceBefore: 120,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := ListCreditTransactionsInput{
				CustomerID: env.CustomerID,
				Limit:      20,
				Type:       &expiredType,
				Currency:   &env.Currency,
				AsOf:       &expiresAt,
			}
			switch {
			case tt.unrestricted:
				input.FeatureFilter = NewUnrestrictedFeatureFilter()
			case len(tt.featureFilter) > 0:
				input.FeatureFilter = NewFeatureFilter(tt.featureFilter)
			}

			expired, err := env.Service.ListCreditTransactions(t.Context(), input)
			require.NoError(t, err)
			requireExpiredTransactions(t, issuedAt, expired.Items, []expectedExpiredListingTransaction{
				{
					expiresAfter:  10 * time.Hour,
					amount:        tt.amount,
					balanceBefore: tt.balanceBefore,
					balanceAfter:  0,
				},
			})
		})
	}
}

func TestListCreditTransactionsExpiredBreakageChargeAnnotations(t *testing.T) {
	env := newTestEnv(t)
	t.Cleanup(func() {
		clock.UnFreeze()
		clock.ResetTime()
	})

	issuedAt := time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC)
	expiresAt := issuedAt.Add(10 * time.Hour)
	charge := env.createPromotionalCreditFunding(t, issuedAt, alpacadecimal.NewFromInt(20), expiresAt)

	expiredType := CreditTransactionTypeExpired
	got, err := env.Service.ListCreditTransactions(t.Context(), ListCreditTransactionsInput{
		CustomerID: env.CustomerID,
		Limit:      20,
		Type:       &expiredType,
		Currency:   &env.Currency,
		AsOf:       &expiresAt,
	})
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	require.Equal(t, charge.ID, got.Items[0].Annotations[ledger.AnnotationChargeID])
}

func TestListCreditTransactionsCombinesFundedConsumedAndExpired(t *testing.T) {
	issuedAt := time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		amount   int64
		consumed int64
		asOf     time.Duration
		expected []expectedCreditTransaction
	}{
		{
			name:     "before expiry lists consumed and funded only",
			amount:   20,
			consumed: 5,
			asOf:     2 * time.Hour,
			expected: []expectedCreditTransaction{
				{txType: CreditTransactionTypeConsumed, bookedAfter: 0, amount: -5, balanceBefore: 20, balanceAfter: 15},
				{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 20, balanceBefore: 0, balanceAfter: 20},
			},
		},
		{
			name:   "unused credit at expiry lists expired and funded",
			amount: 20,
			asOf:   10 * time.Hour,
			expected: []expectedCreditTransaction{
				{txType: CreditTransactionTypeExpired, bookedAfter: 10 * time.Hour, amount: -20, balanceBefore: 20, balanceAfter: 0},
				{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 20, balanceBefore: 0, balanceAfter: 20},
			},
		},
		{
			name:     "partially used credit at expiry lists expired consumed and funded",
			amount:   20,
			consumed: 5,
			asOf:     10 * time.Hour,
			expected: []expectedCreditTransaction{
				{txType: CreditTransactionTypeExpired, bookedAfter: 10 * time.Hour, amount: -15, balanceBefore: 15, balanceAfter: 0},
				{txType: CreditTransactionTypeConsumed, bookedAfter: 0, amount: -5, balanceBefore: 20, balanceAfter: 15},
				{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 20, balanceBefore: 0, balanceAfter: 20},
			},
		},
		{
			name:     "fully used credit at expiry lists consumed and funded only",
			amount:   20,
			consumed: 20,
			asOf:     10 * time.Hour,
			expected: []expectedCreditTransaction{
				{txType: CreditTransactionTypeConsumed, bookedAfter: 0, amount: -20, balanceBefore: 20, balanceAfter: 0},
				{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 20, balanceBefore: 0, balanceAfter: 20},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t)
			t.Cleanup(func() {
				clock.UnFreeze()
				clock.ResetTime()
			})

			env.bookMixedCreditTransactionState(t, issuedAt, tt.amount, tt.consumed, 10*time.Hour)

			asOf := issuedAt.Add(tt.asOf)
			all, err := env.Service.ListCreditTransactions(t.Context(), ListCreditTransactionsInput{
				CustomerID: env.CustomerID,
				Limit:      20,
				Currency:   &env.Currency,
				AsOf:       &asOf,
			})
			require.NoError(t, err)

			requireCreditTransactions(t, issuedAt, all.Items, tt.expected)
		})
	}
}

func TestListCreditTransactionsFeatureFilter(t *testing.T) {
	env := newTestEnv(t)
	t.Cleanup(func() {
		clock.UnFreeze()
		clock.ResetTime()
	})

	issuedAt := time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC)
	expiresAt := issuedAt.Add(24 * time.Hour)

	env.createPromotionalCreditFunding(t, issuedAt, alpacadecimal.NewFromInt(100), expiresAt)
	env.createPromotionalCreditFunding(t, issuedAt.Add(time.Minute), alpacadecimal.NewFromInt(10), expiresAt, testFeatureKey)
	env.createPromotionalCreditFunding(t, issuedAt.Add(2*time.Minute), alpacadecimal.NewFromInt(20), expiresAt, testFeatureKey, "storage")
	env.createPromotionalCreditFunding(t, issuedAt.Add(3*time.Minute), alpacadecimal.NewFromInt(30), expiresAt, "storage")

	beforeConsumptionAsOf := issuedAt.Add(10 * time.Minute)
	beforeConsumption, err := env.Service.ListCreditTransactions(t.Context(), ListCreditTransactionsInput{
		CustomerID:    env.CustomerID,
		Limit:         20,
		Currency:      &env.Currency,
		AsOf:          &beforeConsumptionAsOf,
		FeatureFilter: NewFeatureFilter([]string{testFeatureKey}),
	})
	require.NoError(t, err)
	requireCreditTransactions(t, issuedAt, beforeConsumption.Items, []expectedCreditTransaction{
		{txType: CreditTransactionTypeFunded, bookedAfter: 2 * time.Minute, amount: 20, balanceBefore: 110, balanceAfter: 130},
		{txType: CreditTransactionTypeFunded, bookedAfter: time.Minute, amount: 10, balanceBefore: 100, balanceAfter: 110},
		{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 100, balanceBefore: 0, balanceAfter: 100},
	})

	consumedAt := issuedAt.Add(time.Hour)
	clock.FreezeTime(consumedAt)
	t.Cleanup(clock.UnFreeze)
	charge := env.createFlatFeeCharge(t,
		alpacadecimal.NewFromInt(115),
		productcatalog.CreditOnlySettlementMode,
		timeutil.ClosedPeriod{
			From: consumedAt,
			To:   consumedAt.Add(time.Hour),
		},
		testFeatureKey,
	)
	env.advanceFlatFeeCharge(t, charge)

	afterConsumptionTests := []struct {
		name          string
		asOf          time.Time
		featureFilter mo.Option[creditpurchase.FeatureFilters]
		expected      []expectedCreditTransaction
	}{
		{
			name: "all routes after consumption",
			asOf: consumedAt.Add(time.Minute),
			expected: []expectedCreditTransaction{
				{txType: CreditTransactionTypeConsumed, bookedAfter: time.Hour, amount: -115, balanceBefore: 160, balanceAfter: 45},
				{txType: CreditTransactionTypeFunded, bookedAfter: 3 * time.Minute, amount: 30, balanceBefore: 130, balanceAfter: 160},
				{txType: CreditTransactionTypeFunded, bookedAfter: 2 * time.Minute, amount: 20, balanceBefore: 110, balanceAfter: 130},
				{txType: CreditTransactionTypeFunded, bookedAfter: time.Minute, amount: 10, balanceBefore: 100, balanceAfter: 110},
				{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 100, balanceBefore: 0, balanceAfter: 100},
			},
		},
		{
			name:          "unrestricted routes after consumption",
			asOf:          consumedAt.Add(time.Minute),
			featureFilter: NewUnrestrictedFeatureFilter(),
			expected: []expectedCreditTransaction{
				{txType: CreditTransactionTypeConsumed, bookedAfter: time.Hour, amount: -85, balanceBefore: 100, balanceAfter: 15},
				{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 100, balanceBefore: 0, balanceAfter: 100},
			},
		},
		{
			name:          "matching feature spendable routes after consumption",
			asOf:          consumedAt.Add(time.Minute),
			featureFilter: NewFeatureFilter([]string{testFeatureKey}),
			expected: []expectedCreditTransaction{
				{txType: CreditTransactionTypeConsumed, bookedAfter: time.Hour, amount: -115, balanceBefore: 130, balanceAfter: 15},
				{txType: CreditTransactionTypeFunded, bookedAfter: 2 * time.Minute, amount: 20, balanceBefore: 110, balanceAfter: 130},
				{txType: CreditTransactionTypeFunded, bookedAfter: time.Minute, amount: 10, balanceBefore: 100, balanceAfter: 110},
				{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 100, balanceBefore: 0, balanceAfter: 100},
			},
		},
		{
			name:          "non-matching feature includes unrestricted consumed rows",
			asOf:          consumedAt.Add(time.Minute),
			featureFilter: NewFeatureFilter([]string{"unknown"}),
			expected: []expectedCreditTransaction{
				{txType: CreditTransactionTypeConsumed, bookedAfter: time.Hour, amount: -85, balanceBefore: 100, balanceAfter: 15},
				{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 100, balanceBefore: 0, balanceAfter: 100},
			},
		},
	}

	t.Run("after consumption", func(t *testing.T) {
		for _, tt := range afterConsumptionTests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := env.Service.ListCreditTransactions(t.Context(), ListCreditTransactionsInput{
					CustomerID:    env.CustomerID,
					Limit:         20,
					Currency:      &env.Currency,
					AsOf:          &tt.asOf,
					FeatureFilter: tt.featureFilter,
				})
				require.NoError(t, err)

				requireCreditTransactions(t, issuedAt, got.Items, tt.expected)
			})
		}
	})

	expiryTests := []struct {
		name          string
		featureFilter mo.Option[creditpurchase.FeatureFilters]
		expectedTypes []CreditTransactionType
		expected      []expectedCreditTransaction
	}{
		{
			name:          "matching feature spendable routes after expiry",
			featureFilter: NewFeatureFilter([]string{testFeatureKey}),
			expectedTypes: []CreditTransactionType{
				CreditTransactionTypeExpired,
				CreditTransactionTypeConsumed,
				CreditTransactionTypeFunded,
				CreditTransactionTypeFunded,
				CreditTransactionTypeFunded,
			},
			expected: []expectedCreditTransaction{
				{txType: CreditTransactionTypeExpired, bookedAfter: 24 * time.Hour, amount: -15, balanceBefore: 15, balanceAfter: 0},
				{txType: CreditTransactionTypeConsumed, bookedAfter: time.Hour, amount: -115, balanceBefore: 130, balanceAfter: 15},
				{txType: CreditTransactionTypeFunded, bookedAfter: 2 * time.Minute, amount: 20, balanceBefore: 110, balanceAfter: 130},
				{txType: CreditTransactionTypeFunded, bookedAfter: time.Minute, amount: 10, balanceBefore: 100, balanceAfter: 110},
				{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 100, balanceBefore: 0, balanceAfter: 100},
			},
		},
		{
			name:          "storage feature spendable routes after expiry",
			featureFilter: NewFeatureFilter([]string{"storage"}),
			expectedTypes: []CreditTransactionType{
				CreditTransactionTypeExpired,
				CreditTransactionTypeExpired,
				CreditTransactionTypeConsumed,
				CreditTransactionTypeFunded,
				CreditTransactionTypeFunded,
				CreditTransactionTypeFunded,
			},
			expected: []expectedCreditTransaction{
				{txType: CreditTransactionTypeExpired, bookedAfter: 24 * time.Hour, amount: -30, balanceBefore: 30, balanceAfter: 0},
				{txType: CreditTransactionTypeExpired, bookedAfter: 24 * time.Hour, amount: -15, balanceBefore: 45, balanceAfter: 30},
				{txType: CreditTransactionTypeConsumed, bookedAfter: time.Hour, amount: -105, balanceBefore: 150, balanceAfter: 45},
				{txType: CreditTransactionTypeFunded, bookedAfter: 3 * time.Minute, amount: 30, balanceBefore: 120, balanceAfter: 150},
				{txType: CreditTransactionTypeFunded, bookedAfter: 2 * time.Minute, amount: 20, balanceBefore: 100, balanceAfter: 120},
				{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 100, balanceBefore: 0, balanceAfter: 100},
			},
		},
		{
			name:          "non-matching feature includes unrestricted expiry rows",
			featureFilter: NewFeatureFilter([]string{"unknown"}),
			expectedTypes: []CreditTransactionType{
				CreditTransactionTypeExpired,
				CreditTransactionTypeConsumed,
				CreditTransactionTypeFunded,
			},
			expected: []expectedCreditTransaction{
				{txType: CreditTransactionTypeExpired, bookedAfter: 24 * time.Hour, amount: -15, balanceBefore: 15, balanceAfter: 0},
				{txType: CreditTransactionTypeConsumed, bookedAfter: time.Hour, amount: -85, balanceBefore: 100, balanceAfter: 15},
				{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 100, balanceBefore: 0, balanceAfter: 100},
			},
		},
	}

	t.Run("after expiry", func(t *testing.T) {
		for _, tt := range expiryTests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := env.Service.ListCreditTransactions(t.Context(), ListCreditTransactionsInput{
					CustomerID:    env.CustomerID,
					Limit:         20,
					Currency:      &env.Currency,
					AsOf:          &expiresAt,
					FeatureFilter: tt.featureFilter,
				})
				require.NoError(t, err)

				requireCreditTransactionTypes(t, got.Items, tt.expectedTypes)
				requireCreditTransactions(t, issuedAt, got.Items, tt.expected)
			})
		}
	})
}

func TestListCreditTransactionsDoesNotScanPendingGrantsForRunningBalance(t *testing.T) {
	env := newTestEnv(t)
	t.Cleanup(func() {
		clock.UnFreeze()
		clock.ResetTime()
	})

	issuedAt := time.Date(2026, 4, 10, 9, 0, 0, 0, time.UTC)
	env.bookMixedCreditTransactionState(t, issuedAt, 20, 5, 10*time.Hour)
	store := noListChargesService{ChargesService: env.Service.ChargesService}
	env.Service.ChargesService = store
	env.Service.CreditPurchases = store

	got, err := env.Service.ListCreditTransactions(t.Context(), ListCreditTransactionsInput{
		CustomerID:    env.CustomerID,
		Limit:         10,
		FeatureFilter: AllFeatureFilter(),
		AsOf:          lo.ToPtr(issuedAt.Add(2 * time.Hour)),
	})
	require.NoError(t, err)
	requireCreditTransactions(t, issuedAt, got.Items, []expectedCreditTransaction{
		{txType: CreditTransactionTypeConsumed, bookedAfter: 0, amount: -5, balanceBefore: 20, balanceAfter: 15},
		{txType: CreditTransactionTypeFunded, bookedAfter: 0, amount: 20, balanceBefore: 0, balanceAfter: 20},
	})
}

type expiredListingPlanSetup struct {
	amount       int64
	release      int64
	reopen       int64
	expiresAfter time.Duration
}

type expectedExpiredListingTransaction struct {
	expiresAfter  time.Duration
	amount        int64
	balanceBefore int64
	balanceAfter  int64
}

type expectedCreditTransaction struct {
	txType        CreditTransactionType
	bookedAfter   time.Duration
	amount        int64
	balanceBefore int64
	balanceAfter  int64
}

func (e *testEnv) bookExpiredListingState(t *testing.T, issuedAt time.Time, specs []expiredListingPlanSetup) {
	t.Helper()

	require.True(t, slices.IsSortedFunc(specs, func(a, b expiredListingPlanSetup) int {
		return cmp.Compare(a.expiresAfter, b.expiresAfter)
	}), "test setup expects plans sorted by expiry")

	total := alpacadecimal.Zero
	for _, spec := range specs {
		total = total.Add(alpacadecimal.NewFromInt(spec.amount))
	}

	clock.FreezeTime(issuedAt)
	t.Cleanup(clock.UnFreeze)
	e.bookFBOBalance(t, total)
	e.fundOpenReceivable(t, total)

	for _, spec := range specs {
		e.bookBreakageIssuance(t, ledgerbreakage.PlanIssuanceInput{
			CustomerID: e.CustomerID,
			Amount:     alpacadecimal.NewFromInt(spec.amount),
			Currency:   e.CurrencyReference(),
			ExpiresAt:  issuedAt.Add(spec.expiresAfter),
		})
	}

	plans, err := e.BreakageService.ListPlans(t.Context(), ledgerbreakage.ListPlansInput{
		CustomerID: e.CustomerID,
		Currency:   e.Currency,
		AsOf:       issuedAt,
	})
	require.NoError(t, err)
	require.Len(t, plans, len(specs))

	for idx, spec := range specs {
		if spec.release == 0 {
			continue
		}

		plan := plans[idx]
		releaseAmount := alpacadecimal.NewFromInt(spec.release)
		usageAt := issuedAt.Add(time.Hour + time.Duration(idx)*time.Minute)

		clock.FreezeTime(usageAt)
		t.Cleanup(clock.UnFreeze)
		e.bookFBOUsage(t, usageAt, plan.FBOAddress, releaseAmount)

		releaseGroupID := e.commitBreakagePostings(t, func(ctx context.Context, posting ledgerbreakage.PostingInput) ([]ledger.TransactionInput, error) {
			input, err := e.BreakageService.ReleasePlan(ctx, ledgerbreakage.ReleasePlanInput{
				PostingInput: posting,
				Plan:         plan,
				Amount:       releaseAmount,
				SourceKind:   ledgerbreakage.SourceKindUsage,
			})

			return []ledger.TransactionInput{input}, err
		})
		releases, err := e.BreakageService.ListReleases(t.Context(), ledgerbreakage.ListReleasesInput{
			CustomerID:               e.CustomerID,
			SourceTransactionGroupID: []string{releaseGroupID},
		})
		require.NoError(t, err)
		require.Len(t, releases, 1)

		if spec.reopen == 0 {
			continue
		}

		reopenAmount := alpacadecimal.NewFromInt(spec.reopen)
		reopenAt := usageAt.Add(time.Minute)

		clock.FreezeTime(reopenAt)
		t.Cleanup(clock.UnFreeze)
		e.bookFBORestore(t, reopenAt, reopenAmount)
		e.fundOpenReceivable(t, reopenAmount)

		e.commitBreakagePostings(t, func(ctx context.Context, posting ledgerbreakage.PostingInput) ([]ledger.TransactionInput, error) {
			input, err := e.BreakageService.ReopenRelease(ctx, ledgerbreakage.ReopenReleaseInput{
				PostingInput: posting,
				Release:      releases[0],
				Amount:       reopenAmount,
				SourceKind:   ledgerbreakage.SourceKindUsageCorrection,
			})

			return []ledger.TransactionInput{input}, err
		})
	}
}

func (e *testEnv) bookMixedCreditTransactionState(t *testing.T, issuedAt time.Time, amount, consumed int64, expiresAfter time.Duration) {
	t.Helper()

	total := alpacadecimal.NewFromInt(amount)
	e.createPromotionalCreditFunding(t, issuedAt, total, issuedAt.Add(expiresAfter))

	if consumed == 0 {
		return
	}

	consumedAt := issuedAt.Add(time.Hour)
	clock.FreezeTime(consumedAt)
	t.Cleanup(clock.UnFreeze)

	charge := e.createFlatFeeCharge(t, alpacadecimal.NewFromInt(consumed), productcatalog.CreditOnlySettlementMode, e.sp())
	e.advanceFlatFeeCharge(t, charge)
}

func (e *testEnv) createPromotionalCreditFunding(t *testing.T, fundedAt time.Time, amount alpacadecimal.Decimal, expiresAt time.Time, features ...string) creditpurchase.Charge {
	t.Helper()

	clock.FreezeTime(fundedAt)
	t.Cleanup(clock.UnFreeze)

	servicePeriod := timeutil.ClosedPeriod{
		From: fundedAt,
		To:   fundedAt,
	}

	result, err := e.creditPurchase.Create(t.Context(), creditpurchase.CreateInput{
		Namespace: e.Namespace,
		Intent: creditpurchase.Intent{
			Intent: chargemeta.Intent{
				ManagedBy:  billing.SubscriptionManagedLine,
				CustomerID: e.CustomerID.ID,
				Currency:   currenciestestutils.NewFiatCurrency(t, e.Currency),
				TaxConfig: productcatalog.TaxCodeConfig{
					TaxCodeID: e.taxCodeID,
				},
			},
			IntentMutableFields: creditpurchase.IntentMutableFields{
				IntentMutableFields: chargemeta.IntentMutableFields{
					Name:              "Funding",
					ServicePeriod:     servicePeriod,
					BillingPeriod:     servicePeriod,
					FullServicePeriod: servicePeriod,
				},
				CreditAmount: amount,
				ExpiresAt:    &expiresAt,
				Filters:      ledger.CreditFilters{Version: ledger.CreditFiltersVersion1, Features: creditpurchase.FeatureFilters(features)},
				Settlement:   creditpurchase.NewSettlement(creditpurchase.PromotionalSettlement{}),
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, result.Charge.Realizations.CreditGrantRealization)

	return result.Charge
}

func (e *testEnv) bookBreakageIssuance(t *testing.T, input ledgerbreakage.PlanIssuanceInput) {
	t.Helper()

	e.commitBreakagePostings(t, func(ctx context.Context, posting ledgerbreakage.PostingInput) ([]ledger.TransactionInput, error) {
		input.PostingInput = posting
		return e.BreakageService.PlanIssuance(ctx, input)
	})
}

func (e *testEnv) commitBreakagePostings(t *testing.T, resolve func(context.Context, ledgerbreakage.PostingInput) ([]ledger.TransactionInput, error)) string {
	t.Helper()

	groupID := ulid.Make().String()
	err := transaction.RunWithNoValue(t.Context(), enttx.NewCreator(e.DB), func(ctx context.Context) error {
		inputs, err := resolve(ctx, ledgerbreakage.PostingInput{TransactionGroupID: groupID})
		if err != nil {
			return err
		}

		_, err = e.Deps.HistoricalLedger.CommitGroup(ctx, ledger.WithGroupID(transactions.GroupInputs(e.Namespace, nil, inputs...), groupID))

		return err
	})
	require.NoError(t, err)

	return groupID
}

func (e *testEnv) bookFBOUsage(t *testing.T, at time.Time, address ledger.PostingAddress, amount alpacadecimal.Decimal) {
	t.Helper()

	inputs, err := transactions.ResolveTransactions(
		t.Context(),
		transactions.ResolverDependencies{
			AccountService: e.Deps.ResolversService,
			AccountCatalog: e.Deps.AccountService,
			BalanceQuerier: e.Deps.HistoricalLedger,
		},
		transactions.ResolutionScope{
			CustomerID: e.CustomerID,
			Namespace:  e.Namespace,
		},
		transactions.TransferCustomerFBOToAccruedTemplate{
			At:       at,
			Currency: e.CurrencyReference(),
			Sources: []transactions.PostingAmount{
				{
					Address: address,
					Amount:  amount,
				},
			},
		},
	)
	require.NoError(t, err)

	_, err = e.Deps.HistoricalLedger.CommitGroup(t.Context(), transactions.GroupInputs(e.Namespace, nil, inputs...))
	require.NoError(t, err)
}

func (e *testEnv) bookFBORestore(t *testing.T, at time.Time, amount alpacadecimal.Decimal) {
	t.Helper()

	inputs, err := transactions.ResolveTransactions(
		t.Context(),
		transactions.ResolverDependencies{
			AccountService: e.Deps.ResolversService,
			AccountCatalog: e.Deps.AccountService,
			BalanceQuerier: e.Deps.HistoricalLedger,
		},
		transactions.ResolutionScope{
			CustomerID: e.CustomerID,
			Namespace:  e.Namespace,
		},
		transactions.IssueCustomerReceivableTemplate{
			At:       at,
			Amount:   amount,
			Currency: e.CurrencyReference(),
		},
	)
	require.NoError(t, err)

	_, err = e.Deps.HistoricalLedger.CommitGroup(t.Context(), transactions.GroupInputs(e.Namespace, nil, inputs...))
	require.NoError(t, err)
}

func requireExpiredTransactions(
	t *testing.T,
	issuedAt time.Time,
	actual []CreditTransaction,
	expected []expectedExpiredListingTransaction,
) {
	t.Helper()

	require.Len(t, actual, len(expected))
	for idx, expectedItem := range expected {
		item := actual[idx]

		require.Equal(t, CreditTransactionTypeExpired, item.Type)
		require.True(t, issuedAt.Add(expectedItem.expiresAfter).Equal(item.BookedAt), "expired booked_at at index %d", idx)
		require.True(t, item.BookedAt.Equal(item.CreatedAt), "expired created_at should be projection expiry at index %d", idx)
		require.True(t, alpacadecimal.NewFromInt(expectedItem.amount).Equal(item.Amount), "expired amount at index %d: %s", idx, item.Amount)
		require.True(t, alpacadecimal.NewFromInt(expectedItem.balanceBefore).Equal(item.Balance.Before), "expired balance before at index %d: %s", idx, item.Balance.Before)
		require.True(t, alpacadecimal.NewFromInt(expectedItem.balanceAfter).Equal(item.Balance.After), "expired balance after at index %d: %s", idx, item.Balance.After)
	}
}

func requireCreditTransactions(
	t *testing.T,
	issuedAt time.Time,
	actual []CreditTransaction,
	expected []expectedCreditTransaction,
) {
	t.Helper()

	require.Len(t, actual, len(expected))
	for idx, expectedItem := range expected {
		item := actual[idx]

		require.Equal(t, expectedItem.txType, item.Type, "transaction type at index %d", idx)
		require.True(t, issuedAt.Add(expectedItem.bookedAfter).Equal(item.BookedAt), "booked_at at index %d", idx)
		require.True(t, alpacadecimal.NewFromInt(expectedItem.amount).Equal(item.Amount), "amount at index %d: %s", idx, item.Amount)
		require.True(t, alpacadecimal.NewFromInt(expectedItem.balanceBefore).Equal(item.Balance.Before), "balance before at index %d: %s", idx, item.Balance.Before)
		require.True(t, alpacadecimal.NewFromInt(expectedItem.balanceAfter).Equal(item.Balance.After), "balance after at index %d: %s", idx, item.Balance.After)
	}
}

func requireCreditTransactionEvents(
	t *testing.T,
	issuedAt time.Time,
	actual []CreditTransaction,
	expected []expectedCreditTransaction,
) {
	t.Helper()

	require.Len(t, actual, len(expected))
	for idx, expectedItem := range expected {
		item := actual[idx]

		require.Equal(t, expectedItem.txType, item.Type, "transaction type at index %d", idx)
		require.True(t, issuedAt.Add(expectedItem.bookedAfter).Equal(item.BookedAt), "booked_at at index %d", idx)
		require.True(t, alpacadecimal.NewFromInt(expectedItem.amount).Equal(item.Amount), "amount at index %d: %s", idx, item.Amount)
	}
}

func requireCreditTransactionTypes(t *testing.T, actual []CreditTransaction, expected []CreditTransactionType) {
	t.Helper()

	require.Len(t, actual, len(expected))
	for idx, expectedType := range expected {
		require.Equal(t, expectedType, actual[idx].Type, "transaction type at index %d", idx)
	}
}
