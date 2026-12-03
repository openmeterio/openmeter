package run

import (
	"context"
	"errors"
	"fmt"

	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/invoicedusage"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/models"
)

type BookAccruedInvoiceUsageInput struct {
	Charge usagebased.Charge
	usagebased.RealizationRunRecords
	Line billing.StandardLine
}

func (i BookAccruedInvoiceUsageInput) Validate() error {
	if err := i.Charge.Validate(); err != nil {
		return fmt.Errorf("charge: %w", err)
	}

	if err := i.RealizationRunRecords.Validate(); err != nil {
		return fmt.Errorf("run: %w", err)
	}

	if err := i.Line.Validate(); err != nil {
		return fmt.Errorf("line: %w", err)
	}

	usage, revenue, err := i.RealizationRunRecords.AsCreditThenInvoice()
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}

	if usage.LineID == nil {
		return fmt.Errorf("run %s has no linked standard line", usage.ID.ID)
	}

	if *usage.LineID != i.Line.ID {
		return fmt.Errorf("run %s already linked to a different line", usage.ID.ID)
	}

	if revenue.InvoiceUsage != nil {
		return fmt.Errorf("run %s already has an invoice usage", usage.ID.ID)
	}

	if usage.NoFiatTransactionRequired && !i.Line.Totals.Total.IsZero() {
		return fmt.Errorf("run %s requires no fiat transaction but line total is non-zero", usage.ID.ID)
	}

	if !usage.NoFiatTransactionRequired && i.Line.Totals.Total.IsZero() {
		return fmt.Errorf("run %s has zero line total but requires a fiat transaction", usage.ID.ID)
	}

	return nil
}

type BookAccruedInvoiceUsageResult struct {
	usagebased.RealizationRunRecords
	InvoiceUsage *invoicedusage.AccruedUsage
}

