package reconciler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	chargesmeta "github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/invoicing/legacy/splitlinegroup"
	billinglineengine "github.com/openmeterio/openmeter/openmeter/billing/lineengine"
	"github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/service/persistedstate"
	"github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/service/reconciler/invoiceupdater"
	"github.com/openmeterio/openmeter/openmeter/billing/worker/subscriptionsync/service/targetstate"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/featuregate"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/slicesx"
)

type Reconciler interface {
	Plan(ctx context.Context, input PlanInput) (*Plan, error)
	Apply(ctx context.Context, input ApplyInput) error
}

var _ models.Validator = (*Config)(nil)

type Config struct {
	BillingService          billing.Service
	SplitLineGroupService   splitlinegroup.Service
	LegacyBillingLineEngine *billinglineengine.Engine
	ChargesService          charges.Service
	EnableCreditThenInvoice bool
	Logger                  *slog.Logger
	FeatureGate             *featuregate.FeatureGateChecker
}

func (c Config) Validate() error {
	var errs []error

	if c.SplitLineGroupService == nil {
		errs = append(errs, errors.New("split line group service is required"))
	}

	if c.BillingService == nil {
		errs = append(errs, errors.New("billing service is required"))
	}

	if c.LegacyBillingLineEngine == nil {
		errs = append(errs, errors.New("legacy billing line engine is required"))
	}

	if c.Logger == nil {
		errs = append(errs, errors.New("logger is required"))
	}

	if c.EnableCreditThenInvoice && c.ChargesService == nil {
		errs = append(errs, errors.New("charges service is required when credit then invoice is enabled"))
	}

	if err := c.FeatureGate.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("feature gate: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type Service struct {
	billingService          billing.Service
	chargesService          charges.Service
	logger                  *slog.Logger
	enableCreditThenInvoice bool

	invoiceUpdater *invoiceupdater.Updater
	featureGate    *featuregate.FeatureGateChecker
}

func New(config Config) (*Service, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}

	invoiceUpdater, err := invoiceupdater.New(invoiceupdater.Config{
		BillingService:        config.BillingService,
		SplitLineGroupService: config.SplitLineGroupService,
		LineEngine:            config.LegacyBillingLineEngine,
		Logger:                config.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("creating invoice updater: %w", err)
	}

	return &Service{
		billingService:          config.BillingService,
		logger:                  config.Logger,
		invoiceUpdater:          invoiceUpdater,
		chargesService:          config.ChargesService,
		enableCreditThenInvoice: config.EnableCreditThenInvoice && config.ChargesService != nil,
		featureGate:             config.FeatureGate,
	}, nil
}

type PlanInput struct {
	SubscriptionSettlementMode productcatalog.SettlementMode
	Currency                   currencyx.Currency
	Target                     targetstate.State
	Persisted                  persistedstate.State
}

type ApplyInput struct {
	DryRun   bool
	Customer customer.CustomerID
	Currency currencyx.Currency
	Plan     *Plan
}

func (i ApplyInput) Validate() error {
	var errs []error
	if i.Plan == nil {
		errs = append(errs, fmt.Errorf("plan is required"))
	}

	if err := i.Customer.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("customer: %w", err))
	}

	if i.Currency == nil {
		errs = append(errs, errors.New("currency is required"))
	} else {
		if err := i.Currency.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("currency: %w", err))
		}
	}

	return errors.Join(errs...)
}

type referenceRepairStrategy string

const (
	referenceRepairStrategyUpToDate    referenceRepairStrategy = "up-to-date"
	referenceRepairStrategyReplace     referenceRepairStrategy = "replace"
	referenceRepairStrategySyncAsUsual referenceRepairStrategy = "sync-as-usual"
)

type Plan struct {
	InvoicePatches                     []InvoicePatch
	ChargeReferencePatches             ChargeReferencePatches
	ChargePatches                      charges.ApplyPatchesInput
	Invoices                           persistedstate.Invoices
	SubscriptionMaxGenerationTimeLimit time.Time
	BillingEndsAt                      *time.Time
}

