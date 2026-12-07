package billing

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/app"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/billing/models/externalid"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/unitconfig"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/ref"
	"github.com/openmeterio/openmeter/pkg/slicesx"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

var (
	_ billingfeaturemeter.FeatureReferenceGetter = (*StandardLine)(nil)
	_ billingfeaturemeter.FeatureReferenceOwner  = (*StandardLine)(nil)
)

// StandardLineBase represents the common fields for an invoice item.
type StandardLineBase struct {
	models.ManagedResource

	Metadata    models.Metadata      `json:"metadata,omitempty"`
	Annotations models.Annotations   `json:"annotations,omitempty"`
	ManagedBy   InvoiceLineManagedBy `json:"managedBy"`
	Engine      LineEngineType       `json:"engine,omitempty"`

	InvoiceID string             `json:"invoiceID,omitempty"`
	Currency  currencyx.FiatCode `json:"currency"`

	// Lifecycle
	Period timeutil.ClosedPeriod `json:"period"`
	// InvoiceAt is retained only to display the original invoice-at timestamp
	// when a gathering line is rendered into a standard invoice line. Standard
	// line business logic must not treat it as the line's scheduling source; use
	// the line's service period end when resolving its collection deadline.
	InvoiceAt                   time.Time  `json:"invoiceAt"`
	OverrideCollectionPeriodEnd *time.Time `json:"overrideCollectionPeriodEnd,omitempty"`

	// Relationships
	ParentLineID     *string `json:"parentLine,omitempty"`
	SplitLineGroupID *string `json:"splitLineGroupId,omitempty"`
	ChargeID         *string `json:"chargeId,omitempty"`

	ChildUniqueReferenceID *string `json:"childUniqueReferenceID,omitempty"`

	TaxConfig *productcatalog.TaxCodeConfig `json:"taxOverrides,omitempty"`

	// InvoicingAppTaxCode is the provider tax code the invoice's invoicing app bills
	// this line with, frozen by draft calculation. nil and a pointer to "" both mean the
	// provider default applies (no mapping or Tax Code); anything else is the frozen code.
	// Read it through BilledTaxCode.
	InvoicingAppTaxCode *string `json:"invoicingAppTaxCode,omitempty"`

	RateCardDiscounts Discounts      `json:"rateCardDiscounts,omitempty"`
	CreditsApplied    CreditsApplied `json:"creditsApplied,omitempty"`

	ExternalIDs  externalid.LineExternalIDs `json:"externalIDs,omitempty"`
	Subscription *SubscriptionReference     `json:"subscription,omitempty"`

	Totals totals.Totals `json:"totals,omitempty"`
}

func (i StandardLineBase) Equal(other StandardLineBase) bool {
	return deriveEqualLineBase(&i, &other)
}

func (i StandardLineBase) GetParentID() (string, bool) {
	if i.ParentLineID == nil {
		return "", false
	}

	return *i.ParentLineID, true
}

func (i StandardLineBase) GetChargeID() *string {
	return i.ChargeID
}

func (i StandardLineBase) GetMetadata() models.Metadata {
	return i.Metadata
}

func (i StandardLineBase) GetTaxConfig() *productcatalog.TaxCodeConfig {
	return i.TaxConfig
}

func (i StandardLineBase) Validate() error {
	var errs []error

	if i.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if err := i.Period.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("period: %w", err))
	}

	if i.OverrideCollectionPeriodEnd != nil {
		if i.OverrideCollectionPeriodEnd.IsZero() {
			errs = append(errs, errors.New("overrideCollectionPeriodEnd must not be zero when set"))
		}

		if !i.Period.To.IsZero() && i.OverrideCollectionPeriodEnd.Before(i.Period.To) {
			errs = append(errs, errors.New("overrideCollectionPeriodEnd must be after or equal to period end"))
		}
	}

	if i.Name == "" {
		errs = append(errs, errors.New("name is required"))
	}

	if err := i.Currency.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("currency: %w", err))
	}

	if !slices.Contains(InvoiceLineManagedBy("").Values(), string(i.ManagedBy)) {
		errs = append(errs, fmt.Errorf("invalid managed by %s", i.ManagedBy))
	}

	if i.Engine != "" {
		if err := i.Engine.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("engine: %w", err))
		}
	}

	if i.RateCardDiscounts.Percentage != nil {
		if err := i.RateCardDiscounts.Percentage.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("percentage discounts: %w", err))
		}
	}

	if i.RateCardDiscounts.Usage != nil {
		if err := i.RateCardDiscounts.Usage.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("usage discounts: %w", err))
		}
	}

	if err := i.CreditsApplied.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("creditsApplied: %w", err))
	}

	return errors.Join(errs...)
}

