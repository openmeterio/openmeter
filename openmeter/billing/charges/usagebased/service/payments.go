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
	charge, err := stateMachine.GetCharge().AsCreditThenInvoice()
	if err != nil {
		return err
	}

	run, err := charge.Realizations.GetByLineID(line.ID)
	if err != nil {
		return err
	}

	_, err = e.service.runs.BookInvoicedPaymentAuthorized(ctx, usagebasedrun.BookInvoicedPaymentAuthorizedInput{
		Charge:  charge,
		Run:     run,
		Invoice: invoice,
		Line:    line,
	})
	if err != nil {
		return fmt.Errorf("authorize invoice payment for charge[%s]: %w", charge.ID, err)
	}

	return nil
}

func (e *LineEngine) recordPaymentSettled(ctx context.Context, stateMachine StateMachine, line billing.StandardLine, invoice billing.StandardInvoice) error {
	charge, err := stateMachine.GetCharge().AsCreditThenInvoice()
	if err != nil {
		return err
	}

	run, err := charge.Realizations.GetByLineID(line.ID)
	if err != nil {
		return err
	}

	// A settled booking keeps its ledger entries; the charge may still need advancing.
	alreadySettled := false
	if booked := run.Payment; booked != nil {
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
			Charge:  charge,
			Run:     run,
			Invoice: invoice,
			Line:    line,
		})
		if err != nil {
			return fmt.Errorf("settle invoice payment for charge[%s]: %w", charge.ID, err)
		}

		if err := charge.Realizations.SetRealizationRun(result.Run); err != nil {
			return fmt.Errorf("update realization run: %w", err)
		}
	}

	advancementStateMachine, err := e.service.newStateMachineForCharge(ctx, charge.AsCharge())
	if err != nil {
		return fmt.Errorf("new state machine: %w", err)
	}

	if err := advancementStateMachine.AdvanceUntilStable(ctx); err != nil {
		return fmt.Errorf("advancing charge[%s] after payment settlement: %w", charge.ID, err)
	}

	return nil
}

func areAllRealizationRunsSettled(charge usagebased.CreditThenInvoiceCharge) (bool, error) {
	hasFinalRealization := false

	for _, run := range charge.Realizations {
		if run.IsVoidedBillingHistory() {
			continue
		}

		recognizedRevenue, err := charge.RevenueRecognitions.GetByRealizationRun(run)
		if err != nil {
			return false, err
		}

		// Zero-fiat-amount overages bypass invoice issuance, they are removed from the
		// invoice, thus we can consider them settled.
		fiatOverage, err := calculateFiatOverageForRun(charge, run)
		if err != nil {
			return false, fmt.Errorf("calculating fiat overage for realization run[%s]: %w", run.ID.ID, err)
		}

		if isFinalRunInPeriod(charge, timeutil.ClosedPeriod{
			From: charge.Intent.GetEffectiveServicePeriod().From,
			To:   run.ServicePeriodTo,
		}) && (recognizedRevenue.InvoiceUsage != nil || fiatOverage.ShouldOmitInvoiceLine) {
			hasFinalRealization = true
		}

		if fiatOverage.ShouldOmitInvoiceLine {
			continue
		}

		if recognizedRevenue.InvoiceUsage == nil {
			continue
		}

		if run.NoFiatTransactionRequired {
			continue
		}

		if run.Payment == nil || run.Payment.Status != payment.StatusSettled {
			return false, nil
		}
	}

	return hasFinalRealization, nil
}
