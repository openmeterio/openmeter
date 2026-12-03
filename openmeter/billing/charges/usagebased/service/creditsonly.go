package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/alpacahq/alpacadecimal"
	"github.com/qmuntal/stateless"
	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditreconciliation"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagebasedrating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	usagebasedrun "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/run"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/statelessx"
)

type CreditsOnlyStateMachine struct {
	*stateMachine
}

func NewCreditsOnlyStateMachine(config StateMachineConfig) (*CreditsOnlyStateMachine, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("validate: %w", err)
	}

	if config.Charge.Intent.GetSettlementMode() != productcatalog.CreditOnlySettlementMode {
		return nil, fmt.Errorf("charge %s is not credit_only", config.Charge.ID)
	}

	stateMachine, err := newStateMachineBase(config)
	if err != nil {
		return nil, fmt.Errorf("new state machine: %w", err)
	}

	out := CreditsOnlyStateMachine{
		stateMachine: stateMachine,
	}

	out.configureStates()

	return &out, nil
}

func (s *CreditsOnlyStateMachine) configureStates() {
	s.Configure(usagebased.StatusCreated).
		Permit(
			meta.TriggerNext,
			usagebased.StatusActive,
			statelessx.BoolFn(s.IsInsideServicePeriod),
		).
		Permit(meta.TriggerClearOverride, usagebased.StatusDeletedClearOverride, statelessx.BoolFn(s.IsBaseIntentDeleted)).
		InternalTransition(meta.TriggerDelete, statelessx.WithParameters(s.DeleteCharge)).
		InternalTransition(meta.TriggerSetOverride, statelessx.WithParameters(s.SetOverride)).
		InternalTransition(meta.TriggerClearOverride, statelessx.WithParameters(s.ClearOverride), statelessx.BoolFn(statelessx.Not(s.IsBaseIntentDeleted))).
		InternalTransition(meta.TriggerExtend, statelessx.WithParameters(argAsPeriodPatch[meta.PatchExtend](s.patchCreatedChargePeriod))).
		InternalTransition(meta.TriggerShrink, statelessx.WithParameters(argAsPeriodPatch[meta.PatchShrink](s.patchCreatedChargePeriod))).
		OnActive(
			s.AdvanceAfterServicePeriodFrom,
		)

	s.Configure(usagebased.StatusActive).
		Permit(
			meta.TriggerNext,
			usagebased.StatusActiveRealizationStarted,
			statelessx.BoolFn(s.IsAfterServicePeriod),
		).
		Permit(meta.TriggerClearOverride, usagebased.StatusDeletedClearOverride, statelessx.BoolFn(s.IsBaseIntentDeleted)).
		InternalTransition(meta.TriggerDelete, statelessx.WithParameters(s.DeleteCharge)).
		InternalTransition(meta.TriggerSetOverride, statelessx.WithParameters(s.SetOverride)).
		InternalTransition(meta.TriggerClearOverride, statelessx.WithParameters(s.ClearOverride), statelessx.BoolFn(statelessx.Not(s.IsBaseIntentDeleted))).
		InternalTransition(meta.TriggerExtend, statelessx.WithParameters(s.ExtendCharge)).
		InternalTransition(meta.TriggerShrink, statelessx.WithParameters(s.ShrinkCharge)).
		OnActive(
			statelessx.AllOf(
				s.SyncFeatureIDFromFeatureMeter,
				s.AdvanceAfterServicePeriodTo,
			),
		)

	s.Configure(usagebased.StatusActiveRealizationStarted).
		Permit(
			meta.TriggerNext,
			usagebased.StatusActiveRealizationWaitingForCollection,
		).
		Permit(meta.TriggerClearOverride, usagebased.StatusDeletedClearOverride, statelessx.BoolFn(s.IsBaseIntentDeleted)).
		InternalTransition(meta.TriggerDelete, statelessx.WithParameters(s.DeleteCharge)).
		InternalTransition(meta.TriggerSetOverride, statelessx.WithParameters(s.SetOverride)).
		Permit(meta.TriggerClearOverride, usagebased.StatusActiveClearOverride, statelessx.BoolFn(statelessx.Not(s.IsBaseIntentDeleted))).
		InternalTransition(meta.TriggerExtend, statelessx.WithParameters(s.ExtendCharge)).
		InternalTransition(meta.TriggerShrink, statelessx.WithParameters(s.ShrinkCharge)).
		OnActive(
			s.StartFinalRealizationRun,
		)

	s.Configure(usagebased.StatusActiveRealizationWaitingForCollection).
		Permit(
			meta.TriggerNext,
			usagebased.StatusActiveRealizationProcessing,
			s.IsAfterCollectionPeriod,
		).
		Permit(meta.TriggerClearOverride, usagebased.StatusDeletedClearOverride, statelessx.BoolFn(s.IsBaseIntentDeleted)).
		InternalTransition(meta.TriggerDelete, statelessx.WithParameters(s.DeleteCharge)).
		InternalTransition(meta.TriggerSetOverride, statelessx.WithParameters(s.SetOverride)).
		Permit(meta.TriggerClearOverride, usagebased.StatusActiveClearOverride, statelessx.BoolFn(statelessx.Not(s.IsBaseIntentDeleted))).
		InternalTransition(meta.TriggerExtend, statelessx.WithParameters(s.ExtendCharge)).
		InternalTransition(meta.TriggerShrink, statelessx.WithParameters(s.ShrinkCharge)).
		// TODO: Transition to a failed state if the collection period end is not set
		OnActive(s.AdvanceAfterCollectionPeriodEnd)

	s.Configure(usagebased.StatusActiveRealizationProcessing).
		Permit(
			meta.TriggerNext,
			usagebased.StatusActiveRealizationCompleted,
		).
		Permit(meta.TriggerClearOverride, usagebased.StatusDeletedClearOverride, statelessx.BoolFn(s.IsBaseIntentDeleted)).
		InternalTransition(meta.TriggerDelete, statelessx.WithParameters(s.DeleteCharge)).
		InternalTransition(meta.TriggerSetOverride, statelessx.WithParameters(s.UnsupportedSetOverrideOperation)).
		InternalTransition(meta.TriggerClearOverride, statelessx.WithParameters(s.UnsupportedClearOverrideOperation), statelessx.BoolFn(statelessx.Not(s.IsBaseIntentDeleted))).
		OnActive(
			s.FinalizeRealizationRun,
		)

	s.Configure(usagebased.StatusActiveRealizationCompleted).
		Permit(
			meta.TriggerNext,
			usagebased.StatusFinal,
		).
		Permit(meta.TriggerClearOverride, usagebased.StatusDeletedClearOverride, statelessx.BoolFn(s.IsBaseIntentDeleted)).
		InternalTransition(meta.TriggerDelete, statelessx.WithParameters(s.DeleteCharge)).
		InternalTransition(meta.TriggerSetOverride, statelessx.WithParameters(s.SetOverride)).
		Permit(meta.TriggerClearOverride, usagebased.StatusActiveClearOverride, statelessx.BoolFn(statelessx.Not(s.IsBaseIntentDeleted))).
		InternalTransition(meta.TriggerExtend, statelessx.WithParameters(s.ExtendCharge)).
		InternalTransition(meta.TriggerShrink, statelessx.WithParameters(s.ShrinkCharge))

	s.Configure(usagebased.StatusFinal).
		Permit(meta.TriggerClearOverride, usagebased.StatusDeletedClearOverride, statelessx.BoolFn(s.IsBaseIntentDeleted)).
		InternalTransition(meta.TriggerDelete, statelessx.WithParameters(s.DeleteCharge)).
		InternalTransition(meta.TriggerSetOverride, statelessx.WithParameters(s.SetOverride)).
		Permit(meta.TriggerClearOverride, usagebased.StatusActiveClearOverride, statelessx.BoolFn(statelessx.Not(s.IsBaseIntentDeleted))).
		InternalTransition(meta.TriggerExtend, statelessx.WithParameters(s.ExtendCharge)).
		InternalTransition(meta.TriggerShrink, statelessx.WithParameters(s.ShrinkCharge)).
		OnActive(s.ClearAdvanceAfter)

	s.Configure(usagebased.StatusDeleted).
		InternalTransition(meta.TriggerSetOverride, statelessx.WithParameters(s.UnsupportedSetOverrideOperation)).
		Permit(meta.TriggerClearOverride, usagebased.StatusActiveClearOverride, statelessx.BoolFn(statelessx.Not(s.IsBaseIntentDeleted))).
		InternalTransition(meta.TriggerClearOverride, statelessx.WithParameters(s.ClearOverrideFromDeletedBase), statelessx.BoolFn(s.IsBaseIntentDeleted))

	s.Configure(usagebased.StatusActiveClearOverride).
		PermitDynamic(meta.TriggerNext, s.ResolveStateAfterClearOverride).
		OnActive(s.ActiveClearOverride)

	s.Configure(usagebased.StatusDeletedClearOverride).
		Permit(meta.TriggerNext, usagebased.StatusDeleted).
		OnActive(s.ClearDeletedChargeOverride)
}

