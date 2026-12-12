package customerbalance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	usagerating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	featuremeterservice "github.com/openmeterio/openmeter/openmeter/billing/featuremeter/service"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	ledgerbreakage "github.com/openmeterio/openmeter/openmeter/ledger/breakage"
	"github.com/openmeterio/openmeter/openmeter/ledger/creditvoid"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
)

type Service interface {
	GetBalances(context.Context, GetBalancesInput) ([]BalanceByCurrency, error)
	GetBalance(ctx context.Context, input GetBalanceServiceInput) (Balance, error)
	CalculateBalanceFromLedger(ctx context.Context, input CalculateBalanceFromLedgerInput) (Balance, error)
	GetBookedBalance(ctx context.Context, input GetBalanceServiceInput) (alpacadecimal.Decimal, error)
	ListCreditTransactions(ctx context.Context, input ListCreditTransactionsInput) (ListCreditTransactionsResult, error)
	GetBalanceCurrencies(ctx context.Context, input GetBalanceCurrenciesInput) ([]currencies.CurrencyReference, error)
}

type Balance interface {
	Booked() alpacadecimal.Decimal
	Spendable() alpacadecimal.Decimal
	Live() alpacadecimal.Decimal
	Pending() alpacadecimal.Decimal
}

// ----------------------------------------------------------------------------
// Dependency interfaces
// ----------------------------------------------------------------------------

type chargesService interface {
	GetByIDs(ctx context.Context, input charges.GetByIDsInput) (charges.Charges, error)
	ListCharges(ctx context.Context, input charges.ListChargesInput) (pagination.Result[charges.Charge], error)
}

type spendableBalanceQuerier interface {
	GetSpendableBalanceBuckets(ctx context.Context, query fbo.SpendableBalanceBucketQuery) ([]ledger.BalanceBucket, error)
}

type creditPurchaseLister interface {
	List(context.Context, creditpurchase.ListChargesInput) (pagination.Result[creditpurchase.Charge], error)
}

type usageRater interface {
	GetTotalsForQuantity(usagerating.GetTotalsForQuantityInput) (usagerating.GetTotalsForUsageResult, error)
	GetTotalsForUsage(context.Context, usagerating.GetTotalsForUsageInput) (usagerating.GetTotalsForUsageResult, error)
}

type customerGetter interface {
	GetCustomer(context.Context, customer.GetCustomerInput) (*customer.Customer, error)
}

type currencyLister interface {
	ListCurrencies(ctx context.Context, input currencies.ListCurrenciesInput) (pagination.Result[currencies.Currency], error)
}

const chargeListPageSize = 100

// ----------------------------------------------------------------------------
// Service
// ----------------------------------------------------------------------------

// service is NOT the RTE (Real Time Engine)
// - it is a simple service to bridge the gap until we get to implementing the RTE
// - this should be used for balance queries until the RTE is implemented
type service struct {
	BalanceSnapshot transaction.Creator
	AccountResolver ledger.AccountResolver
	FBO             spendableBalanceQuerier
	ChargesService  chargesService
	CreditPurchases creditPurchaseLister
	UsageRater      usageRater
	FeatureMeters   *featuremeterservice.Resolver
	Customers       customerGetter
	Currencies      currencyLister
	Ledger          ledger.Ledger
	BalanceQuerier  ledger.BalanceQuerier
	Breakage        ledgerbreakage.Service
	CreditVoid      creditvoid.Service

	balanceCalculator chargeLiveBalanceCalculator
}

var _ Service = (*service)(nil)

type Config struct {
	BalanceSnapshot transaction.Creator
	AccountResolver ledger.AccountResolver
	FBO             spendableBalanceQuerier
	ChargesService  chargesService
	CreditPurchases creditPurchaseLister
	UsageRater      usageRater
	FeatureMeters   *featuremeterservice.Resolver
	Customers       customerGetter
	Currencies      currencyLister
	Ledger          ledger.Ledger
	BalanceQuerier  ledger.BalanceQuerier
	Breakage        ledgerbreakage.Service
	CreditVoid      creditvoid.Service
}

type GetBalanceServiceInput struct {
	CustomerID    customer.CustomerID
	Currency      currencies.CurrencyReference
	FeatureFilter mo.Option[creditpurchase.FeatureFilters]
	BalanceQuery  ledger.BalanceQuery
}