func (i StandardLineBase) Clone() StandardLineBase {
	out := i

	// Clone pointer fields (where they are mutable)
	if i.Metadata != nil {
		out.Metadata = make(map[string]string, len(i.Metadata))
		for k, v := range i.Metadata {
			out.Metadata[k] = v
		}
	}

	if i.Annotations != nil {
		out.Annotations = make(models.Annotations, len(i.Annotations))
		for k, v := range i.Annotations {
			out.Annotations[k] = v
		}
	}

	if i.TaxConfig != nil {
		tc := *i.TaxConfig
		out.TaxConfig = &tc
	}

	if i.OverrideCollectionPeriodEnd != nil {
		out.OverrideCollectionPeriodEnd = lo.ToPtr(*i.OverrideCollectionPeriodEnd)
	}

	if i.InvoicingAppTaxCode != nil {
		out.InvoicingAppTaxCode = lo.ToPtr(*i.InvoicingAppTaxCode)
	}

	if len(i.CreditsApplied) > 0 {
		out.CreditsApplied = i.CreditsApplied.Clone()
	}

	out.RateCardDiscounts = i.RateCardDiscounts.Clone()

	return out
}

// BilledTaxCode returns the provider tax code this line is billed with: the stamped
// code, or "" when there is none and the provider default applies. Issued lines never
// look at the live Tax Code.
func (i StandardLineBase) BilledTaxCode() string {
	return lo.FromPtr(i.InvoicingAppTaxCode)
}

// LegacyTaxConfig renders the line's Tax Code Config in the legacy tax config shape. On Stripe
// invoices stripe.code is the Tax Code Snapshot (BilledTaxCode), i.e. what Stripe received, and
// there is no stripe object when the line was billed without a code. On any other invoice it is
// the Tax Code's live mapping. Callers pass an empty app type for previews of gathering
// invoices, whose lines were never stamped. A nil config renders nil.
func (i StandardLine) LegacyTaxConfig(taxCodes productcatalog.TaxCodesByID, invoicingAppType app.AppType) (*productcatalog.TaxConfig, error) {
	if i.TaxConfig == nil {
		return nil, nil
	}

	out, err := i.TaxConfig.ToLegacyTaxConfig(taxCodes)
	if err != nil {
		return nil, err
	}

	if invoicingAppType == app.AppTypeStripe {
		out.Stripe = nil

		if code := i.BilledTaxCode(); code != "" {
			out.Stripe = &productcatalog.StripeTaxConfig{Code: code}
		}
	}

	return &out, nil
}

func (i StandardLineBase) GetCurrency() currencyx.FiatCode {
	return i.Currency
}

func (i StandardLineBase) GetCurrencyCalculator() (currencyx.Currency, error) {
	currency, err := i.Currency.AsFiatCurrency()
	if err != nil {
		return nil, fmt.Errorf("resolving fiat currency calculator: %w", err)
	}

	return currency, nil
}

func (i StandardLineBase) GetName() string {
	return i.Name
}

func (i StandardLineBase) IsProgressivelyBilled() bool {
	return i.SplitLineGroupID != nil
}

type SubscriptionReference struct {
	SubscriptionID string                `json:"subscriptionID"`
	PhaseID        string                `json:"phaseID"`
	ItemID         string                `json:"itemID"`
	BillingPeriod  timeutil.ClosedPeriod `json:"billingPeriod"`
}

func (i SubscriptionReference) Validate() error {
	var errs []error

	if i.SubscriptionID == "" {
		errs = append(errs, errors.New("subscriptionID is required"))
	}

	if i.PhaseID == "" {
		errs = append(errs, errors.New("phaseID is required"))
	}

	if i.ItemID == "" {
		errs = append(errs, errors.New("itemID is required"))
	}

	if err := i.BillingPeriod.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("billingPeriod: %w", err))
	}

	return errors.Join(errs...)
}

func (i SubscriptionReference) Clone() *SubscriptionReference {
	return &SubscriptionReference{
		SubscriptionID: i.SubscriptionID,
		PhaseID:        i.PhaseID,
		ItemID:         i.ItemID,
		BillingPeriod:  i.BillingPeriod,
	}
}

var (
	_ GenericInvoiceLine        = (*standardInvoiceLineGenericWrapper)(nil)
	_ GenericInvoiceLineCreator = (*StandardLine)(nil)
	_ QuantityAccessor          = (*standardInvoiceLineGenericWrapper)(nil)
)

