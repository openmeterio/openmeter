package run

import (
	"context"
	"fmt"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/ledgertransaction"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/payment"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/pkg/clock"
)

type BookInvoicedPaymentAuthorizedInput struct {
	Charge usagebased.Charge
	usagebased.RealizationRunRecords
	Invoice billing.StandardInvoice
	Line    billing.StandardLine
}

func (i BookInvoicedPaymentAuthorizedInput) Validate() error {
	if err := i.Charge.Validate(); err != nil {
		return fmt.Errorf("charge: %w", err)
	}

	if err := i.RealizationRunRecords.Validate(); err != nil {
		return fmt.Errorf("run: %w", err)
	}

	if err := i.Line.Validate(); err != nil {
		return fmt.Errorf("line: %w", err)
	}

	if i.Invoice.ID == "" {
		return fmt.Errorf("invoice id is required")
	}

	usage, err := i.Run.AsCreditThenInvoice()
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}

	if usage.LineID == nil {
		return fmt.Errorf("run %s has no linked standard line", usage.ID.ID)
	}

	if *usage.LineID != i.Line.ID {
		return fmt.Errorf("run %s already linked to a different line", usage.ID.ID)
	}

	return nil
}

type BookInvoicedPaymentAuthorizedResult struct {
	usagebased.RealizationRunRecords
	Payment *payment.Invoiced
}

func (s *Service) BookInvoicedPaymentAuthorized(ctx context.Context, in BookInvoicedPaymentAuthorizedInput) (BookInvoicedPaymentAuthorizedResult, error) {
	if err := in.Validate(); err != nil {
		return BookInvoicedPaymentAuthorizedResult{}, err
	}

	records := in.RealizationRunRecords

	usage, err := records.Run.AsCreditThenInvoice()
	if err != nil {
		return BookInvoicedPaymentAuthorizedResult{}, err
	}

	fiatAmount := in.Line.Totals.Total
	if booked := usage.Payment; booked != nil {
		if booked.IsBookedFor(payment.BookingKey{
			Namespace:  in.Charge.Namespace,
			InvoiceID:  in.Invoice.ID,
			LineID:     in.Line.ID,
			FiatAmount: fiatAmount,
		}) {
			return BookInvoicedPaymentAuthorizedResult{RealizationRunRecords: records, Payment: booked}, nil
		}

		return BookInvoicedPaymentAuthorizedResult{}, payment.ErrPaymentAlreadyAuthorized.
			WithAttrs(in.Charge.ErrorAttributes()).
			WithAttrs(booked.ErrorAttributes())
	}

	if usage.NoFiatTransactionRequired || fiatAmount.IsZero() {
		return BookInvoicedPaymentAuthorizedResult{
			RealizationRunRecords: records,
		}, nil
	}

	eventAt := clock.Now()
	input := usagebased.OnPaymentAuthorizedInput{
		Charge:     in.Charge,
		Run:        records.Run,
		EventAt:    eventAt,
		FiatAmount: fiatAmount,
	}
	if err := input.Validate(); err != nil {
		return BookInvoicedPaymentAuthorizedResult{}, fmt.Errorf("validate on payment authorized input: %w", err)
	}

	ledgerTransactionRef, err := s.handler.OnPaymentAuthorized(ctx, input)
	if err != nil {
		return BookInvoicedPaymentAuthorizedResult{}, fmt.Errorf("on usage-based payment authorized: %w", err)
	}

	paymentRealization, err := s.adapter.CreateRunPayment(ctx, records.RunID(), payment.InvoicedCreate{
		Namespace: in.Charge.Namespace,
		LineID:    in.Line.ID,
		InvoiceID: in.Invoice.ID,
		Base: payment.Base{
			ServicePeriod: in.Line.Period,
			FiatAmount:    fiatAmount,
			Authorized: &ledgertransaction.TimedGroupReference{
				GroupReference: ledgertransaction.GroupReference{
					TransactionGroupID: ledgerTransactionRef.TransactionGroupID,
				},
				Time: eventAt,
			},
			Status: payment.StatusAuthorized,
		},
	})
	if err != nil {
		return BookInvoicedPaymentAuthorizedResult{}, fmt.Errorf("create invoiced payment for run %s: %w", usage.ID.ID, err)
	}

	usage.Payment = &paymentRealization
	records.Run = usagebased.NewRealizationRun(usage)

	return BookInvoicedPaymentAuthorizedResult{
		RealizationRunRecords: records,
		Payment:               &paymentRealization,
	}, nil
}