type GetBalanceCurrenciesInput = GetBalancesInput

func (i GetBalanceServiceInput) Validate() error {
	var errs []error

	if err := i.CustomerID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("customer ID: %w", err))
	}

	if err := ledger.ValidateCurrency(i.Currency.GetCode()); err != nil {
		errs = append(errs, fmt.Errorf("currency: %w", err))
	}

	if err := i.Currency.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("currency reference: %w", err))
	}

	if err := ValidateFeatureFilter(i.FeatureFilter); err != nil {
		errs = append(errs, fmt.Errorf("feature filter: %w", err))
	}

	if i.BalanceQuery.After != nil {
		if err := i.BalanceQuery.After.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("balance query after: %w", err))
		}
	}

	if i.BalanceQuery.AsOf != nil && i.BalanceQuery.AsOf.IsZero() {
		errs = append(errs, errors.New("balance query asOf must not be zero"))
	}

	if i.BalanceQuery.After != nil && i.BalanceQuery.AsOf != nil {
		errs = append(errs, errors.New("balance query after and asOf cannot both be set"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (i GetBalanceServiceInput) chargeScope() GetBalancesInput {
	return GetBalancesInput{
		CustomerID:    i.CustomerID,
		FeatureFilter: i.FeatureFilter,
		AsOf:          i.BalanceQuery.AsOf,
	}
}

func (i GetBalanceServiceInput) balanceQuery() ledger.BalanceQuery {
	query := i.BalanceQuery
	if query.After != nil || query.AsOf != nil {
		return query
	}

	asOf := clock.Now()
	query.AsOf = &asOf

	return query
}

// BookedRoute selects FBO credit for the requested currency and feature scope.
func (i GetBalanceServiceInput) BookedRoute() ledger.RouteFilter {
	route := i.featureRoute()
	route.Currency = i.Currency.Clone()

	return route
}

// AdvanceRoute selects receivables without a cost basis in the same scope.
func (i GetBalanceServiceInput) AdvanceRoute() ledger.RouteFilter {
	route := i.featureRoute()
	route.Currency = i.Currency.Clone()
	route.CostBasis = mo.Some[*alpacadecimal.Decimal](nil)

	return route
}

func (i GetBalanceServiceInput) featureRoute() ledger.RouteFilter {
	return featureFilterRoute(normalizeFeatureFilter(i.FeatureFilter))
}

func (c Config) Validate() error {
	var errs []error

	if c.AccountResolver == nil {
		errs = append(errs, errors.New("account resolver is required"))
	}

	if c.FBO == nil {
		errs = append(errs, errors.New("FBO balance querier is required"))
	}

	if c.ChargesService == nil {
		errs = append(errs, errors.New("charges service is required"))
	}

	if c.CreditPurchases == nil {
		errs = append(errs, errors.New("credit purchase service is required"))
	}

	if c.BalanceSnapshot == nil {
		errs = append(errs, errors.New("balance snapshot is required"))
	}

	if c.UsageRater == nil {
		errs = append(errs, errors.New("usage rater is required"))
	}

	if c.FeatureMeters == nil {
		errs = append(errs, errors.New("feature meter resolver is required"))
	}

	if c.Customers == nil {
		errs = append(errs, errors.New("customer service is required"))
	}

	if c.Currencies == nil {
		errs = append(errs, errors.New("currencies service is required"))
	}

	if c.Ledger == nil {
		errs = append(errs, errors.New("ledger is required"))
	}

	if c.BalanceQuerier == nil {
		errs = append(errs, errors.New("balance querier is required"))
	}

	return errors.Join(errs...)
}

func New(config Config) (*service, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}

	breakageService := config.Breakage
	if breakageService == nil {
		breakageService = ledgerbreakage.NewNoopService()
	}

	creditVoidService := config.CreditVoid
	if creditVoidService == nil {
		creditVoidService = creditvoid.NewNoopService()
	}

	return &service{
		BalanceSnapshot:   config.BalanceSnapshot,
		AccountResolver:   config.AccountResolver,
		FBO:               config.FBO,
		ChargesService:    config.ChargesService,
		CreditPurchases:   config.CreditPurchases,
		UsageRater:        config.UsageRater,
		FeatureMeters:     config.FeatureMeters,
		Customers:         config.Customers,
		Currencies:        config.Currencies,
		Ledger:            config.Ledger,
		BalanceQuerier:    config.BalanceQuerier,
		Breakage:          breakageService,
		CreditVoid:        creditVoidService,
		balanceCalculator: chargeLiveBalanceCalculator{},
	}, nil
}

func (s *service) GetBalance(ctx context.Context, input GetBalanceServiceInput) (Balance, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	if input.BalanceQuery.After != nil {
		return nil, models.NewGenericValidationError(errors.New("transaction cursors are only supported for booked balance queries"))
	}

	read := newBalanceChargeRead(input.BalanceQuery.AsOf, []currencies.CurrencyReference{input.Currency})
	loaded, err := transaction.Run(ctx, s.BalanceSnapshot, func(ctx context.Context) (CalculateBalanceFromLedgerInput, error) {
		accounts, err := s.AccountResolver.GetCustomerAccounts(ctx, input.CustomerID)
		if err != nil {
			return CalculateBalanceFromLedgerInput{}, fmt.Errorf("get customer accounts: %w", err)
		}

		if err := read.load(ctx, s, input.chargeScope()); err != nil {
			return CalculateBalanceFromLedgerInput{}, err
		}

		ledgerRead := balanceLedgerRead{service: s, accounts: accounts, at: read.at}

		return ledgerRead.balance(ctx, input)
	})
	if err != nil {
		return nil, err
	}

	if err := read.rate(ctx, s, input.chargeScope()); err != nil {
		return nil, err
	}

	return s.calculateBalanceFromLedger(loaded, read), nil
}

// A balance read uses the same accounts and cutoff for currency discovery
// and for every currency returned to the caller.
type balanceLedgerRead struct {
	service  *service
	accounts ledger.CustomerAccounts
	at       time.Time
}

func (r balanceLedgerRead) balance(ctx context.Context, input GetBalanceServiceInput) (CalculateBalanceFromLedgerInput, error) {
	query := ledger.BalanceQuery{AsOf: &r.at}
	buckets, err := r.service.FBO.GetSpendableBalanceBuckets(ctx, fbo.SpendableBalanceBucketQuery{
		Namespace: input.CustomerID.Namespace,
		Filters: ledger.Filters{
			AccountID: lo.ToPtr(r.accounts.FBOAccount.ID().ID),
			Route:     input.BookedRoute(),
			AsOf:      query.AsOf,
		},
	})
	if err != nil {
		return CalculateBalanceFromLedgerInput{}, fmt.Errorf("get spendable balance: %w", err)
	}

	advance, err := r.service.BalanceQuerier.GetAccountBalance(ctx, r.accounts.ReceivableAccount, input.AdvanceRoute(), query)
	if err != nil {
		return CalculateBalanceFromLedgerInput{}, fmt.Errorf("get advance balance: %w", err)
	}

	bookedFBO, err := r.service.BalanceQuerier.GetAccountBalance(ctx, r.accounts.FBOAccount, input.BookedRoute(), query)
	if err != nil {
		return CalculateBalanceFromLedgerInput{}, fmt.Errorf("get booked balance: %w", err)
	}

	sources := make([]SpendableSource, 0, len(buckets))
	for _, bucket := range buckets {
		route := bucket.Address.Route().Route()
		sources = append(sources, SpendableSource{
			SubAccountID:   bucket.Address.SubAccountID(),
			Filters:        route.Filters,
			CreditPriority: route.CreditPriority,
			Amount:         bucket.SettledAmount,
		})
	}

	return CalculateBalanceFromLedgerInput{
		GetBalanceServiceInput: input,
		BookedFBO:              bookedFBO,
		Advance:                advance,
		SpendableSources:       sources,
	}, nil
}

func (s *service) GetBookedBalance(ctx context.Context, input GetBalanceServiceInput) (alpacadecimal.Decimal, error) {
	if err := input.Validate(); err != nil {
		return alpacadecimal.Zero, err
	}

	return s.getBookedBalance(ctx, input)
}

func (s *service) getBookedBalance(ctx context.Context, input GetBalanceServiceInput) (alpacadecimal.Decimal, error) {
	query := input.balanceQuery()

	customerAccounts, err := s.AccountResolver.GetCustomerAccounts(ctx, input.CustomerID)
	if err != nil {
		return alpacadecimal.Zero, fmt.Errorf("get customer accounts: %w", err)
	}

	bookedBalance, err := s.BalanceQuerier.GetAccountBalance(ctx, customerAccounts.FBOAccount, input.BookedRoute(), query)
	if err != nil {
		return alpacadecimal.Zero, fmt.Errorf("get booked balance: %w", err)
	}

	advanceBalance, err := s.BalanceQuerier.GetAccountBalance(ctx, customerAccounts.ReceivableAccount, input.AdvanceRoute(), query)
	if err != nil {
		return alpacadecimal.Zero, fmt.Errorf("get advance balance: %w", err)
	}

	return bookedBalance.Add(advanceBalance), nil
}

func (s *service) GetBalanceCurrencies(ctx context.Context, input GetBalanceCurrenciesInput) ([]currencies.CurrencyReference, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	read := newBalanceChargeRead(input.AsOf, nil)

	codes := dedupeCurrencies(input.Currencies.Codes)

	// A fiat-only selection needs neither ledger activity nor a catalog lookup.
	if len(codes) > 0 && lo.EveryBy(codes, currencyx.Code.IsFiat) {
		return lo.Map(codes, func(code currencyx.Code, _ int) currencies.CurrencyReference {
			return currencies.NewCurrencyReference(code)
		}), nil
	}

	accounts, err := s.AccountResolver.GetCustomerAccounts(ctx, input.CustomerID)
	if err != nil {
		return nil, fmt.Errorf("get customer accounts: %w", err)
	}

	ledgerRead := balanceLedgerRead{service: s, accounts: accounts, at: read.at}
	if len(codes) > 0 {
		return ledgerRead.requestedCurrencies(ctx, codes)
	}

	ledgerCurrencies, err := ledgerRead.currencies(ctx, nil)
	if err != nil {
		return nil, err
	}

	if err := read.load(ctx, s, input); err != nil {
		return nil, err
	}

	if err := read.rate(ctx, s, input); err != nil {
		return nil, err
	}

	return read.visibleCurrencies(ledgerCurrencies), nil
}

func (r balanceLedgerRead) requestedCurrencies(ctx context.Context, codes []currencyx.Code) ([]currencies.CurrencyReference, error) {
	referencesByCode := make(map[currencyx.Code][]currencies.CurrencyReference, len(codes))
	customCodes := make([]currencyx.Code, 0, len(codes))
	for _, code := range codes {
		if code.IsFiat() {
			referencesByCode[code] = []currencies.CurrencyReference{currencies.NewCurrencyReference(code)}
			continue
		}

		customCodes = append(customCodes, code)
	}

	if len(customCodes) > 0 {
		codeValues := lo.Map(customCodes, func(code currencyx.Code, _ int) string {
			return code.String()
		})
		customType := currencyx.CurrencyTypeCustom
		catalogCurrencies, err := pagination.CollectAll(
			ctx,
			pagination.NewPaginator(func(ctx context.Context, page pagination.Page) (pagination.Result[currencies.Currency], error) {
				return r.service.Currencies.ListCurrencies(ctx, currencies.ListCurrenciesInput{
					Page:         page,
					Namespace:    r.accounts.FBOAccount.ID().Namespace,
					CurrencyType: &customType,
					Code:         &filter.FilterString{In: &codeValues},
				})
			}),
			chargeListPageSize,
		)
		if err != nil {
			return nil, fmt.Errorf("list requested custom currencies: %w", err)
		}

		for _, currency := range catalogCurrencies {
			code := currency.GetCode()
			referencesByCode[code] = append(referencesByCode[code], currency.Reference())
		}

		ledgerCurrencies, err := r.currencies(ctx, customCodes)
		if err != nil {
			return nil, err
		}

		for _, reference := range ledgerCurrencies {
			if !slices.Contains(customCodes, reference.GetCode()) {
				continue
			}

			referencesByCode[reference.GetCode()] = append(referencesByCode[reference.GetCode()], reference.Clone())
		}
	}

	references := make([]currencies.CurrencyReference, 0, len(codes))
	for _, code := range codes {
		matches := lo.UniqBy(referencesByCode[code], func(reference currencies.CurrencyReference) string {
			return reference.IdentityKey()
		})
		if len(matches) == 0 {
			return nil, models.NewGenericValidationError(fmt.Errorf("custom currency %q is not defined", code))
		}

		slices.SortFunc(matches, func(a, b currencies.CurrencyReference) int {
			return cmp.Compare(a.IdentityKey(), b.IdentityKey())
		})
		references = append(references, matches...)
	}

	return references, nil
}

// currencies discovers identities from booked balance activity.
// Balance buckets retain fully consumed routes, while the cutoff and visibility
// filter prevent future or internal-only subaccounts from leaking into the view.
func (r balanceLedgerRead) currencies(ctx context.Context, currencyCodes []currencyx.Code) ([]currencies.CurrencyReference, error) {
	references := make([]currencies.CurrencyReference, 0)
	for _, query := range []struct {
		account          ledger.Account
		nilCostBasisOnly bool
	}{
		{account: r.accounts.FBOAccount},
		{
			account:          r.accounts.ReceivableAccount,
			nilCostBasisOnly: true,
		},
	} {
		routes := []ledger.RouteFilter{{}}
		if len(currencyCodes) > 0 {
			routes = lo.Map(currencyCodes, func(code currencyx.Code, _ int) ledger.RouteFilter {
				return ledger.RouteFilter{Currency: currencies.NewCurrencyReference(code)}
			})
		}

		for _, route := range routes {
			accountID := query.account.ID().ID
			buckets, err := r.service.BalanceQuerier.GetBalanceBuckets(ctx, ledger.BalanceBucketQuery{
				Namespace: query.account.ID().Namespace,
				Filters: ledger.Filters{
					AccountID: &accountID,
					AsOf:      &r.at,
					Route:     route,
				},
				ExcludeAnnotationFilters: map[string]string{
					ledger.AnnotationCustomerBalanceVisibility: ledger.CustomerBalanceVisibilityInternal,
				},
			})
			if err != nil {
				return nil, fmt.Errorf("list customer balance buckets: %w", err)
			}

			for _, bucket := range buckets {
				bucketRoute := bucket.Address.Route().Route()
				if query.nilCostBasisOnly && bucketRoute.CostBasis != nil {
					continue
				}

				references = append(references, bucketRoute.Currency.Clone())
			}
		}
	}

	return lo.UniqBy(references, func(reference currencies.CurrencyReference) string {
		return reference.IdentityKey()
	}), nil
}

// currencyReferenceMatches treats a reference without a managed custom-currency
// ID as a code filter. References carrying an ID match one immutable currency.
func currencyReferenceMatches(currency, filter currencies.CurrencyReference) bool {
	if currency.GetCode() != filter.GetCode() {
		return false
	}

	return filter.CustomCurrencyID == nil || currency.Equal(filter)
}

func (s *service) listPendingGrantCandidateCharges(ctx context.Context, customerID customer.CustomerID, at time.Time) ([]creditpurchase.Charge, error) {
	return pagination.CollectAll(
		ctx,
		pagination.NewPaginator(func(ctx context.Context, page pagination.Page) (pagination.Result[creditpurchase.Charge], error) {
			return s.CreditPurchases.List(ctx, creditpurchase.ListChargesInput{
				Page:                    page,
				Namespace:               customerID.Namespace,
				CustomerIDs:             []string{customerID.ID},
				PendingGrantCandidateAt: &at,
				Expands:                 meta.Expands{meta.ExpandRealizations},
			})
		}),
		chargeListPageSize,
	)
}

// isPendingCreditGrantAt reports whether a credit purchase should contribute to
// the scheduled-grant pending amount at asOf.
//
// A charge is pending only while it can still legitimately become effective
// ledger credit and either has no credit grant realization yet, or has already
// been realized with a future ledger booking time.
func isPendingCreditGrantAt(charge creditpurchase.Charge, asOf time.Time) bool {
	if !canBecomeEffectiveLedgerCreditAt(charge, asOf) {
		return false
	}

	if charge.Realizations.CreditGrantRealization == nil {
		return true
	}

	return charge.Intent.ServicePeriod.To.After(asOf)
}

func canBecomeEffectiveLedgerCreditAt(charge creditpurchase.Charge, asOf time.Time) bool {
	if charge.CreatedAt.After(asOf) {
		return false
	}

	if charge.Status == creditpurchase.StatusDeleted || charge.IsDeletedAt(asOf) {
		return false
	}

	if charge.Realizations.InvoiceSettlement != nil && charge.Realizations.InvoiceSettlement.IsDeletedAt(asOf) {
		return false
	}

	if charge.Realizations.ExternalPaymentSettlement != nil && charge.Realizations.ExternalPaymentSettlement.IsDeletedAt(asOf) {
		return false
	}

	// CreditGrantRealization is a successful ledger transaction reference, not a
	// realization state machine. Failed grant writes leave it unset; voided
	// settlement paths are represented by deleted charge/payment realizations
	// above.
	if charge.Status == creditpurchase.StatusFinal && charge.Realizations.CreditGrantRealization == nil {
		return false
	}

	return true
}

func featureFilterMatchesCreditPurchase(featureFilter mo.Option[creditpurchase.FeatureFilters], grantFeatures creditpurchase.FeatureFilters) bool {
	if featureFilter.IsAbsent() {
		return true
	}

	grantFeatures = grantFeatures.Normalize()
	filterFeatures := featureFilter.OrEmpty()
	if filterFeatures == nil {
		return len(grantFeatures) == 0
	}

	if len(grantFeatures) == 0 {
		return true
	}

	return len(filterFeatures) == 1 && slices.Contains(grantFeatures, filterFeatures[0])
}

func (s *service) listChargeLiveBalanceCandidates(ctx context.Context, customerID customer.CustomerID, currency *currencies.CurrencyReference) ([]charges.Charge, error) {
	items, err := pagination.CollectAll(
		ctx,
		pagination.NewPaginator(func(ctx context.Context, page pagination.Page) (pagination.Result[charges.Charge], error) {
			return s.ChargesService.ListCharges(ctx, charges.ListChargesInput{
				Page:           page,
				Namespace:      customerID.Namespace,
				CustomerIDs:    []string{customerID.ID},
				ChargeCurrency: currency,
				ChargeTypes: []meta.ChargeType{
					meta.ChargeTypeFlatFee,
					meta.ChargeTypeUsageBased,
				},
				Status:  &filter.FilterString{Nin: &[]string{string(meta.ChargeStatusFinal)}},
				Expands: meta.Expands{meta.ExpandRealizations},
			})
		}),
		chargeListPageSize,
	)
	if err != nil {
		return nil, fmt.Errorf("list charges: %w", err)
	}

	return items, nil
}

// featureFilterMatchesChargeFeatureKey is query-scope matching: a feature
// balance view includes unrestricted charge impacts so it can show the customer's
// shared-credit exposure for that feature. Actual credit allocability is checked
// separately when live impacts are applied to concrete credit sources.
func featureFilterMatchesChargeFeatureKey(featureFilter mo.Option[creditpurchase.FeatureFilters], featureKey string) bool {
	if featureFilter.IsAbsent() {
		return true
	}

	features := featureFilter.OrEmpty()
	if features == nil {
		return featureKey == ""
	}

	if featureKey == "" {
		return true
	}

	return len(features) == 1 && features[0] == featureKey
}

func newImpactOrNil(charge charges.Charge, amount alpacadecimal.Decimal) (*Impact, error) {
	impact, err := NewImpact(charge, amount)
	if err != nil {
		return nil, err
	}

	if impact.OutstandingAmount().IsZero() {
		return nil, nil
	}

	return &impact, nil
}

type balance struct {
	booked    alpacadecimal.Decimal
	spendable alpacadecimal.Decimal
	live      alpacadecimal.Decimal
	pending   alpacadecimal.Decimal
}

var _ Balance = balance{}

func (b balance) Booked() alpacadecimal.Decimal {
	return b.booked
}

func (b balance) Spendable() alpacadecimal.Decimal {
	return b.spendable
}

func (b balance) Live() alpacadecimal.Decimal {
	return b.live
}

func (b balance) Pending() alpacadecimal.Decimal {
	return b.pending
}