// standardInvoiceLineGenericWrapper is a wrapper around a standard line that implements the GenericInvoiceLine interface.
// for methods that are present for the specific line type too.
type standardInvoiceLineGenericWrapper struct {
	*StandardLine
}

func (i standardInvoiceLineGenericWrapper) Clone() (GenericInvoiceLine, error) {
	cloned, err := i.StandardLine.Clone()
	if err != nil {
		return nil, err
	}

	return standardInvoiceLineGenericWrapper{StandardLine: cloned}, nil
}

func (i standardInvoiceLineGenericWrapper) CloneWithoutChildren() (GenericInvoiceLine, error) {
	cloned, err := i.StandardLine.CloneWithoutChildren()
	if err != nil {
		return nil, err
	}

	return standardInvoiceLineGenericWrapper{StandardLine: cloned}, nil
}

// WithTargetState keeps the persisted standard-line identity from the receiver
// and applies the target's business state. Detailed lines reuse receiver child
// row IDs by ChildUniqueReferenceID so invoice updates become DB updates instead
// of conflicting inserts.
func (i standardInvoiceLineGenericWrapper) WithTargetState(target GenericInvoiceLine) (GenericInvoiceLine, error) {
	if target == nil {
		return nil, errors.New("target line is required")
	}

	targetLine, err := target.AsInvoiceLine().AsStandardLine()
	if err != nil {
		return nil, fmt.Errorf("target line must be a standard line: %w", err)
	}

	merged, err := targetLine.Clone()
	if err != nil {
		return nil, fmt.Errorf("cloning target line: %w", err)
	}

	merged.Namespace = i.Namespace
	merged.ID = i.ID
	merged.CreatedAt = i.CreatedAt
	merged.UpdatedAt = i.UpdatedAt
	merged.DeletedAt = i.DeletedAt
	merged.InvoiceID = i.InvoiceID
	merged.ExternalIDs = i.ExternalIDs
	merged.DBState = i.DBState
	// Targets are rebuilt from charge state and don't know the billed tax code. Keep
	// the stored one: draft calculation restamps it before the next sync anyway.
	merged.InvoicingAppTaxCode = i.InvoicingAppTaxCode
	merged.DetailedLines = i.DetailedLinesWithIDReuse(merged.DetailedLines)

	return merged.AsGenericLine(), nil
}

func (i standardInvoiceLineGenericWrapper) AsGenericInvoiceLine() GenericInvoiceLine {
	return &i
}

type StandardLineWithInvoiceHeader struct {
	Line    *StandardLine
	Invoice StandardInvoice
}

func (l StandardLineWithInvoiceHeader) Validate() error {
	if l.Line == nil {
		return errors.New("line is required")
	}

	if err := l.Line.Validate(); err != nil {
		return fmt.Errorf("line: %w", err)
	}

	// This transport only carries the parent invoice entity as a header object,
	// so we validate invoice identity here instead of requiring a fully fetched invoice aggregate.
	if l.Invoice.ID == "" {
		return errors.New("invoice id is required")
	}

	return nil
}

type StandardLine struct {
	StandardLineBase `json:",inline"`

	UsageBased *UsageBasedLine `json:"usageBased,omitempty"`

	DetailedLines DetailedLines `json:"detailedLines,omitempty"`

	Discounts StandardLineDiscounts `json:"discounts,omitempty"`

	DBState *StandardLine `json:"-"`
}

func (i StandardLine) GetLineID() LineID {
	return LineID{
		Namespace: i.Namespace,
		ID:        i.ID,
	}
}

func (i StandardLine) GetID() string {
	return i.ID
}

func (i StandardLine) GetManagedBy() InvoiceLineManagedBy {
	return i.ManagedBy
}

func (i StandardLine) GetAnnotations() models.Annotations {
	return i.Annotations
}

func (i *StandardLine) SetDeletedAt(at *time.Time) {
	i.DeletedAt = at
}

func (i *StandardLine) SetManagedBy(managedBy InvoiceLineManagedBy) {
	i.ManagedBy = managedBy
}

func (i *StandardLine) SetEngine(engine LineEngineType) {
	i.Engine = engine
}

func (i *StandardLine) UpdateServicePeriod(fn func(p *timeutil.ClosedPeriod)) {
	period := i.Period
	fn(&period)
	i.Period = period
}

func (i StandardLine) GetInvoiceID() string {
	return i.InvoiceID
}

func (i StandardLine) GetEngine() LineEngineType {
	return i.Engine
}

func (i StandardLine) GetLineEngineType() LineEngineType {
	return i.Engine
}

