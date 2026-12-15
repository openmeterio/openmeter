package usagebased

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/costbasis"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	billingrating "github.com/openmeterio/openmeter/openmeter/billing/rating"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/equal"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/ref"
	"github.com/openmeterio/openmeter/pkg/slicesx"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

var (
	_ meta.ChargeAccessor                        = (*ChargeBase)(nil)
	_ billingfeaturemeter.FeatureReferenceGetter = ChargeBase{}
	_ billingfeaturemeter.FeatureReferenceOwner  = ChargeBase{}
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

func (c ChargeBase) GetIntent() OverridableIntent {
	return c.Intent
}

func (c ChargeBase) GetState() State {
	return c.State
}

func (c ChargeBase) GetManagedModel() models.ManagedModel {
	return c.ManagedModel
}

func (c ChargeBase) GetValidationIssues() billing.ValidationIssues {
	return c.ValidationIssues
}

// GetIntentDeletedAt returns the effective intent deletion timestamp.
// If an override is present, the override intent owns deletion; otherwise the base intent does.
func (c ChargeBase) GetIntentDeletedAt() *time.Time {
	return c.Intent.GetDeletedAt()
}

func (c ChargeBase) ConvertCustomCurrencyOverageToFiat(creditCurrencyTotals totals.Totals) (meta.FiatOverage, error) {
	return meta.ConvertCustomCurrencyOverageToFiat(meta.ConvertCustomCurrencyOverageToFiatInput{
		Currency:          c.Intent.GetCurrency(),
		CostBasisIntent:   c.Intent.GetCostBasisIntent(),
		ResolvedCostBasis: c.State.ResolvedCostBasis,
		Totals:            creditCurrencyTotals,
	})
}

func (c ChargeBase) GetFeatureMeterRef() *billingfeaturemeter.FeatureMeterRef {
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

func (c ChargeBase) GetFeatureMeterOwner() billingfeaturemeter.FeatureReferenceIdentity {
	return billingfeaturemeter.FeatureReferenceIdentity{
		Kind: billingfeaturemeter.FeatureReferenceKindCharges,
		ID:   c.ID,
	}
}

func (c ChargeBase) ErrorAttributes() models.Attributes {
	return models.Attributes{
		"charge_id":   c.ID,
		"namespace":   c.Namespace,
		"charge_type": string(meta.ChargeTypeUsageBased),
	}
}

var (
	_ ChargeAccessor = CreditThenInvoiceCharge{}
	_ ChargeAccessor = CreditsOnlyCharge{}
)

// ChargeAccessor is what every usage-based charge offers for reading
// regardless of its settlement mode, so rating history, balance and API code
// can read a charge without unwrapping it into a typed charge.
type ChargeAccessor interface {
	meta.ChargeAccessor
	billingfeaturemeter.FeatureReferenceGetter

	GetSettlementMode() productcatalog.SettlementMode
	GetBase() ChargeBase
	GetManagedModel() models.ManagedModel
	GetIntent() OverridableIntent
	GetState() State
	GetStatus() Status
	GetValidationIssues() billing.ValidationIssues
	GetExpands() Expands

	// GetRealizationBases and GetRevenueRecognitionBases return the shared
	// fields of the charge's records. Code that needs the invoice line, payment
	// or invoiced usage takes the typed charge.
	GetRealizationBases() RealizationRunBases
	GetRevenueRecognitionBases() RecognizedRevenueBases
	GetCurrentRealizationRunBase() (RealizationRunBase, error)

	AsCharge() Charge
	Validate() error
}

var (
	_ MutableCharge = (*CreditThenInvoiceCharge)(nil)
	_ MutableCharge = (*CreditsOnlyCharge)(nil)
)

// MutableCharge changes the charge it was taken from: updates made through it
// are visible on that Charge.
type MutableCharge interface {
	ChargeAccessor

	UpdateBase(func(ChargeBase) (ChargeBase, error)) (MutableCharge, error)
	UpdateExpands(func(Expands) (Expands, error)) (MutableCharge, error)
	MapRealizationRuns(func(MutableRealizationRun, int) (MutableRealizationRun, error)) (MutableCharge, error)
	UpdateRealizationRunByID(RealizationRunID, func(MutableRealizationRun) (MutableRealizationRun, error)) (MutableCharge, error)
	UpdateRecognizedRevenueByID(RecognizedRevenueID, func(MutableRecognizedRevenue) (MutableRecognizedRevenue, error)) (MutableCharge, error)
	// AppendRealizationRevenueRecord adds a realization run and its recognized
	// revenue record. The record must be of the charge's settlement mode.
	AppendRealizationRevenueRecord(RealizationRevenueRecord) (MutableCharge, error)
}

var (
	_ RealizationRunAccessor = RealizationRunBase{}
	_ RealizationRunAccessor = CreditThenInvoiceRealizationRun{}
	_ RealizationRunAccessor = CreditsOnlyRealizationRun{}
)

type RealizationRunAccessor interface {
	GetID() string
	GetRunID() RealizationRunID
	GetType() RealizationRunType
	GetIncludesRecognizedRevenueFrom() []RecognizedRevenueID
	GetStoredAtLT() time.Time
	GetMeteredQuantity() alpacadecimal.Decimal
	GetTotals() totals.DeltaTotals
	GetDetailedLines() mo.Option[DetailedLines]

	// AsCreditThenInvoice and AsCreditsOnly return the typed run of that
	// settlement mode, for the fields the shared getters do not cover. They
	// fail for a run of the other mode and for a bare RealizationRunBase.
	AsCreditThenInvoice() (CreditThenInvoiceRealizationRun, error)
	AsCreditsOnly() (CreditsOnlyRealizationRun, error)
}

var (
	_ MutableRealizationRun = (*CreditThenInvoiceRealizationRun)(nil)
	_ MutableRealizationRun = (*CreditsOnlyRealizationRun)(nil)
)

type MutableRealizationRun interface {
	RealizationRunAccessor
	WithBase(RealizationRunBase) MutableRealizationRun
	WithDetailedLines(mo.Option[DetailedLines]) MutableRealizationRun
	SetStoredAtLT(time.Time)
	SetMeteredQuantity(alpacadecimal.Decimal)
}

var _ CreditThenInvoiceRealizationRunMutator = (*CreditThenInvoiceRealizationRun)(nil)

type CreditThenInvoiceRealizationRunMutator interface {
	RealizationRunAccessor
	GetDetailedLinesIncludeCreditAllocations() bool
	SetDetailedLinesIncludeCreditAllocations(bool)
	SetNoFiatTransactionRequired(bool)
}

var (
	_ RecognizedRevenueAccessor = RecognizedRevenueBase{}
	_ RecognizedRevenueAccessor = CreditThenInvoiceRecognizedRevenue{}
	_ RecognizedRevenueAccessor = CreditsOnlyRecognizedRevenue{}
)

type RecognizedRevenueAccessor interface {
	GetID() string
	GetRecognizedRevenueID() RecognizedRevenueID
	GetRealizationRunID() *RealizationRunID
}

var (
	_ MutableRecognizedRevenue = (*CreditThenInvoiceRecognizedRevenue)(nil)
	_ MutableRecognizedRevenue = (*CreditsOnlyRecognizedRevenue)(nil)
)

type MutableRecognizedRevenue interface {
	RecognizedRevenueAccessor
	WithBase(RecognizedRevenueBase) MutableRecognizedRevenue
}

// Charge is a usage-based charge of either settlement mode. Code that only
// needs the shared fields reads it through AsChargeAccessor; code that depends
// on the settlement mode takes the typed charge.
type Charge struct {
	t productcatalog.SettlementMode

	creditThenInvoice *CreditThenInvoiceCharge
	creditsOnly       *CreditsOnlyCharge
}

func NewCharge[T CreditThenInvoiceCharge | CreditsOnlyCharge](charge T) Charge {
	switch v := any(charge).(type) {
	case CreditThenInvoiceCharge:
		return Charge{
			t:                 productcatalog.CreditThenInvoiceSettlementMode,
			creditThenInvoice: &v,
		}
	case CreditsOnlyCharge:
		return Charge{
			t:           productcatalog.CreditOnlySettlementMode,
			creditsOnly: &v,
		}
	}

	return Charge{}
}

func (c Charge) SettlementMode() productcatalog.SettlementMode {
	return c.t
}

func (c Charge) Validate() error {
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

func (c Charge) AsCreditThenInvoice() (CreditThenInvoiceCharge, error) {
	if c.t != productcatalog.CreditThenInvoiceSettlementMode {
		return CreditThenInvoiceCharge{}, fmt.Errorf("charge is not a credit then invoice charge")
	}

	if c.creditThenInvoice == nil {
		return CreditThenInvoiceCharge{}, fmt.Errorf("credit then invoice charge is nil")
	}

	return *c.creditThenInvoice, nil
}

func (c Charge) AsCreditsOnly() (CreditsOnlyCharge, error) {
	if c.t != productcatalog.CreditOnlySettlementMode {
		return CreditsOnlyCharge{}, fmt.Errorf("charge is not a credits only charge")
	}

	if c.creditsOnly == nil {
		return CreditsOnlyCharge{}, fmt.Errorf("credits only charge is nil")
	}

	return *c.creditsOnly, nil
}

// AsChargeAccessor returns a copy of the typed charge, so the result cannot be
// turned into a MutableCharge of this charge.
func (c Charge) AsChargeAccessor() (ChargeAccessor, error) {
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

func (c Charge) AsMutableCharge() (MutableCharge, error) {
	switch c.t {
	case productcatalog.CreditThenInvoiceSettlementMode:
		if c.creditThenInvoice == nil {
			return nil, fmt.Errorf("credit then invoice charge is nil")
		}

		return c.creditThenInvoice, nil
	case productcatalog.CreditOnlySettlementMode:
		if c.creditsOnly == nil {
			return nil, fmt.Errorf("credits only charge is nil")
		}

		return c.creditsOnly, nil
	}

	return nil, fmt.Errorf("invalid charge settlement mode: %s", c.t)
}

// CreditThenInvoiceCharge is a usage-based charge that is invoiced. Its
// realization runs belong to invoice lines.
type CreditThenInvoiceCharge struct {
	ChargeBase

	Realizations        CreditThenInvoiceRealizationRuns    `json:"realizations"`
	RevenueRecognitions CreditThenInvoiceRecognizedRevenues `json:"revenueRecognitions"`

	Expands Expands `json:"expands"`
}

func (c CreditThenInvoiceCharge) AsCharge() Charge {
	return NewCharge(c)
}

func (c CreditThenInvoiceCharge) GetSettlementMode() productcatalog.SettlementMode {
	return productcatalog.CreditThenInvoiceSettlementMode
}

func (c CreditThenInvoiceCharge) GetStatus() Status {
	return c.Status
}

func (c CreditThenInvoiceCharge) GetCurrentRealizationRunID() *string {
	return c.State.CurrentRealizationRunID
}

func (c CreditThenInvoiceCharge) WithStatus(status Status) CreditThenInvoiceCharge {
	c.Status = status
	return c
}

func (c CreditThenInvoiceCharge) GetBase() ChargeBase {
	return c.ChargeBase
}

func (c CreditThenInvoiceCharge) WithBase(base ChargeBase) CreditThenInvoiceCharge {
	c.ChargeBase = base
	return c
}

func (c CreditThenInvoiceCharge) GetExpands() Expands {
	return c.Expands
}

func (c CreditThenInvoiceCharge) GetRevenueRecognitionBases() RecognizedRevenueBases {
	return lo.Map(c.RevenueRecognitions, func(revenue CreditThenInvoiceRecognizedRevenue, _ int) RecognizedRevenueBase {
		return revenue.RecognizedRevenueBase
	})
}

func (c CreditThenInvoiceCharge) GetRealizationBases() RealizationRunBases {
	return lo.Map(c.Realizations, func(run CreditThenInvoiceRealizationRun, _ int) RealizationRunBase {
		return run.RealizationRunBase
	})
}

func (c CreditThenInvoiceCharge) GetCurrentRealizationRun() (CreditThenInvoiceRealizationRun, error) {
	if c.GetCurrentRealizationRunID() == nil {
		return CreditThenInvoiceRealizationRun{}, fmt.Errorf("no current realization run")
	}

	return c.Realizations.GetByID(*c.GetCurrentRealizationRunID())
}

func (c CreditThenInvoiceCharge) GetCurrentRealizationRunBase() (RealizationRunBase, error) {
	run, err := c.GetCurrentRealizationRun()
	if err != nil {
		return RealizationRunBase{}, err
	}

	return run.RealizationRunBase, nil
}

// ServicePeriodFor returns the nominal service period of a realization run.
// A run starts at its referenced predecessor's persisted end, or at the
// effective intent's service-period start when it has no predecessor.
func (c CreditThenInvoiceCharge) ServicePeriodFor(currentRun RealizationRunBase) (timeutil.ClosedPeriod, error) {
	return c.GetRealizationBases().ServicePeriodFor(c.Intent.GetEffectiveServicePeriod().From, currentRun)
}

// ServicePeriodFor returns the nominal service period of a realization run.
// A run starts at its referenced predecessor's persisted end, or at
// servicePeriodFrom when it has no predecessor.
func (r RealizationRunBases) ServicePeriodFor(servicePeriodFrom time.Time, currentRun RealizationRunBase) (timeutil.ClosedPeriod, error) {
	periodTo := meta.NormalizeTimestamp(currentRun.ServicePeriodTo)
	if currentRun.PriorRunID == nil {
		return timeutil.ClosedPeriod{
			From: meta.NormalizeTimestamp(servicePeriodFrom),
			To:   periodTo,
		}, nil
	}

	priorRun, err := r.GetByID(currentRun.PriorRunID.ID)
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
func (c CreditThenInvoiceCharge) BisectRealizationRunsByTimestamp(at time.Time) (before CreditThenInvoiceRealizationRuns, containingOrAfter CreditThenInvoiceRealizationRuns, err error) {
	at = meta.NormalizeTimestamp(at)

	nonVoidedRuns := c.Realizations.WithoutVoidedBillingHistory()
	slices.SortStableFunc(nonVoidedRuns, func(a CreditThenInvoiceRealizationRun, b CreditThenInvoiceRealizationRun) int {
		if comparison := meta.NormalizeTimestamp(a.ServicePeriodTo).Compare(meta.NormalizeTimestamp(b.ServicePeriodTo)); comparison != 0 {
			return comparison
		}

		return a.CreatedAt.Compare(b.CreatedAt)
	})

	for _, run := range nonVoidedRuns {
		runPeriod, err := c.ServicePeriodFor(run.RealizationRunBase)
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

// MapToBillingMeteredQuantity maps the run's cumulative metered quantity to
// the invoice line's quantities. The current run is passed in because a
// gathering preview run is not stored on the charge; only the prior run is
// looked up.
func (c CreditThenInvoiceCharge) MapToBillingMeteredQuantity(currentRun RealizationRunBase) (BillingMeteredQuantity, error) {
	preLinePeriod := alpacadecimal.Zero
	if currentRun.PriorRunID != nil {
		priorRun, err := c.GetRealizationBases().GetByID(currentRun.PriorRunID.ID)
		if err != nil {
			return BillingMeteredQuantity{}, fmt.Errorf("resolve prior realization run %s for run %s: %w", currentRun.PriorRunID.ID, currentRun.ID.ID, err)
		}

		if priorRun.ID.Namespace != currentRun.ID.Namespace {
			return BillingMeteredQuantity{}, fmt.Errorf("prior realization run %s namespace does not match run %s namespace", priorRun.ID.ID, currentRun.ID.ID)
		}

		if priorRun.ID == currentRun.ID {
			return BillingMeteredQuantity{}, fmt.Errorf("prior realization run cannot reference run %s itself", currentRun.ID.ID)
		}

		// Standard invoice line quantities intentionally use the prior run's
		// persisted cumulative quantity. That value may have been captured with
		// an older StoredAtLT than the current run. Period-preserving rating may
		// still freshly snapshot prior event-time periods with the current
		// StoredAtLT for correction calculation, but the invoice line's raw
		// metered fields retain the persisted prior snapshot.
		preLinePeriod = priorRun.GetMeteredQuantity()
	}

	clampedCurrent := alpacadecimal.Max(alpacadecimal.Zero, currentRun.GetMeteredQuantity())
	clampedPreLinePeriod := alpacadecimal.Max(alpacadecimal.Zero, preLinePeriod)

	return BillingMeteredQuantity{
		PreLinePeriod: preLinePeriod,
		LinePeriod:    currentRun.GetMeteredQuantity().Sub(preLinePeriod),
		// The invoice retains the signed meter interval, while its billable quantity
		// reflects the difference between clamped cumulative snapshots.
		//
		// Example:
		// - PreLinePeriod: -5
		// - MeteredQuantity: 8
		// - LinePeriod: 8 - (-5) = 13
		//
		// BillableUsage will be:
		// - Quantity: 8 - 0 = 8
		// - PreLinePeriodQuantity: 0
		BillableUsage: billingrating.Usage{
			Quantity:              clampedCurrent.Sub(clampedPreLinePeriod),
			PreLinePeriodQuantity: clampedPreLinePeriod,
		},
	}, nil
}

func (c *CreditThenInvoiceCharge) UpdateBase(f func(ChargeBase) (ChargeBase, error)) (MutableCharge, error) {
	base, err := f(c.ChargeBase)
	if err != nil {
		return nil, err
	}

	c.ChargeBase = base

	return c, nil
}

func (c *CreditThenInvoiceCharge) UpdateExpands(f func(Expands) (Expands, error)) (MutableCharge, error) {
	expands, err := f(c.Expands)
	if err != nil {
		return nil, err
	}

	c.Expands = expands

	return c, nil
}

func (c *CreditThenInvoiceCharge) AppendRealizationRevenueRecord(record RealizationRevenueRecord) (MutableCharge, error) {
	typedRecord, ok := record.(CreditThenInvoiceRealizationRevenueRecord)
	if !ok {
		return nil, fmt.Errorf("record is not of type CreditThenInvoiceRealizationRevenueRecord")
	}

	c.Realizations = append(c.Realizations, typedRecord.RealizationRun)
	c.RevenueRecognitions = append(c.RevenueRecognitions, typedRecord.RecognizedRevenue)

	return c, nil
}

func (c *CreditThenInvoiceCharge) MapRealizationRuns(f func(MutableRealizationRun, int) (MutableRealizationRun, error)) (MutableCharge, error) {
	realizations, err := lo.MapErr(c.Realizations, func(_ CreditThenInvoiceRealizationRun, idx int) (CreditThenInvoiceRealizationRun, error) {
		updatedRun, err := f(&c.Realizations[idx], idx)
		if err != nil {
			return CreditThenInvoiceRealizationRun{}, fmt.Errorf("failed to update realization run at index %d: %w", idx, err)
		}

		updatedRunTyped, ok := updatedRun.(*CreditThenInvoiceRealizationRun)
		if !ok {
			return CreditThenInvoiceRealizationRun{}, fmt.Errorf("updated realization run at index %d is not of type CreditThenInvoiceRealizationRun", idx)
		}

		if updatedRunTyped == nil {
			return CreditThenInvoiceRealizationRun{}, fmt.Errorf("updated realization run at index %d is nil", idx)
		}

		return *updatedRunTyped, nil
	})
	if err != nil {
		return nil, err
	}

	c.Realizations = realizations

	return c, nil
}

func (c *CreditThenInvoiceCharge) UpdateRealizationRunByID(id RealizationRunID, f func(MutableRealizationRun) (MutableRealizationRun, error)) (MutableCharge, error) {
	idx := slices.IndexFunc(c.Realizations, func(run CreditThenInvoiceRealizationRun) bool {
		return run.ID == id
	})
	if idx < 0 {
		return nil, fmt.Errorf("realization run not found [id=%s]", id.ID)
	}

	run := c.Realizations[idx]

	updatedRun, err := f(&run)
	if err != nil {
		return nil, err
	}

	updatedRunTyped, ok := updatedRun.(*CreditThenInvoiceRealizationRun)
	if !ok || updatedRunTyped == nil {
		return nil, fmt.Errorf("updated realization run is not of type CreditThenInvoiceRealizationRun [id=%s]", id.ID)
	}

	c.Realizations[idx] = *updatedRunTyped

	return c, nil
}

func (c *CreditThenInvoiceCharge) UpdateRecognizedRevenueByID(id RecognizedRevenueID, f func(MutableRecognizedRevenue) (MutableRecognizedRevenue, error)) (MutableCharge, error) {
	idx := slices.IndexFunc(c.RevenueRecognitions, func(revenue CreditThenInvoiceRecognizedRevenue) bool {
		return revenue.ID == id
	})
	if idx < 0 {
		return nil, fmt.Errorf("recognized revenue not found [id=%s]", id.ID)
	}

	revenue := c.RevenueRecognitions[idx]

	updatedRevenue, err := f(&revenue)
	if err != nil {
		return nil, err
	}

	updatedRevenueTyped, ok := updatedRevenue.(*CreditThenInvoiceRecognizedRevenue)
	if !ok || updatedRevenueTyped == nil {
		return nil, fmt.Errorf("updated recognized revenue is not of type CreditThenInvoiceRecognizedRevenue [id=%s]", id.ID)
	}

	c.RevenueRecognitions[idx] = *updatedRevenueTyped

	return c, nil
}

func (c CreditThenInvoiceCharge) Validate() error {
	var errs []error

	if err := c.ChargeBase.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge base: %w", err))
	}

	if settlementMode := c.Intent.GetSettlementMode(); settlementMode != productcatalog.CreditThenInvoiceSettlementMode {
		errs = append(errs, fmt.Errorf("intent settlement mode %s does not match a credit then invoice charge", settlementMode))
	}

	if err := validateRecognizedRevenueLinks(c.Intent.GetEffectiveServicePeriod().From, c.GetRealizationBases(), c.GetRevenueRecognitionBases()); err != nil {
		errs = append(errs, err)
	}

	// TODO[revrecog-split]: a custom-currency charge will accrue invoice usage on recognized revenue too, so this check has to loosen.
	isCustomCurrency := c.Intent.GetCurrency().IsCustom()
	for _, run := range c.Realizations {
		if !isCustomCurrency && run.FiatOverageInvoiceUsage != nil {
			errs = append(errs, fmt.Errorf("realization run %s: fiat overage invoice usage requires a custom-currency charge", run.ID.ID))
		}
	}

	for _, recognizedRevenue := range c.RevenueRecognitions {
		if isCustomCurrency && recognizedRevenue.InvoiceUsage != nil {
			errs = append(errs, fmt.Errorf("recognized revenue %s: a custom-currency charge keeps its invoice usage on the realization run", recognizedRevenue.ID.ID))
		}
	}

	if err := c.Expands.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("expands: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// HasInvoiceUsage reports whether the usage of the run's invoice line has been
// accrued: the fiat overage on the run for a custom-currency charge, the
// invoice usage on the run's recognized revenue for a fiat charge.
func (c CreditThenInvoiceCharge) HasInvoiceUsage(run CreditThenInvoiceRealizationRun) (bool, error) {
	// TODO[revrecog-split]: a custom-currency charge will accrue invoice usage on recognized revenue too, review which side this reads.
	if c.Intent.GetCurrency().IsCustom() {
		return run.FiatOverageInvoiceUsage != nil, nil
	}

	recognizedRevenue, err := c.RevenueRecognitions.GetByRealizationRun(run)
	if err != nil {
		return false, err
	}

	return recognizedRevenue.InvoiceUsage != nil, nil
}

// CreditsOnlyCharge is a usage-based charge settled from credits alone. It
// has no invoice, so its realization runs carry no line, payment, or issuance
// state.
type CreditsOnlyCharge struct {
	ChargeBase

	Realizations        CreditsOnlyRealizationRuns     `json:"realizations"`
	RevenueRecognitions []CreditsOnlyRecognizedRevenue `json:"revenueRecognitions"`

	Expands Expands `json:"expands"`
}

func (c CreditsOnlyCharge) AsCharge() Charge {
	return NewCharge(c)
}

func (c CreditsOnlyCharge) GetSettlementMode() productcatalog.SettlementMode {
	return productcatalog.CreditOnlySettlementMode
}

func (c CreditsOnlyCharge) GetStatus() Status {
	return c.Status
}

func (c CreditsOnlyCharge) GetCurrentRealizationRunID() *string {
	return c.State.CurrentRealizationRunID
}

func (c CreditsOnlyCharge) WithStatus(status Status) CreditsOnlyCharge {
	c.Status = status
	return c
}

func (c CreditsOnlyCharge) GetBase() ChargeBase {
	return c.ChargeBase
}

func (c CreditsOnlyCharge) WithBase(base ChargeBase) CreditsOnlyCharge {
	c.ChargeBase = base
	return c
}

func (c CreditsOnlyCharge) GetExpands() Expands {
	return c.Expands
}

func (c CreditsOnlyCharge) GetRealizationBases() RealizationRunBases {
	return lo.Map(c.Realizations, func(run CreditsOnlyRealizationRun, _ int) RealizationRunBase {
		return run.RealizationRunBase
	})
}

func (c CreditsOnlyCharge) GetCurrentRealizationRunBase() (RealizationRunBase, error) {
	if c.GetCurrentRealizationRunID() == nil {
		return RealizationRunBase{}, fmt.Errorf("no current realization run")
	}

	return c.GetRealizationBases().GetByID(*c.GetCurrentRealizationRunID())
}

func (c CreditsOnlyCharge) GetRevenueRecognitionBases() RecognizedRevenueBases {
	return lo.Map(c.RevenueRecognitions, func(revenue CreditsOnlyRecognizedRevenue, _ int) RecognizedRevenueBase {
		return revenue.RecognizedRevenueBase
	})
}

func (c *CreditsOnlyCharge) UpdateBase(f func(ChargeBase) (ChargeBase, error)) (MutableCharge, error) {
	base, err := f(c.ChargeBase)
	if err != nil {
		return nil, err
	}

	c.ChargeBase = base

	return c, nil
}

func (c *CreditsOnlyCharge) UpdateExpands(f func(Expands) (Expands, error)) (MutableCharge, error) {
	expands, err := f(c.Expands)
	if err != nil {
		return nil, err
	}

	c.Expands = expands

	return c, nil
}

func (c *CreditsOnlyCharge) AppendRealizationRevenueRecord(record RealizationRevenueRecord) (MutableCharge, error) {
	typedRecord, ok := record.(CreditsOnlyRealizationRevenueRecord)
	if !ok {
		return nil, fmt.Errorf("record is not of type CreditsOnlyRealizationRevenueRecord")
	}

	c.Realizations = append(c.Realizations, typedRecord.RealizationRun)
	c.RevenueRecognitions = append(c.RevenueRecognitions, typedRecord.RecognizedRevenue)

	return c, nil
}

func (c *CreditsOnlyCharge) MapRealizationRuns(f func(MutableRealizationRun, int) (MutableRealizationRun, error)) (MutableCharge, error) {
	realizations, err := lo.MapErr(c.Realizations, func(_ CreditsOnlyRealizationRun, idx int) (CreditsOnlyRealizationRun, error) {
		updatedRun, err := f(&c.Realizations[idx], idx)
		if err != nil {
			return CreditsOnlyRealizationRun{}, fmt.Errorf("failed to update realization run at index %d: %w", idx, err)
		}

		updatedRunTyped, ok := updatedRun.(*CreditsOnlyRealizationRun)
		if !ok {
			return CreditsOnlyRealizationRun{}, fmt.Errorf("updated realization run at index %d is not of type CreditsOnlyRealizationRun", idx)
		}

		if updatedRunTyped == nil {
			return CreditsOnlyRealizationRun{}, fmt.Errorf("updated realization run at index %d is nil", idx)
		}

		return *updatedRunTyped, nil
	})
	if err != nil {
		return nil, err
	}

	c.Realizations = realizations

	return c, nil
}

func (c *CreditsOnlyCharge) UpdateRealizationRunByID(id RealizationRunID, f func(MutableRealizationRun) (MutableRealizationRun, error)) (MutableCharge, error) {
	idx := slices.IndexFunc(c.Realizations, func(run CreditsOnlyRealizationRun) bool {
		return run.ID == id
	})
	if idx < 0 {
		return nil, fmt.Errorf("realization run not found [id=%s]", id.ID)
	}

	run := c.Realizations[idx]

	updatedRun, err := f(&run)
	if err != nil {
		return nil, err
	}

	updatedRunTyped, ok := updatedRun.(*CreditsOnlyRealizationRun)
	if !ok || updatedRunTyped == nil {
		return nil, fmt.Errorf("updated realization run is not of type CreditsOnlyRealizationRun [id=%s]", id.ID)
	}

	c.Realizations[idx] = *updatedRunTyped

	return c, nil
}

func (c *CreditsOnlyCharge) UpdateRecognizedRevenueByID(id RecognizedRevenueID, f func(MutableRecognizedRevenue) (MutableRecognizedRevenue, error)) (MutableCharge, error) {
	idx := slices.IndexFunc(c.RevenueRecognitions, func(revenue CreditsOnlyRecognizedRevenue) bool {
		return revenue.ID == id
	})
	if idx < 0 {
		return nil, fmt.Errorf("recognized revenue not found [id=%s]", id.ID)
	}

	revenue := c.RevenueRecognitions[idx]

	updatedRevenue, err := f(&revenue)
	if err != nil {
		return nil, err
	}

	updatedRevenueTyped, ok := updatedRevenue.(*CreditsOnlyRecognizedRevenue)
	if !ok || updatedRevenueTyped == nil {
		return nil, fmt.Errorf("updated recognized revenue is not of type CreditsOnlyRecognizedRevenue [id=%s]", id.ID)
	}

	c.RevenueRecognitions[idx] = *updatedRevenueTyped

	return c, nil
}

func (c CreditsOnlyCharge) Validate() error {
	var errs []error

	if err := c.ChargeBase.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge base: %w", err))
	}

	if settlementMode := c.Intent.GetSettlementMode(); settlementMode != productcatalog.CreditOnlySettlementMode {
		errs = append(errs, fmt.Errorf("intent settlement mode %s does not match a credits only charge", settlementMode))
	}

	if err := validateRecognizedRevenueLinks(c.Intent.GetEffectiveServicePeriod().From, c.GetRealizationBases(), c.GetRevenueRecognitionBases()); err != nil {
		errs = append(errs, err)
	}

	if err := c.Expands.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("expands: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type Charges []Charge

// GetAccessors returns the accessor of every charge, in the same order.
func (c Charges) GetAccessors() (ChargeAccessors, error) {
	return slicesx.MapWithErr(c, Charge.AsChargeAccessor)
}

type ChargeAccessors []ChargeAccessor

func (a ChargeAccessors) GetBases() []ChargeBase {
	return lo.Map(a, func(accessor ChargeAccessor, _ int) ChargeBase {
		return accessor.GetBase()
	})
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
