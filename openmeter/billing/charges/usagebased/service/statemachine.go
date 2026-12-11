package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/costbasis"
	chargestatemachine "github.com/openmeterio/openmeter/openmeter/billing/charges/statemachine"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagebasedrating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	usagebasedrun "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/run"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
)

// typedCharge is a settlement mode specific usage-based charge the state
// machine can hold: CreditThenInvoiceCharge or CreditsOnlyCharge.
type typedCharge[C any] interface {
	chargestatemachine.ChargeLike[C, usagebased.ChargeBase, usagebased.Status]
	usagebased.ChargeAccessor
}

type stateMachine[C typedCharge[C]] struct {
	*chargestatemachine.Machine[C, usagebased.ChargeBase, usagebased.Status]

	Logger *slog.Logger

	Adapter usagebased.Adapter
	Rater   usagebasedrating.Service
	Runs    *usagebasedrun.Service

	CustomerBillingProfile billing.CustomerBillingProfile
	FeatureMeters          billingfeaturemeter.FeatureMeters
	CurrencyCalculator     currencyx.Currency
	CostBasisResolver      costbasis.Resolver
}

type StateMachine = chargestatemachine.StateMachine[usagebased.Charge]

// GetCharge hides the typed charge of the embedded machine, so callers get the
// same charge type for both settlement modes.
func (s *stateMachine[C]) GetCharge() usagebased.Charge {
	return s.Charge.AsCharge()
}

type StateMachineConfig struct {
	Charge                 usagebased.Charge
	Adapter                usagebased.Adapter
	Rater                  usagebasedrating.Service
	Runs                   *usagebasedrun.Service
	Logger                 *slog.Logger
	CustomerBillingProfile billing.CustomerBillingProfile
	FeatureMeters          billingfeaturemeter.FeatureMeters
	CurrencyCalculator     currencyx.Currency
	CostBasisResolver      costbasis.Resolver
}

func (c StateMachineConfig) Validate() error {
	var errs []error

	if err := c.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if c.Adapter == nil {
		errs = append(errs, errors.New("adapter is required"))
	}

	if c.Rater == nil {
		errs = append(errs, errors.New("rater is required"))
	}

	if c.Runs == nil {
		errs = append(errs, errors.New("run service is required"))
	}

	if c.CustomerBillingProfile.Customer == nil {
		errs = append(errs, errors.New("expanded customer is required"))
	}

	if err := c.CustomerBillingProfile.EffectiveProfile.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("merged profile is required: %w", err))
	}

	if c.FeatureMeters == nil {
		errs = append(errs, errors.New("feature meters are required"))
	}

	if c.CurrencyCalculator == nil {
		return fmt.Errorf("currency calculator is required")
	}

	if c.CurrencyCalculator != nil {
		if err := c.CurrencyCalculator.Validate(); err != nil {
			return fmt.Errorf("currency calculator: %w", err)
		}
	}

	if c.CostBasisResolver == nil {
		errs = append(errs, errors.New("cost basis resolver is required"))
	}

	return errors.Join(errs...)
}