func (i StandardLine) GetChildUniqueReferenceID() *string {
	return i.ChildUniqueReferenceID
}

func (i *StandardLine) SetChildUniqueReferenceID(id *string) {
	i.ChildUniqueReferenceID = id
}

func (i StandardLine) AsInvoiceLine() InvoiceLine {
	return InvoiceLine{
		t:            InvoiceLineTypeStandard,
		standardLine: &i,
	}
}

func (i *StandardLine) AsGenericLine() GenericInvoiceLine {
	return &standardInvoiceLineGenericWrapper{StandardLine: i}
}

func (i StandardLine) GetQuantity() *alpacadecimal.Decimal {
	if i.UsageBased == nil {
		return nil
	}

	return i.UsageBased.Quantity
}

func (i StandardLine) GetMeteredQuantity() (*alpacadecimal.Decimal, error) {
	if i.UsageBased == nil {
		return nil, errors.New("usage based line is required")
	}

	return i.UsageBased.MeteredQuantity, nil
}

func (i StandardLine) GetMeteredPreLinePeriodQuantity() (*alpacadecimal.Decimal, error) {
	if i.UsageBased == nil {
		return nil, errors.New("usage based line is required")
	}

	return i.UsageBased.MeteredPreLinePeriodQuantity, nil
}

func (i StandardLine) GetStandardLineDiscounts() StandardLineDiscounts {
	return i.Discounts
}

// ToGatheringLineBase converts the standard line to a gathering line base.
// This is temporary until the full gathering invoice functionality is split.
func (i StandardLine) ToGatheringLineBase() (GatheringLineBase, error) {
	if i.UsageBased == nil {
		return GatheringLineBase{}, errors.New("usage based line is required")
	}

	if i.UsageBased.Price == nil {
		return GatheringLineBase{}, errors.New("usage based line price is required")
	}

	clonedMetadata := i.Metadata.Clone()

	clonedAnnotations, err := i.Annotations.Clone()
	if err != nil {
		return GatheringLineBase{}, fmt.Errorf("cloning annotations: %w", err)
	}

	return GatheringLineBase{
		ManagedResource: i.ManagedResource,
		Metadata:        clonedMetadata,
		Annotations:     clonedAnnotations,
		ManagedBy:       i.ManagedBy,
		Engine:          i.Engine,
		InvoiceID:       i.InvoiceID,
		Currency:        i.Currency,
		ServicePeriod: timeutil.ClosedPeriod{
			From: i.Period.From,
			To:   i.Period.To,
		},
		InvoiceAt:              i.InvoiceAt,
		Price:                  lo.FromPtr(i.UsageBased.Price),
		FeatureKey:             i.UsageBased.FeatureKey,
		TaxConfig:              i.TaxConfig,
		RateCardDiscounts:      i.RateCardDiscounts,
		ChildUniqueReferenceID: i.ChildUniqueReferenceID,
		Subscription:           i.Subscription,
		SplitLineGroupID:       i.SplitLineGroupID,
		UBPConfigID:            i.UsageBased.ConfigID,
	}, nil
}

type StandardLineEditFunction func(*StandardLine)

// CloneWithoutDependencies returns a clone of the line without any external dependencies. Could be used
// for creating a new line without any references to the parent or children (or config IDs).
func (i StandardLine) CloneWithoutDependencies(edits ...StandardLineEditFunction) (*StandardLine, error) {
	clone, err := i.clone(cloneOptions{
		skipDBState:   true,
		skipChildren:  true,
		skipDiscounts: true,
	})
	if err != nil {
		return nil, fmt.Errorf("cloning line: %w", err)
	}

	clone.ID = ""
	clone.CreatedAt = time.Time{}
	clone.UpdatedAt = time.Time{}
	clone.DeletedAt = nil

	clone.ParentLineID = nil
	clone.SplitLineGroupID = nil

	if clone.UsageBased != nil {
		clone.UsageBased.ConfigID = ""
	}

	for _, edit := range edits {
		if edit != nil {
			edit(clone)
		}
	}

	return clone, nil
}

func (i StandardLine) WithoutDBState() *StandardLine {
	i.DBState = nil
	return &i
}

func (i StandardLine) RemoveCircularReferences() (*StandardLine, error) {
	clone, err := i.Clone()
	if err != nil {
		return nil, err
	}

	clone.DBState = nil

	return clone, nil
}

// RemoveMetaForCompare returns a copy of the invoice without the fields that are not relevant for higher level
// tests that compare invoices. What gets removed:
// - Line's DB state
// - Line's dependencies are marked as resolved
// - Parent pointers are removed
func (i StandardLine) RemoveMetaForCompare() (*StandardLine, error) {
	out, err := i.Clone()
	if err != nil {
		return nil, err
	}

	out.DetailedLines = nil
	out.DBState = nil

	return out, nil
}