func (s *CreditsOnlyStateMachine) ClearAdvanceAfter(ctx context.Context) error {
	s.Charge.State.AdvanceAfter = nil
	return nil
}

func (s *CreditsOnlyStateMachine) SetOverride(ctx context.Context, patch usagebased.PatchSetOverride) error {
	if err := s.setOverrideIntent(ctx, patch); err != nil {
		return err
	}

	if s.Charge.Status == usagebased.StatusCreated {
		return s.AdvanceAfterServicePeriodFrom(ctx)
	}

	if err := s.voidAllRuns(ctx); err != nil {
		return err
	}

	return s.persistActivePeriodPatch(ctx)
}

func (s *CreditsOnlyStateMachine) ClearOverride(ctx context.Context, _ meta.PatchClearOverride) error {
	return s.ActiveClearOverride(ctx)
}

func (s *CreditsOnlyStateMachine) ActiveClearOverride(ctx context.Context) error {
	if err := s.clearOverrideIntent(ctx); err != nil {
		return err
	}

	if s.Charge.Intent.GetBaseIntent().IntentDeletedAt != nil {
		return errors.New("clearing usage-based override unexpectedly restored a deleted base intent")
	}

	if err := s.voidAllRuns(ctx); err != nil {
		return err
	}

	s.Charge.State.CurrentRealizationRunID = nil

	return nil
}

