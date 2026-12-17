package persistedstate

import (
	"fmt"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/billing/invoicing/legacy/splitlinegroup"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type ItemType string

const (
	ItemTypeInvoiceLine           ItemType = "invoice.line"
	ItemTypeInvoiceSplitLineGroup ItemType = "invoice.splitLineGroup"
	ItemTypeChargeFlatFee         ItemType = "charge.flatFee"
	ItemTypeChargeUsageBased      ItemType = "charge.usageBased"
)

type Item interface {
	ID() models.NamespacedID
	Type() ItemType
	ChildUniqueReferenceID() *string
	ServicePeriod() timeutil.ClosedPeriod
	GetSubscriptionReference() *meta.SubscriptionReference
	IsSubscriptionManaged() bool
	HasLastLineAnnotation(annotation string) bool
}

type LineGetter interface {
	GetLine() billing.GenericInvoiceLine
}

type SplitLineHierarchyGetter interface {
	GetSplitLineHierarchy() *splitlinegroup.SplitLineHierarchy
}

type UsageBasedChargeGetter interface {
	GetUsageBasedCharge() usagebased.ChargeAccessor
}

type FlatFeeChargeGetter interface {
	GetFlatFeeCharge() flatfee.Charge
}

type persistedLine struct {
	line billing.GenericInvoiceLine
}

var (
	_ Item       = persistedLine{}
	_ LineGetter = persistedLine{}
)

// newPersistedLine constructs a persisted line item.
// Kept private so persistedstate controls construction-time validation and Item
// implementations can expose non-erroring accessors.
func newPersistedLine(line billing.GenericInvoiceLine) (persistedLine, error) {
	if line == nil {
		return persistedLine{}, fmt.Errorf("line is nil")
	}

	return persistedLine{line: line}, nil
}

func (i persistedLine) Type() ItemType {
	return ItemTypeInvoiceLine
}

func (i persistedLine) ChildUniqueReferenceID() *string {
	return i.line.GetChildUniqueReferenceID()
}

func (i persistedLine) ServicePeriod() timeutil.ClosedPeriod {
	return i.line.GetServicePeriod()
}

func (i persistedLine) GetSubscriptionReference() *meta.SubscriptionReference {
	return subscriptionReferenceFromBilling(i.line.GetSubscriptionReference())
}

func (i persistedLine) GetLine() billing.GenericInvoiceLine {
	return i.line
}

func (i persistedLine) ID() models.NamespacedID {
	lineId := i.line.GetLineID()

	return models.NamespacedID{
		Namespace: lineId.Namespace,
		ID:        lineId.ID,
	}
}

func (i persistedLine) IsSubscriptionManaged() bool {
	return i.line.GetManagedBy() == billing.SubscriptionManagedLine
}

func (i persistedLine) HasLastLineAnnotation(annotation string) bool {
	return i.line.GetAnnotations().GetBool(annotation)
}

// ItemAsLine returns the wrapped line when the persisted item is line-backed.
func ItemAsLine(in Item) (billing.GenericInvoiceLine, error) {
	lineGetter, ok := in.(LineGetter)
	if !ok {
		return nil, fmt.Errorf("persisted item does not implement line getter: %s", getErrorDetails(in))
	}

	return lineGetter.GetLine(), nil
}

type persistedSplitLineHierarchy struct {
	hierarchy *splitlinegroup.SplitLineHierarchy
}

var (
	_ Item                     = persistedSplitLineHierarchy{}
	_ SplitLineHierarchyGetter = persistedSplitLineHierarchy{}
)

// newPersistedSplitLineHierarchy constructs a persisted split line hierarchy item.
// Kept private so persistedstate controls construction-time validation and Item
// implementations can expose non-erroring accessors.
func newPersistedSplitLineHierarchy(hierarchy *splitlinegroup.SplitLineHierarchy) (persistedSplitLineHierarchy, error) {
	if hierarchy == nil {
		return persistedSplitLineHierarchy{}, fmt.Errorf("split line hierarchy is nil")
	}

	return persistedSplitLineHierarchy{hierarchy: hierarchy}, nil
}

func (i persistedSplitLineHierarchy) Type() ItemType {
	return ItemTypeInvoiceSplitLineGroup
}

func (i persistedSplitLineHierarchy) ChildUniqueReferenceID() *string {
	return i.hierarchy.Group.UniqueReferenceID
}

func (i persistedSplitLineHierarchy) ServicePeriod() timeutil.ClosedPeriod {
	return i.hierarchy.Group.ServicePeriod
}

func (i persistedSplitLineHierarchy) GetSubscriptionReference() *meta.SubscriptionReference {
	return subscriptionReferenceFromBilling(i.hierarchy.Group.Subscription)
}

func (i persistedSplitLineHierarchy) GetSplitLineHierarchy() *splitlinegroup.SplitLineHierarchy {
	return i.hierarchy
}

func (i persistedSplitLineHierarchy) ID() models.NamespacedID {
	return models.NamespacedID{
		Namespace: i.hierarchy.Group.Namespace,
		ID:        i.hierarchy.Group.ID,
	}
}

func (i persistedSplitLineHierarchy) IsSubscriptionManaged() bool {
	child := i.getLastLineForAnnotations()
	if child == nil {
		return false
	}

	return child.ManagedBy == billing.SubscriptionManagedLine
}

func (i persistedSplitLineHierarchy) HasLastLineAnnotation(annotation string) bool {
	child := i.getLastLineForAnnotations()
	if child == nil {
		return false
	}

	return child.Annotations.GetBool(annotation)
}

func (i persistedSplitLineHierarchy) getLastLineForAnnotations() *splitlinegroup.SplitLineHierarchyLine {
	servicePeriod := i.hierarchy.Group.ServicePeriod
	for childIdx := range i.hierarchy.Lines {
		child := &i.hierarchy.Lines[childIdx]
		if child.ServicePeriod.To.Equal(servicePeriod.To) && child.DeletedAt == nil {
			return child
		}
	}

	return nil
}

// ItemAsSplitLineHierarchy returns the wrapped hierarchy when the persisted item is hierarchy-backed.
func ItemAsSplitLineHierarchy(in Item) (*splitlinegroup.SplitLineHierarchy, error) {
	hierarchyGetter, ok := in.(SplitLineHierarchyGetter)
	if !ok {
		return nil, fmt.Errorf("persisted item does not implement split line hierarchy getter: %s", getErrorDetails(in))
	}

	return hierarchyGetter.GetSplitLineHierarchy(), nil
}

type persistedUsageBasedCharge struct {
	charge     usagebased.ChargeAccessor
	baseIntent usagebased.Intent
}

var (
	_ Item                   = persistedUsageBasedCharge{}
	_ UsageBasedChargeGetter = persistedUsageBasedCharge{}
)

// newPersistedUsageBasedCharge constructs a persisted usage-based charge item.
// Kept private so persistedstate controls construction-time validation and Item
// implementations can expose non-erroring accessors.
func newPersistedUsageBasedCharge(charge usagebased.Charge) (persistedUsageBasedCharge, error) {
	if err := charge.Validate(); err != nil {
		return persistedUsageBasedCharge{}, fmt.Errorf("usage based charge is invalid: %w", err)
	}

	accessor, err := charge.AsChargeAccessor()
	if err != nil {
		return persistedUsageBasedCharge{}, fmt.Errorf("getting usage based charge accessor: %w", err)
	}

	return persistedUsageBasedCharge{
		charge:     accessor,
		baseIntent: accessor.GetIntent().GetBaseIntent(),
	}, nil
}

func (i persistedUsageBasedCharge) ID() models.NamespacedID {
	chargeID := i.charge.GetChargeID()

	return models.NamespacedID{
		Namespace: chargeID.Namespace,
		ID:        chargeID.ID,
	}
}

func (i persistedUsageBasedCharge) Type() ItemType {
	return ItemTypeChargeUsageBased
}

func (i persistedUsageBasedCharge) ChildUniqueReferenceID() *string {
	return i.charge.GetIntent().GetUniqueReferenceID()
}

func (i persistedUsageBasedCharge) ServicePeriod() timeutil.ClosedPeriod {
	return i.baseIntent.ServicePeriod
}

func (i persistedUsageBasedCharge) GetSubscriptionReference() *meta.SubscriptionReference {
	if i.baseIntent.Subscription == nil {
		return nil
	}

	return lo.ToPtr(*i.baseIntent.Subscription)
}

func (i persistedUsageBasedCharge) IsSubscriptionManaged() bool {
	return i.baseIntent.ManagedBy == billing.SubscriptionManagedLine
}

// Charges carry subscription-sync annotations on their intent, so the effective
// "last line" annotation is always the charge intent annotation itself.
func (i persistedUsageBasedCharge) HasLastLineAnnotation(annotation string) bool {
	return i.baseIntent.Annotations.GetBool(annotation)
}

func (i persistedUsageBasedCharge) GetUsageBasedCharge() usagebased.ChargeAccessor {
	return i.charge
}

// ItemAsUsageBasedCharge returns the wrapped usage-based charge when the persisted item is usage-based.
func ItemAsUsageBasedCharge(in Item) (usagebased.ChargeAccessor, error) {
	chargeGetter, ok := in.(UsageBasedChargeGetter)
	if !ok {
		return nil, fmt.Errorf("persisted item does not implement usage based charge getter: %s", getErrorDetails(in))
	}

	return chargeGetter.GetUsageBasedCharge(), nil
}

type persistedFlatFeeCharge struct {
	charge     flatfee.Charge
	baseIntent flatfee.Intent
}

var (
	_ Item                = persistedFlatFeeCharge{}
	_ FlatFeeChargeGetter = persistedFlatFeeCharge{}
)

// newPersistedFlatFeeCharge constructs a persisted flat-fee charge item.
// Kept private so persistedstate controls construction-time validation and Item
// implementations can expose non-erroring accessors.
func newPersistedFlatFeeCharge(charge flatfee.Charge) (persistedFlatFeeCharge, error) {
	if err := charge.Validate(); err != nil {
		return persistedFlatFeeCharge{}, fmt.Errorf("flat fee charge is invalid: %w", err)
	}

	return persistedFlatFeeCharge{
		charge:     charge,
		baseIntent: charge.Intent.GetBaseIntent(),
	}, nil
}

func (i persistedFlatFeeCharge) ID() models.NamespacedID {
	chargeID := i.charge.GetChargeID()

	return models.NamespacedID{
		Namespace: chargeID.Namespace,
		ID:        chargeID.ID,
	}
}

func (i persistedFlatFeeCharge) Type() ItemType {
	return ItemTypeChargeFlatFee
}

func (i persistedFlatFeeCharge) ChildUniqueReferenceID() *string {
	return i.charge.Intent.GetUniqueReferenceID()
}

func (i persistedFlatFeeCharge) ServicePeriod() timeutil.ClosedPeriod {
	return i.baseIntent.ServicePeriod
}

func (i persistedFlatFeeCharge) GetSubscriptionReference() *meta.SubscriptionReference {
	if i.baseIntent.Subscription == nil {
		return nil
	}

	return lo.ToPtr(*i.baseIntent.Subscription)
}

func (i persistedFlatFeeCharge) IsSubscriptionManaged() bool {
	return i.baseIntent.ManagedBy == billing.SubscriptionManagedLine
}

// Charges carry subscription-sync annotations on their intent, so the effective
// "last line" annotation is always the charge intent annotation itself.
func (i persistedFlatFeeCharge) HasLastLineAnnotation(annotation string) bool {
	return i.baseIntent.Annotations.GetBool(annotation)
}

func (i persistedFlatFeeCharge) GetFlatFeeCharge() flatfee.Charge {
	return i.charge
}

// ItemAsFlatFeeCharge returns the wrapped flat-fee charge when the persisted item is flat-fee-backed.
func ItemAsFlatFeeCharge(in Item) (flatfee.Charge, error) {
	chargeGetter, ok := in.(FlatFeeChargeGetter)
	if !ok {
		return flatfee.Charge{}, fmt.Errorf("persisted item does not implement flat fee charge getter: %s", getErrorDetails(in))
	}

	return chargeGetter.GetFlatFeeCharge(), nil
}

func NewChargeItemFromChargeType(chargeType meta.ChargeType, usageBasedCharge *usagebased.Charge, flatFeeCharge *flatfee.Charge) (Item, error) {
	switch chargeType {
	case meta.ChargeTypeUsageBased:
		if usageBasedCharge == nil {
			return nil, fmt.Errorf("usage based charge is nil")
		}

		return newPersistedUsageBasedCharge(*usageBasedCharge)
	case meta.ChargeTypeFlatFee:
		if flatFeeCharge == nil {
			return nil, fmt.Errorf("flat fee charge is nil")
		}

		return newPersistedFlatFeeCharge(*flatFeeCharge)
	default:
		return nil, fmt.Errorf("unsupported charge type: %s", chargeType)
	}
}

func subscriptionReferenceFromBilling(reference *billing.SubscriptionReference) *meta.SubscriptionReference {
	if reference == nil {
		return nil
	}

	return &meta.SubscriptionReference{
		SubscriptionID: reference.SubscriptionID,
		PhaseID:        reference.PhaseID,
		ItemID:         reference.ItemID,
	}
}

func getErrorDetails(in Item) string {
	return fmt.Sprintf("[id=%s, type=%s]", in.ID(), in.Type())
}