func (i StandardLine) Clone() (*StandardLine, error) {
	return i.clone(cloneOptions{})
}

func (i StandardLine) GetFeatureKey() string {
	if i.UsageBased == nil {
		return ""
	}

	return i.UsageBased.FeatureKey
}

// GetFeatureMeterRef returns the line's feature dependency. Metered prices
// require the associated meter, while flat prices may use a meterless feature.
func (i StandardLine) GetFeatureMeterRef() *billingfeaturemeter.FeatureMeterRef {
	if i.UsageBased == nil || i.UsageBased.FeatureKey == "" {
		return nil
	}

	return &billingfeaturemeter.FeatureMeterRef{
		IDOrKey:      ref.IDOrKey{Key: i.UsageBased.FeatureKey},
		RequireMeter: i.UsageBased.Price != nil && i.UsageBased.Price.Type() != productcatalog.FlatPriceType,
	}
}

func (i StandardLine) GetFeatureMeterOwner() billingfeaturemeter.FeatureReferenceIdentity {
	return billingfeaturemeter.FeatureReferenceIdentity{
		Kind: billingfeaturemeter.FeatureReferenceKindLines,
		ID:   i.ID,
	}
}

func (i StandardLine) GetPrice() *productcatalog.Price {
	if i.UsageBased == nil {
		return nil
	}

	return i.UsageBased.Price
}

func (i *StandardLine) SetPrice(price productcatalog.Price) {
	if i.UsageBased == nil {
		return
	}

	i.UsageBased.Price = price.Clone()
}

func (i StandardLine) GetRateCardDiscounts() Discounts {
	return i.RateCardDiscounts
}

// GetUnitConfig returns the unit_config snapshot captured at billing time, so
// re-rating converts from raw metered quantities exactly as the original rating
// did — even if the originating rate card's unit_config was edited since.
func (i StandardLine) GetUnitConfig() *productcatalog.UnitConfig {
	if i.UsageBased == nil {
		return nil
	}

	return i.UsageBased.UnitConfig
}

func (i StandardLine) GetServicePeriod() timeutil.ClosedPeriod {
	return timeutil.ClosedPeriod{
		From: i.Period.From,
		To:   i.Period.To,
	}
}

func (i StandardLine) GetSplitLineGroupID() *string {
	return i.SplitLineGroupID
}

func (i StandardLine) GetSubscriptionReference() *SubscriptionReference {
	if i.Subscription == nil {
		return nil
	}

	return i.Subscription.Clone()
}

type cloneOptions struct {
	skipDBState   bool
	skipChildren  bool
	skipDiscounts bool
}

func (i StandardLine) clone(opts cloneOptions) (*StandardLine, error) {
	res := &StandardLine{}
	if !opts.skipDBState {
		// DBStates are considered immutable, so it's safe to clone
		res.DBState = i.DBState
	}

	res.UsageBased = i.UsageBased.Clone()
	res.StandardLineBase = i.StandardLineBase.Clone()

	if !opts.skipChildren {
		res.DetailedLines = i.DetailedLines.Clone()
	}

	if !opts.skipDiscounts {
		res.Discounts = i.Discounts.Clone()
	}

	return res, nil
}

func (i StandardLine) CloneWithoutChildren() (*StandardLine, error) {
	return i.clone(cloneOptions{
		skipChildren: true,
	})
}

func (i *StandardLine) SaveDBSnapshot() error {
	cloned, err := i.Clone()
	if err != nil {
		return err
	}

	i.DBState = cloned

	return nil
}

func (i StandardLine) Validate() error {
	var errs []error

	// Fail fast cases (most of the validation logic uses these)
	if i.UsageBased == nil {
		return errors.New("usage based line is required")
	}

	if i.UsageBased.Price == nil {
		return errors.New("usage based line price is required")
	}

	if err := i.StandardLineBase.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := i.Totals.ValidateTotalNonNegative(); err != nil {
		errs = append(errs, fmt.Errorf("totals: %w", err))
	}

	if err := i.Discounts.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("discounts: %w", err))
	}

	if err := i.DetailedLines.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("detailed lines: %w", err))
	}

	if err := i.UsageBased.Validate(); err != nil {
		errs = append(errs, err)
	}

	if i.UsageBased.Price.Type() != productcatalog.FlatPriceType {
		if i.Period.Truncate(streaming.MinimumWindowSizeDuration).IsEmpty() {
			errs = append(errs, ValidationError{
				Err: ErrInvoiceCreateUBPLinePeriodIsEmpty,
			})
		}
	} else {
		if i.RateCardDiscounts.Usage != nil {
			errs = append(errs, fmt.Errorf("usage discounts are not allowed for flat price lines"))
		}
	}

	if err := i.RateCardDiscounts.ValidateForPrice(i.UsageBased.Price); err != nil {
		errs = append(errs, fmt.Errorf("rateCardDiscounts: %w", err))
	}

	return errors.Join(errs...)
}