func (s *CreditsOnlyStateMachine) ResolveStateAfterClearOverride(_ context.Context, _ ...any) (stateless.State, error) {
	if clock.Now().Before(s.Charge.Intent.GetEffectiveServicePeriod().From) {
		return usagebased.StatusCreated, nil
	}

	return usagebased.StatusActive, nil
}

func (s *CreditsOnlyStateMachine) ClearDeletedChargeOverride(ctx context.Context) error {
	if err := s.clearOverrideIntent(ctx); err != nil {
		return err
	}

	if s.Charge.Intent.GetDeletedAt() == nil {
		return errors.New("clearing usage-based override did not restore a deleted base intent")
	}

	if err := s.reconcileDeletedCharge(ctx, meta.RefundAsCreditsDeletePolicy); err != nil {
		return err
	}

	return nil
}

func (s *CreditsOnlyStateMachine) DeleteCharge(ctx context.Context, patch meta.PatchDelete) error {
	deletedAt := lo.ToPtr(clock.Now())
	target, err := patch.GetTargetLayer(s.Charge.Intent)
	if err != nil {
		return fmt.Errorf("getting patch target layer: %w", err)
	}

	if err := s.rejectHiddenIntentTarget(target); err != nil {
		return err
	}

	if err := s.mutateIntentLayer(ctx, target, func(fields *usagebased.IntentMutableFields) error {
		fields.IntentDeletedAt = deletedAt
		return nil
	}); err != nil {
		return fmt.Errorf("deleting intent: %w", err)
	}

	s.Charge.Status = usagebased.StatusDeleted
	if err := s.reconcileDeletedCharge(ctx, patch.GetPolicy()); err != nil {
		return err
	}

	return nil
}

