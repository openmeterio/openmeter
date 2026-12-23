package run

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/invoicedusage"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/pkg/models"
)

type BookAccruedInvoiceUsageInput struct {
	Charge            usagebased.CreditThenInvoiceCharge
	Run               usagebased.CreditThenInvoiceRealizationRun
	RecognizedRevenue usagebased.CreditThenInvoiceRecognizedRevenue
	Line              billing.StandardLine
}

func (i BookAccruedInvoiceUsageInput) Validate() error {
	if err := i.Charge.Validate(); err != nil {
		return fmt.Errorf("charge: %w", err)
	}

	if err := i.Run.Validate(); err != nil {
		return fmt.Errorf("run: %w", err)
	}

	if err := i.RecognizedRevenue.Validate(); err != nil {
		return fmt.Errorf("recognized revenue: %w", err)
	}

	if !slices.Contains(i.Run.IncludesRecognizedRevenueFrom, i.RecognizedRevenue.ID) {
		return fmt.Errorf("run %s does not include the recognized revenue", i.Run.ID.ID)
	}

	if err := i.Line.Validate(); err != nil {
		return fmt.Errorf("line: %w", err)
	}

	if i.Run.LineID == nil {
		return fmt.Errorf("run %s has no linked standard line", i.Run.ID.ID)
	}

	if *i.Run.LineID != i.Line.ID {
		return fmt.Errorf("run %s already linked to a different line", i.Run.ID.ID)
	}

	if i.Run.FiatOverageInvoiceUsage != nil || i.RecognizedRevenue.InvoiceUsage != nil {
		return fmt.Errorf("run %s already has an invoice usage", i.Run.ID.ID)
	}

	if i.Run.NoFiatTransactionRequired && !i.Line.Totals.Total.IsZero() {
		return fmt.Errorf("run %s requires no fiat transaction but line total is non-zero", i.Run.ID.ID)
	}

	if !i.Run.NoFiatTransactionRequired && i.Line.Totals.Total.IsZero() {
		return fmt.Errorf("run %s has zero line total but requires a fiat transaction", i.Run.ID.ID)
	}

	return nil
}

// withInvoiceUsage puts the accrued usage where the charge's currency keeps
// it: the fiat overage on the run, charge-currency usage on recognized revenue.
func (i BookAccruedInvoiceUsageInput) withInvoiceUsage(accruedUsage invoicedusage.AccruedUsage) BookAccruedInvoiceUsageResult {
	// TODO[revrecog-split]: a custom-currency charge will accrue on recognized revenue too, review which side is written.
	if i.Charge.Intent.GetCurrency().IsCustom() {
		i.Run.FiatOverageInvoiceUsage = &accruedUsage
	} else {
		i.RecognizedRevenue.InvoiceUsage = &accruedUsage
	}

	return BookAccruedInvoiceUsageResult{
		Run:               i.Run,
		RecognizedRevenue: i.RecognizedRevenue,
		InvoiceUsage:      &accruedUsage,
	}
}

type BookAccruedInvoiceUsageResult struct {
	Run               usagebased.CreditThenInvoiceRealizationRun
	RecognizedRevenue usagebased.CreditThenInvoiceRecognizedRevenue
	InvoiceUsage      *invoicedusage.AccruedUsage
}

func (s *Service) BookAccruedInvoiceUsage(ctx context.Context, in BookAccruedInvoiceUsageInput) (BookAccruedInvoiceUsageResult, error) {
	if err := in.Validate(); err != nil {
		return BookAccruedInvoiceUsageResult{}, err
	}

	if in.Run.NoFiatTransactionRequired {
		accruedUsage, err := s.adapter.CreateRunInvoicedUsage(ctx, in.Run.ID, invoicedusage.AccruedUsage{
			ServicePeriod: in.Line.Period,
			Totals:        totals.DeltaTotals{Totals: in.Line.Totals},
		})
		if err != nil {
			return BookAccruedInvoiceUsageResult{}, fmt.Errorf("create invoiced usage for run %s: %w", in.Run.ID.ID, err)
		}

		return in.withInvoiceUsage(accruedUsage), nil
	}

	var ledgerTransactionRef ledgertransaction.GroupReference
	if in.Charge.Intent.GetCurrency().IsCustom() {
		input := usagebased.OnCustomCurrencyOverageAccruedInput{
			Charge: in.Charge,
			Run:    in.Run,
		}
		if err := input.Validate(); err != nil {
			return BookAccruedInvoiceUsageResult{}, fmt.Errorf("validate on custom currency overage accrued input: %w", err)
		}

		result, err := s.handler.OnCustomCurrencyOverageAccrued(ctx, input)
		if err != nil {
			return BookAccruedInvoiceUsageResult{}, fmt.Errorf("on usage-based custom currency overage accrued: %w", err)
		}

		if err := result.Validate(); err != nil {
			return BookAccruedInvoiceUsageResult{}, fmt.Errorf("validate on custom currency overage accrued result: %w", err)
		}

		if !result.TotalFiatAmount.Equal(in.Line.Totals.Total) {
			return BookAccruedInvoiceUsageResult{}, fmt.Errorf(
				"custom currency overage booked fiat amount does not match line total: %s != %s",
				result.TotalFiatAmount,
				in.Line.Totals.Total,
			)
		}

		ledgerTransactionRef = result.TransactionGroup
	} else {
		input := usagebased.OnInvoiceUsageAccruedInput{
			Charge:        in.Charge,
			Run:           in.Run,
			ServicePeriod: in.Line.Period,
			BookedAt:      in.Line.Period.To,
			Amount:        in.Line.Totals.Total,
		}
		if err := input.Validate(); err != nil {
			return BookAccruedInvoiceUsageResult{}, fmt.Errorf("validate on invoice usage accrued input: %w", err)
		}

		var err error
		ledgerTransactionRef, err = s.handler.OnInvoiceUsageAccrued(ctx, input)
		if err != nil {
			return BookAccruedInvoiceUsageResult{}, fmt.Errorf("on usage-based invoice usage accrued: %w", err)
		}
	}

	if ledgerTransactionRef.TransactionGroupID == "" {
		return BookAccruedInvoiceUsageResult{}, fmt.Errorf("no ledger transaction is returned for run %s", in.Run.ID.ID)
	}

	accruedUsage, err := s.adapter.CreateRunInvoicedUsage(ctx, in.Run.ID, invoicedusage.AccruedUsage{
		ServicePeriod:     in.Line.Period,
		Totals:            totals.DeltaTotals{Totals: in.Line.Totals},
		LedgerTransaction: &ledgerTransactionRef,
	})
	if err != nil {
		return BookAccruedInvoiceUsageResult{}, fmt.Errorf("create invoiced usage for run %s: %w", in.Run.ID.ID, err)
	}

	return in.withInvoiceUsage(accruedUsage), nil
}