func (p *Plan) IsEmpty() bool {
	if p == nil {
		return true
	}

	return len(p.InvoicePatches) == 0 && p.ChargeReferencePatches.IsEmpty() && p.ChargePatches.IsEmpty()
}

func (s *Service) diffItem(
	ctx context.Context,
	target *targetstate.StateItem,
	existing persistedstate.Item,
	patches PatchCollection,
	chargeReferencePatches ChargeReferencePatches,
) error {
	switch {
	case target == nil && existing == nil:
		return nil
	case target == nil && existing != nil:
		uniqueID := lo.FromPtr(existing.ChildUniqueReferenceID())
		return patches.AddDelete(uniqueID, existing)
	case target != nil && existing == nil:
		return patches.AddCreate(*target)
	}

	if patches.GetLineEngineType().IsCharge() {
		var err error
		switch charge := existing.(type) {
		case persistedstate.FlatFeeChargeGetter:
			err = validateMatchedChargeOwnership(charge.GetFlatFeeCharge().Intent.GetBaseIntent().Intent, *target)
		case persistedstate.UsageBasedChargeGetter:
			err = validateMatchedChargeOwnership(charge.GetUsageBasedCharge().GetIntent().GetBaseIntent().Intent, *target)
		default:
			return fmt.Errorf("unsupported charge item type for subscription reconciliation: %s", existing.Type())
		}

		if err != nil {
			return err
		}
	}

	existingPeriod := existing.ServicePeriod()
	targetPeriod := target.GetServicePeriod()

	referenceRepairStrategy := referenceRepairStrategyUpToDate
	if patches.GetLineEngineType().IsCharge() && !targetPeriod.From.Truncate(streaming.MinimumWindowSizeDuration).Equal(existingPeriod.From.Truncate(streaming.MinimumWindowSizeDuration)) {
		// The legacy repair path silently overwrote the subscription reference when a logical
		// child reference matched, even if the target was a replacement item with a different
		// service-period start. Shrink and extend cannot repair that invalid persisted state
		// because they only move the period end, so the artifact must be retired and recreated.
		// Compare at streaming precision because persisted billing periods are normalized to it.
		referenceRepairStrategy = referenceRepairStrategyReplace
	}

	if patches.GetLineEngineType().IsCharge() && referenceRepairStrategy == referenceRepairStrategyUpToDate {
		existingReference := existing.GetSubscriptionReference()
		if existingReference == nil {
			// Subscription-managed charges must have an ownership reference; without it
			// reconciliation cannot distinguish a repair from adopting an unrelated charge.
			return fmt.Errorf("existing subscription-managed item[%s] is missing its subscription reference", existing.ID().ID)
		}

		targetReference := target.GetSubscriptionReference()
		if targetReference == nil {
			return fmt.Errorf("target subscription item[%s] is missing its subscription reference", target.UniqueID)
		}

		if !existingReference.Equal(*targetReference) {
			// Periods are classified by the existing shrink/extend flow below and the physical
			// reference is handled separately. Any remaining base-intent difference means the
			// subscription replaced the charge rather than merely reassigning it.
			var billingTermsMatch bool
			var err error
			switch existingCharge := existing.(type) {
			case persistedstate.FlatFeeChargeGetter:
				billingTermsMatch, err = flatFeeBillingTermsMatch(existingCharge, *target)
			case persistedstate.UsageBasedChargeGetter:
				billingTermsMatch, err = usageBasedBillingTermsMatch(existingCharge, *target)
			default:
				return fmt.Errorf("unsupported charge item type for subscription reference repair: %s", existing.Type())
			}

			if err != nil {
				return fmt.Errorf("comparing charge billing terms: %w", err)
			}

			if !billingTermsMatch {
				referenceRepairStrategy = referenceRepairStrategyReplace
			} else {
				referencePatch, err := targetReference.AsPatchUpdateSubscriptionReference(*existingReference)
				if err != nil {
					return fmt.Errorf("converting target subscription reference to patch: %w", err)
				}

				if err := chargeReferencePatches.add(chargesmeta.ChargeID(existing.ID()), referencePatch); err != nil {
					return fmt.Errorf("adding subscription reference patch: %w", err)
				}

				// Continue through normal period reconciliation so a reference repair can be
				// combined with a compatible shrink or extend in the same sync plan.
				referenceRepairStrategy = referenceRepairStrategySyncAsUsual
			}
		} else {
			referenceRepairStrategy = referenceRepairStrategySyncAsUsual
		}
	}

	if referenceRepairStrategy == referenceRepairStrategyReplace {
		if err := s.ensureChargeCanBeReplaced(ctx, existing); err != nil {
			return fmt.Errorf("reconciling subscription item[%s]: replacing charge[%s]: %w", target.UniqueID, existing.ID().ID, err)
		}

		// Replacement preserves the logical child reference while retiring the old physical
		// charge. Charge deletion remains visible to downstream consumers; economic history
		// and any user-managed overrides stay owned by the charge lifecycle, not this diff.
		if err := patches.AddDelete(target.UniqueID, existing); err != nil {
			return fmt.Errorf("adding delete patch for existing item[%s]: %w", existing.ID().ID, err)
		}

		if err := patches.AddCreate(*target); err != nil {
			return fmt.Errorf("adding create patch for target item[%s]: %w", target.UniqueID, err)
		}

		return nil
	}

	// Charge-backed targets do not use invoice-style semantic proration. The charge
	// stack materializes and prorates the charge state itself, so reconciliation only
	// needs to detect create/delete/period-shape changes here.
	//
	// In case of charges based sync, the flatfee charge is responsible for handling the omission
	// of empty invoice lines.
	if patches.GetLineEngineType() == billing.LineEngineTypeInvoice {
		if decision, err := semanticProrateDecision(existing, *target); err != nil {
			return err
		} else if decision.ShouldProrate {
			// Flat fee lines do not produce usage-based shrink/extend patches. Any period
			// change for a flat fee line is reconciled through ProratePatch so that the
			// service period and per-unit amount are updated together.
			return patches.AddProrate(existing, *target, existingPeriod, targetPeriod, decision.OriginalAmount, decision.TargetAmount)
		}
	}

	switch {
	case targetPeriod.To.Before(existingPeriod.To):
		return patches.AddShrink(target.UniqueID, existing, *target)
	case targetPeriod.To.After(existingPeriod.To):
		return patches.AddExtend(existing, *target)
	default:
		return nil
	}
}

