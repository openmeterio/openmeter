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
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	ledgerbreakage "github.com/openmeterio/openmeter/openmeter/ledger/breakage"
	"github.com/openmeterio/openmeter/openmeter/ledger/creditvoid"
	"github.com/openmeterio/openmeter/openmeter/ledger/fbo"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/cmpx"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
)

type Service interface {
	GetBalance(ctx context.Context, input GetBalanceServiceInput) (Balance, error)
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

type usageBasedService interface {
	GetCurrentTotals(ctx context.Context, input usagebased.GetCurrentTotalsInput) (usagebased.GetCurrentTotalsResult, error)
	ListByCustomer(ctx context.Context, input usagebased.ListByCustomerInput) ([]usagebased.Charge, error)
}

type flatFeeService interface {
	ListByCustomer(ctx context.Context, input flatfee.ListByCustomerInput) ([]flatfee.Charge, error)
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
	AccountResolver   ledger.AccountResolver
	FBO               spendableBalanceQuerier
	ChargesService    chargesService
	FlatFeeService    flatFeeService
	UsageBasedService usageBasedService
	Currencies        currencyLister
	Ledger            ledger.Ledger
	BalanceQuerier    ledger.BalanceQuerier
	Breakage          ledgerbreakage.Service
	CreditVoid        creditvoid.Service

	balanceCalculator chargeLiveBalanceCalculator
}

var _ Service = (*service)(nil)

type Config struct {
	AccountResolver   ledger.AccountResolver
	FBO               spendableBalanceQuerier
	ChargesService    chargesService
	FlatFeeService    flatFeeService
	UsageBasedService usageBasedService
	Currencies        currencyLister
	Ledger            ledger.Ledger
	BalanceQuerier    ledger.BalanceQuerier
	Breakage          ledgerbreakage.Service
	CreditVoid        creditvoid.Service
}

type GetBalanceServiceInput struct {
	CustomerID    customer.CustomerID
	Currency      currencies.CurrencyReference
	FeatureFilter mo.Option[creditpurchase.FeatureFilters]
	BalanceQuery  ledger.BalanceQuery
}

type GetBalanceCurrenciesInput struct {
	CustomerID    customer.CustomerID
	Currencies    CurrencyFilter
	FeatureFilter mo.Option[creditpurchase.FeatureFilters]
	AsOf          *time.Time
}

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

func (i GetBalanceServiceInput) balanceQuery() ledger.BalanceQuery {
	query := i.BalanceQuery
	if query.After != nil || query.AsOf != nil {
		return query
	}

	asOf := clock.Now()
	query.AsOf = &asOf

	return query
}

func (i GetBalanceServiceInput) pendingGrantAsOf() time.Time {
	if i.BalanceQuery.AsOf != nil {
		return *i.BalanceQuery.AsOf
	}

	return clock.Now()
}

func (i GetBalanceCurrenciesInput) Validate() error {
	var errs []error

	if err := i.CustomerID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("customer ID: %w", err))
	}

	if err := i.Currencies.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("currencies: %w", err))
	}

	for _, code := range i.Currencies.Codes {
		if err := ledger.ValidateCurrency(code); err != nil {
			errs = append(errs, fmt.Errorf("currency %q is not supported by ledger: %w", code, err))
		}
	}

	if err := ValidateFeatureFilter(i.FeatureFilter); err != nil {
		errs = append(errs, fmt.Errorf("feature filter: %w", err))
	}

	if i.AsOf != nil && i.AsOf.IsZero() {
		errs = append(errs, errors.New("asOf must not be zero"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (i GetBalanceCurrenciesInput) pendingGrantAsOf() time.Time {
	if i.AsOf != nil {
		return *i.AsOf
	}

	return clock.Now()
}

func (i GetBalanceServiceInput) bookedRoute() ledger.RouteFilter {
	route := i.featureRoute()
	route.Currency = i.Currency.Clone()

	return route
}

func (i GetBalanceServiceInput) advanceRoute() ledger.RouteFilter {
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

	if c.FlatFeeService == nil {
		errs = append(errs, errors.New("flat fee service is required"))
	}

	if c.UsageBasedService == nil {
		errs = append(errs, errors.New("usage based service is required"))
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
		AccountResolver:   config.AccountResolver,
		FBO:               config.FBO,
		ChargesService:    config.ChargesService,
		FlatFeeService:    config.FlatFeeService,
		UsageBasedService: config.UsageBasedService,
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

	result, sources, err := s.getBalanceSources(ctx, input)
	if err != nil {
		return nil, err
	}

	live := alpacadecimal.Zero
	// Open-charge state is only available as a current projection. Historical
	// queries return zero instead of mixing current impacts with a past ledger
	// balance that never represented one coherent point in time.
	if input.BalanceQuery.AsOf == nil {
		impacts, err := s.getChargeLiveBalanceImpacts(ctx, input.CustomerID, input.Currency, normalizeFeatureFilter(input.FeatureFilter))
		if err != nil {
			return nil, fmt.Errorf("get charge live balance impacts: %w", err)
		}

		// Apply unbooked usage against credit that collection could still consume.
		live = s.balanceCalculator.CalculateLiveBalanceFromSources(result.spendable, sources, impacts)
	}

	pending, err := s.getPendingGrantAmount(ctx, input.CustomerID, input.Currency, normalizeFeatureFilter(input.FeatureFilter), input.pendingGrantAsOf())
	if err != nil {
		return nil, fmt.Errorf("get pending grant amount: %w", err)
	}

	result.live = live
	result.pending = pending

	return result, nil
}

type liveBalanceSource struct {
	route  ledger.Route
	amount alpacadecimal.Decimal
	cursor string
}

var _ cmpx.Comparable[liveBalanceSource] = liveBalanceSource{}

// Compare keeps the source walk aligned with collection order. This matters for
// live balance because source amounts are consumed in-memory as impacts are
// applied, so a shared unrestricted source exhausted by one impact must not be
// counted again for a later impact.
func (s liveBalanceSource) Compare(other liveBalanceSource) int {
	if c := cmp.Compare(lo.FromPtrOr(s.route.CreditPriority, ledger.DefaultCustomerFBOPriority), lo.FromPtrOr(other.route.CreditPriority, ledger.DefaultCustomerFBOPriority)); c != 0 {
		return c
	}

	leftRestricted := !s.route.Filters.IsEmpty()
	rightRestricted := !other.route.Filters.IsEmpty()
	if leftRestricted != rightRestricted {
		if leftRestricted {
			return -1
		}

		return 1
	}

	return cmp.Compare(s.cursor, other.cursor)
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

	bookedBalance, err := s.BalanceQuerier.GetAccountBalance(ctx, customerAccounts.FBOAccount, input.bookedRoute(), query)
	if err != nil {
		return alpacadecimal.Zero, fmt.Errorf("get booked balance: %w", err)
	}

	advanceBalance, err := s.BalanceQuerier.GetAccountBalance(ctx, customerAccounts.ReceivableAccount, input.advanceRoute(), query)
	if err != nil {
		return alpacadecimal.Zero, fmt.Errorf("get advance balance: %w", err)
	}

	return bookedBalance.Add(advanceBalance), nil
}

// Read spendable credit once, then use the same amounts for the live projection.
// Advance debt is still a journal balance and can make the total negative.
func (s *service) getBalanceSources(ctx context.Context, input GetBalanceServiceInput) (balance, []liveBalanceSource, error) {
	query := input.balanceQuery()

	customerAccounts, err := s.AccountResolver.GetCustomerAccounts(ctx, input.CustomerID)
	if err != nil {
		return balance{}, nil, fmt.Errorf("get customer accounts: %w", err)
	}

	buckets, err := s.FBO.GetSpendableBalanceBuckets(ctx, fbo.SpendableBalanceBucketQuery{
		Namespace: input.CustomerID.Namespace,
		Filters: ledger.Filters{
			AccountID: lo.ToPtr(customerAccounts.FBOAccount.ID().ID),
			Route:     input.bookedRoute(),
			AsOf:      query.AsOf,
		},
	})
	if err != nil {
		return balance{}, nil, fmt.Errorf("get spendable balance: %w", err)
	}

	credit := alpacadecimal.Zero
	sources := make([]liveBalanceSource, 0, len(buckets))
	for _, bucket := range buckets {
		credit = credit.Add(bucket.SettledAmount)
		sources = append(sources, liveBalanceSource{
			route:  bucket.Address.Route().Route(),
			amount: bucket.SettledAmount,
			cursor: bucket.Address.SubAccountID(),
		})
	}

	slices.SortStableFunc(sources, cmpx.Compare[liveBalanceSource])

	advanceBalance, err := s.BalanceQuerier.GetAccountBalance(ctx, customerAccounts.ReceivableAccount, input.advanceRoute(), query)
	if err != nil {
		return balance{}, nil, fmt.Errorf("get advance balance: %w", err)
	}

	bookedBalance, err := s.BalanceQuerier.GetAccountBalance(ctx, customerAccounts.FBOAccount, input.bookedRoute(), query)
	if err != nil {
		return balance{}, nil, fmt.Errorf("get booked balance: %w", err)
	}

	return balance{
		booked:    bookedBalance.Add(advanceBalance),
		spendable: credit.Add(advanceBalance),
	}, sources, nil
}

func (s *service) GetBalanceCurrencies(ctx context.Context, input GetBalanceCurrenciesInput) ([]currencies.CurrencyReference, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	asOf := input.pendingGrantAsOf()
	if len(input.Currencies.Codes) > 0 {
		return s.getRequestedBalanceCurrencies(ctx, input.CustomerID, dedupeCurrencies(input.Currencies.Codes), asOf)
	}

	// FIXME[RTE]: when GetBalances discovers currencies without an explicit
	// filter, pending grants and live charge impacts are scanned here and then
	// again once per currency in GetBalance. This is accepted as temporary bridge
	// behavior until they have an RTE-owned fact/index or a shared candidate cache
	// in this service.
	ledgerCurrencies, err := s.getLedgerBalanceCurrencies(ctx, input.CustomerID, nil, asOf)
	if err != nil {
		return nil, err
	}

	pendingCurrencies, err := s.getPendingGrantCurrencies(ctx, input.CustomerID, normalizeFeatureFilter(input.FeatureFilter), asOf)
	if err != nil {
		return nil, err
	}

	references := append(ledgerCurrencies, pendingCurrencies...)
	if input.AsOf == nil {
		liveCurrencies, err := s.getChargeLiveBalanceCurrencies(ctx, input.CustomerID, normalizeFeatureFilter(input.FeatureFilter))
		if err != nil {
			return nil, err
		}

		references = append(references, liveCurrencies...)
	}

	return lo.UniqBy(references, func(reference currencies.CurrencyReference) string {
		return reference.IdentityKey()
	}), nil
}

func (s *service) getRequestedBalanceCurrencies(ctx context.Context, customerID customer.CustomerID, codes []currencyx.Code, asOf time.Time) ([]currencies.CurrencyReference, error) {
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
				return s.Currencies.ListCurrencies(ctx, currencies.ListCurrenciesInput{
					Page:         page,
					Namespace:    customerID.Namespace,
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

		ledgerCurrencies, err := s.getLedgerBalanceCurrencies(ctx, customerID, customCodes, asOf)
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

// getLedgerBalanceCurrencies discovers identities from booked balance activity.
// Balance buckets retain fully consumed routes, while the cutoff and visibility
// filter prevent future or internal-only subaccounts from leaking into the view.
func (s *service) getLedgerBalanceCurrencies(ctx context.Context, customerID customer.CustomerID, currencyCodes []currencyx.Code, asOf time.Time) ([]currencies.CurrencyReference, error) {
	customerAccounts, err := s.AccountResolver.GetCustomerAccounts(ctx, customerID)
	if err != nil {
		return nil, fmt.Errorf("get customer accounts: %w", err)
	}

	references := make([]currencies.CurrencyReference, 0)
	for _, query := range []struct {
		account          ledger.Account
		nilCostBasisOnly bool
	}{
		{account: customerAccounts.FBOAccount},
		{
			account:          customerAccounts.ReceivableAccount,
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
			buckets, err := s.BalanceQuerier.GetBalanceBuckets(ctx, ledger.BalanceBucketQuery{
				Namespace: query.account.ID().Namespace,
				Filters: ledger.Filters{
					AccountID: &accountID,
					AsOf:      &asOf,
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

func (s *service) getPendingGrantCurrencies(
	ctx context.Context,
	customerID customer.CustomerID,
	featureFilter mo.Option[creditpurchase.FeatureFilters],
	asOf time.Time,
) ([]currencies.CurrencyReference, error) {
	charges, err := s.listPendingGrantCandidateCharges(ctx, customerID)
	if err != nil {
		return nil, err
	}

	references := make([]currencies.CurrencyReference, 0, len(charges))
	for _, charge := range charges {
		creditPurchaseCharge, err := charge.AsCreditPurchaseCharge()
		if err != nil {
			return nil, fmt.Errorf("map credit purchase charge: %w", err)
		}

		if !isPendingCreditGrantAt(creditPurchaseCharge, asOf) {
			continue
		}

		if !featureFilterMatchesCreditPurchase(featureFilter, creditPurchaseCharge.Intent.Filters.Features) {
			continue
		}

		references = append(references, creditPurchaseCharge.Intent.Currency.Reference())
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

func (s *service) getPendingGrantAmount(
	ctx context.Context,
	customerID customer.CustomerID,
	currency currencies.CurrencyReference,
	featureFilter mo.Option[creditpurchase.FeatureFilters],
	asOf time.Time,
) (alpacadecimal.Decimal, error) {
	charges, err := s.listPendingGrantCandidateCharges(ctx, customerID)
	if err != nil {
		return alpacadecimal.Zero, err
	}

	total := alpacadecimal.Zero
	for _, charge := range charges {
		creditPurchaseCharge, err := charge.AsCreditPurchaseCharge()
		if err != nil {
			return alpacadecimal.Zero, fmt.Errorf("map credit purchase charge: %w", err)
		}

		if !currencyReferenceMatches(creditPurchaseCharge.Intent.Currency.Reference(), currency) {
			continue
		}

		if !isPendingCreditGrantAt(creditPurchaseCharge, asOf) {
			continue
		}

		if !featureFilterMatchesCreditPurchase(featureFilter, creditPurchaseCharge.Intent.Filters.Features) {
			continue
		}

		total = total.Add(creditPurchaseCharge.Intent.CreditAmount)
	}

	return total, nil
}

func (s *service) listPendingGrantCandidateCharges(ctx context.Context, customerID customer.CustomerID) ([]charges.Charge, error) {
	// FIXME[RTE]: this is terrible and too slow. It expands and scans
	// credit-purchase charges on every balance read until pending scheduled
	// grants have a durable query shape. Keep query-side heuristics conservative:
	// only exclude charges that definitely cannot become ledger credit, and let
	// isPendingCreditGrantAt handle lifecycle edge cases like final realized
	// grants booked in the future.
	items, err := pagination.CollectAll(
		ctx,
		pagination.NewPaginator(func(ctx context.Context, page pagination.Page) (pagination.Result[charges.Charge], error) {
			return s.ChargesService.ListCharges(ctx, charges.ListChargesInput{
				Page:        page,
				Namespace:   customerID.Namespace,
				CustomerIDs: []string{customerID.ID},
				ChargeTypes: []meta.ChargeType{
					meta.ChargeTypeCreditPurchase,
				},
				Status:  &filter.FilterString{Nin: &[]string{string(meta.ChargeStatusDeleted)}},
				Expands: meta.Expands{meta.ExpandRealizations},
			})
		}),
		chargeListPageSize,
	)
	if err != nil {
		return nil, fmt.Errorf("list credit purchase charges: %w", err)
	}

	return items, nil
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

func (s *service) getChargeLiveBalanceImpacts(ctx context.Context, customerID customer.CustomerID, currency currencies.CurrencyReference, featureFilter mo.Option[creditpurchase.FeatureFilters]) ([]Impact, error) {
	items, err := s.listChargeLiveBalanceCandidates(ctx, customerID)
	if err != nil {
		return nil, err
	}

	impacts := make([]Impact, 0, len(items))
	for _, charge := range items {
		impact, err := s.getChargeLiveBalanceImpact(ctx, charge, currency, featureFilter)
		if err != nil {
			return nil, err
		}

		if impact == nil {
			continue
		}

		impacts = append(impacts, *impact)
	}

	return impacts, nil
}

func (s *service) getChargeLiveBalanceCurrencies(ctx context.Context, customerID customer.CustomerID, featureFilter mo.Option[creditpurchase.FeatureFilters]) ([]currencies.CurrencyReference, error) {
	items, err := s.listChargeLiveBalanceCandidates(ctx, customerID)
	if err != nil {
		return nil, err
	}

	references := make([]currencies.CurrencyReference, 0, len(items))
	for _, charge := range items {
		reference, err := s.chargeCurrencyReference(charge)
		if err != nil {
			return nil, err
		}

		impact, err := s.getChargeLiveBalanceImpact(ctx, charge, reference, featureFilter)
		if err != nil {
			return nil, err
		}

		// credit_then_invoice overage does not change credit balance after its
		// eligible FBO sources are exhausted. Any such source already provides a
		// ledger-backed currency identity, so only credit_only can introduce a
		// previously undiscovered live balance.
		if impact != nil && impact.UnboundedAmount().IsPositive() {
			references = append(references, reference)
		}
	}

	return lo.UniqBy(references, func(reference currencies.CurrencyReference) string {
		return reference.IdentityKey()
	}), nil
}

func (s *service) listChargeLiveBalanceCandidates(ctx context.Context, customerID customer.CustomerID) ([]charges.Charge, error) {
	// Live balance candidates come from the per-type charge tables, not the
	// charges_search_v1s union view: a balance read must not pay a COUNT and a
	// full-row select over every charge type on each page (#5274). The partial
	// (namespace, customer_id) index covers exactly this filter shape.
	expands := meta.Expands{meta.ExpandRealizations}
	statusNotIn := []meta.ChargeStatus{meta.ChargeStatusFinal}

	flatFeeCharges, err := s.FlatFeeService.ListByCustomer(ctx, flatfee.ListByCustomerInput{
		Namespace:   customerID.Namespace,
		CustomerID:  customerID.ID,
		StatusNotIn: statusNotIn,
		Expands:     expands,
	})
	if err != nil {
		return nil, fmt.Errorf("list flat fee charges: %w", err)
	}

	usageBasedCharges, err := s.UsageBasedService.ListByCustomer(ctx, usagebased.ListByCustomerInput{
		Namespace:   customerID.Namespace,
		CustomerID:  customerID.ID,
		StatusNotIn: statusNotIn,
		Expands:     expands,
	})
	if err != nil {
		return nil, fmt.Errorf("list usage based charges: %w", err)
	}

	// The search view ordered candidates by creation time; merge the two
	// per-type lists so live impacts keep that order.
	items := make([]charges.Charge, 0, len(flatFeeCharges)+len(usageBasedCharges))
	flatIdx, usageIdx := 0, 0
	for flatIdx < len(flatFeeCharges) && usageIdx < len(usageBasedCharges) {
		flatCharge := flatFeeCharges[flatIdx]
		usageCharge := usageBasedCharges[usageIdx]
		if compareChargeCandidates(flatCharge.CreatedAt, flatCharge.ID, usageCharge.CreatedAt, usageCharge.ID) <= 0 {
			items = append(items, charges.NewCharge(flatCharge))
			flatIdx++
		} else {
			items = append(items, charges.NewCharge(usageCharge))
			usageIdx++
		}
	}
	for ; flatIdx < len(flatFeeCharges); flatIdx++ {
		items = append(items, charges.NewCharge(flatFeeCharges[flatIdx]))
	}
	for ; usageIdx < len(usageBasedCharges); usageIdx++ {
		items = append(items, charges.NewCharge(usageBasedCharges[usageIdx]))
	}

	return items, nil
}

func compareChargeCandidates(leftCreatedAt time.Time, leftID string, rightCreatedAt time.Time, rightID string) int {
	if c := leftCreatedAt.Compare(rightCreatedAt); c != 0 {
		return c
	}

	return cmp.Compare(leftID, rightID)
}

func (s *service) chargeCurrencyReference(charge charges.Charge) (currencies.CurrencyReference, error) {
	switch charge.Type() {
	case meta.ChargeTypeFlatFee:
		flatFeeCharge, err := charge.AsFlatFeeCharge()
		if err != nil {
			return currencies.CurrencyReference{}, fmt.Errorf("map flat fee charge: %w", err)
		}

		return flatFeeCharge.Intent.GetCurrency().Reference(), nil
	case meta.ChargeTypeUsageBased:
		usageBasedCharge, err := charge.AsUsageBasedCharge()
		if err != nil {
			return currencies.CurrencyReference{}, fmt.Errorf("map usage based charge: %w", err)
		}

		return usageBasedCharge.Intent.GetCurrency().Reference(), nil
	default:
		return currencies.CurrencyReference{}, fmt.Errorf("charge type %s does not affect live credit balance", charge.Type())
	}
}

func (s *service) getChargeLiveBalanceImpact(ctx context.Context, charge charges.Charge, currency currencies.CurrencyReference, featureFilter mo.Option[creditpurchase.FeatureFilters]) (*Impact, error) {
	if !chargeHasStarted(charge) {
		return nil, nil
	}

	switch charge.Type() {
	case meta.ChargeTypeFlatFee:
		return getFlatFeeChargePendingBalanceImpact(charge, currency, featureFilter)
	case meta.ChargeTypeUsageBased:
		return s.getUsageBasedChargePendingBalanceImpact(ctx, charge, currency, featureFilter)
	default:
		return nil, nil
	}
}

func getFlatFeeChargePendingBalanceImpact(charge charges.Charge, currency currencies.CurrencyReference, featureFilter mo.Option[creditpurchase.FeatureFilters]) (*Impact, error) {
	flatFeeCharge, err := charge.AsFlatFeeCharge()
	if err != nil {
		return nil, fmt.Errorf("map flat fee charge: %w", err)
	}

	if !currencyReferenceMatches(flatFeeCharge.Intent.GetCurrency().Reference(), currency) {
		return nil, nil
	}

	if !featureFilterMatchesChargeFeatureKey(featureFilter, flatFeeCharge.Intent.GetFeatureKey()) {
		return nil, nil
	}

	return newImpactOrNil(charge, flatFeeCharge.State.AmountAfterProration)
}

func (s *service) getUsageBasedChargePendingBalanceImpact(ctx context.Context, charge charges.Charge, currency currencies.CurrencyReference, featureFilter mo.Option[creditpurchase.FeatureFilters]) (*Impact, error) {
	usageBasedCharge, err := charge.AsUsageBasedCharge()
	if err != nil {
		return nil, fmt.Errorf("map usage based charge: %w", err)
	}

	if !currencyReferenceMatches(usageBasedCharge.Intent.GetCurrency().Reference(), currency) {
		return nil, nil
	}

	if !featureFilterMatchesChargeFeatureKey(featureFilter, usageBasedCharge.Intent.GetFeatureKey()) {
		return nil, nil
	}

	currentTotals, err := s.UsageBasedService.GetCurrentTotals(ctx, usagebased.GetCurrentTotalsInput{
		ChargeID: usageBasedCharge.GetChargeID(),
	})
	if err != nil {
		return nil, fmt.Errorf("get current totals for charge %s: %w", usageBasedCharge.ID, err)
	}

	return newImpactOrNil(charges.NewCharge(currentTotals.Charge), currentTotals.DueTotals.Total)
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

func chargeHasStarted(charge charges.Charge) bool {
	now := clock.Now()

	switch charge.Type() {
	case meta.ChargeTypeFlatFee:
		flatFeeCharge, err := charge.AsFlatFeeCharge()
		if err != nil {
			return false
		}

		return !now.Before(flatFeeCharge.Intent.GetEffectiveInvoiceAt())
	case meta.ChargeTypeUsageBased:
		usageBasedCharge, err := charge.AsUsageBasedCharge()
		if err != nil {
			return false
		}

		return !now.Before(usageBasedCharge.Intent.GetEffectiveServicePeriod().From)
	default:
		return false
	}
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