// NormalizeValues normalizes the values of the line for persistence:
// - Period is truncated to the minimum window size duration
// - the historical InvoiceAt value is truncated to the minimum window size duration
// - UsageBased.Price is normalized to have the default inAdvance payment term for flat prices
func (i StandardLine) WithNormalizedValues() (*StandardLine, error) {
	out, err := i.Clone()
	if err != nil {
		return nil, err
	}

	if out.UsageBased == nil {
		return nil, fmt.Errorf("usage based line is nil")
	}

	if out.UsageBased.Price == nil {
		return nil, fmt.Errorf("usage based line price is nil")
	}

	out.Period = out.Period.Truncate(streaming.MinimumWindowSizeDuration)
	out.InvoiceAt = out.InvoiceAt.Truncate(streaming.MinimumWindowSizeDuration)
	if out.OverrideCollectionPeriodEnd != nil {
		out.OverrideCollectionPeriodEnd = lo.ToPtr(out.OverrideCollectionPeriodEnd.Truncate(streaming.MinimumWindowSizeDuration))
	}

	if err := setDefaultPaymentTermForFlatPrice(out.UsageBased.Price); err != nil {
		return nil, fmt.Errorf("setting default payment term for flat price: %w", err)
	}

	return out, nil
}

func setDefaultPaymentTermForFlatPrice(price *productcatalog.Price) error {
	if price.Type() != productcatalog.FlatPriceType {
		return nil
	}

	flatPrice, err := price.AsFlat()
	if err != nil {
		return err
	}

	if flatPrice.PaymentTerm == "" {
		flatPrice.PaymentTerm = productcatalog.InAdvancePaymentTerm
		*price = lo.FromPtr(productcatalog.NewPriceFrom(flatPrice))
	}

	return nil
}

// DissacociateChildren removes the Children both from the DBState and the current line, so that the
// line can be safely persisted/managed without the children.
//
// The childrens receive DBState objects, so that they can be safely persisted/managed without the parent.
func (i *StandardLine) DisassociateChildren() {
	i.DetailedLines = nil
	if i.DBState != nil {
		i.DBState.DetailedLines = nil
	}
}

func (i StandardLine) DependsOnMeteredQuantity() bool {
	return i.UsageBased.Price.Type() != productcatalog.FlatPriceType
}

func (i *StandardLine) SortDetailedLines() {
	sort.Slice(i.DetailedLines, func(a, b int) bool {
		lineA := i.DetailedLines[a]
		lineB := i.DetailedLines[b]

		if lineA.Index != nil && lineB.Index != nil {
			return *lineA.Index < *lineB.Index
		}

		if lineA.Index != nil {
			return true
		}

		if lineB.Index != nil {
			return false
		}

		if nameOrder := strings.Compare(lineA.Name, lineB.Name); nameOrder != 0 {
			return nameOrder < 0
		}

		if !lineA.ServicePeriod.From.Equal(lineB.ServicePeriod.From) {
			return lineA.ServicePeriod.From.Before(lineB.ServicePeriod.From)
		}

		return strings.Compare(lineA.ID, lineB.ID) < 0
	})
}

// helper functions for generating new lines
type NewFlatFeeLineInput struct {
	ID        string
	CreatedAt time.Time
	UpdatedAt time.Time

	Namespace string
	Period    timeutil.ClosedPeriod
	InvoiceAt time.Time

	InvoiceID string

	Name        string
	Metadata    map[string]string
	Annotations models.Annotations
	Description *string

	Currency currencyx.FiatCode

	ManagedBy InvoiceLineManagedBy

	PerUnitAmount alpacadecimal.Decimal
	PaymentTerm   productcatalog.PaymentTermType

	RateCardDiscounts Discounts
}

type usageBasedLineOptions struct {
	featureKey string
}

type usageBasedLineOption func(*usageBasedLineOptions)

func WithFeatureKey(fk string) usageBasedLineOption {
	return func(ublo *usageBasedLineOptions) {
		ublo.featureKey = fk
	}
}