func (s *Service) BookAccruedInvoiceUsage(ctx context.Context, in BookAccruedInvoiceUsageInput) (BookAccruedInvoiceUsageResult, error) {
	if err := in.Validate(); err != nil {
		return BookAccruedInvoiceUsageResult{}, err
	}

	records := in.RealizationRunRecords

	usage, revenue, err := records.AsCreditThenInvoice()
	if err != nil {
		return BookAccruedInvoiceUsageResult{}, err
	}

	if usage.NoFiatTransactionRequired {
		accruedUsage, err := s.adapter.CreateRunInvoicedUsage(ctx, records.RunID(), invoicedusage.AccruedUsage{
			ServicePeriod: in.Line.Period,
			Totals:        totals.DeltaTotals{Totals: in.Line.Totals},
		})
		if err != nil {
			return BookAccruedInvoiceUsageResult{}, fmt.Errorf("create invoiced usage for run %s: %w", usage.ID.ID, err)
		}

		revenue.InvoiceUsage = &accruedUsage
		records.RecognizedRevenue = usagebased.NewRecognizedRevenue(revenue)

		return BookAccruedInvoiceUsageResult{
			RealizationRunRecords: records,
			InvoiceUsage:          &accruedUsage,
		}, nil
	}

	var ledgerTransactionRef ledgertransaction.GroupReference
	if in.Charge.Intent.GetCurrency().IsCustom() {
		input := usagebased.OnCustomCurrencyOverageAccruedInput{
			Charge:            in.Charge,
			Run:               records.Run,
			RecognizedRevenue: records.RecognizedRevenue,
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
			Run:           records.Run,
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
		return BookAccruedInvoiceUsageResult{}, fmt.Errorf("no ledger transaction is returned for run %s", usage.ID.ID)
	}

	accruedUsage, err := s.adapter.CreateRunInvoicedUsage(ctx, records.RunID(), invoicedusage.AccruedUsage{
		ServicePeriod:     in.Line.Period,
		Totals:            totals.DeltaTotals{Totals: in.Line.Totals},
		LedgerTransaction: &ledgerTransactionRef,
	})
	if err != nil {
		return BookAccruedInvoiceUsageResult{}, fmt.Errorf("create invoiced usage for run %s: %w", usage.ID.ID, err)
	}

	revenue.InvoiceUsage = &accruedUsage
	records.RecognizedRevenue = usagebased.NewRecognizedRevenue(revenue)

	return BookAccruedInvoiceUsageResult{
		RealizationRunRecords: records,
		InvoiceUsage:          &accruedUsage,
	}, nil
}

type CorrectAccruedUsageInput struct {
	Charge usagebased.Charge
	usagebased.RealizationRunRecords
}

func (i CorrectAccruedUsageInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if err := i.RealizationRunRecords.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	}

	if i.Charge.Intent.GetSettlementMode() != productcatalog.CreditThenInvoiceSettlementMode {
		errs = append(errs, errors.New("settlement mode must be credit_then_invoice"))
	}

	if !i.Charge.Intent.GetCurrency().IsCustom() {
		errs = append(errs, errors.New("charge currency must be custom"))
	}

	usage, revenue, err := i.RealizationRunRecords.AsCreditThenInvoice()
	if err != nil {
		errs = append(errs, fmt.Errorf("run: %w", err))
	} else {
		if usage.Immutable {
			errs = append(errs, errors.New("cannot correct accrued usage for immutable run"))
		}

		if revenue.InvoiceUsage == nil {
			errs = append(errs, errors.New("run must have accrued usage"))
		}
	}

	if i.Charge.State.CurrentRealizationRunID == nil {
		errs = append(errs, errors.New("charge has no current realization run"))
	} else if *i.Charge.State.CurrentRealizationRunID != i.RunID().ID {
		errs = append(errs, fmt.Errorf(
			"run is not the charge's current realization run [current_run_id=%s run_id=%s]",
			*i.Charge.State.CurrentRealizationRunID,
			i.RunID().ID,
		))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// CorrectAccruedUsage reverses a mutable custom-currency run's prepared gross
// overage and removes the transient preparation so the run can be prepared again.
func (s *Service) CorrectAccruedUsage(ctx context.Context, input CorrectAccruedUsageInput) (usagebased.RealizationRunRecords, error) {
	if err := input.Validate(); err != nil {
		return usagebased.RealizationRunRecords{}, err
	}

	records := input.RealizationRunRecords

	correctionInput := usagebased.OnCustomCurrencyOverageAccruedCorrectionInput{
		Charge:            input.Charge,
		Run:               records.Run,
		RecognizedRevenue: records.RecognizedRevenue,
	}
	if err := correctionInput.Validate(); err != nil {
		return usagebased.RealizationRunRecords{}, fmt.Errorf("validate custom-currency overage accrual correction: %w", err)
	}

	if err := s.handler.OnCustomCurrencyOverageAccruedCorrection(ctx, correctionInput); err != nil {
		return usagebased.RealizationRunRecords{}, fmt.Errorf("correct custom-currency overage accrual: %w", err)
	}

	revenue, err := records.RecognizedRevenue.AsCreditThenInvoice()
	if err != nil {
		return usagebased.RealizationRunRecords{}, err
	}

	if err := s.adapter.DeleteRunInvoicedUsage(ctx, revenue.InvoiceUsage.NamespacedID); err != nil {
		return usagebased.RealizationRunRecords{}, fmt.Errorf("delete custom-currency overage preparation: %w", err)
	}

	revenue.InvoiceUsage = nil
	records.RecognizedRevenue = usagebased.NewRecognizedRevenue(revenue)

	return records, nil
}

func (s *Service) MarkInvoiceIssued(ctx context.Context, records usagebased.RealizationRunRecords) (usagebased.RealizationRunRecords, error) {
	row, err := s.adapter.UpdateRealizationRun(ctx, usagebased.UpdateRealizationRunInput{
		ID:        records.RunID(),
		Immutable: mo.Some(true),
	})
	if err != nil {
		return usagebased.RealizationRunRecords{}, fmt.Errorf("updating issued realization run: %w", err)
	}

	records, err = records.WithRow(row)
	if err != nil {
		return usagebased.RealizationRunRecords{}, fmt.Errorf("apply updated realization run: %w", err)
	}

	return records, nil
}
