package service

import (
	"fmt"
	"slices"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// resolveFlatFeeRealizations presents a flat-fee charge's realization
// history as the API sees it: every run in booking order, voided runs kept
// as inert audit entries, with the booked invoice attached when expanded.
//
// A flat fee is never partially invoiced: one live run realizes the whole
// service period. A charge with no live run is therefore wholly outstanding
// and its history is followed by a single outstanding entry for the whole
// service period — except for final and deleted charges, whose remainder
// nothing will ever realize.
func resolveFlatFeeRealizations(charge flatfee.Charge, invoiceLinesByID map[string]billing.StandardInvoice) ([]charges.CustomerChargeFlatFeeRealization, error) {
	status, err := charge.Status.ToMetaChargeStatus()
	if err != nil {
		return nil, fmt.Errorf("converting charge status: %w", err)
	}

	servicePeriod := charge.Intent.GetEffectiveIntent().ServicePeriod

	// Copied so appending the current run does not write into the caller's
	// PriorRuns backing array.
	runs := make(flatfee.RealizationRuns, 0, len(charge.Realizations.PriorRuns)+1)
	runs = append(runs, charge.Realizations.PriorRuns...)
	if charge.Realizations.CurrentRun != nil {
		runs = append(runs, *charge.Realizations.CurrentRun)
	}

	slices.SortStableFunc(runs, func(a flatfee.RealizationRun, b flatfee.RealizationRun) int {
		return a.CreatedAt.Compare(b.CreatedAt)
	})

	out := make([]charges.CustomerChargeFlatFeeRealization, 0, len(runs)+1)
	hasLiveRun := false

	for idx := range runs {
		run := runs[idx]
		voided := run.IsVoidedBillingHistory()

		entry := charges.CustomerChargeFlatFeeRealization{
			Run:           &runs[idx],
			ServicePeriod: meta.NormalizeClosedPeriod(run.ServicePeriod),
			Voided:        voided,
		}

		if run.LineID != nil {
			if invoice, ok := invoiceLinesByID[*run.LineID]; ok {
				entry.Invoice = &invoice
			}
		}

		out = append(out, entry)

		if !voided {
			hasLiveRun = true
		}
	}

	if status != meta.ChargeStatusFinal && status != meta.ChargeStatusDeleted && !hasLiveRun {
		out = append(out, charges.CustomerChargeFlatFeeRealization{
			ServicePeriod: meta.NormalizeClosedPeriod(servicePeriod),
		})
	}

	return out, nil
}

// resolveUsageBasedRealizations presents a usage-based charge's realization
// history as the API sees it: every run in booking order, voided runs kept
// as inert audit entries, and an outstanding entry for whatever part of the
// service period is still unrealized.
//
// Runs are cumulative snapshots, so each entry reports only the usage it
// realized since the previous live run; that delta stays signed because a
// downward usage correction is a legitimate billing event.
// Voided runs never count as realized coverage. Final and deleted charges
// have no outstanding entry: nothing will ever realize their remainder.
func resolveUsageBasedRealizations(charge usagebased.Charge, invoiceLinesByID map[string]billing.StandardInvoice) ([]charges.CustomerChargeUsageBasedRealization, error) {
	chargeAccessor, err := charge.AsChargeAccessor()
	if err != nil {
		return nil, err
	}

	status, err := chargeAccessor.GetStatus().ToMetaChargeStatus()
	if err != nil {
		return nil, fmt.Errorf("converting charge status: %w", err)
	}

	servicePeriod := chargeAccessor.GetIntent().GetEffectiveServicePeriod()
	runBases := chargeAccessor.GetRealizationBases()

	// The entry carries the typed run, so the API can still reach the invoice
	// line and payment of a credit-then-invoice run. A run base cannot be
	// turned back into one.
	type realizationRun struct {
		run  usagebased.RealizationRunAccessor
		base usagebased.RealizationRunBase
		// lineID is set only for a credit-then-invoice run.
		lineID *string
	}

	var runs []realizationRun

	switch charge.SettlementMode() {
	case productcatalog.CreditThenInvoiceSettlementMode:
		creditThenInvoice, err := charge.AsCreditThenInvoice()
		if err != nil {
			return nil, err
		}

		runs = lo.Map(creditThenInvoice.Realizations, func(run usagebased.CreditThenInvoiceRealizationRun, _ int) realizationRun {
			return realizationRun{run: run, base: run.RealizationRunBase, lineID: run.LineID}
		})
	case productcatalog.CreditOnlySettlementMode:
		creditsOnly, err := charge.AsCreditsOnly()
		if err != nil {
			return nil, err
		}

		runs = lo.Map(creditsOnly.Realizations, func(run usagebased.CreditsOnlyRealizationRun, _ int) realizationRun {
			return realizationRun{run: run, base: run.RealizationRunBase}
		})
	default:
		return nil, fmt.Errorf("unsupported settlement mode: %s", charge.SettlementMode())
	}

	slices.SortStableFunc(runs, func(a realizationRun, b realizationRun) int {
		return a.base.CreatedAt.Compare(b.base.CreatedAt)
	})

	out := make([]charges.CustomerChargeUsageBasedRealization, 0, len(runs)+1)

	// maxCoveredTo is the furthest period end any live run has booked,
	// independent of booking order. The outstanding entry starts there so a
	// later run with an earlier period end cannot move it back over
	// already-realized time.
	maxCoveredTo := meta.NormalizeTimestamp(servicePeriod.From)

	for _, run := range runs {
		voided := run.base.IsVoidedBillingHistory()

		runPeriod, err := runBases.ServicePeriodFor(servicePeriod.From, run.base)
		if err != nil {
			return nil, fmt.Errorf("resolving service period for run %s: %w", run.base.ID.ID, err)
		}

		priorQuantity, err := runBases.PriorMeteredQuantity(run.base.PriorRunID)
		if err != nil {
			return nil, fmt.Errorf("resolving prior quantity for run %s: %w", run.base.ID.ID, err)
		}

		entry := charges.CustomerChargeUsageBasedRealization{
			Run:           run.run,
			ServicePeriod: runPeriod,
			Quantity:      lo.ToPtr(run.base.GetMeteredQuantity().Sub(priorQuantity)),
			Voided:        voided,
		}

		if run.lineID != nil {
			if invoice, ok := invoiceLinesByID[*run.lineID]; ok {
				entry.Invoice = &invoice
			}
		}

		out = append(out, entry)

		if !voided && runPeriod.To.After(maxCoveredTo) {
			maxCoveredTo = runPeriod.To
		}
	}

	servicePeriodTo := meta.NormalizeTimestamp(servicePeriod.To)
	if status != meta.ChargeStatusFinal && status != meta.ChargeStatusDeleted && maxCoveredTo.Before(servicePeriodTo) {
		outstanding := charges.CustomerChargeUsageBasedRealization{
			ServicePeriod: timeutil.ClosedPeriod{From: maxCoveredTo, To: servicePeriodTo},
		}

		// The unrealized remainder is the live read minus the cumulative of
		// the run the next run would chain from, floored at zero when booked
		// history is ahead of the read.
		if realtimeQuantity := chargeAccessor.GetExpands().RealtimeQuantity; realtimeQuantity != nil {
			bookedQuantity, err := runBases.PriorMeteredQuantity(runBases.PriorRunIDForNextRun())
			if err != nil {
				return nil, fmt.Errorf("resolving booked quantity for outstanding entry: %w", err)
			}

			realtimeOutstanding := realtimeQuantity.Sub(bookedQuantity)
			if realtimeOutstanding.IsNegative() {
				realtimeOutstanding = alpacadecimal.Zero
			}

			outstanding.Quantity = &realtimeOutstanding
		}

		out = append(out, outstanding)
	}

	return out, nil
}
