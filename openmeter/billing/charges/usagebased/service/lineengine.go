package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/invoiceupdater"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagebasedrun "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/run"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/billing/rating"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/slicesx"
)

var _ billing.LineEngine = (*LineEngine)(nil)

type LineEngine struct {
	service *service
}

func (e *LineEngine) GetLineEngineType() billing.LineEngineType {
	return billing.LineEngineTypeChargeUsageBased
}

func (e *LineEngine) AreLinesBillableAsOf(ctx context.Context, input billing.AreLinesBillableAsOfInput) ([]billing.IsLineBillableAsOfResult, error) {
	if err := input.Validate(); err != nil {
		return nil, fmt.Errorf("validating input: %w", err)
	}

	chargeIDs, err := lo.MapErr(input.Lines, func(line billing.GatheringLine, _ int) (string, error) {
		if line.ChargeID == nil || *line.ChargeID == "" {
			return "", fmt.Errorf("usage based gathering line[%s]: charge id is required", line.ID)
		}

		return *line.ChargeID, nil
	})
	if err != nil {
		return nil, err
	}

	charges, err := e.service.GetByIDs(ctx, usagebased.GetByIDsInput{
		Namespace: input.Invoice.Namespace,
		IDs:       chargeIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("getting usage based charges for billability: %w", err)
	}

	chargeBases, err := slicesx.MapWithErr(charges, func(charge usagebased.Charge) (usagebased.ChargeBase, error) {
		chargeAccessor, err := charge.AsChargeAccessor()
		if err != nil {
			return usagebased.ChargeBase{}, err
		}

		return chargeAccessor.GetBase(), nil
	})
	if err != nil {
		return nil, err
	}

	featureMeters, err := e.service.featureMeterResolver.Resolve(ctx, input.Invoice.Namespace, chargeBases...)
	if err != nil {
		return nil, fmt.Errorf("resolving feature meters for usage based charges: %w", err)
	}

	return slicesx.MapWithErrPreservingResults(input.Lines, func(line billing.GatheringLine, index int) (billing.IsLineBillableAsOfResult, error) {
		var errs []error
		charge := chargeBases[index]
		ratingInput := rating.ResolveBillablePeriodInput{
			Line:               line,
			ProgressiveBilling: input.ProgressiveBilling,
			AsOf:               input.AsOf,
		}
		featureMeter, err := featureMeters.Get(charge)
		if err != nil {
			// This becomes a validation issue on the resulting standard invoice, but we still need to provide
			// the result too.
			//
			// Rating engine will resolve these usagebased items as if progressive billing was disabled as we don't
			// know the underlying meter.
			errs = append(errs, err)
		} else {
			ratingInput.Feature = &featureMeter.Feature
			ratingInput.Meter = featureMeter.Meter
		}

		result, err := e.service.ratingService.ResolveBillablePeriod(ratingInput)
		if err != nil {
			errs = append(errs, fmt.Errorf("resolving billable period for line[%s]: %w", line.ID, err))
		}

		return result, errors.Join(errs...)
	})
}

func (e *LineEngine) GateInvoiceAssignment(ctx context.Context, input billing.GateInvoiceAssignmentInput) (billing.GateInvoiceAssignmentResult, error) {
	if err := input.Validate(); err != nil {
		return nil, fmt.Errorf("validating input: %w", err)
	}

	namespace := input.Lines[0].Namespace
	chargeIDs := make([]string, 0, len(input.Lines))
	linesByChargeID := make(map[string]billing.GatheringLines)
	for _, line := range input.Lines {
		if line.Namespace != namespace {
			return nil, fmt.Errorf("usage based gathering line[%s] namespace %s does not match namespace %s", line.ID, line.Namespace, namespace)
		}

		if line.ChargeID == nil || *line.ChargeID == "" {
			return nil, fmt.Errorf("usage based gathering line[%s]: charge ID is required", line.ID)
		}

		if _, ok := linesByChargeID[*line.ChargeID]; !ok {
			chargeIDs = append(chargeIDs, *line.ChargeID)
		}

		linesByChargeID[*line.ChargeID] = append(linesByChargeID[*line.ChargeID], line)
	}

	charges, err := e.service.GetByIDs(ctx, usagebased.GetByIDsInput{
		Namespace: namespace,
		IDs:       chargeIDs,
		Expands:   meta.Expands{meta.ExpandRealizations},
	})
	if err != nil {
		return nil, fmt.Errorf("getting usage based charges for invoice assignment: %w", err)
	}

	creditThenInvoiceCharges, err := slicesx.MapWithErr(charges, func(charge usagebased.Charge) (usagebased.CreditThenInvoiceCharge, error) {
		return charge.AsCreditThenInvoice()
	})
	if err != nil {
		return nil, fmt.Errorf("getting usage based charges for invoice assignment: %w", err)
	}

	chargesByID := lo.KeyBy(creditThenInvoiceCharges, func(charge usagebased.CreditThenInvoiceCharge) string {
		return charge.ID
	})
	featureMeters, err := e.service.featureMeterResolver.Resolve(ctx, namespace, creditThenInvoiceCharges...)
	if err != nil {
		return nil, fmt.Errorf("resolving feature meters for usage based invoice assignment: %w", err)
	}

	result := make(billing.GateInvoiceAssignmentResult)
	for _, chargeID := range chargeIDs {
		charge, ok := chargesByID[chargeID]
		if !ok {
			return nil, fmt.Errorf("usage based charge[%s] not found for invoice assignment", chargeID)
		}

		validationIssues := charge.ValidationIssues
		validationIssuesChanged := false

		// A missing feature or required meter makes the charge impossible to rate,
		// so its lines must remain in gathering until the dependency is repaired.
		featureMeterCheck, err := checkFeatureMeterAvailability(featureMeters, charge)
		if err != nil {
			return nil, fmt.Errorf("checking feature meter availability for usage based charge[%s]: %w", charge.ID, err)
		}

		var changed bool
		validationIssues, changed = replaceValidationIssueComponent(
			validationIssues,
			billing.ValidationComponentProductCatalog,
			featureMeterCheck.ValidationIssues,
		)
		validationIssuesChanged = validationIssuesChanged || changed

		// A charge can have only one invoice-backed realization in progress.
		// Reassignment before it finishes would create parallel billing realities.
		currentRunCheck, err := checkCurrentRealizationRun(charge)
		if err != nil {
			return nil, fmt.Errorf("checking current realization run for usage based charge[%s]: %w", charge.ID, err)
		}

		validationIssues, changed = replaceValidationIssueComponent(
			validationIssues,
			usagebased.ValidationIssueComponentLineEngine,
			currentRunCheck.ValidationIssues,
		)
		validationIssuesChanged = validationIssuesChanged || changed

		excludeFromInvoice := featureMeterCheck.ExcludeFromInvoice || currentRunCheck.ExcludeFromInvoice

		if validationIssuesChanged {
			if err := e.service.adapter.UpdateChargeValidationIssues(ctx, usagebased.UpdateChargeValidationIssuesInput{
				ChargeID:         charge.GetChargeID(),
				ValidationIssues: validationIssues,
			}); err != nil {
				return nil, err
			}
		}

		if excludeFromInvoice {
			for _, line := range linesByChargeID[chargeID] {
				result[line.GetLineID()] = billing.InvoiceAssignmentGateResponse{ExcludeFromInvoice: true}
			}
		}
	}

	return result, nil
}

func (e *LineEngine) SplitGatheringLine(_ context.Context, input billing.SplitGatheringLineInput) (billing.SplitGatheringLineResult, error) {
	res := billing.SplitGatheringLineResult{}

	if err := input.Validate(); err != nil {
		return res, fmt.Errorf("validating input: %w", err)
	}

	line := input.Line
	if line.ChargeID == nil || *line.ChargeID == "" {
		return res, fmt.Errorf("usage based gathering line[%s]: charge id is required", line.ID)
	}

	if !line.ServicePeriod.Contains(input.SplitAt) {
		return res, fmt.Errorf("usage based gathering line[%s]: splitAt is not within the line period", line.ID)
	}

	postSplitAtLine, err := line.CloneForCreate(func(l *billing.GatheringLine) {
		l.ServicePeriod.From = input.SplitAt
		l.ChildUniqueReferenceID = nil
	})
	if err != nil {
		return res, fmt.Errorf("cloning post split line: %w", err)
	}

	postSplitAtLineEmpty, err := isUsageBasedSplitPeriodEmpty(postSplitAtLine)
	if err != nil {
		return res, fmt.Errorf("checking if post split line is empty: %w", err)
	}

	if !postSplitAtLineEmpty {
		if err := postSplitAtLine.Validate(); err != nil {
			return res, fmt.Errorf("validating post split line: %w", err)
		}
	}

	line.ServicePeriod.To = input.SplitAt
	line.InvoiceAt = input.SplitAt
	line.ChildUniqueReferenceID = nil

	preSplitAtLine := line

	preSplitAtLineEmpty, err := isUsageBasedSplitPeriodEmpty(preSplitAtLine)
	if err != nil {
		return res, fmt.Errorf("checking if pre split line is empty: %w", err)
	}

	if preSplitAtLineEmpty {
		preSplitAtLine.DeletedAt = lo.ToPtr(clock.Now())
	} else {
		if err := preSplitAtLine.Validate(); err != nil {
			return res, fmt.Errorf("validating pre split line: %w", err)
		}
	}

	var postSplitAtLinePtr *billing.GatheringLine
	if !postSplitAtLineEmpty {
		postSplitAtLinePtr = &postSplitAtLine
	}

	return billing.SplitGatheringLineResult{
		PreSplitAtLine:  preSplitAtLine,
		PostSplitAtLine: postSplitAtLinePtr,
	}, nil
}

func (e *LineEngine) BuildStandardInvoiceLines(ctx context.Context, input billing.BuildStandardInvoiceLinesInput) (billing.StandardLines, error) {
	if err := input.Validate(); err != nil {
		return nil, fmt.Errorf("validating input: %w", err)
	}

	stdLines, err := slicesx.MapWithErr(input.GatheringLines, func(gatheringLine billing.GatheringLine) (*billing.StandardLine, error) {
		stdLine, err := gatheringLine.AsNewStandardLine(input.Invoice.ID)
		if err != nil {
			return nil, fmt.Errorf("converting gathering line to standard line: %w", err)
		}

		return stdLine, nil
	})
	if err != nil {
		return nil, err
	}

	chargesByID, err := e.getChargesForStandardLineEvent(ctx, billing.StandardLineEventInput{
		Invoice: input.Invoice,
		Lines:   stdLines,
	}, nil, "building standard invoice lines")
	if err != nil {
		return nil, err
	}

	for _, stdLine := range stdLines {
		charge, ok := chargesByID[*stdLine.ChargeID]
		if !ok {
			return nil, fmt.Errorf("usage based charge[%s] not found for gathering line[%s]", *stdLine.ChargeID, stdLine.ID)
		}

		stdLine.RateCardDiscounts = charge.Intent.GetEffectiveIntent().Discounts.Clone()
	}

	return stdLines, nil
}

func (e *LineEngine) BuildStandardLinesForGatheringPreview(ctx context.Context, input billing.BuildStandardInvoiceLinesInput) (billing.StandardLines, error) {
	if err := input.Validate(); err != nil {
		return nil, fmt.Errorf("validating input: %w", err)
	}

	stdLines, err := input.GatheringLines.ToStandardLines(input.Invoice.ID)
	if err != nil {
		return nil, err
	}

	chargesByID, err := e.getChargesForStandardLineEvent(ctx, billing.StandardLineEventInput{
		Invoice: input.Invoice,
		Lines:   stdLines,
	}, meta.Expands{
		meta.ExpandRealizations,
		meta.ExpandDetailedLines,
	}, "gathering preview")
	if err != nil {
		return nil, err
	}

	featureMeters := e.service.featureMeterResolver.ResolveLazy(ctx, input.Invoice.Namespace, lo.Values(chargesByID)...)
	recorder := billing.ValidationIssueRecorder{}

	for _, stdLine := range stdLines {
		charge, ok := chargesByID[*stdLine.ChargeID]
		if !ok {
			return nil, fmt.Errorf("usage based charge[%s] not found for gathering preview line[%s]", *stdLine.ChargeID, stdLine.ID)
		}

		// Custom-currency gathering lines are scheduling placeholders. A preview
		// cannot allocate credits to calculate the post-allocation overage, so the
		// zero-fiat placeholder is omitted from the returned invoice.
		if charge.Intent.GetCurrency().IsCustom() {
			stdLine.DeletedAt = lo.ToPtr(clock.Now())

			if err := stdLine.Validate(); err != nil {
				return nil, fmt.Errorf("validating custom currency gathering preview line[%s]: %w", stdLine.ID, err)
			}

			continue
		}

		previewResult, err := e.buildGatheringPreviewRun(ctx, charge, featureMeters, stdLine)
		if err := recorder.RecordWarnings(err, billing.WithAttributes(models.Annotations{billing.AttributeKeyLineID: stdLine.ID})); err != nil {
			return nil, fmt.Errorf("building gathering preview run for line[%s]: %w", stdLine.ID, err)
		}

		if err := populateStandardLineFromRun(stdLine, populateStandardLineFromRunInput{
			Charge:            charge,
			Run:               previewResult.Run,
			RecognizedRevenue: previewResult.RecognizedRevenue,
			Stage:             standardLinePopulationStageGatheringPreview,
		}); err != nil {
			return nil, fmt.Errorf("populating gathering preview line[%s] from run: %w", stdLine.ID, err)
		}

		if err := stdLine.Validate(); err != nil {
			return nil, fmt.Errorf("validating gathering preview line[%s]: %w", stdLine.ID, err)
		}
	}

	return stdLines, recorder.ErrorsOrNil()
}

func (e *LineEngine) buildGatheringPreviewRun(ctx context.Context, charge usagebased.CreditThenInvoiceCharge, featureMeters billingfeaturemeter.FeatureMeters, stdLine *billing.StandardLine) (usagebasedrun.BuildCreditThenInvoiceGatheringPreviewRunResult, error) {
	stateMachineConfig, err := e.service.getStateMachineConfigForCharge(ctx, charge)
	if err != nil {
		return usagebasedrun.BuildCreditThenInvoiceGatheringPreviewRunResult{}, fmt.Errorf("getting state machine config for line[%s]: %w", stdLine.ID, err)
	}

	runType := getInvoiceRealizationRunType(charge, stdLine.Period)
	storedAtLT := meta.NormalizeTimestamp(stdLine.Period.To)
	servicePeriodTo := storedAtLT
	if runType == usagebased.RealizationRunTypeFinalRealization {
		storedAtLT, _ = stateMachineConfig.CustomerBillingProfile.EffectiveProfile.WorkflowConfig.Collection.Interval.AddTo(charge.Intent.GetEffectiveServicePeriod().To)
		storedAtLT = meta.NormalizeTimestamp(storedAtLT)
		servicePeriodTo = meta.NormalizeTimestamp(charge.Intent.GetEffectiveServicePeriod().To)
	}

	featureMeter, err := featureMeters.Get(charge)
	if err != nil {
		return usagebasedrun.BuildCreditThenInvoiceGatheringPreviewRunResult{}, err
	}

	return e.service.runs.BuildCreditThenInvoiceGatheringPreviewRun(ctx, usagebasedrun.BuildCreditThenInvoiceGatheringPreviewRunInput{
		Charge:                 charge,
		CustomerBillingProfile: stateMachineConfig.CustomerBillingProfile,
		FeatureMeter:           featureMeter,
		Type:                   runType,
		StoredAtLT:             storedAtLT,
		ServicePeriodTo:        servicePeriodTo,
		LineID:                 stdLine.ID,
		InvoiceID:              stdLine.InvoiceID,
		CurrencyCalculator:     stateMachineConfig.CurrencyCalculator,
	})
}

func (e *LineEngine) OnStandardInvoiceCreated(ctx context.Context, input billing.OnStandardInvoiceCreatedInput) (billing.StandardLines, error) {
	if err := input.Validate(); err != nil {
		return nil, fmt.Errorf("validating input: %w", err)
	}

	return slicesx.MapWithErrPreservingResults(input.Lines, func(stdLine *billing.StandardLine, _ int) (*billing.StandardLine, error) {
		stateMachine, err := e.newStateMachineForStandardLine(ctx, stdLine)
		if err != nil {
			return stdLine, err
		}

		if stateMachine.GetCharge().SettlementMode() != productcatalog.CreditThenInvoiceSettlementMode {
			return stdLine, fmt.Errorf(
				"usage based standard line[%s]: unsupported settlement mode for standard invoice creation: %s",
				stdLine.ID,
				stateMachine.GetCharge().SettlementMode(),
			)
		}

		// Becoming active after the service period starts is not an invoice lifecycle event, so we
		// still rely on the generic TriggerNext/AdvanceUntilStable flow before invoice-created
		// lifecycle transitions take over.
		if err := stateMachine.AdvanceUntilStable(ctx); err != nil {
			return stdLine, fmt.Errorf("advancing usage based charge[%s]: %w", *stdLine.ChargeID, err)
		}

		charge, err := stateMachine.GetCharge().AsCreditThenInvoice()
		if err != nil {
			return stdLine, err
		}

		if charge.State.CurrentRealizationRunID != nil {
			return stdLine, usagebased.ErrActiveRealizationRunAlreadyExists.WithAttrs(models.Attributes{
				billing.AttributeKeyLineID: stdLine.ID,
			})
		}

		// Early activation saves the resolved cost basis before the run starts, so a failed
		// run start has to undo it even when the caller keeps its transaction.
		if err := transaction.RunWithNoValue(ctx, e.service.adapter, func(ctx context.Context) error {
			return stateMachine.FireAndAdvanceUntilStable(ctx, meta.TriggerInvoiceCreated, invoiceCreatedInput{
				LineID:        stdLine.ID,
				InvoiceID:     input.Invoice.ID,
				ServicePeriod: stdLine.Period,
			})
		}); err != nil {
			return stdLine, fmt.Errorf("triggering %s for charge[%s]: %w", meta.TriggerInvoiceCreated, *stdLine.ChargeID, err)
		}

		charge, err = stateMachine.GetCharge().AsCreditThenInvoice()
		if err != nil {
			return stdLine, err
		}

		currentRun, err := charge.GetCurrentRealizationRun()
		if err != nil {
			return stdLine, fmt.Errorf("getting current realization run for charge[%s]: %w", charge.ID, err)
		}

		recognizedRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(currentRun)
		if err != nil {
			return stdLine, fmt.Errorf("getting recognized revenue for charge[%s]: %w", charge.ID, err)
		}

		if err := populateStandardLineFromRun(stdLine, populateStandardLineFromRunInput{
			Charge:            charge,
			Run:               currentRun,
			RecognizedRevenue: recognizedRevenue,
			Stage:             standardLinePopulationStageInvoiceCreated,
		}); err != nil {
			return stdLine, fmt.Errorf("populating standard line from run for charge[%s]: %w", charge.ID, err)
		}

		if err := stdLine.Validate(); err != nil {
			return stdLine, fmt.Errorf("validating standard line[%s]: %w", stdLine.ID, err)
		}

		return stdLine, ratingValidationIssues(charge.ChargeBase).AsError()
	})
}

func (e *LineEngine) OnCollectionCompleted(ctx context.Context, input billing.OnCollectionCompletedInput) (billing.StandardLines, error) {
	if err := input.Validate(); err != nil {
		return nil, fmt.Errorf("validating input: %w", err)
	}

	recorder := billing.ValidationIssueRecorder{}
	for _, stdLine := range input.Lines {
		stateMachine, err := e.newStateMachineForStandardLine(ctx, stdLine)
		if err != nil {
			return nil, err
		}

		canFire, err := stateMachine.CanFire(ctx, meta.TriggerCollectionCompleted)
		if err != nil {
			return nil, fmt.Errorf("checking collection_completed for charge[%s]: %w", *stdLine.ChargeID, err)
		}

		if !canFire {
			continue
		}

		if err := stateMachine.FireAndAdvanceUntilStable(ctx, meta.TriggerCollectionCompleted); err != nil {
			return nil, fmt.Errorf("triggering collection_completed for charge[%s]: %w", *stdLine.ChargeID, err)
		}

		charge, err := stateMachine.GetCharge().AsCreditThenInvoice()
		if err != nil {
			return nil, err
		}

		// Advancement can finalize a zero-fiat-amount overage and clear the
		// current run before the collected line is mapped. The line ID remains
		// the stable association for both current and completed runs.
		currentRun, err := charge.Realizations.GetByLineID(stdLine.ID)
		if err != nil {
			return nil, fmt.Errorf("getting realization run for charge[%s] and line[%s]: %w", charge.ID, stdLine.ID, err)
		}

		recognizedRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(currentRun)
		if err != nil {
			return nil, fmt.Errorf("getting recognized revenue for charge[%s] and line[%s]: %w", charge.ID, stdLine.ID, err)
		}

		if err := populateStandardLineFromRun(stdLine, populateStandardLineFromRunInput{
			Charge:            charge,
			Run:               currentRun,
			RecognizedRevenue: recognizedRevenue,
			Stage:             standardLinePopulationStageCollectionCompleted,
		}); err != nil {
			return nil, fmt.Errorf("populating standard line from run for charge[%s]: %w", charge.ID, err)
		}

		if err := stdLine.Validate(); err != nil {
			return nil, fmt.Errorf("validating standard line[%s]: %w", stdLine.ID, err)
		}

		if err := recorder.RecordWarnings(
			ratingValidationIssues(charge.ChargeBase).AsError(),
			billing.WithAttributes(models.Annotations{billing.AttributeKeyLineID: stdLine.ID}),
		); err != nil {
			return nil, fmt.Errorf("recording rating validation issues for line[%s]: %w", stdLine.ID, err)
		}
	}

	return input.Lines, recorder.ErrorsOrNil()
}

func (e *LineEngine) OnMutableInvoiceLinesEditedViaAPI(ctx context.Context, input billing.OnMutableInvoiceUpdateInput) (billing.OnMutableInvoiceUpdateResult, error) {
	if err := input.Validate(); err != nil {
		return billing.OnMutableInvoiceUpdateResult{}, fmt.Errorf("validating input: %w", err)
	}

	createdLines, err := e.createManualInvoiceLines(ctx, input)
	if err != nil {
		return billing.OnMutableInvoiceUpdateResult{}, err
	}

	if len(input.Updated) > 0 {
		return billing.OnMutableInvoiceUpdateResult{}, fmt.Errorf("usage-based charge update: %w", billing.ErrCannotUpdateChargeManagedLine)
	}

	for _, line := range input.Deleted {
		err = transaction.RunWithNoValue(ctx, e.service.adapter, func(ctx context.Context) error {
			return e.handleInvoiceLineDeleteViaAPI(ctx, input.Invoice, line)
		})
		if err != nil {
			return billing.OnMutableInvoiceUpdateResult{}, err
		}
	}

	return billing.OnMutableInvoiceUpdateResult{
		CreatedLines: createdLines,
	}, nil
}

func (e *LineEngine) ValidateMutableInvoiceLineEditViaAPI(ctx context.Context, input billing.OnMutableInvoiceUpdateInput) error {
	if err := input.Validate(); err != nil {
		return fmt.Errorf("validating input: %w", err)
	}

	for _, line := range input.Created {
		if _, err := intentFromManualCreatedLine(ctx, input.Invoice, line, input.DefaultTaxCodeResolvers.Invoicing); err != nil {
			if line == nil {
				return fmt.Errorf("building manually created usage-based charge intent: %w", err)
			}

			return fmt.Errorf("building manually created usage-based charge intent for line[%s]: %w", line.GetID(), err)
		}
	}

	if len(input.Updated) > 0 {
		return fmt.Errorf("usage-based charge update: %w", billing.ErrCannotUpdateChargeManagedLine)
	}

	for _, line := range input.Deleted {
		if _, err := e.validateInvoiceLineDeleteViaAPI(ctx, input.Invoice, line); err != nil {
			return err
		}
	}

	return nil
}

type manualCreatedInvoiceLine struct {
	sourceLine billing.GenericInvoiceLine
	intent     usagebased.Intent
}

func (e *LineEngine) createManualInvoiceLines(ctx context.Context, input billing.OnMutableInvoiceUpdateInput) ([]billing.GenericInvoiceLine, error) {
	if len(input.Created) == 0 {
		return nil, nil
	}

	if input.Invoice == nil {
		return nil, fmt.Errorf("invoice is required")
	}

	created, err := lo.MapErr(input.Created, func(line billing.GenericInvoiceLine, _ int) (manualCreatedInvoiceLine, error) {
		intent, err := intentFromManualCreatedLine(ctx, input.Invoice, line, input.DefaultTaxCodeResolvers.Invoicing)
		if err != nil {
			if line == nil {
				return manualCreatedInvoiceLine{}, fmt.Errorf("building manually created usage-based charge intent: %w", err)
			}

			return manualCreatedInvoiceLine{}, fmt.Errorf("building manually created usage-based charge intent for line[%s]: %w", line.GetID(), err)
		}

		return manualCreatedInvoiceLine{
			sourceLine: line,
			intent:     intent,
		}, nil
	})
	if err != nil {
		return nil, err
	}

	namespace := input.Invoice.GetInvoiceID().Namespace
	intents := lo.Map(created, func(line manualCreatedInvoiceLine, _ int) usagebased.Intent { return line.intent })
	createdCharges, err := e.service.Create(ctx, usagebased.CreateInput{
		Namespace: namespace,
		Intents:   usagebased.NewCreateIntents(intents...),
	})
	if err != nil {
		return nil, fmt.Errorf("creating manually managed usage-based charges: %w", err)
	}

	if len(createdCharges) != len(created) {
		return nil, fmt.Errorf("expected %d manually created usage-based charges, got %d", len(created), len(createdCharges))
	}

	out, err := lo.MapErr(createdCharges, func(charge usagebased.ChargeWithGatheringLine, idx int) (billing.GenericInvoiceLine, error) {
		sourceLine := created[idx].sourceLine

		chargeAccessor, err := charge.Charge.AsChargeAccessor()
		if err != nil {
			return nil, err
		}

		chargeID := chargeAccessor.GetChargeID().ID

		switch sourceLine.AsInvoiceLine().Type() {
		case billing.InvoiceLineTypeGathering:
			if charge.GatheringLineToCreate == nil {
				return nil, fmt.Errorf("line[%s]: manually created usage-based charge[%s] did not create a gathering line", sourceLine.GetID(), chargeID)
			}

			line, err := sourceLine.WithTargetState(charge.GatheringLineToCreate.AsGenericLine())
			if err != nil {
				return nil, fmt.Errorf("line[%s]: merging manually created usage-based charge target state: %w", sourceLine.GetID(), err)
			}

			return line, nil
		case billing.InvoiceLineTypeStandard:
			standardInvoice, err := input.Invoice.AsInvoice().AsStandardInvoice()
			if err != nil {
				return nil, fmt.Errorf("getting standard invoice for created line[%s]: %w", sourceLine.GetID(), err)
			}

			standardLine, err := sourceLine.AsInvoiceLine().AsStandardLine()
			if err != nil {
				return nil, fmt.Errorf("getting created standard line[%s]: %w", sourceLine.GetID(), err)
			}

			line, err := e.attachManualStandardLine(ctx, standardInvoice, standardLine, sourceLine, charge.Charge)
			if err != nil {
				return nil, err
			}

			return line, nil
		default:
			return nil, fmt.Errorf("unsupported manually created usage-based line type [charge_id=%s,line_id=%s,line_type=%s]: %w",
				chargeID,
				sourceLine.GetID(),
				sourceLine.AsInvoiceLine().Type(),
				billing.ErrCannotUpdateChargeManagedLine)
		}
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

func (e *LineEngine) attachManualStandardLine(ctx context.Context, standardInvoice billing.StandardInvoice, standardLine billing.StandardLine, sourceLine billing.GenericInvoiceLine, charge usagebased.Charge) (billing.GenericInvoiceLine, error) {
	creditThenInvoiceCharge, err := charge.AsCreditThenInvoice()
	if err != nil {
		return nil, err
	}

	chargeID := creditThenInvoiceCharge.ID

	stateMachine, err := e.service.newStateMachineForCharge(ctx, creditThenInvoiceCharge)
	if err != nil {
		return nil, fmt.Errorf("new state machine for usage-based charge[%s]: %w", chargeID, err)
	}

	if err := stateMachine.AdvanceUntilStable(ctx); err != nil {
		return nil, fmt.Errorf("advancing usage-based charge[%s]: %w", chargeID, err)
	}

	creditThenInvoiceCharge, err = stateMachine.GetCharge().AsCreditThenInvoice()
	if err != nil {
		return nil, err
	}

	if creditThenInvoiceCharge.State.CurrentRealizationRunID != nil {
		return nil, billing.WrapAsValidationIssue(billing.ValidationWithAttributes(
			models.Annotations{
				billing.AttributeKeyLineID: sourceLine.GetID(),
			},
			usagebased.ErrActiveRealizationRunAlreadyExists,
		))
	}

	if err := transaction.RunWithNoValue(ctx, e.service.adapter, func(ctx context.Context) error {
		return stateMachine.FireAndAdvanceUntilStable(ctx, meta.TriggerInvoiceCreated, invoiceCreatedInput{
			LineID:        standardLine.ID,
			InvoiceID:     standardInvoice.ID,
			ServicePeriod: standardLine.Period,
		})
	}); err != nil {
		return nil, fmt.Errorf("triggering %s for charge[%s]: %w", meta.TriggerInvoiceCreated, chargeID, err)
	}

	creditThenInvoiceCharge, err = stateMachine.GetCharge().AsCreditThenInvoice()
	if err != nil {
		return nil, err
	}

	currentRun, err := creditThenInvoiceCharge.GetCurrentRealizationRun()
	if err != nil {
		return nil, fmt.Errorf("getting current realization run for charge[%s]: %w", chargeID, err)
	}

	recognizedRevenue, err := creditThenInvoiceCharge.RevenueRecognitions.GetByRealizationRun(currentRun)
	if err != nil {
		return nil, fmt.Errorf("getting recognized revenue for charge[%s]: %w", chargeID, err)
	}

	standardLine.ChargeID = lo.ToPtr(chargeID)
	standardLine.Engine = billing.LineEngineTypeChargeUsageBased
	standardLine.ManagedBy = billing.ManuallyManagedLine

	if err := populateStandardLineFromRun(&standardLine, populateStandardLineFromRunInput{
		Charge:            creditThenInvoiceCharge,
		Run:               currentRun,
		RecognizedRevenue: recognizedRevenue,
		Stage:             standardLinePopulationStageManualAttachment,
	}); err != nil {
		return nil, fmt.Errorf("populating standard line from run for charge[%s]: %w", chargeID, err)
	}

	if err := standardLine.Validate(); err != nil {
		return nil, fmt.Errorf("validating standard line[%s]: %w", standardLine.ID, err)
	}

	line, err := sourceLine.WithTargetState(standardLine.AsGenericLine())
	if err != nil {
		return nil, fmt.Errorf("line[%s]: merging manually created usage-based standard line target state: %w", sourceLine.GetID(), err)
	}

	return line, nil
}

func (e *LineEngine) validateInvoiceLineDeleteViaAPI(ctx context.Context, invoice billing.GenericInvoiceReader, line billing.GenericInvoiceLine) (usagebased.CreditThenInvoiceCharge, error) {
	if invoice == nil {
		return usagebased.CreditThenInvoiceCharge{}, fmt.Errorf("invoice is required")
	}

	chargeID := line.GetChargeID()
	if chargeID == nil || *chargeID == "" {
		return usagebased.CreditThenInvoiceCharge{}, fmt.Errorf("usage based line[%s]: charge id is required", line.GetID())
	}

	loadedCharge, err := e.service.GetByID(ctx, usagebased.GetByIDInput{
		ChargeID: meta.ChargeID{
			Namespace: line.GetLineID().Namespace,
			ID:        *chargeID,
		},
		Expands: meta.Expands{
			meta.ExpandRealizations,
			meta.ExpandDetailedLines,
		},
	})
	if err != nil {
		return usagebased.CreditThenInvoiceCharge{}, fmt.Errorf("getting usage based charge for deleted line[%s]: %w", line.GetID(), err)
	}

	if loadedCharge.SettlementMode() != productcatalog.CreditThenInvoiceSettlementMode {
		return usagebased.CreditThenInvoiceCharge{}, billing.ValidationWithAttributes(
			models.Annotations{
				billing.AttributeKeyLineID:         line.GetID(),
				billing.AttributeKeyOperation:      "delete",
				billing.AttributeKeySettlementMode: loadedCharge.SettlementMode(),
			},
			billing.ErrInvoiceLineUnsupportedSettlementMode,
		)
	}

	charge, err := loadedCharge.AsCreditThenInvoice()
	if err != nil {
		return usagebased.CreditThenInvoiceCharge{}, err
	}

	nonVoidedRuns := charge.GetRealizationBases().WithoutVoidedBillingHistory()
	switch line.AsInvoiceLine().Type() {
	case billing.InvoiceLineTypeGathering:
		// No pre-validation is required, deletion is supported regardless of the charge state.
	case billing.InvoiceLineTypeStandard:
		if len(nonVoidedRuns) > 1 {
			return usagebased.CreditThenInvoiceCharge{}, fmt.Errorf("usage based standard line[%s] cannot be deleted with multiple realization runs: %w",
				line.GetID(),
				billing.ErrCannotEditProgressivelyBilledUsageBasedLine)
		}

		if len(nonVoidedRuns) == 0 {
			// This is an internal consistency error, we are not supposed to surface this to the user, so no typed error wrapping.
			return usagebased.CreditThenInvoiceCharge{}, fmt.Errorf("usage based standard line[%s] cannot be deleted with no realization runs", line.GetID())
		}

		run, err := charge.Realizations.GetByLineID(line.GetID())
		if err != nil {
			return usagebased.CreditThenInvoiceCharge{}, fmt.Errorf("getting usage based realization run for line[%s]: %w", line.GetID(), err)
		}

		if charge.Intent.GetEffectiveIntent().Currency.IsCustom() {
			if err := validateCustomCurrencyInvoiceLineDelete(invoice, line, run); err != nil {
				return usagebased.CreditThenInvoiceCharge{}, err
			}
		}
	default:
		return usagebased.CreditThenInvoiceCharge{}, fmt.Errorf("usage based line[%s]: unexpected line type: %s", line.GetID(), line.AsInvoiceLine().Type())
	}

	return charge, nil
}

func (e *LineEngine) handleInvoiceLineDeleteViaAPI(ctx context.Context, invoice billing.GenericInvoiceReader, line billing.GenericInvoiceLine) error {
	chargeID := line.GetChargeID()
	if chargeID == nil || *chargeID == "" {
		return fmt.Errorf("usage based line[%s]: charge id is required", line.GetID())
	}

	charge, err := e.validateInvoiceLineDeleteViaAPI(ctx, invoice, line)
	if err != nil {
		return err
	}

	switch line.AsInvoiceLine().Type() {
	case billing.InvoiceLineTypeGathering:
		nonVoidedRuns := charge.GetRealizationBases().WithoutVoidedBillingHistory()
		var patch meta.Patch
		if len(nonVoidedRuns) > 0 {
			lineServicePeriod := line.GetServicePeriod()
			shrinkToRealizedPeriodPatch, err := meta.NewPatchShrinkToRealizedPeriod(meta.NewPatchShrinkToRealizedPeriodInput{
				ChangeSource:        billing.ChangeSourceAPIRequest,
				NewServicePeriodEnd: lineServicePeriod.From,
			})
			if err != nil {
				return fmt.Errorf("creating usage based charge[%s] API shrink to realized period patch: %w", charge.ID, err)
			}

			patch = shrinkToRealizedPeriodPatch
		} else {
			deletePatch, err := meta.NewPatchDelete(meta.NewPatchDeleteInput{
				ChangeSource: billing.ChangeSourceAPIRequest,
				Policy:       meta.RefundAsCreditsDeletePolicy,
			})
			if err != nil {
				return fmt.Errorf("creating usage based charge[%s] API delete patch: %w", charge.ID, err)
			}

			patch = deletePatch
		}

		_, patches, err := e.applyChargePatchForInvoiceLineEditViaAPI(ctx, charge, patch)
		if err != nil {
			return fmt.Errorf("usage based line[%s]: applying %s patch for charge[%s]: %w", line.GetID(), patch.Op(), charge.ID, err)
		}

		// The edited gathering invoice already deletes this line. The charge
		// state machine must still agree by emitting the same pending-line
		// deletion, which proves the API edit persisted the matching charge
		// intent change instead of leaving charge state behind.
		gatheringPatch, err := patches.RequireSingularGatheringLinePatchForCharge(*chargeID)
		if err != nil {
			return fmt.Errorf("line[%s]: validating gathering-line API delete patch target: %w", line.GetID(), err)
		}

		if gatheringPatch.Op() != invoiceupdater.PatchOpDeleteGatheringLineByChargeID {
			return fmt.Errorf("line[%s]: expected gathering-line delete patch, got %s", line.GetID(), gatheringPatch.Op())
		}

		return nil
	case billing.InvoiceLineTypeStandard:
		deletePatch, err := meta.NewPatchDelete(meta.NewPatchDeleteInput{
			ChangeSource: billing.ChangeSourceAPIRequest,
			Policy:       meta.RefundAsCreditsDeletePolicy,
		})
		if err != nil {
			return fmt.Errorf("creating usage based charge[%s] API delete patch: %w", charge.ID, err)
		}

		_, patches, err := e.applyChargePatchForInvoiceLineEditViaAPI(ctx, charge, deletePatch)
		if err != nil {
			return fmt.Errorf("usage based line[%s]: applying charge delete patch for charge[%s]: %w", line.GetID(), charge.ID, err)
		}

		standardInvoice, err := invoice.AsInvoice().AsStandardInvoice()
		if err != nil {
			return fmt.Errorf("usage based line[%s]: getting standard invoice: %w", line.GetID(), err)
		}

		stdInvoicePatches, rest, err := patches.BisectByStandardInvoiceID(standardInvoice.ID)
		if err != nil {
			return fmt.Errorf("usage based line[%s]: bisecting invoice patches for charge[%s]: %w", line.GetID(), charge.ID, err)
		}

		if len(stdInvoicePatches) != 1 {
			return fmt.Errorf("usage based line[%s]: requires one standard invoice delete patch, got %d: %v", line.GetID(), len(stdInvoicePatches), stdInvoicePatches)
		}

		stdInvoicePatch, err := stdInvoicePatches.RequireSingularStandardInvoiceLineDeletePatch()
		if err != nil {
			return fmt.Errorf("usage based line[%s]: requiring singular standard invoice line delete patch for charge[%s]: %w", line.GetID(), charge.ID, err)
		}

		if err := stdInvoicePatch.RequireTarget(line); err != nil {
			return fmt.Errorf("usage based line[%s]: validating standard invoice line delete patch target for charge[%s]: %w", line.GetID(), charge.ID, err)
		}

		standardLine, err := line.AsInvoiceLine().AsStandardLine()
		if err != nil {
			return fmt.Errorf("usage based line[%s]: getting standard line for charge[%s]: %w", line.GetID(), charge.ID, err)
		}

		if err := e.validateDeletedStandardLines(ctx, billing.StandardLineEventInput{
			Invoice: standardInvoice,
			Lines:   billing.StandardLines{&standardLine},
		}); err != nil {
			return fmt.Errorf("usage based line[%s]: validating API delete line patch result for charge[%s]: %w", line.GetID(), charge.ID, err)
		}

		// Handle the remaining gathering line patches
		if err := rest.RequireType(invoiceupdater.PatchOpDeleteGatheringLineByChargeID, invoiceupdater.CountLessThanOrEqualTo(1)); err != nil {
			return fmt.Errorf("usage based line[%s]: validating remaining gathering line delete patches for charge[%s]: %w", line.GetID(), charge.ID, err)
		}

		if len(rest) > 0 {
			err := e.service.invoiceUpdater.ApplyPatches(ctx, invoice.GetCustomerID(), rest)
			if err != nil {
				return fmt.Errorf("usage based line[%s]: applying remaining gathering line delete patches for charge[%s]: %w", line.GetID(), charge.ID, err)
			}
		}

		return nil
	default:
		return fmt.Errorf("usage based line[%s]: unexpected line type: %s", line.GetID(), line.AsInvoiceLine().Type())
	}
}

// validateCustomCurrencyInvoiceLineDelete verifies the invoice and run
// association required to delete a custom-currency line.
func validateCustomCurrencyInvoiceLineDelete(
	invoice billing.GenericInvoiceReader,
	line billing.GenericInvoiceLine,
	run usagebased.CreditThenInvoiceRealizationRun,
) error {
	if err := line.AsInvoiceLine().Type().Require(billing.InvoiceLineTypeStandard); err != nil {
		return fmt.Errorf("custom-currency usage based line[%s] must be a standard line: %w", line.GetID(), billing.ErrCannotUpdateChargeManagedLine)
	}

	standardInvoice, err := invoice.AsInvoice().AsStandardInvoice()
	if err != nil {
		return fmt.Errorf("usage based line[%s]: getting standard invoice: %w", line.GetID(), err)
	}

	if run.LineID == nil || *run.LineID != line.GetID() || run.InvoiceID == nil || *run.InvoiceID != standardInvoice.ID {
		return fmt.Errorf("custom-currency usage based line[%s] does not match realization run[%s]: %w", line.GetID(), run.ID.ID, billing.ErrCannotUpdateChargeManagedLine)
	}

	return nil
}

func (e *LineEngine) applyChargePatchForInvoiceLineEditViaAPI(
	ctx context.Context,
	charge usagebased.CreditThenInvoiceCharge,
	patch meta.Patch,
) (usagebased.Charge, invoiceupdater.Patches, error) {
	if err := patch.Validate(); err != nil {
		return usagebased.Charge{}, nil, fmt.Errorf("validating usage based charge[%s] API line edit patch: %w", charge.ID, err)
	}

	stateMachine, err := e.service.newStateMachineForCharge(ctx, charge)
	if err != nil {
		return usagebased.Charge{}, nil, fmt.Errorf("new state machine for usage based charge[%s]: %w", charge.ID, err)
	}

	invoicePatches, err := stateMachine.FireAndAdvanceUntilInvoicePatchesOrStable(ctx, patch.Trigger(), patch)
	if err != nil {
		return usagebased.Charge{}, nil, fmt.Errorf("triggering %s for charge[%s]: %w", patch.Trigger(), charge.ID, err)
	}

	return stateMachine.GetCharge(), invoicePatches, nil
}

func (e *LineEngine) OnMutableStandardLinesDeletedBySystem(ctx context.Context, input billing.OnMutableStandardLinesDeletedInput) error {
	if err := input.Validate(); err != nil {
		return fmt.Errorf("validating input: %w", err)
	}

	gatheringLinePatches, err := e.reconcileDeletedStandardLines(ctx, input)
	if err != nil {
		return err
	}

	if err := e.validateDeletedStandardLines(ctx, input); err != nil {
		return err
	}

	if len(gatheringLinePatches) > 0 {
		if err := e.service.invoiceUpdater.ApplyPatches(ctx, input.Invoice.GetCustomerID(), gatheringLinePatches); err != nil {
			return fmt.Errorf("applying gathering line delete patches for deleted usage based standard lines: %w", err)
		}
	}

	return nil
}

// reconcileDeletedStandardLines routes system-owned invoice deletions through
// the charge state machine when the originating charge operation has not
// already canceled the run. It consumes the matching line patch because
// billing is already applying that deletion and returns any gathering-line
// effects for the invoice updater.
func (e *LineEngine) reconcileDeletedStandardLines(ctx context.Context, input billing.StandardLineEventInput) (invoiceupdater.Patches, error) {
	chargesByID, err := e.getChargesForStandardLineEvent(ctx, input, meta.Expands{
		meta.ExpandRealizations,
		meta.ExpandDeletedRealizations,
	}, "reconciling deleted standard lines")
	if err != nil {
		return nil, err
	}

	gatheringLinePatches := make(invoiceupdater.Patches, 0, len(input.Lines))
	for _, stdLine := range input.Lines {
		charge, ok := chargesByID[*stdLine.ChargeID]
		if !ok {
			return nil, fmt.Errorf("usage based charge[%s] not found for deleted standard line[%s]", *stdLine.ChargeID, stdLine.ID)
		}

		run, err := charge.Realizations.GetByLineID(stdLine.ID)
		if err != nil {
			return nil, fmt.Errorf("getting realization run for deleted usage based standard line[%s]: %w", stdLine.ID, err)
		}

		if run.InvoiceID == nil || *run.InvoiceID != input.Invoice.ID {
			return nil, fmt.Errorf("usage based standard line[%s] cannot be deleted because realization run[%s] is not associated with invoice[%s]", stdLine.ID, run.ID.ID, input.Invoice.ID)
		}

		if run.DeletedAt != nil || run.Immutable {
			continue
		}

		fiatOverage, err := calculateFiatOverageForRun(charge, run)
		if err != nil {
			return nil, fmt.Errorf("calculating fiat overage for usage based realization run[%s]: %w", run.ID.ID, err)
		}

		if fiatOverage.ShouldOmitInvoiceLine {
			continue
		}

		stateMachine, err := e.service.newStateMachineForCharge(ctx, charge)
		if err != nil {
			return nil, fmt.Errorf("new state machine for usage based charge[%s]: %w", charge.ID, err)
		}

		patches, err := stateMachine.FireAndAdvanceUntilInvoicePatchesOrStable(ctx, triggerSystemInvoiceLineDeleted, billing.StandardLineWithInvoiceHeader{
			Line:    stdLine,
			Invoice: input.Invoice,
		})
		if err != nil {
			return nil, fmt.Errorf("reconciling deleted usage based standard line[%s] through charge[%s]: %w", stdLine.ID, charge.ID, err)
		}

		standardInvoicePatches, remainingPatches, err := patches.BisectByStandardInvoiceID(input.Invoice.ID)
		if err != nil {
			return nil, fmt.Errorf("bisecting reconciled patches for deleted usage based standard line[%s]: %w", stdLine.ID, err)
		}

		deletePatch, err := standardInvoicePatches.RequireSingularStandardInvoiceLineDeletePatch()
		if err != nil {
			return nil, fmt.Errorf("requiring singular delete patch for reconciled usage based standard line[%s]: %w", stdLine.ID, err)
		}

		if err := deletePatch.RequireTarget(stdLine.AsGenericLine()); err != nil {
			return nil, fmt.Errorf("validating reconciled delete patch target for usage based standard line[%s]: %w", stdLine.ID, err)
		}

		if err := remainingPatches.RequireType(invoiceupdater.PatchOpDeleteGatheringLineByChargeID, invoiceupdater.CountLessThanOrEqualTo(1)); err != nil {
			return nil, fmt.Errorf("validating gathering patches for deleted usage based standard line[%s]: %w", stdLine.ID, err)
		}

		if len(remainingPatches) > 0 {
			if _, err := remainingPatches.RequireSingularGatheringLinePatchForCharge(charge.ID); err != nil {
				return nil, fmt.Errorf("validating gathering patch target for deleted usage based standard line[%s]: %w", stdLine.ID, err)
			}

			gatheringLinePatches = append(gatheringLinePatches, remainingPatches...)
		}
	}

	return gatheringLinePatches, nil
}

// validateDeletedStandardLines confirms that charge lifecycle handling ran
// before billing persisted a standard-line deletion. It never changes charge
// accounting or realization state.
func (e *LineEngine) validateDeletedStandardLines(ctx context.Context, input billing.StandardLineEventInput) error {
	chargesByID, err := e.getChargesForStandardLineEvent(ctx, input, meta.Expands{
		meta.ExpandRealizations,
		meta.ExpandDeletedRealizations,
	}, "deleted standard lines")
	if err != nil {
		return err
	}

	for _, stdLine := range input.Lines {
		charge, ok := chargesByID[*stdLine.ChargeID]
		if !ok {
			return fmt.Errorf("usage based charge[%s] not found for deleted standard line[%s]", *stdLine.ChargeID, stdLine.ID)
		}

		run, err := charge.Realizations.GetByLineID(stdLine.ID)
		if err != nil {
			return fmt.Errorf("getting realization run for deleted usage based standard line[%s]: %w", stdLine.ID, err)
		}

		if run.InvoiceID == nil || *run.InvoiceID != input.Invoice.ID {
			return fmt.Errorf("usage based standard line[%s] cannot be deleted because realization run[%s] is not associated with invoice[%s]", stdLine.ID, run.ID.ID, input.Invoice.ID)
		}

		// A deleted run proves that its state machine completed reversible
		// cleanup before handing the invoice effect to billing.
		if run.DeletedAt != nil {
			continue
		}

		// Immutable runs retain their accounting when billing can only record
		// unsupported invoice drift.
		if run.Immutable {
			continue
		}

		// Collection deletes only the presentation line for a zero-fiat-amount
		// overage. Its run, credits, and line reference remain durable billing
		// history and must not enter mutable-line cleanup.
		fiatOverage, err := calculateFiatOverageForRun(charge, run)
		if err != nil {
			return fmt.Errorf("calculating fiat overage for usage based realization run[%s]: %w", run.ID.ID, err)
		}

		if fiatOverage.ShouldOmitInvoiceLine {
			continue
		}

		return fmt.Errorf("usage based standard line[%s] cannot be deleted because mutable realization run[%s] was not canceled by the charge state machine", stdLine.ID, run.ID.ID)
	}

	return nil
}

func (e *LineEngine) OnUnsupportedCreditNote(ctx context.Context, input billing.OnUnsupportedCreditNoteInput) error {
	if err := input.Validate(); err != nil {
		return fmt.Errorf("validating input: %w", err)
	}

	chargesByID, err := e.getChargesForStandardLineEvent(ctx, input, meta.Expands{
		meta.ExpandRealizations,
		meta.ExpandDeletedRealizations,
	}, "unsupported credit note")
	if err != nil {
		return err
	}

	for _, stdLine := range input.Lines {
		charge, ok := chargesByID[*stdLine.ChargeID]
		if !ok {
			return fmt.Errorf("usage based charge[%s] not found for unsupported credit note line[%s]", *stdLine.ChargeID, stdLine.ID)
		}

		// Unsupported credit notes void the run for future rating history, but
		// they must not mark it deleted; deleted runs mean invoice/ledger cleanup
		// already happened, while this state preserves audit history.
		run, err := charge.Realizations.GetByLineID(stdLine.ID)
		if err != nil {
			return err
		}

		if run.InvoiceID == nil || *run.InvoiceID != input.Invoice.ID {
			return fmt.Errorf("usage based standard line[%s] cannot be marked unsupported credit note because realization run[%s] is not associated with invoice[%s]", stdLine.ID, run.ID.ID, input.Invoice.ID)
		}

		if run.DeletedAt != nil {
			continue
		}

		if run.Type == usagebased.RealizationRunTypeInvalidDueToUnsupportedCreditNote {
			continue
		}

		// We need to mark the run as invalid to prevent it from being considered in further realization runs.
		if _, err := e.service.adapter.UpdateRealizationRun(ctx, usagebased.UpdateRealizationRunInput{
			ID:   run.ID,
			Type: mo.Some(usagebased.RealizationRunTypeInvalidDueToUnsupportedCreditNote),
		}); err != nil {
			return fmt.Errorf("marking realization run[%s] invalid due to unsupported credit note for usage based standard line[%s]: %w", run.ID.ID, stdLine.ID, err)
		}
	}

	return nil
}

func (e *LineEngine) getChargesForStandardLineEvent(ctx context.Context, input billing.StandardLineEventInput, expands meta.Expands, operation string) (map[string]usagebased.CreditThenInvoiceCharge, error) {
	chargeIDs := make([]string, 0, len(input.Lines))
	seenChargeIDs := make(map[string]struct{}, len(input.Lines))

	for _, stdLine := range input.Lines {
		if stdLine.ChargeID == nil || *stdLine.ChargeID == "" {
			return nil, fmt.Errorf("usage based standard line[%s]: charge id is required", stdLine.ID)
		}

		if stdLine.Namespace != input.Invoice.Namespace {
			return nil, fmt.Errorf("usage based standard line[%s]: namespace %s does not match invoice namespace %s", stdLine.ID, stdLine.Namespace, input.Invoice.Namespace)
		}

		if _, ok := seenChargeIDs[*stdLine.ChargeID]; ok {
			continue
		}

		seenChargeIDs[*stdLine.ChargeID] = struct{}{}
		chargeIDs = append(chargeIDs, *stdLine.ChargeID)
	}

	charges, err := e.service.GetByIDs(ctx, usagebased.GetByIDsInput{
		Namespace: input.Invoice.Namespace,
		IDs:       chargeIDs,
		Expands:   expands,
	})
	if err != nil {
		return nil, fmt.Errorf("getting usage based charges for %s: %w", operation, err)
	}

	// A standard line can only belong to a credit then invoice charge.
	chargesByID := make(map[string]usagebased.CreditThenInvoiceCharge, len(charges))
	for _, charge := range charges {
		creditThenInvoiceCharge, err := charge.AsCreditThenInvoice()
		if err != nil {
			return nil, fmt.Errorf("getting usage based charges for %s: %w", operation, err)
		}

		chargesByID[creditThenInvoiceCharge.ID] = creditThenInvoiceCharge
	}

	return chargesByID, nil
}

func (e *LineEngine) OnInvoiceFinalizing(ctx context.Context, input billing.OnInvoiceFinalizingInput) (billing.StandardLines, error) {
	if err := input.Validate(); err != nil {
		return nil, fmt.Errorf("validating input: %w", err)
	}

	return slicesx.MapWithErr(input.Lines, func(stdLine *billing.StandardLine) (*billing.StandardLine, error) {
		if stdLine.IsDeleted() {
			return stdLine, nil
		}

		stateMachine, err := e.newStateMachineForStandardLine(ctx, stdLine)
		if err != nil {
			return nil, err
		}

		if stateMachine.GetCharge().SettlementMode() != productcatalog.CreditThenInvoiceSettlementMode {
			return stdLine, nil
		}

		patches, err := stateMachine.FireAndAdvanceUntilInvoicePatchesOrStable(ctx, meta.TriggerInvoiceFinalizing, billing.StandardLineWithInvoiceHeader{
			Line:    stdLine,
			Invoice: input.Invoice,
		})
		if err != nil {
			return nil, fmt.Errorf("finalizing invoice line for charge[%s]: %w", *stdLine.ChargeID, err)
		}

		updatedLine, err := patches.RequireSingularStandardLineUpdateOrEmpty(stdLine.GetLineID(), input.Invoice.ID)
		if err != nil {
			return nil, fmt.Errorf("validating finalizing update for line[%s]: %w", stdLine.ID, err)
		}

		if updatedLine == nil {
			return stdLine, nil
		}

		return updatedLine, nil
	})
}

func (e *LineEngine) OnInvoiceIssued(ctx context.Context, input billing.OnInvoiceIssuedInput) error {
	if err := input.Validate(); err != nil {
		return fmt.Errorf("validating input: %w", err)
	}

	return e.fireLineTrigger(ctx, fireLineTriggerInput{
		Lines:   input.Lines,
		Trigger: meta.TriggerInvoiceIssued,
		InputFn: func(stdLine *billing.StandardLine) models.Validator {
			return billing.StandardLineWithInvoiceHeader{
				Line:    stdLine,
				Invoice: input.Invoice,
			}
		},
		ShouldSkipFn: func(charge usagebased.Charge, stdLine *billing.StandardLine) (bool, error) {
			// Billing retries invoice_issued for every line when any line callback fails.
			// A preceding line can therefore have committed its charge and ledger updates.
			// Immutable is persisted only after that work succeeds, so a matching run is
			// already complete and must not receive invoice_issued again.
			// See TestCreditThenInvoiceTestSuite/TestUsageBasedIssuingRetryPreservesCompletedChargeBooking.
			creditThenInvoiceCharge, err := charge.AsCreditThenInvoice()
			if err != nil {
				return false, nil
			}

			run, err := creditThenInvoiceCharge.Realizations.GetByLineID(stdLine.ID)
			if err != nil || !run.Immutable {
				return false, nil
			}

			if run.InvoiceID == nil || *run.InvoiceID != input.Invoice.ID {
				return false, fmt.Errorf("issued realization run[%s] invoice does not match invoice[%s]", run.ID.ID, input.Invoice.ID)
			}

			return true, nil
		},
	})
}

func (e *LineEngine) OnPaymentAuthorized(ctx context.Context, input billing.OnPaymentAuthorizedInput) error {
	if err := input.Validate(); err != nil {
		return fmt.Errorf("validating input: %w", err)
	}

	return e.recordRunPayments(ctx, recordRunPaymentsInput{
		Lines:    input.Lines,
		Invoice:  input.Invoice,
		RecordFn: e.recordPaymentAuthorized,
	})
}

func (e *LineEngine) OnPaymentSettled(ctx context.Context, input billing.OnPaymentSettledInput) error {
	if err := input.Validate(); err != nil {
		return fmt.Errorf("validating input: %w", err)
	}

	return e.recordRunPayments(ctx, recordRunPaymentsInput{
		Lines:    input.Lines,
		Invoice:  input.Invoice,
		RecordFn: e.recordPaymentSettled,
	})
}

type fireLineTriggerInput struct {
	Lines        billing.StandardLines
	Trigger      meta.Trigger
	InputFn      func(*billing.StandardLine) models.Validator
	ShouldSkipFn func(usagebased.Charge, *billing.StandardLine) (bool, error)
}

func (i fireLineTriggerInput) Validate() error {
	if len(i.Lines) == 0 {
		return fmt.Errorf("lines are required")
	}

	if i.Trigger == "" {
		return fmt.Errorf("trigger is required")
	}

	if i.InputFn == nil {
		return fmt.Errorf("inputFn is required")
	}

	return nil
}

func (e *LineEngine) fireLineTrigger(ctx context.Context, input fireLineTriggerInput) error {
	if err := input.Validate(); err != nil {
		return fmt.Errorf("validating fire line trigger input: %w", err)
	}

	for _, stdLine := range input.Lines {
		stateMachine, err := e.newStateMachineForStandardLine(ctx, stdLine)
		if err != nil {
			return err
		}

		charge := stateMachine.GetCharge()

		chargeAccessor, err := charge.AsChargeAccessor()
		if err != nil {
			return err
		}

		chargeBase := chargeAccessor.GetBase()

		if input.ShouldSkipFn != nil {
			shouldSkip, err := input.ShouldSkipFn(charge, stdLine)
			if err != nil {
				return fmt.Errorf("checking whether to skip %s for charge[%s]: %w", input.Trigger, chargeBase.ID, err)
			}

			if shouldSkip {
				continue
			}
		}

		canFire, err := stateMachine.CanFire(ctx, input.Trigger)
		if err != nil {
			return fmt.Errorf("checking %s for charge[%s]: %w", input.Trigger, chargeBase.ID, err)
		}

		if !canFire {
			return fmt.Errorf(
				"charge[%s] in status %s cannot handle %s for standard line[%s]",
				chargeBase.ID,
				chargeBase.Status,
				input.Trigger,
				stdLine.ID,
			)
		}

		if err := stateMachine.FireAndAdvanceUntilStable(ctx, input.Trigger, input.InputFn(stdLine)); err != nil {
			return fmt.Errorf("triggering %s for charge[%s]: %w", input.Trigger, chargeBase.ID, err)
		}
	}

	return nil
}

func (e *LineEngine) newStateMachineForStandardLine(ctx context.Context, stdLine *billing.StandardLine) (StateMachine, error) {
	if stdLine.ChargeID == nil {
		return nil, fmt.Errorf("usage based standard line[%s]: charge id is required", stdLine.ID)
	}

	charge, err := e.service.GetByID(ctx, usagebased.GetByIDInput{
		ChargeID: meta.ChargeID{
			Namespace: stdLine.Namespace,
			ID:        *stdLine.ChargeID,
		},
		Expands: meta.Expands{meta.ExpandRealizations},
	})
	if err != nil {
		return nil, fmt.Errorf("getting usage based charge for line[%s]: %w", stdLine.ID, err)
	}

	chargeAccessor, err := charge.AsChargeAccessor()
	if err != nil {
		return nil, err
	}

	stateMachine, err := e.service.newStateMachineForCharge(ctx, chargeAccessor)
	if err != nil {
		return nil, fmt.Errorf("creating state machine for line[%s]: %w", stdLine.ID, err)
	}

	return stateMachine, nil
}

func isUsageBasedSplitPeriodEmpty(line billing.GatheringLine) (bool, error) {
	price := line.GetPrice()
	if price == nil {
		return false, fmt.Errorf("price is nil")
	}

	if price.Type() == productcatalog.FlatPriceType {
		return false, nil
	}

	return line.GetServicePeriod().Truncate(streaming.MinimumWindowSizeDuration).IsEmpty(), nil
}