func (s *CreditsOnlyStateMachine) reconcileDeletedCharge(ctx context.Context, policy meta.PatchDeletePolicy) error {
	if policy.CreditRefundPolicy == meta.CreditRefundPolicyCorrect {
		for _, run := range s.Charge.Realizations {
			runBase := run.GetBase()

			records, err := s.Charge.GetRealizationRunRecords(run)
			if err != nil {
				return fmt.Errorf("get records for run %s: %w", runBase.ID.ID, err)
			}

			if err := s.Runs.CorrectAllCreditRealizations(ctx, usagebasedrun.CreditReconciliationHandlerInput{
				Charge:                s.Charge,
				RealizationRunRecords: records,
				AllocateAt:            runBase.ServicePeriodTo,
			}); err != nil {
				return fmt.Errorf("correct credits for run %s: %w", runBase.ID.ID, err)
			}
		}
	}

	if err := s.Adapter.DeleteCharge(ctx, s.Charge); err != nil {
		return fmt.Errorf("delete charge: %w", err)
	}

	if err := s.RefetchCharge(ctx); err != nil {
		return fmt.Errorf("refetch deleted charge: %w", err)
	}

	return nil
}

func (s *CreditsOnlyStateMachine) ExtendCharge(ctx context.Context, patch meta.PatchExtend) error {
	if err := s.applyPeriodPatch(patch); err != nil {
		return err
	}

	if err := s.voidAllRuns(ctx); err != nil {
		return err
	}

	return s.persistActivePeriodPatch(ctx)
}

func (s *CreditsOnlyStateMachine) ShrinkCharge(ctx context.Context, patch meta.PatchShrink) error {
	if err := s.applyPeriodPatch(patch); err != nil {
		return err
	}

	if err := s.voidAllRuns(ctx); err != nil {
		return err
	}

	return s.persistActivePeriodPatch(ctx)
}

func (s *CreditsOnlyStateMachine) applyPeriodPatch(patch periodPatch) error {
	target, err := patch.GetTargetLayer(s.Charge.Intent)
	if err != nil {
		return fmt.Errorf("getting patch target layer: %w", err)
	}

	if err := s.rejectHiddenIntentTarget(target); err != nil {
		return err
	}

	if err := s.Charge.Intent.Mutate(target, func(fields *usagebased.IntentMutableFields) error {
		if err := patch.ValidateWith(fields.IntentMutableFields); err != nil {
			return fmt.Errorf("validate %s patch: %w", patch.Op(), err)
		}

		fields.ServicePeriod.To = patch.GetNewServicePeriodTo()
		fields.FullServicePeriod.To = patch.GetNewFullServicePeriodTo()
		fields.BillingPeriod.To = patch.GetNewBillingPeriodTo()
		fields.InvoiceAt = patch.GetNewInvoiceAt()

		return nil
	}); err != nil {
		return fmt.Errorf("mutating %s intent: %w", target, err)
	}

	return nil
}

func (s *CreditsOnlyStateMachine) patchCreatedChargePeriod(ctx context.Context, patch periodPatch) error {
	if err := s.applyPeriodPatch(patch); err != nil {
		return err
	}

	s.Charge.State.AdvanceAfter = lo.ToPtr(meta.NormalizeTimestamp(s.Charge.Intent.GetEffectiveServicePeriod().From))

	return nil
}

func argAsPeriodPatch[T periodPatch](fn func(context.Context, periodPatch) error) func(context.Context, T) error {
	return func(ctx context.Context, arg T) error {
		return fn(ctx, arg)
	}
}

func (s *CreditsOnlyStateMachine) persistActivePeriodPatch(ctx context.Context) error {
	s.Charge.Status = usagebased.StatusActive
	s.Charge.State.CurrentRealizationRunID = nil
	s.Charge.State.AdvanceAfter = lo.ToPtr(meta.NormalizeTimestamp(s.Charge.Intent.GetEffectiveServicePeriod().To))

	updatedBase, err := s.Adapter.UpdateCharge(ctx, s.Charge.ChargeBase)
	if err != nil {
		return fmt.Errorf("update charge after period patch: %w", err)
	}

	s.Charge.ChargeBase = updatedBase

	return nil
}