type SettleInvoicedPaymentInput struct {
	Charge usagebased.Charge
	usagebased.RealizationRunRecords
	Invoice billing.StandardInvoice
	Line    billing.StandardLine
}

func (i SettleInvoicedPaymentInput) Validate() error {
	if err := i.Charge.Validate(); err != nil {
		return fmt.Errorf("charge: %w", err)
	}

	if err := i.RealizationRunRecords.Validate(); err != nil {
		return fmt.Errorf("run: %w", err)
	}

	if err := i.Line.Validate(); err != nil {
		return fmt.Errorf("line: %w", err)
	}

	if i.Invoice.ID == "" {
		return fmt.Errorf("invoice id is required")
	}

	usage, err := i.Run.AsCreditThenInvoice()
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}

	if usage.LineID == nil {
		return fmt.Errorf("run %s has no linked standard line", usage.ID.ID)
	}

	if *usage.LineID != i.Line.ID {
		return fmt.Errorf("run %s already linked to a different line", usage.ID.ID)
	}

	if usage.NoFiatTransactionRequired {
		return nil
	}

	if usage.Payment == nil {
		return payment.ErrCannotSettleNotAuthorizedPayment.WithAttrs(i.Charge.ErrorAttributes())
	}

	if usage.Payment.LineID != i.Line.ID {
		return fmt.Errorf("payment line ID does not match the line ID: %s != %s", usage.Payment.LineID, i.Line.ID)
	}

	if usage.Payment.Status != payment.StatusAuthorized {
		return payment.ErrPaymentAlreadySettled.WithAttrs(i.Charge.ErrorAttributes())
	}

	return nil
}

type SettleInvoicedPaymentResult struct {
	usagebased.RealizationRunRecords
	Payment *payment.Invoiced
}

func (s *Service) SettleInvoicedPayment(ctx context.Context, in SettleInvoicedPaymentInput) (SettleInvoicedPaymentResult, error) {
	if err := in.Validate(); err != nil {
		return SettleInvoicedPaymentResult{}, err
	}

	records := in.RealizationRunRecords

	usage, err := records.Run.AsCreditThenInvoice()
	if err != nil {
		return SettleInvoicedPaymentResult{}, err
	}

	fiatAmount := in.Line.Totals.Total
	if usage.NoFiatTransactionRequired || fiatAmount.IsZero() {
		return SettleInvoicedPaymentResult{
			RealizationRunRecords: records,
		}, nil
	}

	eventAt := clock.Now()
	input := usagebased.OnPaymentSettledInput{
		Charge:     in.Charge,
		Run:        records.Run,
		EventAt:    eventAt,
		FiatAmount: fiatAmount,
	}
	if err := input.Validate(); err != nil {
		return SettleInvoicedPaymentResult{}, fmt.Errorf("validate on payment settled input: %w", err)
	}

	ledgerTransactionRef, err := s.handler.OnPaymentSettled(ctx, input)
	if err != nil {
		return SettleInvoicedPaymentResult{}, fmt.Errorf("on usage-based payment settled: %w", err)
	}

	paymentRealization := *usage.Payment
	paymentRealization.Settled = &ledgertransaction.TimedGroupReference{
		GroupReference: ledgertransaction.GroupReference{
			TransactionGroupID: ledgerTransactionRef.TransactionGroupID,
		},
		Time: eventAt,
	}
	paymentRealization.Status = payment.StatusSettled

	paymentRealization, err = s.adapter.UpdateRunPayment(ctx, paymentRealization)
	if err != nil {
		return SettleInvoicedPaymentResult{}, fmt.Errorf("update invoiced payment for run %s: %w", usage.ID.ID, err)
	}

	usage.Payment = &paymentRealization
	records.Run = usagebased.NewRealizationRun(usage)

	return SettleInvoicedPaymentResult{
		RealizationRunRecords: records,
		Payment:               &paymentRealization,
	}, nil
}