type CorrectAccruedUsageInput struct {
	Charge            usagebased.CreditThenInvoiceCharge
	Run               usagebased.CreditThenInvoiceRealizationRun
	RecognizedRevenue usagebased.CreditThenInvoiceRecognizedRevenue
}

func (i CorrectAccruedUsageInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.Run.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	if err := i.RecognizedRevenue.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("recognized revenue: %w", err))
	}

	if !slices.Contains(i.Run.IncludesRecognizedRevenueFrom, i.RecognizedRevenue.ID) {
		errs = append(errs, errors.New("run does not include the recognized revenue"))
	}

	if !i.Charge.Intent.GetCurrency().IsCustom() {
		errs = append(errs, errors.New("charge currency must be custom"))
	}

	if i.Run.Immutable {
		errs = append(errs, errors.New("cannot correct accrued usage for immutable run"))
	}

	if i.Run.FiatOverageInvoiceUsage == nil {
		errs = append(errs, errors.New("run must have accrued usage"))
	}

	if i.Charge.GetCurrentRealizationRunID() == nil {
		errs = append(errs, errors.New("charge has no current realization run"))
	} else if *i.Charge.GetCurrentRealizationRunID() != i.Run.ID.ID {
		errs = append(errs, fmt.Errorf(
			"run is not the charge's current realization run [current_run_id=%s run_id=%s]",
			*i.Charge.GetCurrentRealizationRunID(),
			i.Run.ID.ID,
		))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// CorrectAccruedUsage reverses a mutable custom-currency run's prepared gross
// overage and removes the transient preparation so the run can be prepared again.
func (s *Service) CorrectAccruedUsage(ctx context.Context, input CorrectAccruedUsageInput) (usagebased.CreditThenInvoiceRealizationRun, error) {
	if err := input.Validate(); err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRun](), err
	}

	correctionInput := usagebased.OnCustomCurrencyOverageAccruedCorrectionInput{
		Charge: input.Charge,
		Run:    input.Run,
	}
	if err := correctionInput.Validate(); err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRun](), fmt.Errorf("validate custom-currency overage accrual correction: %w", err)
	}

	if err := s.handler.OnCustomCurrencyOverageAccruedCorrection(ctx, correctionInput); err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRun](), fmt.Errorf("correct custom-currency overage accrual: %w", err)
	}

	// TODO[revrecog-split]: only the run's fiat overage accrual is removed, the recognized revenue's accrual will need the same.
	if err := s.adapter.DeleteRunInvoicedUsage(ctx, input.Run.FiatOverageInvoiceUsage.NamespacedID); err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRun](), fmt.Errorf("delete custom-currency overage preparation: %w", err)
	}

	input.Run.FiatOverageInvoiceUsage = nil

	return input.Run, nil
}

func (s *Service) MarkInvoiceIssued(ctx context.Context, run usagebased.CreditThenInvoiceRealizationRun) (usagebased.CreditThenInvoiceRealizationRun, error) {
	runBase, err := s.adapter.UpdateRealizationRun(ctx, usagebased.UpdateRealizationRunInput{
		ID:        run.ID,
		Immutable: mo.Some(true),
	})
	if err != nil {
		return usagebased.CreditThenInvoiceRealizationRun{}, fmt.Errorf("updating issued realization run: %w", err)
	}

	// The stored run row holds neither the detailed lines nor the link to the
	// recognized revenue, so the base read back from it must not drop them.
	runBase.IncludesRecognizedRevenueFrom = run.IncludesRecognizedRevenueFrom
	runBase.DetailedLines = run.DetailedLines

	run.RealizationRunBase = runBase
	run.Immutable = true

	return run, nil
}