func (s *CreditsOnlyStateMachine) voidAllRuns(ctx context.Context) error {
	// Credit-only usage-based charges currently have one realization run for the
	// whole service period. Void every run until periodic reconciliation and
	// progressive "billing" are implemented for usage-based charges.
	for _, run := range s.Charge.Realizations {
		if run.IsVoidedBillingHistory() {
			continue
		}

		if _, err := s.voidRealizationRun(ctx, run); err != nil {
			return err
		}
	}

	return nil
}

func (s *CreditsOnlyStateMachine) voidRealizationRun(ctx context.Context, run usagebased.RealizationRun) (usagebased.RealizationRun, error) {
	runBase := run.GetBase()

	records, err := s.Charge.GetRealizationRunRecords(run)
	if err != nil {
		return usagebased.RealizationRun{}, fmt.Errorf("get records for run %s: %w", runBase.ID.ID, err)
	}

	if err := s.Runs.CorrectAllCreditRealizations(ctx, usagebasedrun.CreditReconciliationHandlerInput{
		Charge:                s.Charge,
		RealizationRunRecords: records,
		AllocateAt:            runBase.ServicePeriodTo,
	}); err != nil {
		return usagebased.RealizationRun{}, fmt.Errorf("correct credits for run %s: %w", runBase.ID.ID, err)
	}

	row, err := s.Adapter.UpdateRealizationRun(ctx, usagebased.UpdateRealizationRunInput{
		ID:        records.RunID(),
		DeletedAt: mo.Some(lo.ToPtr(clock.Now())),
	})
	if err != nil {
		return usagebased.RealizationRun{}, fmt.Errorf("void realization run %s: %w", runBase.ID.ID, err)
	}

	records, err = records.WithRow(row)
	if err != nil {
		return usagebased.RealizationRun{}, fmt.Errorf("apply voided realization run %s: %w", row.ID.ID, err)
	}

	if err := s.Charge.SetRealizationRunRecords(records); err != nil {
		return usagebased.RealizationRun{}, fmt.Errorf("update voided realization run %s: %w", row.ID.ID, err)
	}

	return records.Run, nil
}

func (s *CreditsOnlyStateMachine) StartFinalRealizationRun(ctx context.Context) error {
	if s.Charge.State.CurrentRealizationRunID != nil {
		return nil
	}

	storedAtLT, err := s.getFinalRunStoredAtLT()
	if err != nil {
		return fmt.Errorf("get stored at lt: %w", err)
	}

	featureMeter, err := s.FeatureMeters.Get(s.Charge)
	if err != nil {
		return err
	}

	result, err := s.Runs.CreateRatedRun(ctx, usagebasedrun.CreateRatedRunInput{
		Charge:                 s.Charge,
		CustomerBillingProfile: s.CustomerBillingProfile,
		FeatureMeter:           featureMeter,
		Type:                   usagebased.RealizationRunTypeFinalRealization,
		StoredAtLT:             storedAtLT,
		ServicePeriodTo:        meta.NormalizeTimestamp(s.Charge.Intent.GetEffectiveServicePeriod().To),
		CurrencyCalculator:     s.CurrencyCalculator,
	})
	ratingIssues, err := billing.ToValidationIssues(err, billing.RequireWarningsOnly())
	if err != nil {
		return err
	}

	s.Charge = result.Charge
	s.Charge.ValidationIssues, _ = replaceValidationIssueComponent(
		s.Charge.ValidationIssues,
		billing.ValidationComponentBillingRating,
		ratingIssues,
	)

	return nil
}