func newStateMachineBase[C typedCharge[C]](
	config StateMachineConfig,
	asTypedCharge func(usagebased.Charge) (C, error),
	updateBaseHandlers ...chargestatemachine.UpdateBaseHandler[usagebased.ChargeBase],
) (*stateMachine[C], error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}

	charge, err := asTypedCharge(config.Charge)
	if err != nil {
		return nil, fmt.Errorf("charge: %w", err)
	}

	out := &stateMachine[C]{
		Logger:                 lo.CoalesceOrEmpty(config.Logger, slog.Default()),
		Adapter:                config.Adapter,
		Rater:                  config.Rater,
		Runs:                   config.Runs,
		CustomerBillingProfile: config.CustomerBillingProfile,
		FeatureMeters:          config.FeatureMeters,
		CurrencyCalculator:     config.CurrencyCalculator,
		CostBasisResolver:      config.CostBasisResolver,
	}

	machine, err := chargestatemachine.New(chargestatemachine.Config[C, usagebased.ChargeBase, usagebased.Status]{
		Charge:             charge,
		UpdateBaseHandlers: updateBaseHandlers,
		Persistence: chargestatemachine.Persistence[C, usagebased.ChargeBase]{
			UpdateBase: out.Adapter.UpdateCharge,
			Refetch: func(ctx context.Context, chargeID meta.ChargeID) (C, error) {
				refetched, err := out.Adapter.GetByID(ctx, usagebased.GetByIDInput{
					ChargeID: chargeID,
					Expands:  meta.Expands{meta.ExpandRealizations},
				})
				if err != nil {
					return lo.Empty[C](), err
				}

				return asTypedCharge(refetched)
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("new machine: %w", err)
	}

	out.Machine = machine

	return out, nil
}

// mutateIntentLayer mutates the requested intent layer, creating a new override
// layer first when the target is override and the charge has no override yet.
func (s *stateMachine[C]) mutateIntentLayer(ctx context.Context, target meta.ChangeTarget, editFn func(*usagebased.IntentMutableFields) error) error {
	chargeBase := s.Charge.GetBase()

	switch target {
	case meta.ChangeTargetBase:
		if err := chargeBase.Intent.Mutate(meta.ChangeTargetBase, func(fields *usagebased.IntentMutableFields) error {
			return mutateUsageBasedIntentFields(fields, editFn)
		}); err != nil {
			return fmt.Errorf("mutating base intent: %w", err)
		}

		s.Charge = s.Charge.WithBase(chargeBase)
	case meta.ChangeTargetOverride:
		if chargeBase.Intent.HasOverrideLayer() {
			if err := chargeBase.Intent.Mutate(meta.ChangeTargetOverride, func(fields *usagebased.IntentMutableFields) error {
				return mutateUsageBasedIntentFields(fields, editFn)
			}); err != nil {
				return fmt.Errorf("mutating override intent: %w", err)
			}

			s.Charge = s.Charge.WithBase(chargeBase)

			return nil
		}

		overrideFields := chargeBase.Intent.GetEffectiveIntent().IntentMutableFields
		if err := mutateUsageBasedIntentFields(&overrideFields, editFn); err != nil {
			return err
		}

		overrideFields = overrideFields.Normalized()
		if err := overrideFields.Validate(); err != nil {
			return fmt.Errorf("validating override intent: %w", err)
		}

		base, err := s.Adapter.CreateChargeOverride(ctx, chargeBase, overrideFields)
		if err != nil {
			return fmt.Errorf("creating override intent: %w", err)
		}

		s.Charge = s.Charge.WithBase(base)
	default:
		return fmt.Errorf("invalid change target: %s", target)
	}

	return nil
}

func mutateUsageBasedIntentFields(fields *usagebased.IntentMutableFields, editFn func(*usagebased.IntentMutableFields) error) error {
	if err := editFn(fields); err != nil {
		return err
	}

	fields.Discounts = fields.Discounts.UpsertCorrelationIDs()

	return nil
}

// setOverrideIntent replaces the complete mutable override snapshot while
// preserving the charge's base intent.
func (s *stateMachine[C]) setOverrideIntent(ctx context.Context, patch usagebased.PatchSetOverride) error {
	target, err := patch.GetTargetLayer(s.Charge.GetBase().Intent)
	if err != nil {
		return fmt.Errorf("getting patch target layer: %w", err)
	}

	fields := patch.GetIntentMutableFields()
	if err := s.mutateIntentLayer(ctx, target, func(current *usagebased.IntentMutableFields) error {
		*current = fields
		return nil
	}); err != nil {
		return fmt.Errorf("setting usage-based override intent: %w", err)
	}

	return nil
}

func (s *stateMachine[C]) UnsupportedSetOverrideOperation(_ context.Context, _ usagebased.PatchSetOverride) error {
	return models.NewGenericPreConditionFailedError(
		fmt.Errorf("cannot set override for usage-based charge in status %s; retry after billing advances", s.Charge.GetStatus()),
	)
}

// clearOverrideIntent removes the effective override layer so the current base
// intent becomes customer-facing again. State-machine transitions own
// reconciling the restored intent's lifecycle, including deletion.
func (s *stateMachine[C]) clearOverrideIntent(ctx context.Context) error {
	chargeBase := s.Charge.GetBase()

	if !chargeBase.Intent.HasOverrideLayer() {
		return errors.New("clearing usage-based override intent: override intent is required")
	}

	base, err := s.Adapter.DeleteChargeOverride(ctx, chargeBase)
	if err != nil {
		return fmt.Errorf("deleting usage-based override intent: %w", err)
	}

	s.Charge = s.Charge.WithBase(base)

	return nil
}

func (s *stateMachine[C]) IsBaseIntentDeleted() bool {
	return s.Charge.GetBase().Intent.GetBaseIntent().IntentDeletedAt != nil
}

// ClearOverrideFromDeletedBase removes a redundant override from a charge whose
// source intent and lifecycle are already deleted. Deletion reconciliation has
// already completed, so it must not be repeated.
func (s *stateMachine[C]) ClearOverrideFromDeletedBase(ctx context.Context, _ meta.PatchClearOverride) error {
	if err := s.clearOverrideIntent(ctx); err != nil {
		return err
	}

	if s.Charge.GetBase().Intent.GetDeletedAt() == nil {
		return errors.New("clearing usage-based override did not restore the deleted base intent")
	}

	return nil
}

func (s *stateMachine[C]) UnsupportedClearOverrideOperation(_ context.Context, _ meta.PatchClearOverride) error {
	return models.NewGenericPreConditionFailedError(
		fmt.Errorf("cannot clear override for usage-based charge in status %s; retry after billing advances", s.Charge.GetStatus()),
	)
}

// rejectHiddenIntentTarget prevents lifecycle state machines from processing a
// hidden source intent. When an override layer exists, the override is the
// active customer-facing charge: it owns status transitions, realization runs,
// credit corrections, and invoice patches. Subscription-owned base/source
// changes must be applied before state-machine dispatch by service-level
// reconciliation, not interpreted as lifecycle events.
func (s *stateMachine[C]) rejectHiddenIntentTarget(target meta.ChangeTarget) error {
	if target == meta.ChangeTargetBase && s.Charge.GetBase().Intent.HasOverrideLayer() {
		return models.NewGenericPreConditionFailedError(
			fmt.Errorf("cannot mutate hidden base intent while override intent is active"),
		)
	}

	return nil
}

func (s *stateMachine[C]) IsManuallyManagedBeforeServicePeriod() bool {
	return s.Charge.GetBase().Intent.GetBaseManagedBy() == billing.ManuallyManagedLine && !s.IsInsideServicePeriod()
}

func (s *stateMachine[C]) IsInsideServicePeriod() bool {
	return !clock.Now().Before(s.Charge.GetBase().Intent.GetEffectiveServicePeriod().From)
}

func (s *stateMachine[C]) IsAfterServicePeriod() bool {
	return !clock.Now().Before(s.Charge.GetBase().Intent.GetEffectiveServicePeriod().To)
}

func (s *stateMachine[C]) AdvanceAfterServicePeriodTo(ctx context.Context) error {
	chargeBase := s.Charge.GetBase()
	chargeBase.State.AdvanceAfter = lo.ToPtr(meta.NormalizeTimestamp(chargeBase.Intent.GetEffectiveServicePeriod().To))
	s.Charge = s.Charge.WithBase(chargeBase)

	return nil
}

func (s *stateMachine[C]) SyncFeatureIDFromFeatureMeter(ctx context.Context) error {
	chargeBase := s.Charge.GetBase()

	if chargeBase.State.FeatureID != "" && !chargeBase.ValidationIssues.HasComponent(billing.ValidationComponentProductCatalog) {
		return nil
	}

	featureMeter, err := s.FeatureMeters.Get(chargeBase)
	if err != nil {
		return err
	}

	if chargeBase.State.FeatureID == "" {
		chargeBase.State.FeatureID = featureMeter.Feature.ID
	}

	chargeBase.ValidationIssues = chargeBase.ValidationIssues.WithoutComponent(billing.ValidationComponentProductCatalog)
	s.Charge = s.Charge.WithBase(chargeBase)

	return nil
}

func (s *stateMachine[C]) AdvanceAfterServicePeriodFrom(ctx context.Context) error {
	chargeBase := s.Charge.GetBase()
	chargeBase.State.AdvanceAfter = lo.ToPtr(meta.NormalizeTimestamp(chargeBase.Intent.GetEffectiveServicePeriod().From))
	s.Charge = s.Charge.WithBase(chargeBase)

	return nil
}

func (s *stateMachine[C]) AdvanceAfterCollectionPeriodEnd(ctx context.Context) error {
	snapshotAfter, err := s.getCurrentRunSnapshotAfter()
	if err != nil {
		return err
	}

	chargeBase := s.Charge.GetBase()
	chargeBase.State.AdvanceAfter = lo.ToPtr(snapshotAfter)
	s.Charge = s.Charge.WithBase(chargeBase)

	return nil
}

func (s *stateMachine[C]) IsAfterCollectionPeriod(ctx context.Context, _ ...any) bool {
	snapshotAfter, err := s.getCurrentRunSnapshotAfter()
	if err != nil {
		s.Logger.ErrorContext(ctx, "failed to get snapshot after", "error", err, "customerID", s.Charge.GetBase().Intent.GetCustomerID())
		return false
	}

	return !clock.Now().Before(snapshotAfter)
}

func (s *stateMachine[C]) getFinalRunStoredAtLT() (time.Time, error) {
	collectionPeriod := s.CustomerBillingProfile.EffectiveProfile.WorkflowConfig.Collection.Interval
	storedAtLT, _ := collectionPeriod.AddTo(s.Charge.GetBase().Intent.GetEffectiveServicePeriod().To)

	return meta.NormalizeTimestamp(storedAtLT), nil
}

func (s *stateMachine[C]) getCurrentRunSnapshotAfter() (time.Time, error) {
	if s.Charge.GetBase().State.CurrentRealizationRunID == nil {
		return time.Time{}, fmt.Errorf("no realization run in progress [charge_id=%s]", s.Charge.GetChargeID().ID)
	}

	currentRun, err := s.Charge.GetCurrentRealizationRunBase()
	if err != nil {
		return time.Time{}, fmt.Errorf("get current realization run: %w", err)
	}

	recognizedRevenue, err := s.Charge.GetRevenueRecognitionBases().GetByRealizationRun(currentRun)
	if err != nil {
		return time.Time{}, fmt.Errorf("get current realization run: %w", err)
	}

	return meta.NormalizeTimestamp(recognizedRevenue.StoredAtLT.Add(usagebased.InternalCollectionPeriod)), nil
}
