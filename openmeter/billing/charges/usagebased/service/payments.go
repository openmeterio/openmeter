package service

import (
	"context"
	"fmt"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/payment"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagebasedrun "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/run"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type recordRunPaymentsInput struct {
	Lines    billing.StandardLines
	Invoice  billing.StandardInvoice
	RecordFn func(ctx context.Context, stateMachine StateMachine, line billing.StandardLine, invoice billing.StandardInvoice) error
}

func (i recordRunPaymentsInput) Validate() error {
	if len(i.Lines) == 0 {
		return fmt.Errorf("lines are required")
	}

	if i.Invoice.ID == "" {
		return fmt.Errorf("invoice is required")
	}

	if i.RecordFn == nil {
		return fmt.Errorf("recordFn is required")
	}

	return nil
}

func (e *LineEngine) recordRunPayments(ctx context.Context, input recordRunPaymentsInput) error {
	if err := input.Validate(); err != nil {
		return fmt.Errorf("validating record run payments input: %w", err)
	}

	for _, stdLine := range input.Lines {
		stateMachine, err := e.newStateMachineForStandardLine(ctx, stdLine)
		if err != nil {
			return err
		}

		if err := input.RecordFn(ctx, stateMachine, *stdLine, input.Invoice); err != nil {
			return err
		}
	}

	return nil
}

func (e *LineEngine) recordPaymentAuthorized(ctx context.Context, stateMachine StateMachine, line billing.StandardLine, invoice billing.StandardInvoice) error {
	charge := stateMachine.GetCharge()

	run, err := getRunForLine(charge, line.ID)
	if err != nil {
		return err
	}

	records, err := charge.GetRealizationRunRecords(run)
	if err != nil {
		return fmt.Errorf("getting realization run records for line %s: %w", line.ID, err)
	}

	_, err = e.service.runs.BookInvoicedPaymentAuthorized(ctx, usagebasedrun.BookInvoicedPaymentAuthorizedInput{
		Charge:                charge,
		RealizationRunRecords: records,
		Invoice:               invoice,
		Line:                  line,
	})
	if err != nil {
		return fmt.Errorf("authorize invoice payment for charge[%s]: %w", charge.ID, err)
	}

	return nil
}

func (e *LineEngine) recordPaymentSettled(ctx context.Context, stateMachine StateMachine, line billing.StandardLine, invoice billing.StandardInvoice) error {
	charge := stateMachine.GetCharge()

	run, err := getRunForLine(charge, line.ID)
	if err != nil {
		return err
	}

	records, err := charge.GetRealizationRunRecords(run)
	if err != nil {
		return fmt.Errorf("getting realization run records for line %s: %w", line.ID, err)
	}

	usage, err := run.AsCreditThenInvoice()
	if err != nil {
		return fmt.Errorf("realization run for line %s: %w", line.ID, err)
	}

	// A settled booking keeps its ledger entries; the charge may still need advancing.
	alreadySettled := false
	if booked := usage.Payment; booked != nil {
		alreadySettled, err = booked.IsSettledFor(payment.BookingKey{
			Namespace:  charge.Namespace,
			InvoiceID:  invoice.ID,
			LineID:     line.ID,
			FiatAmount: line.Totals.Total,
		})
		if err != nil {
			return fmt.Errorf("charge[%s]: %w", charge.ID, err)
		}
	}

	if !alreadySettled {
		result, err := e.service.runs.SettleInvoicedPayment(ctx, usagebasedrun.SettleInvoicedPaymentInput{
			Charge:                charge,
			RealizationRunRecords: records,
			Invoice:               invoice,
			Line:                  line,
		})
		if err != nil {
			return fmt.Errorf("settle invoice payment for charge[%s]: %w", charge.ID, err)
		}

		if err := charge.SetRealizationRunRecords(result.RealizationRunRecords); err != nil {
			return fmt.Errorf("update realization run: %w", err)
		}
	}

	advancementStateMachine, err := e.service.newStateMachineForCharge(ctx, charge)
	if err != nil {
		return fmt.Errorf("new state machine: %w", err)
	}

	if err := advancementStateMachine.AdvanceUntilStable(ctx); err != nil {
		return fmt.Errorf("advancing charge[%s] after payment settlement: %w", charge.ID, err)
	}

	return nil
}

func areAllRealizationRunsSettled(charge usagebased.Charge) (bool, error) {
	hasFinalRealization := false

	for _, run := range charge.Realizations {
		if run.IsVoidedBillingHistory() {
			continue
		}

		// Zero-fiat-amount overages bypass invoice issuance, they are removed from the
		// invoice, thus we can consider them settled.
		fiatOverage, err := calculateFiatOverageForRun(charge, run)
		if err != nil {
			return false, fmt.Errorf("calculating fiat overage for realization run[%s]: %w", run.GetBase().ID.ID, err)
		}

		records, err := charge.GetRealizationRunRecords(run)
		if err != nil {
			return false, fmt.Errorf("getting records of realization run[%s]: %w", run.GetBase().ID.ID, err)
		}

		usage, revenue, err := records.AsCreditThenInvoice()
		if err != nil {
			return false, fmt.Errorf("realization run[%s]: %w", run.GetBase().ID.ID, err)
		}

		if isFinalRunInPeriod(charge, timeutil.ClosedPeriod{
			From: charge.Intent.GetEffectiveServicePeriod().From,
			To:   usage.ServicePeriodTo,
		}) && (revenue.InvoiceUsage != nil || fiatOverage.ShouldOmitInvoiceLine) {
			hasFinalRealization = true
		}

		if fiatOverage.ShouldOmitInvoiceLine {
			continue
		}

		if revenue.InvoiceUsage == nil {
			continue
		}

		if usage.NoFiatTransactionRequired {
			continue
		}

		if usage.Payment == nil || usage.Payment.Status != payment.StatusSettled {
			return false, nil
		}
	}

	return hasFinalRealization, nil
}