func (s *CreditsOnlyStateMachine) FinalizeRealizationRun(ctx context.Context) error {
	if s.Charge.State.CurrentRealizationRunID == nil {
		return fmt.Errorf("no realization run in progress [charge_id=%s]", s.Charge.ID)
	}

	currentRecords, err := s.Charge.GetCurrentRealizationRunRecords()
	if err != nil {
		return fmt.Errorf("get current realization run: %w", err)
	}

	currentRunBase := currentRecords.Run.GetBase()
	currentRevenueBase := currentRecords.RecognizedRevenue.GetBase()

	storedAtLT := meta.NormalizeTimestamp(currentRevenueBase.StoredAtLT)

	featureMeter, err := s.FeatureMeters.Get(s.Charge)
	if err != nil {
		return err
	}

	ratingResult, err := s.Rater.GetDetailedRatingForUsage(ctx, usagebasedrating.GetDetailedRatingForUsageInput{
		Charge:          s.Charge,
		StoredAtLT:      storedAtLT,
		ServicePeriodTo: currentRunBase.ServicePeriodTo,
		Customer:        s.CustomerBillingProfile,
		FeatureMeter:    featureMeter,
	})
	ratingIssues, err := billing.ToValidationIssues(err, billing.RequireWarningsOnly())
	if err != nil {
		return fmt.Errorf("get detailed rating for usage: %w", err)
	}

	currentTotals := ratingResult.Totals.RoundToPrecision(s.CurrencyCalculator)
	targetCreditsTotal := currentTotals.Total

	if _, err := creditreconciliation.Reconcile(ctx, creditreconciliation.ReconcileInput{
		TargetAmount:    targetCreditsTotal,
		ExactAllocation: true,
		Handler: s.Runs.NewChargeCurrencyCreditReconciliationHandler(usagebasedrun.CreditReconciliationHandlerInput{
			Charge:                s.Charge,
			RealizationRunRecords: currentRecords,
			AllocateAt:            currentRunBase.ServicePeriodTo,
		}),
	}); err != nil {
		return fmt.Errorf("reconcile lifecycle: %w", err)
	}

	currentTotals.CreditsTotal = currentTotals.CreditsTotal.Add(targetCreditsTotal)
	currentTotals.Total = alpacadecimal.Zero

	if err := s.Adapter.UpsertRunDetailedLines(ctx, usagebased.UpsertRunDetailedLinesInput{
		ChargeID:      s.Charge.GetChargeID(),
		RunID:         currentRecords.RunID(),
		DetailedLines: ratingResult.DetailedLines,
	}); err != nil {
		return fmt.Errorf("upsert run detailed lines: %w", err)
	}

	// The communicated usage owns the detailed lines; the recognized revenue
	// record mirrors them as its snapshot.
	currentRunBase.DetailedLines = mo.Some(ratingResult.DetailedLines)
	currentRevenueBase.DetailedLines = mo.Some(ratingResult.DetailedLines)
	currentRecords.Run = currentRecords.Run.WithBase(currentRunBase)
	currentRecords.RecognizedRevenue = currentRecords.RecognizedRevenue.WithBase(currentRevenueBase)

	currentRunRow, err := s.Adapter.UpdateRealizationRun(ctx, usagebased.UpdateRealizationRunInput{
		ID:                        currentRecords.RunID(),
		StoredAtLT:                mo.Some(storedAtLT),
		MeteredQuantity:           mo.Some(ratingResult.Quantity),
		Totals:                    mo.Some(totals.DeltaTotals{Totals: currentTotals}),
		NoFiatTransactionRequired: mo.Some(true),
	})
	if err != nil {
		return fmt.Errorf("update realization run: %w", err)
	}

	currentRecords, err = currentRecords.WithRow(currentRunRow)
	if err != nil {
		return fmt.Errorf("update realization run: %w", err)
	}

	if err := s.Charge.SetRealizationRunRecords(currentRecords); err != nil {
		return fmt.Errorf("update realization run: %w", err)
	}

	s.Charge.State.CurrentRealizationRunID = nil
	if _, err := s.Adapter.UpdateCharge(ctx, s.Charge.ChargeBase); err != nil {
		return fmt.Errorf("update charge: %w", err)
	}

	if err := s.RefetchCharge(ctx); err != nil {
		return fmt.Errorf("refetch charge: %w", err)
	}

	s.Charge.ValidationIssues, _ = replaceValidationIssueComponent(
		s.Charge.ValidationIssues,
		billing.ValidationComponentBillingRating,
		ratingIssues,
	)

	return nil
}