func validateMatchedChargeOwnership(existing chargesmeta.Intent, target targetstate.StateItem) error {
	if existing.ManagedBy != billing.SubscriptionManagedLine {
		return errors.New("existing charge is not subscription-managed")
	}

	if existing.CustomerID != target.Subscription.CustomerId {
		return errors.New("existing charge customer does not match subscription customer")
	}

	if existing.Subscription == nil {
		return errors.New("existing charge is missing its subscription reference")
	}

	if existing.Subscription.SubscriptionID != target.Subscription.ID {
		return errors.New("subscription ID cannot be updated")
	}

	return nil
}

// filterInScopeLines removes target items that should not participate in
// reconciliation. We intentionally do this before diff planning so
// non-billable targets behave as absent targets and naturally reconcile to
// delete/no-op outcomes.
//
// Existing artifacts retain their persisted backend; only new targets use the
// default backend. Invoicing-backed targets are gated on GetExpectedLine(): if
// a target does not realize to an invoice line, it should behave as absent and
// naturally retire any existing invoice artifact. Charge-backed targets are
// filtered by billability only.
func filterInScopeLines(
	inScopeLines []targetstate.StateItem,
	persistedByUniqueID map[string]persistedstate.Item,
	patchCollections *patchCollectionRouter,
) ([]targetstate.StateItem, error) {
	out := make([]targetstate.StateItem, 0, len(inScopeLines))

	for _, line := range inScopeLines {
		if !line.IsBillable() {
			continue
		}

		var collection PatchCollection
		var err error
		if existing := persistedByUniqueID[line.UniqueID]; existing != nil {
			collection, err = patchCollections.GetCollectionFor(existing)
		} else {
			collection, err = patchCollections.ResolveDefaultCollection(line)
		}

		if err != nil {
			return nil, fmt.Errorf("resolving patch collection for line[%s]: %w", line.UniqueID, err)
		}

		if collection.GetLineEngineType().IsCharge() {
			out = append(out, line)
			continue
		}

		expectedLine, err := line.GetExpectedLine()
		if err != nil {
			return nil, fmt.Errorf("generating expected line[%s]: %w", line.UniqueID, err)
		}

		if expectedLine == nil {
			continue
		}

		out = append(out, line)
	}

	return out, nil
}

