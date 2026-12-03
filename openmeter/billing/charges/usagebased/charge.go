package usagebased

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/costbasis"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/equal"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/ref"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

var (
	_ meta.ChargeAccessor                        = (*ChargeBase)(nil)
	_ billingfeaturemeter.FeatureReferenceGetter = Charge{}
	_ billingfeaturemeter.FeatureReferenceOwner  = Charge{}
	_ billingfeaturemeter.FeatureReferenceGetter = Intent{}
	_ models.Equaler[Intent]                     = Intent{}
)

type ChargeBase struct {
	meta.ManagedResource

	Intent           OverridableIntent        `json:"intent"`
	Status           Status                   `json:"status"`
	ValidationIssues billing.ValidationIssues `json:"validationIssues,omitempty"`

	State State `json:"state"`
}

func (c ChargeBase) Validate() error {
	var errs []error

	if err := c.ManagedResource.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("managed resource: %w", err))
	}

	if err := c.Intent.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("intent: %w", err))
	}

	if err := c.Status.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("status: %w", err))
	}

	if err := c.State.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("state: %w", err))
	}

	costBasisIntent := c.Intent.GetCostBasisIntent()
	if costBasisIntent == nil {
		if c.State.CostBasisID != nil {
			errs = append(errs, errors.New("cost basis ID must not be set without a cost basis intent"))
		}

		if c.State.ResolvedCostBasis != nil {
			errs = append(errs, errors.New("resolved cost basis must not be set without a cost basis intent"))
		}
	} else if c.State.CostBasisID == nil {
		errs = append(errs, errors.New("cost basis ID is required with a cost basis intent"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (c ChargeBase) GetChargeID() meta.ChargeID {
	return meta.ChargeID{
		Namespace: c.Namespace,
		ID:        c.ID,
	}
}

func (c ChargeBase) GetCustomerID() customer.CustomerID {
	return customer.CustomerID{
		Namespace: c.Namespace,
		ID:        c.Intent.GetCustomerID(),
	}
}

func (c ChargeBase) GetCurrency() currencies.Currency {
	return c.Intent.GetCurrency()
}

// GetResolvedCostBasis returns the charge's persisted cost-basis snapshot, or
// nil if the charge's currency is fiat or the dynamic cost basis has not been
// resolved yet.
func (c ChargeBase) GetResolvedCostBasis() *costbasis.State {
	return c.State.ResolvedCostBasis
}

func (c ChargeBase) GetInvoiceCurrency() (currencyx.FiatCode, error) {
	currency := c.GetCurrency()
	if currency.IsFiat() {
		return currencyx.FiatCode(currency.GetCode()), nil
	}

	costBasisIntent := c.Intent.GetCostBasisIntent()
	if costBasisIntent == nil {
		return "", errors.New("cost basis intent is required for a custom-currency invoice")
	}

	fiatCurrency, err := costBasisIntent.GetFiatCurrency()
	if err != nil {
		return "", fmt.Errorf("getting cost basis fiat currency: %w", err)
	}

	return fiatCurrency.GetFiatCode(), nil
}

// GetIntentDeletedAt returns the effective intent deletion timestamp.
// If an override is present, the override intent owns deletion; otherwise the base intent does.
func (c ChargeBase) GetIntentDeletedAt() *time.Time {
	return c.Intent.GetDeletedAt()
}

func (c ChargeBase) ErrorAttributes() models.Attributes {
	return models.Attributes{
		"charge_id":   c.ID,
		"namespace":   c.Namespace,
		"charge_type": string(meta.ChargeTypeUsageBased),
	}
}

var _ meta.ChargeAccessor = (*Charge)(nil)

type Charge struct {
	ChargeBase

	Realizations RealizationRuns `json:"realizations"`
	Expands      Expands         `json:"expands"`
}

var (
	_ GenericCharge = CreditThenInvoiceCharge{}
	_ GenericCharge = CreditsOnlyCharge{}
)

// GenericCharge is what every usage-based charge offers regardless of its
// settlement mode, so rating history, balance and API code can read a charge
// without unwrapping it into a typed charge.
type GenericCharge interface {
	meta.ChargeAccessor

	GetSettlementMode() productcatalog.SettlementMode
	GetBase() ChargeBase
	GetExpands() Expands

	// GetRealizationsBase and GetRevenueRecognitionsBase return the shared
	// fields of the charge's records. Code that needs the invoice line, payment
	// or invoiced usage takes the typed charge.
	GetRealizationsBase() []RealizationRunV2Base
	GetRevenueRecognitionsBase() []RecognizedRevenueBase

	AsCharge() ChargeV2
	Validate() error
}

// ChargeV2 is a usage-based charge of either settlement mode. Code that only
// needs the shared fields reads it through AsGenericCharge; code that depends
// on the settlement mode takes the typed charge.
type ChargeV2 struct {
	t productcatalog.SettlementMode

	creditThenInvoice *CreditThenInvoiceCharge
	creditsOnly       *CreditsOnlyCharge
}

func NewChargeV2[T CreditThenInvoiceCharge | CreditsOnlyCharge](charge T) ChargeV2 {
	switch v := any(charge).(type) {
	case CreditThenInvoiceCharge:
		return ChargeV2{
			t:                 productcatalog.CreditThenInvoiceSettlementMode,
			creditThenInvoice: &v,
		}
	case CreditsOnlyCharge:
		return ChargeV2{
			t:           productcatalog.CreditOnlySettlementMode,
			creditsOnly: &v,
		}
	}

	return ChargeV2{}
}

func (c ChargeV2) SettlementMode() productcatalog.SettlementMode {
	return c.t
}

func (c ChargeV2) Validate() error {
	switch c.t {
	case productcatalog.CreditThenInvoiceSettlementMode:
		if c.creditThenInvoice == nil {
			return models.NewGenericValidationError(fmt.Errorf("credit then invoice charge is nil"))
		}

		return c.creditThenInvoice.Validate()
	case productcatalog.CreditOnlySettlementMode:
		if c.creditsOnly == nil {
			return models.NewGenericValidationError(fmt.Errorf("credits only charge is nil"))
		}

		return c.creditsOnly.Validate()
	}

	return models.NewGenericValidationError(fmt.Errorf("invalid charge settlement mode: %s", c.t))
}

func (c ChargeV2) AsCreditThenInvoice() (CreditThenInvoiceCharge, error) {
	if c.t != productcatalog.CreditThenInvoiceSettlementMode {
		return CreditThenInvoiceCharge{}, fmt.Errorf("charge is not a credit then invoice charge")
	}

	if c.creditThenInvoice == nil {
		return CreditThenInvoiceCharge{}, fmt.Errorf("credit then invoice charge is nil")
	}

	return *c.creditThenInvoice, nil
}

func (c ChargeV2) AsCreditsOnly() (CreditsOnlyCharge, error) {
	if c.t != productcatalog.CreditOnlySettlementMode {
		return CreditsOnlyCharge{}, fmt.Errorf("charge is not a credits only charge")
	}

	if c.creditsOnly == nil {
		return CreditsOnlyCharge{}, fmt.Errorf("credits only charge is nil")
	}

	return *c.creditsOnly, nil
}

func (c ChargeV2) AsGenericCharge() (GenericCharge, error) {
	switch c.t {
	case productcatalog.CreditThenInvoiceSettlementMode:
		if c.creditThenInvoice == nil {
			return nil, fmt.Errorf("credit then invoice charge is nil")
		}

		return *c.creditThenInvoice, nil
	case productcatalog.CreditOnlySettlementMode:
		if c.creditsOnly == nil {
			return nil, fmt.Errorf("credits only charge is nil")
		}

		return *c.creditsOnly, nil
	}

	return nil, fmt.Errorf("invalid charge settlement mode: %s", c.t)
}

// CreditThenInvoiceCharge is a usage-based charge that is invoiced. Its
// realization runs belong to invoice lines.
type CreditThenInvoiceCharge struct {
	ChargeBase

	Realizations        []CreditThenInvoiceRealizationRun    `json:"realizations"`
	RevenueRecognitions []CreditThenInvoiceRecognizedRevenue `json:"revenueRecognitions"`

	Expands Expands `json:"expands"`
}

func (c CreditThenInvoiceCharge) AsCharge() ChargeV2 {
	return NewChargeV2(c)
}

func (c CreditThenInvoiceCharge) GetSettlementMode() productcatalog.SettlementMode {
	return productcatalog.CreditThenInvoiceSettlementMode
}

func (c CreditThenInvoiceCharge) GetBase() ChargeBase {
	return c.ChargeBase
}

func (c CreditThenInvoiceCharge) GetExpands() Expands {
	return c.Expands
}

func (c CreditThenInvoiceCharge) GetRealizationsBase() []RealizationRunV2Base {
	return lo.Map(c.Realizations, func(run CreditThenInvoiceRealizationRun, _ int) RealizationRunV2Base {
		return run.RealizationRunV2Base
	})
}

func (c CreditThenInvoiceCharge) GetRevenueRecognitionsBase() []RecognizedRevenueBase {
	return lo.Map(c.RevenueRecognitions, func(revenue CreditThenInvoiceRecognizedRevenue, _ int) RecognizedRevenueBase {
		return revenue.RecognizedRevenueBase
	})
}

func (c CreditThenInvoiceCharge) Validate() error {
	var errs []error

	if err := c.ChargeBase.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge base: %w", err))
	}

	if settlementMode := c.Intent.GetSettlementMode(); settlementMode != productcatalog.CreditThenInvoiceSettlementMode {
		errs = append(errs, fmt.Errorf("intent settlement mode %s does not match a credit then invoice charge", settlementMode))
	}

	if err := validateRecognizedRevenueLinks(c.GetRealizationsBase(), c.GetRevenueRecognitionsBase()); err != nil {
		errs = append(errs, err)
	}

	if err := c.Expands.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("expands: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// CreditsOnlyCharge is a usage-based charge settled from credits alone. It
// has no invoice, so its realization runs carry no line, payment, or issuance
// state.
type CreditsOnlyCharge struct {
	ChargeBase

	Realizations        []CreditsOnlyRealizationRun    `json:"realizations"`
	RevenueRecognitions []CreditsOnlyRecognizedRevenue `json:"revenueRecognitions"`

	Expands Expands `json:"expands"`
}

func (c CreditsOnlyCharge) AsCharge() ChargeV2 {
	return NewChargeV2(c)
}

func (c CreditsOnlyCharge) GetSettlementMode() productcatalog.SettlementMode {
	return productcatalog.CreditOnlySettlementMode
}

func (c CreditsOnlyCharge) GetBase() ChargeBase {
	return c.ChargeBase
}

func (c CreditsOnlyCharge) GetExpands() Expands {
	return c.Expands
}

func (c CreditsOnlyCharge) GetRealizationsBase() []RealizationRunV2Base {
	return lo.Map(c.Realizations, func(run CreditsOnlyRealizationRun, _ int) RealizationRunV2Base {
		return run.RealizationRunV2Base
	})
}

func (c CreditsOnlyCharge) GetRevenueRecognitionsBase() []RecognizedRevenueBase {
	return lo.Map(c.RevenueRecognitions, func(revenue CreditsOnlyRecognizedRevenue, _ int) RecognizedRevenueBase {
		return revenue.RecognizedRevenueBase
	})
}

func (c CreditsOnlyCharge) Validate() error {
	var errs []error

	if err := c.ChargeBase.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge base: %w", err))
	}

	if settlementMode := c.Intent.GetSettlementMode(); settlementMode != productcatalog.CreditOnlySettlementMode {
		errs = append(errs, fmt.Errorf("intent settlement mode %s does not match a credits only charge", settlementMode))
	}

	if err := validateRecognizedRevenueLinks(c.GetRealizationsBase(), c.GetRevenueRecognitionsBase()); err != nil {
		errs = append(errs, err)
	}

	if err := c.Expands.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("expands: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// validateRecognizedRevenueLinks checks that every realization run includes
// exactly one of the charge's recognized revenue records, ending at the run's
// service period end.
//
// The invoice line, the API and re-rating read StoredAtLT and MeteredQuantity
// through that record, so a run without one must not pass. Exactly one holds
// while a stored run maps to a single record.
func validateRecognizedRevenueLinks(runs []RealizationRunV2Base, revenues []RecognizedRevenueBase) error {
	var errs []error

	revenuesByID := lo.KeyBy(revenues, func(revenue RecognizedRevenueBase) RecognizedRevenueID {
		return revenue.ID
	})

	for idx, run := range runs {
		if len(run.IncludesRecognizedRevenueFrom) != 1 {
			errs = append(errs, fmt.Errorf("realizations[%d]: must include exactly one recognized revenue record, got %d", idx, len(run.IncludesRecognizedRevenueFrom)))

			continue
		}

		revenueID := run.IncludesRecognizedRevenueFrom[0]

		revenue, found := revenuesByID[revenueID]
		if !found {
			errs = append(errs, fmt.Errorf("realizations[%d]: recognized revenue %s is missing from the charge's revenue recognitions", idx, revenueID.ID))

			continue
		}

		if !revenue.ServicePeriodTo.Equal(run.ServicePeriodTo) {
			errs = append(errs, fmt.Errorf("realizations[%d]: service period to %s does not match recognized revenue %s ending at %s", idx, run.ServicePeriodTo, revenueID.ID, revenue.ServicePeriodTo))
		}
	}

	return errors.Join(errs...)
}

type Charges []Charge

func (c Charge) GetStatus() Status {
	return c.Status
}

func (c Charge) WithStatus(status Status) Charge {
	c.Status = status
	return c
}

func (c Charge) GetBase() ChargeBase {
	return c.ChargeBase
}

func (c Charge) WithBase(base ChargeBase) Charge {
	c.ChargeBase = base
	return c
}

func (c Charge) Validate() error {
	var errs []error

	if err := c.ChargeBase.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge base: %w", err))
	}

	if err := c.Expands.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("expands: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (c Charge) GetCurrentRealizationRun() (RealizationRun, error) {
	if c.State.CurrentRealizationRunID == nil {
		return RealizationRun{}, fmt.Errorf("no current realization run")
	}

	return c.Realizations.GetByID(*c.State.CurrentRealizationRunID)
}

// ServicePeriodFor returns the nominal service period of a realization run.
// A run starts at its referenced predecessor's persisted end, or at the
// effective intent's service-period start when it has no predecessor.
func (c Charge) ServicePeriodFor(currentRun RealizationRun) (timeutil.ClosedPeriod, error) {
	periodTo := meta.NormalizeTimestamp(currentRun.ServicePeriodTo)
	if currentRun.PriorRunID == nil {
		return timeutil.ClosedPeriod{
			From: meta.NormalizeTimestamp(c.Intent.GetEffectiveServicePeriod().From),
			To:   periodTo,
		}, nil
	}

	priorRun, err := c.Realizations.GetByID(currentRun.PriorRunID.ID)
	if err != nil {
		return timeutil.ClosedPeriod{}, fmt.Errorf("resolve prior realization run %s for run %s: %w", currentRun.PriorRunID.ID, currentRun.ID.ID, err)
	}

	if priorRun.ID.Namespace != currentRun.ID.Namespace {
		return timeutil.ClosedPeriod{}, fmt.Errorf("prior realization run %s namespace does not match run %s namespace", priorRun.ID.ID, currentRun.ID.ID)
	}

	if priorRun.ID == currentRun.ID {
		return timeutil.ClosedPeriod{}, fmt.Errorf("prior realization run cannot reference run %s itself", currentRun.ID.ID)
	}

	return timeutil.ClosedPeriod{
		From: meta.NormalizeTimestamp(priorRun.ServicePeriodTo),
		To:   periodTo,
	}, nil
}

// BisectRealizationRunsByTimestamp splits non-voided realization runs by their
// nominal service period relative to at.
//
// The returned before slice contains every non-voided run whose derived
// service period ends at or before at. The returned containingOrAfter slice
// contains every non-voided run whose derived service period contains at, or
// whose nominal service period starts after at. Both returned slices are sorted
// by ServicePeriodTo and then CreatedAt.
func (c Charge) BisectRealizationRunsByTimestamp(at time.Time) (before RealizationRuns, containingOrAfter RealizationRuns, err error) {
	at = meta.NormalizeTimestamp(at)

	nonVoidedRuns := c.Realizations.WithoutVoidedBillingHistory()
	slices.SortStableFunc(nonVoidedRuns, func(a RealizationRun, b RealizationRun) int {
		if comparison := meta.NormalizeTimestamp(a.ServicePeriodTo).Compare(meta.NormalizeTimestamp(b.ServicePeriodTo)); comparison != 0 {
			return comparison
		}

		return a.CreatedAt.Compare(b.CreatedAt)
	})

	for _, run := range nonVoidedRuns {
		runPeriod, err := c.ServicePeriodFor(run)
		if err != nil {
			return nil, nil, err
		}

		containsAt := !at.Before(runPeriod.From) && at.Before(runPeriod.To)
		startsAfterAt := runPeriod.From.After(at)
		if containsAt || startsAfterAt {
			containingOrAfter = append(containingOrAfter, run)
		} else {
			before = append(before, run)
		}
	}

	return before, containingOrAfter, nil
}

func (c Charge) ConvertCustomCurrencyOverageToFiat(creditCurrencyTotals totals.Totals) (meta.FiatOverage, error) {
	return meta.ConvertCustomCurrencyOverageToFiat(meta.ConvertCustomCurrencyOverageToFiatInput{
		Currency:          c.Intent.GetCurrency(),
		CostBasisIntent:   c.Intent.GetCostBasisIntent(),
		ResolvedCostBasis: c.State.ResolvedCostBasis,
		Totals:            creditCurrencyTotals,
	})
}

func (c Charge) GetCustomerID() customer.CustomerID {
	return customer.CustomerID{
		Namespace: c.Namespace,
		ID:        c.Intent.GetCustomerID(),
	}
}

func (c Charge) GetFeatureMeterRef() *billingfeaturemeter.FeatureMeterRef {
	featureRef := ref.IDOrKey{ID: c.State.FeatureID}
	if featureRef.ID == "" {
		featureRef = ref.IDOrKey{Key: c.Intent.GetBaseIntent().FeatureKey}
	}

	if lo.IsEmpty(featureRef) {
		return nil
	}

	return &billingfeaturemeter.FeatureMeterRef{
		IDOrKey:      featureRef,
		RequireMeter: true,
	}
}

func (c Charge) GetFeatureMeterOwner() billingfeaturemeter.FeatureReferenceIdentity {
	return billingfeaturemeter.FeatureReferenceIdentity{
		Kind: billingfeaturemeter.FeatureReferenceKindCharges,
		ID:   c.ID,
	}
}

type Intent struct {
	meta.Intent
	IntentMutableFields `json:"intentMutableFields"`
	SettlementMode      productcatalog.SettlementMode `json:"settlementMode"`
	FeatureKey          string                        `json:"featureKey"`
	FeatureID           string                        `json:"featureId"`
	CostBasis           *costbasis.Intent             `json:"costBasis,omitempty"`
}

func (i Intent) Equal(other Intent) bool {
	return deriveEqualIntent(&i, &other)
}

// AsOverridableIntent maps the intent's mutable fields as the base layer.
func (i Intent) AsOverridableIntent() OverridableIntent {
	return OverridableIntent{
		intent:         i.Intent,
		baseLayer:      i.IntentMutableFields,
		settlementMode: i.SettlementMode,
		featureKey:     i.FeatureKey,
		costBasis:      i.CostBasis,
	}
}

func (i Intent) Normalized() Intent {
	i.IntentMutableFields = i.IntentMutableFields.Normalized()

	return i
}

func (i Intent) Validate() error {
	var errs []error

	if err := i.Intent.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.IntentMutableFields.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.SettlementMode.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("settlement mode: %w", err))
	}

	if i.FeatureID == "" && i.FeatureKey == "" {
		errs = append(errs, fmt.Errorf("either feature id or feature key is required"))
	}

	if err := validateCostBasis(i.Currency, i.SettlementMode, i.CostBasis); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (i Intent) GetFeatureRef() ref.IDOrKey {
	if i.FeatureID != "" {
		return ref.IDOrKey{ID: i.FeatureID}
	}

	return ref.IDOrKey{Key: i.FeatureKey}
}

func (i Intent) GetFeatureMeterRef() *billingfeaturemeter.FeatureMeterRef {
	return &billingfeaturemeter.FeatureMeterRef{
		IDOrKey:      i.GetFeatureRef(),
		RequireMeter: true,
	}
}

func validateCostBasis(currency currencies.Currency, settlementMode productcatalog.SettlementMode, intent *costbasis.Intent) error {
	isCostBasisRequired := currency.IsCustom() && settlementMode == productcatalog.CreditThenInvoiceSettlementMode
	if !isCostBasisRequired {
		if intent != nil {
			return errors.New("cost basis must not be set unless currency is custom and settlement mode is credit then invoice")
		}

		return nil
	}

	if intent == nil {
		return errors.New("cost basis is required for custom currency with credit then invoice settlement")
	}

	if err := intent.Validate(); err != nil {
		return fmt.Errorf("cost basis: %w", err)
	}

	return nil
}

// OverridableIntent stores the immutable intent plus the base and optional
// override mutable layers. Direct layer access is error-prone because callers
// must manually decide which layer is active; this API centralizes that choice
// so reads and mutations use the correct override layer when present.
type OverridableIntent struct {
	intent meta.Intent

	baseLayer     IntentMutableFields
	overrideLayer *IntentMutableFields

	settlementMode productcatalog.SettlementMode
	featureKey     string
	costBasis      *costbasis.Intent
}

func NewOverridableIntent(baseIntent Intent, overrideLayer *IntentMutableFields) OverridableIntent {
	return OverridableIntent{
		intent:         baseIntent.Intent,
		baseLayer:      baseIntent.IntentMutableFields,
		overrideLayer:  overrideLayer,
		settlementMode: baseIntent.SettlementMode,
		featureKey:     baseIntent.FeatureKey,
		costBasis:      baseIntent.CostBasis,
	}
}

func (i OverridableIntent) Normalized() OverridableIntent {
	i.baseLayer = i.baseLayer.Normalized()
	if i.overrideLayer != nil {
		overrideLayer := i.overrideLayer.Normalized()
		i.overrideLayer = &overrideLayer
	}

	return i
}

func (i OverridableIntent) GetCustomerID() string {
	return i.intent.CustomerID
}

func (i OverridableIntent) GetCurrency() currencies.Currency {
	return i.intent.Currency
}

func (i OverridableIntent) GetSettlementMode() productcatalog.SettlementMode {
	return i.settlementMode
}

func (i OverridableIntent) GetUniqueReferenceID() *string {
	return i.intent.UniqueReferenceID
}

func (i OverridableIntent) GetSubscription() *meta.SubscriptionReference {
	if i.intent.Subscription == nil {
		return nil
	}

	subscription := *i.intent.Subscription

	return &subscription
}

func (i OverridableIntent) Validate() error {
	var errs []error

	if err := i.intent.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("intent: %w", err))
	}

	if err := i.baseLayer.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("base layer: %w", err))
	}

	if i.overrideLayer != nil {
		if err := i.overrideLayer.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("override layer: %w", err))
		}
	}

	if err := i.settlementMode.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("settlement mode: %w", err))
	}

	if err := validateCostBasis(i.intent.Currency, i.settlementMode, i.costBasis); err != nil {
		errs = append(errs, err)
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// GetEffectiveIntent returns the customer-facing intent by combining the
// immutable intent with the active mutable layer.
//
// WARNING: this clones and normalizes the intent and mutable fields. Prefer the
// narrower effective getters when only a few fields are required.
func (i OverridableIntent) GetEffectiveIntent() Intent {
	intent := Intent{
		Intent:              i.intent.Clone(),
		IntentMutableFields: i.baseLayer.Clone(),
		SettlementMode:      i.settlementMode,
		FeatureKey:          i.featureKey,
		CostBasis:           i.GetCostBasisIntent(),
	}

	if i.overrideLayer != nil {
		intent.IntentMutableFields = i.overrideLayer.Clone()
	}

	return intent.Normalized()
}

// GetEffectiveServicePeriod returns the service period from the active mutable
// layer, preferring the override layer when it is present.
func (i OverridableIntent) GetEffectiveServicePeriod() timeutil.ClosedPeriod {
	if i.overrideLayer != nil {
		return i.overrideLayer.ServicePeriod
	}

	return i.baseLayer.ServicePeriod
}

// GetEffectiveInvoiceAt returns the invoice-at timestamp from the active
// mutable layer, preferring the override layer when it is present.
func (i OverridableIntent) GetEffectiveInvoiceAt() time.Time {
	if i.overrideLayer != nil {
		return i.overrideLayer.InvoiceAt
	}

	return i.baseLayer.InvoiceAt
}

// GetFeatureKey returns the immutable usage-based feature key from
// the base intent. Override layers cannot change usage attribution.
func (i OverridableIntent) GetFeatureKey() string {
	return i.featureKey
}

// GetCostBasisIntent returns the immutable cost-basis intent from the base intent.
// Override layers cannot change how the charge's custom-currency value is resolved.
func (i OverridableIntent) GetCostBasisIntent() *costbasis.Intent {
	if i.costBasis == nil {
		return nil
	}

	return lo.ToPtr(i.costBasis.Clone())
}

// GetEffectivePrice returns a cloned price from the active mutable layer,
// preferring the override layer when it is present.
func (i OverridableIntent) GetEffectivePrice() productcatalog.Price {
	if i.overrideLayer != nil {
		return *i.overrideLayer.Price.Clone()
	}

	return *i.baseLayer.Price.Clone()
}

// GetEffectiveDiscounts returns cloned discounts from the active mutable layer,
// preferring the override layer when it is present.
func (i OverridableIntent) GetEffectiveDiscounts() billing.Discounts {
	if i.overrideLayer != nil {
		return i.overrideLayer.Discounts.Clone()
	}

	return i.baseLayer.Discounts.Clone()
}

// GetEffectiveUnitConfig returns the cloned unit_config from the active mutable
// layer, preferring the override layer when it is present. Nil when the rate card
// carries no unit_config.
//
// The override layer is a full snapshot of the effective fields (like Price/Discounts),
// so a nil override value means the config was cleared, not inherited from the base.
func (i OverridableIntent) GetEffectiveUnitConfig() *productcatalog.UnitConfig {
	unitConfig := i.baseLayer.UnitConfig
	if i.overrideLayer != nil {
		unitConfig = i.overrideLayer.UnitConfig
	}

	if unitConfig == nil {
		return nil
	}

	return lo.ToPtr(unitConfig.Clone())
}

// GetTaxConfig returns the immutable tax config from the base intent.
// Override layers cannot change tax attribution.
func (i OverridableIntent) GetTaxConfig() productcatalog.TaxCodeConfig {
	return i.intent.TaxConfig
}

// GetEffectiveMetaIntentMutableFields returns the shared meta mutable fields
// from the active mutable layer, preferring the override layer when it is
// present.
func (i OverridableIntent) GetEffectiveMetaIntentMutableFields() meta.IntentMutableFields {
	if i.overrideLayer != nil {
		return i.overrideLayer.IntentMutableFields
	}

	return i.baseLayer.IntentMutableFields
}

func (i OverridableIntent) GetBaseManagedBy() billing.InvoiceLineManagedBy {
	return i.intent.ManagedBy
}

func (i OverridableIntent) GetBaseIntent() Intent {
	return Intent{
		Intent:              i.intent.Clone(),
		IntentMutableFields: i.baseLayer.Clone(),
		SettlementMode:      i.settlementMode,
		FeatureKey:          i.featureKey,
		CostBasis:           i.GetCostBasisIntent(),
	}
}

func (i OverridableIntent) GetIntentForTarget(target meta.ChangeTarget) (Intent, error) {
	out := Intent{
		Intent:         i.intent.Clone(),
		SettlementMode: i.settlementMode,
		FeatureKey:     i.featureKey,
		CostBasis:      i.GetCostBasisIntent(),
	}

	switch target {
	case meta.ChangeTargetBase:
		out.IntentMutableFields = i.baseLayer.Clone()
	case meta.ChangeTargetOverride:
		if i.overrideLayer == nil {
			return Intent{}, fmt.Errorf("override layer not present for charge")
		}

		out.IntentMutableFields = i.overrideLayer.Clone()
	default:
		return Intent{}, fmt.Errorf("invalid change target: %s", target)
	}

	return out, nil
}

func (i OverridableIntent) GetOverrideLayerMutableFields() *IntentMutableFields {
	if i.overrideLayer == nil {
		return nil
	}

	return lo.ToPtr(i.overrideLayer.Clone())
}

func (i OverridableIntent) HasOverrideLayer() bool {
	return i.overrideLayer != nil
}

func (i OverridableIntent) GetDeletedAt() *time.Time {
	if i.overrideLayer != nil {
		return i.overrideLayer.IntentDeletedAt
	}

	return i.baseLayer.IntentDeletedAt
}

func (i *OverridableIntent) MutateEffective(editFn func(*IntentMutableFields) error) error {
	target := meta.ChangeTargetBase
	if i.overrideLayer != nil {
		target = meta.ChangeTargetOverride
	}

	return i.Mutate(target, editFn)
}

// Mutate edits the requested intent mutable field layer.
//
// The callback always receives a non-nil pointer to a cloned mutable-field value.
// The clone is written back only after it normalizes and validates, so validation
// errors do not partially mutate the intent.
func (i *OverridableIntent) Mutate(target meta.ChangeTarget, editFn func(*IntentMutableFields) error) error {
	var targetFields IntentMutableFields
	switch target {
	case meta.ChangeTargetBase:
		targetFields = i.baseLayer.Clone()
	case meta.ChangeTargetOverride:
		if i.overrideLayer == nil {
			return fmt.Errorf("override layer not present for charge")
		}

		targetFields = i.overrideLayer.Clone()
	}

	if err := editFn(&targetFields); err != nil {
		return err
	}

	normalizedFields := targetFields.Normalized()

	if err := normalizedFields.Validate(); err != nil {
		return fmt.Errorf("validating intent: %w", err)
	}

	switch target {
	case meta.ChangeTargetBase:
		i.baseLayer = normalizedFields
	case meta.ChangeTargetOverride:
		if i.overrideLayer == nil {
			return fmt.Errorf("override layer not present for charge")
		}

		i.overrideLayer = &normalizedFields
	default:
		return fmt.Errorf("invalid change target: %s", target)
	}

	return nil
}

type IntentMutableFields struct {
	meta.IntentMutableFields

	// IntentDeletedAt marks the usage-based base/original intent as deleted.
	// Adapters derive the effective charge DeletedAt from this value when no intent override is present.
	IntentDeletedAt *time.Time `json:"intentDeletedAt,omitempty"`

	InvoiceAt time.Time `json:"invoiceAt"`

	Price productcatalog.Price `json:"price"`

	Discounts billing.Discounts `json:"discounts"`

	// UnitConfig is the optional unit conversion snapshotted from the effective
	// rate card. Like Price it is a mutable rating input (set on create and
	// update) so re-rates read the config in effect for the charge.
	UnitConfig *productcatalog.UnitConfig `json:"unitConfig,omitempty"`
}

func (f IntentMutableFields) Equal(other IntentMutableFields) bool {
	return f.Name == other.Name &&
		equal.ComparablePtrEqual(f.Description, other.Description) &&
		f.Metadata.Equal(other.Metadata) &&
		f.ServicePeriod.Equal(other.ServicePeriod) &&
		f.FullServicePeriod.Equal(other.FullServicePeriod) &&
		f.BillingPeriod.Equal(other.BillingPeriod) &&
		equal.PtrEqual(f.IntentDeletedAt, other.IntentDeletedAt) &&
		f.InvoiceAt.Equal(other.InvoiceAt) &&
		(&f.Price).Equal(&other.Price) &&
		f.Discounts.Equal(other.Discounts) &&
		f.UnitConfig.Equal(other.UnitConfig)
}

func (f IntentMutableFields) Normalized() IntentMutableFields {
	f.IntentMutableFields = f.IntentMutableFields.Normalized()
	f.InvoiceAt = meta.NormalizeTimestamp(f.InvoiceAt)

	return f
}

func (f IntentMutableFields) Clone() IntentMutableFields {
	out := f
	out.IntentMutableFields = f.IntentMutableFields.Clone()
	out.Price = *f.Price.Clone()
	out.Discounts = f.Discounts.Clone()

	if f.UnitConfig != nil {
		out.UnitConfig = lo.ToPtr(f.UnitConfig.Clone())
	}

	return out
}

func (f IntentMutableFields) GetIntentDeletedAt() *time.Time {
	return f.IntentDeletedAt
}

func (f IntentMutableFields) Validate() error {
	var errs []error

	if err := f.IntentMutableFields.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("intent mutable fields: %w", err))
	}

	if err := f.Discounts.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("discounts: %w", err))
	}

	if f.InvoiceAt.IsZero() {
		errs = append(errs, fmt.Errorf("invoice at is required"))
	}

	if err := f.Price.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("price: %w", err))
	}

	if err := f.UnitConfig.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("unit config: %w", err))
	}

	if f.UnitConfig != nil && !f.Price.SupportsUnitConfig() {
		errs = append(errs, errors.New("unit config requires a usage-based price (unit, graduated, or volume)"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type State struct {
	CurrentRealizationRunID *string          `json:"currentRealizationRunId"`
	AdvanceAfter            *time.Time       `json:"advanceAfter"`
	FeatureID               string           `json:"featureId"`
	RatingEngine            RatingEngine     `json:"ratingEngine"`
	CostBasisID             *string          `json:"-"`
	ResolvedCostBasis       *costbasis.State `json:"resolvedCostBasis,omitempty"`
}

func (s State) Normalized() State {
	s.AdvanceAfter = meta.NormalizeOptionalTimestamp(s.AdvanceAfter)

	return s
}

func (s State) Validate() error {
	var errs []error

	if s.CurrentRealizationRunID != nil && *s.CurrentRealizationRunID == "" {
		errs = append(errs, fmt.Errorf("current realization run ID must be non-empty"))
	}

	if err := s.RatingEngine.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("rating engine: %w", err))
	}

	if s.CostBasisID != nil && *s.CostBasisID == "" {
		errs = append(errs, fmt.Errorf("cost basis ID is required"))
	}

	if s.ResolvedCostBasis != nil {
		if err := s.ResolvedCostBasis.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("resolved cost basis: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type Expands struct {
	RealtimeUsage *totals.Totals `json:"realtimeUsage,omitempty"`
	// RealtimeQuantity is the cumulative metered quantity behind
	// RealtimeUsage, captured by the same live read; set only under the
	// realtime usage expand.
	RealtimeQuantity *alpacadecimal.Decimal `json:"realtimeQuantity,omitempty"`
}

func (e Expands) Validate() error {
	var errs []error

	if e.RealtimeUsage != nil {
		if err := e.RealtimeUsage.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("realtime usage: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (i OverridableIntent) GetCreditFilters() ledger.CreditFilters {
	return i.intent.GetCreditFilters(i.GetFeatureKey())
}