// NewFlatFeeLine creates a new invoice-level flat fee line.
func NewFlatFeeLine(input NewFlatFeeLineInput, opts ...usageBasedLineOption) *StandardLine {
	ubpOptions := usageBasedLineOptions{}

	for _, opt := range opts {
		opt(&ubpOptions)
	}

	return &StandardLine{
		StandardLineBase: StandardLineBase{
			ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
				Namespace:   input.Namespace,
				ID:          input.ID,
				CreatedAt:   input.CreatedAt,
				UpdatedAt:   input.UpdatedAt,
				Name:        input.Name,
				Description: input.Description,
			}),
			Period:    input.Period,
			InvoiceAt: input.InvoiceAt,
			InvoiceID: input.InvoiceID,

			Metadata:    input.Metadata,
			Annotations: input.Annotations,

			ManagedBy: lo.CoalesceOrEmpty(input.ManagedBy, SystemManagedLine),
			Engine:    LineEngineTypeInvoice,

			Currency:          input.Currency,
			RateCardDiscounts: input.RateCardDiscounts,
		},
		UsageBased: &UsageBasedLine{
			Price: productcatalog.NewPriceFrom(productcatalog.FlatPrice{
				Amount:      input.PerUnitAmount,
				PaymentTerm: input.PaymentTerm,
			}),

			FeatureKey: ubpOptions.featureKey,
		},
	}
}

// DetailedLinesWithIDReuse returns a new DetailedLines instance with the given lines. If the line has a child
// with a unique reference ID, it will try to retain the database ID of the existing child to avoid a delete/create.
func (c StandardLine) DetailedLinesWithIDReuse(l DetailedLines) DetailedLines {
	clonedNewLines := l.Clone()

	existingItems := c.DetailedLines
	childrenRefToLine := make(map[string]DetailedLine, len(existingItems))

	for _, child := range existingItems {
		if child.ChildUniqueReferenceID == "" {
			continue
		}

		// Let's only reuse lines that were not deleted before
		if child.DeletedAt != nil {
			continue
		}

		childrenRefToLine[child.ChildUniqueReferenceID] = child
	}

	for idx := range clonedNewLines {
		newChild := &clonedNewLines[idx]

		if newChild.ChildUniqueReferenceID == "" {
			continue
		}

		if existing, ok := childrenRefToLine[newChild.ChildUniqueReferenceID]; ok {
			// Let's retain the database ID to achieve an update instead of a delete/create
			newChild.ID = existing.ID

			// Let's make sure we retain the created and updated at timestamps so that we
			// don't trigger an update in vain
			newChild.CreatedAt = existing.CreatedAt
			newChild.UpdatedAt = existing.UpdatedAt

			// The reused row is still the same object in the invoicing app
			newChild.ExternalIDs = existing.ExternalIDs

			discountsWithIDReuse := newChild.AmountDiscounts.ReuseIDsFrom(existing.AmountDiscounts)
			newChild.AmountDiscounts = discountsWithIDReuse
		}
	}

	return clonedNewLines
}

type StandardLines []*StandardLine

func NewStandardLines(children []*StandardLine) StandardLines {
	// Note: this helps with test equality checks
	if len(children) == 0 {
		children = nil
	}

	return StandardLines(children)
}

func (c StandardLines) Validate() error {
	return errors.Join(lo.Map(c, func(line *StandardLine, idx int) error {
		return ValidationWithFieldPrefix(fmt.Sprintf("%d", idx), line.Validate())
	})...)
}

func (c StandardLines) GetByChildUniqueReferenceID(id string) *StandardLine {
	return lo.FindOrElse(c, nil, func(line *StandardLine) bool {
		return lo.FromPtr(line.ChildUniqueReferenceID) == id
	})
}

func (c StandardLines) WithoutDeletedLines() StandardLines {
	return lo.Filter(c, func(line *StandardLine, _ int) bool {
		return line.DeletedAt == nil
	})
}

func ValidateStandardLineIDsMatchExactly(expected StandardLines, actual StandardLines) error {
	expectedIDs := lo.Map(expected, func(line *StandardLine, _ int) string {
		return line.ID
	})
	actualIDs := lo.Map(actual, func(line *StandardLine, _ int) string {
		return line.ID
	})

	if !lo.ElementsMatch(expectedIDs, actualIDs) {
		return fmt.Errorf("line ids mismatch: expected %v, got %v", expectedIDs, actualIDs)
	}

	return nil
}

func (c StandardLines) Map(fn func(*StandardLine) *StandardLine) StandardLines {
	return StandardLines(
		lo.Map(c, func(l *StandardLine, _ int) *StandardLine {
			return fn(l)
		}),
	)
}