func (s *Service) Plan(ctx context.Context, input PlanInput) (*Plan, error) {
	if input.SubscriptionSettlementMode == productcatalog.CreditOnlySettlementMode && s.chargesService == nil {
		return nil, fmt.Errorf("credit only settlement mode is not supported without charges service enabled")
	}

	if len(input.Target.Items) == 0 && len(input.Persisted.ByUniqueID) == 0 {
		return &Plan{
			SubscriptionMaxGenerationTimeLimit: input.Target.MaxGenerationTimeLimit,
			BillingEndsAt:                      input.Target.BillingEndsAt,
		}, nil
	}

	patchCollections, err := newPatchCollectionRouter(
		patchCollectionRouterConfig{
			capacity:                 len(input.Target.Items) + len(input.Persisted.ByUniqueID),
			invoices:                 input.Persisted.Invoices,
			creditThenInvoiceEnabled: s.enableCreditThenInvoice,
			creditsEnabled:           s.chargesService != nil,
			featureGate:              s.featureGate,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("creating collection by type: %w", err)
	}

	if patchCollections == nil {
		return nil, fmt.Errorf("patchCollectionRouter is nil")
	}

	chargeReferencePatches := make(ChargeReferencePatches, len(input.Target.Items)+len(input.Persisted.ByUniqueID))

	persisted := input.Persisted
	inScopeLines, err := filterInScopeLines(input.Target.Items, persisted.ByUniqueID, patchCollections)
	if err != nil {
		return nil, fmt.Errorf("filtering in-scope lines: %w", err)
	}

	if len(inScopeLines) == 0 && len(persisted.ByUniqueID) == 0 {
		return &Plan{
			SubscriptionMaxGenerationTimeLimit: input.Target.MaxGenerationTimeLimit,
			BillingEndsAt:                      input.Target.BillingEndsAt,
		}, nil
	}

	inScopeLinesByUniqueID, unique := slicesx.UniqueGroupBy(inScopeLines, func(i targetstate.StateItem) string {
		return i.UniqueID
	})
	if !unique {
		return nil, fmt.Errorf("duplicate unique ids in the upcoming lines")
	}

	existingLineUniqueIDs := lo.Keys(persisted.ByUniqueID)
	inScopeLineUniqueIDs := lo.Keys(inScopeLinesByUniqueID)
	deletedLines, _ := lo.Difference(existingLineUniqueIDs, inScopeLineUniqueIDs)
	// Keep patch planning order stable between runs for logging, debugging and
	// testability. Downstream application does not depend on this ordering.
	slices.Sort(deletedLines)
	slices.Sort(inScopeLineUniqueIDs)

	for _, id := range deletedLines {
		line, ok := persisted.ByUniqueID[id]
		if !ok {
			return nil, fmt.Errorf("existing line[%s] not found in the existing lines", id)
		}

		patchCollection, err := patchCollections.GetCollectionFor(line)
		if err != nil {
			return nil, fmt.Errorf("getting patch collection for deleted line[%s]: %w", id, err)
		}

		if err := s.diffItem(ctx, nil, line, patchCollection, chargeReferencePatches); err != nil {
			return nil, fmt.Errorf("diffing deleted line[%s]: %w", id, err)
		}
	}

	for _, id := range inScopeLineUniqueIDs {
		targetLine := inScopeLinesByUniqueID[id]
		existingLine, ok := persisted.ByUniqueID[id]
		if !ok {
			// The line is not in the persisted state, so we need to fall back to the default collection essentially
			// forcing it to be created using the specified collection. This allows us to transition from invoicing based
			// upcoming lines to charges based provisioning in a graceful manner.
			defaultCollection, err := patchCollections.ResolveDefaultCollection(targetLine)
			if err != nil {
				return nil, fmt.Errorf("resolving default patch collection for new line[%s]: %w", id, err)
			}

			if err := s.diffItem(ctx, &targetLine, nil, defaultCollection, chargeReferencePatches); err != nil {
				return nil, fmt.Errorf("diffing new line[%s]: %w", id, err)
			}

			continue
		}

		patchCollection, err := patchCollections.GetCollectionFor(existingLine)
		if err != nil {
			return nil, fmt.Errorf("getting patch collection for existing line[%s]: %w", id, err)
		}

		if err := s.diffItem(ctx, &targetLine, existingLine, patchCollection, chargeReferencePatches); err != nil {
			return nil, fmt.Errorf("diffing existing line[%s]: %w", id, err)
		}
	}

	chargePatches, err := patchCollections.CollectChargePatches()
	if err != nil {
		return nil, fmt.Errorf("collecting charge patches: %w", err)
	}

	return &Plan{
		InvoicePatches:                     patchCollections.CollectInvoicePatches(),
		ChargeReferencePatches:             chargeReferencePatches,
		ChargePatches:                      chargePatches,
		Invoices:                           input.Persisted.Invoices,
		SubscriptionMaxGenerationTimeLimit: input.Target.MaxGenerationTimeLimit,
		BillingEndsAt:                      input.Target.BillingEndsAt,
	}, nil
}

func (s *Service) Apply(ctx context.Context, input ApplyInput) error {
	if err := input.Validate(); err != nil {
		return fmt.Errorf("validating input: %w", err)
	}

	if input.Plan == nil || input.Plan.IsEmpty() {
		return nil
	}

	patches := input.Plan.InvoicePatches
	invoicePatches := make([]invoiceupdater.Patch, 0, len(patches))

	for _, patch := range patches {
		newInvoicePatches, err := patch.GetInvoicePatches()
		if err != nil {
			return fmt.Errorf("getting invoice patches for patch[%s/%s]: %w", patch.Operation(), patch.UniqueReferenceID(), err)
		}

		invoicePatches = append(invoicePatches, newInvoicePatches...)
	}

	chargeReferencePatches, err := input.Plan.ChargeReferencePatches.asApplyPatchesInput(input.Customer)
	if err != nil {
		return fmt.Errorf("building charge reference patches: %w", err)
	}

	if input.DryRun {
		s.invoiceUpdater.LogPatches(invoicePatches, input.Plan.Invoices)
		logChargesPatches(ctx, s.logger, chargeReferencePatches)
		logChargesPatches(ctx, s.logger, input.Plan.ChargePatches)

		return nil
	}

	if err := s.invoiceUpdater.ApplyPatches(ctx, input.Customer, invoicePatches); err != nil {
		return fmt.Errorf("updating invoices: %w", err)
	}

	if !input.Plan.ChargeReferencePatches.IsEmpty() {
		if s.chargesService == nil {
			return fmt.Errorf("charges service is required when there are charge reference patches")
		}

		// Reference updates use a separate batch because ApplyPatches accepts one patch per
		// charge. Applying it first lets a subsequent shrink or extend operate on the repaired
		// ownership reference without coupling the two patch implementations.
		if err := s.chargesService.ApplyPatches(ctx, chargeReferencePatches); err != nil {
			return fmt.Errorf("updating charge subscription references: %w", err)
		}
	}

	if !input.Plan.ChargePatches.IsEmpty() {
		if s.chargesService != nil {
			// Let's finalize the input's global fields
			chargePatches := input.Plan.ChargePatches
			chargePatches.CustomerID = input.Customer

			if err := s.chargesService.ApplyPatches(ctx, chargePatches); err != nil {
				return fmt.Errorf("updating charges: %w", err)
			}
		} else {
			return fmt.Errorf("charges service is required when there are charge patches")
		}
	}

	return nil
}