func (c *StandardLines) Sort() {
	sort.Slice(*c, func(a, b int) bool {
		lineA := (*c)[a]
		lineB := (*c)[b]

		if nameOrder := strings.Compare(lineA.Name, lineB.Name); nameOrder != 0 {
			return nameOrder < 0
		}

		if !lineA.Period.From.Equal(lineB.Period.From) {
			return lineA.Period.From.Before(lineB.Period.From)
		}

		return strings.Compare(lineA.ID, lineB.ID) < 0
	})

	for idx := range *c {
		(*c)[idx].SortDetailedLines()
	}
}

func (i StandardLines) AsGenericLines() []GenericInvoiceLine {
	return lo.Map(i, func(line *StandardLine, _ int) GenericInvoiceLine {
		return &standardInvoiceLineGenericWrapper{StandardLine: line}
	})
}

func (i StandardLine) SetDiscountExternalIDs(externalIDs map[string]string) []string {
	foundIDs := []string{}

	for idx := range i.Discounts.Usage {
		discount := &i.Discounts.Usage[idx]

		if externalID, ok := externalIDs[discount.ID]; ok {
			discount.ExternalIDs.Invoicing = externalID
			foundIDs = append(foundIDs, discount.ID)
		}
	}

	return foundIDs
}

func (i StandardLines) Clone() (StandardLines, error) {
	return slicesx.MapWithErr(i, func(line *StandardLine) (*StandardLine, error) {
		return line.Clone()
	})
}

type UsageBasedLine struct {
	ConfigID string `json:"configId,omitempty"`

	// Price is the price of the usage based line. Note: this should be a pointer or marshaling will fail for
	// empty prices.
	Price      *productcatalog.Price `json:"price"`
	FeatureKey string                `json:"featureKey"`

	Quantity        *alpacadecimal.Decimal `json:"quantity,omitempty"`
	MeteredQuantity *alpacadecimal.Decimal `json:"meteredQuantity,omitempty"`

	PreLinePeriodQuantity        *alpacadecimal.Decimal `json:"preLinePeriodQuantity,omitempty"`
	MeteredPreLinePeriodQuantity *alpacadecimal.Decimal `json:"meteredPreLinePeriodQuantity,omitempty"`

	// UnitConfig is the unit_config snapshot captured at billing time.
	// It is nil for lines billed before unit_config was introduced, or for lines
	// on prices that do not support unit conversion.
	UnitConfig *unitconfig.UnitConfig `json:"unitConfig,omitempty"`
}

func (i UsageBasedLine) Equal(other *UsageBasedLine) bool {
	return deriveEqualUsageBasedLine(&i, other)
}

func (i UsageBasedLine) Clone() *UsageBasedLine {
	return &i
}

func (i UsageBasedLine) Validate() error {
	var errs []error

	if err := i.Price.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("price: %w", err))
	}

	if i.Price.Type() != productcatalog.FlatPriceType {
		if i.FeatureKey == "" {
			errs = append(errs, errors.New("featureKey is required"))
		}
	}

	return errors.Join(errs...)
}

type UpsertInvoiceLinesAdapterInput struct {
	Namespace string
	Lines     StandardLines
	InvoiceID string
}

func (c UpsertInvoiceLinesAdapterInput) Validate() error {
	if c.Namespace == "" {
		return errors.New("namespace is required")
	}

	for i, line := range c.Lines {
		if err := line.Validate(); err != nil {
			return fmt.Errorf("line[%d]: %w", i, err)
		}

		if line.Namespace == "" {
			return fmt.Errorf("line[%d]: namespace is required", i)
		}

		if line.InvoiceID == "" {
			return fmt.Errorf("line[%d]: invoice id is required", i)
		}
	}

	if c.InvoiceID == "" {
		return errors.New("invoice id is required")
	}

	return nil
}

type ListInvoiceLinesAdapterInput struct {
	Namespace string

	CustomerID      string
	InvoiceIDs      []string
	InvoiceStatuses []StandardInvoiceStatus
	IncludeDeleted  bool
	Statuses        []InvoiceLineStatus

	LineIDs []string
}

func (g ListInvoiceLinesAdapterInput) Validate() error {
	if g.Namespace == "" {
		return errors.New("namespace is required")
	}

	return nil
}

type GetInvoiceLineAdapterInput = LineID

type GetInvoiceLineInput = LineID

type GetInvoiceLineOwnershipAdapterInput = LineID

type DeleteInvoiceLineInput = LineID
