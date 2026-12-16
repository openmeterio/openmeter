package adapter

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/chargemeta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/costbasis"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditrealization"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/invoicedusage"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/payment"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/convert"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/slicesx"
)

func FromDB(entity *entdb.ChargeUsageBased, expands meta.Expands) (usagebased.Charge, error) {
	chargeMeta, err := chargemeta.FromDB(entity, entity.Edges)
	if err != nil {
		return usagebased.Charge{}, fmt.Errorf("mapping usage based charge meta [id=%s]: %w", entity.ID, err)
	}

	return fromDBWithMeta(entity, chargeMeta, expands)
}

func FromDBWithCurrency(entity *entdb.ChargeUsageBased, currency currencies.Currency, expands meta.Expands) (usagebased.Charge, error) {
	chargeMeta, err := chargemeta.FromDBWithCurrency(entity, currency)
	if err != nil {
		return usagebased.Charge{}, fmt.Errorf("mapping usage based charge meta [id=%s]: %w", entity.ID, err)
	}

	return fromDBWithMeta(entity, chargeMeta, expands)
}

func fromDBWithMeta(entity *entdb.ChargeUsageBased, chargeMeta meta.Charge, expands meta.Expands) (usagebased.Charge, error) {
	base, err := fromDBBase(entity, chargeMeta)
	if err != nil {
		return usagebased.Charge{}, fmt.Errorf("mapping usage based charge base [id=%s]: %w", entity.ID, err)
	}

	switch entity.SettlementMode {
	case productcatalog.CreditThenInvoiceSettlementMode:
		var realizations usagebased.CreditThenInvoiceRealizationRevenueRecords
		if expands.Has(meta.ExpandRealizations) {
			var err error
			realizations, err = fromDBCreditThenInvoiceRuns(entity, base.GetCurrency().IsCustom())
			if err != nil {
				return usagebased.Charge{}, fmt.Errorf("mapping usage based credit then invoice charge [id=%s]: %w", entity.ID, err)
			}
		}

		return usagebased.NewCharge(usagebased.CreditThenInvoiceCharge{
			ChargeBase:          base,
			Realizations:        realizations.RealizationRuns(),
			RevenueRecognitions: realizations.RecognizedRevenues(),
		}), nil
	case productcatalog.CreditOnlySettlementMode:
		var realizations usagebased.CreditsOnlyRealizationRevenueRecords
		if expands.Has(meta.ExpandRealizations) {
			var err error
			realizations, err = fromDBCreditsOnlyRuns(entity)
			if err != nil {
				return usagebased.Charge{}, fmt.Errorf("mapping usage based credits only charge [id=%s]: %w", entity.ID, err)
			}
		}

		return usagebased.NewCharge(usagebased.CreditsOnlyCharge{
			ChargeBase:          base,
			Realizations:        realizations.RealizationRuns(),
			RevenueRecognitions: realizations.RecognizedRevenues(),
		}), nil
	default:
		return usagebased.Charge{}, errors.New("unable to create charge, invalid settlement mode")
	}
}

func fromDBBaseWithCurrency(entity *entdb.ChargeUsageBased, currency currencies.Currency) (usagebased.ChargeBase, error) {
	chargeMeta, err := chargemeta.FromDBWithCurrency(entity, currency)
	if err != nil {
		return usagebased.ChargeBase{}, fmt.Errorf("mapping charge meta: %w", err)
	}

	return fromDBBase(entity, chargeMeta)
}

func fromDBBase(entity *entdb.ChargeUsageBased, chargeMeta meta.Charge) (usagebased.ChargeBase, error) {
	var costBasisIntent *costbasis.Intent
	var resolvedCostBasis *costbasis.State
	var costBasisID *string
	if entity.CostBasisID != nil {
		if entity.Edges.CostBasis == nil {
			return usagebased.ChargeBase{}, fmt.Errorf("cost basis not loaded for usage based charge [id=%s,cost_basis_id=%s]", entity.ID, *entity.CostBasisID)
		}

		if entity.Edges.CostBasis.ID != *entity.CostBasisID {
			return usagebased.ChargeBase{}, fmt.Errorf("cost basis ID mismatch for usage based charge [id=%s,cost_basis_id=%s,edge_id=%s]", entity.ID, *entity.CostBasisID, entity.Edges.CostBasis.ID)
		}

		mappedCostBasis, err := costbasis.Get(entity.Edges.CostBasis)
		if err != nil {
			return usagebased.ChargeBase{}, fmt.Errorf("mapping cost basis: %w", err)
		}

		costBasisID = lo.ToPtr(*entity.CostBasisID)
		costBasisIntent = &mappedCostBasis.Intent
		resolvedCostBasis = mappedCostBasis.State
	} else if entity.Edges.CostBasis != nil {
		return usagebased.ChargeBase{}, fmt.Errorf("cost basis edge loaded without a reference for usage based charge [id=%s,edge_id=%s]", entity.ID, entity.Edges.CostBasis.ID)
	}

	intent := usagebased.Intent{
		Intent:     chargeMeta.Intent,
		FeatureKey: entity.FeatureKey,
		CostBasis:  costBasisIntent,
		IntentMutableFields: usagebased.IntentMutableFields{
			IntentMutableFields: chargeMeta.IntentMutableFields,
			InvoiceAt:           entity.InvoiceAt.UTC(),
			IntentDeletedAt:     convert.TimePtrIn(entity.IntentDeletedAt, time.UTC),
			Discounts:           lo.FromPtr(entity.Discounts),
			Price:               lo.FromPtr(entity.Price),
			UnitConfig:          entity.UnitConfig,
		},
		SettlementMode: entity.SettlementMode,
	}

	return usagebased.ChargeBase{
		ManagedResource:  chargeMeta.ManagedResource,
		Status:           entity.StatusDetailed,
		ValidationIssues: chargeMeta.ValidationIssues,
		Intent:           usagebased.NewOverridableIntent(intent, fromDBOverride(entity.Edges.IntentOverride)),
		State: usagebased.State{
			CurrentRealizationRunID: entity.CurrentRealizationRunID,
			AdvanceAfter:            entity.AdvanceAfter,
			FeatureID:               lo.FromPtr(entity.FeatureID),
			RatingEngine:            entity.RatingEngine,
			CostBasisID:             costBasisID,
			ResolvedCostBasis:       resolvedCostBasis,
		},
	}, nil
}

func fromDBCreditThenInvoiceRuns(entity *entdb.ChargeUsageBased, isCustomCurrency bool) (usagebased.CreditThenInvoiceRealizationRevenueRecords, error) {
	dbRuns, err := entity.Edges.RunsOrErr()
	if err != nil {
		return nil, fmt.Errorf("mapping usage based credit then invoice charge [id=%s]: %w", entity.ID, err)
	}

	runs, err := slicesx.MapWithErr(dbRuns, func(run *entdb.ChargeUsageBasedRuns) (usagebased.CreditThenInvoiceRealizationRevenueRecord, error) {
		return fromDBCreditThenInvoiceRun(run, isCustomCurrency)
	})
	if err != nil {
		return nil, fmt.Errorf("mapping usage based credit then invoice charge [id=%s]: %w", entity.ID, err)
	}

	if len(runs) == 0 {
		// Force nil value for easier testing
		runs = nil
	}

	// Let's keep the runs sorted by period end.
	slices.SortStableFunc(runs, func(a, b usagebased.CreditThenInvoiceRealizationRevenueRecord) int {
		return cmp.Compare(a.RealizationRun.ServicePeriodTo.UnixNano(), b.RealizationRun.ServicePeriodTo.UnixNano())
	})

	return runs, nil
}

func fromDBCreditsOnlyRuns(entity *entdb.ChargeUsageBased) (usagebased.CreditsOnlyRealizationRevenueRecords, error) {
	dbRuns, err := entity.Edges.RunsOrErr()
	if err != nil {
		return nil, fmt.Errorf("mapping usage based credits only charge [id=%s]: %w", entity.ID, err)
	}

	runs, err := slicesx.MapWithErr(dbRuns, func(run *entdb.ChargeUsageBasedRuns) (usagebased.CreditsOnlyRealizationRevenueRecord, error) {
		return fromDBCreditsOnlyRun(run)
	})
	if err != nil {
		return nil, fmt.Errorf("mapping usage based credits only charge [id=%s]: %w", entity.ID, err)
	}

	if len(runs) == 0 {
		// Force nil value for easier testing
		runs = nil
	}

	// Let's keep the runs sorted by period end.
	slices.SortStableFunc(runs, func(a, b usagebased.CreditsOnlyRealizationRevenueRecord) int {
		return cmp.Compare(a.RealizationRun.ServicePeriodTo.UnixNano(), b.RealizationRun.ServicePeriodTo.UnixNano())
	})

	return runs, nil
}

func fromDBCreditThenInvoiceRunBase(dbRun *entdb.ChargeUsageBasedRuns) (usagebased.CreditThenInvoiceRealizationRevenueRecord, error) {
	base, err := fromDBRunBase(dbRun)
	if err != nil {
		return usagebased.CreditThenInvoiceRealizationRevenueRecord{}, err
	}

	recognizedRevenue := fromDBRecognizedRevenueBase(base)
	base.IncludesRecognizedRevenueFrom = []usagebased.RecognizedRevenueID{recognizedRevenue.ID}

	return usagebased.CreditThenInvoiceRealizationRevenueRecord{
		RealizationRun: usagebased.CreditThenInvoiceRealizationRun{
			RealizationRunBase: base,
			LineID:             dbRun.LineID,
			InvoiceID:          dbRun.InvoiceID,

			NoFiatTransactionRequired:             dbRun.NoFiatTransactionRequired,
			Immutable:                             dbRun.Immutable,
			FiatOverageCreditAllocationCompleted:  dbRun.FiatOverageCreditAllocationCompleted,
			DetailedLinesIncludeCreditAllocations: dbRun.DetailedLinesIncludeCreditAllocations,
		},
		RecognizedRevenue: usagebased.CreditThenInvoiceRecognizedRevenue{
			// TODO[revrecog-split]: add missing fields
			RecognizedRevenueBase: recognizedRevenue,
		},
	}, nil
}

// One stored row backs the run and its recognized revenue record today, so
// the record shares the run's ID and its prior record is the prior run's.
//
// TODO[revrecog-split]: drop it when RecognizedRevenue has it's own table
func fromDBRecognizedRevenueBase(run usagebased.RealizationRunBase) usagebased.RecognizedRevenueBase {
	var priorID *usagebased.RecognizedRevenueID
	if run.PriorRunID != nil {
		priorID = lo.ToPtr(usagebased.RecognizedRevenueID(*run.PriorRunID))
	}

	return usagebased.RecognizedRevenueBase{
		ID:                       usagebased.RecognizedRevenueID(run.ID),
		ManagedModel:             run.ManagedModel,
		FeatureID:                run.FeatureID,
		ServicePeriodTo:          run.ServicePeriodTo,
		PriorRecognizedRevenueID: priorID,
		RealizationRunID:         lo.ToPtr(run.ID),
		StoredAtLT:               run.StoredAtLT,
		MeteredQuantity:          run.MeteredQuantity,
	}
}

func fromDBRunBase(dbRun *entdb.ChargeUsageBasedRuns) (usagebased.RealizationRunBase, error) {
	if dbRun.SchemaLevel != usagebased.CurrentRealizationRunSchemaLevel {
		return usagebased.RealizationRunBase{}, fmt.Errorf("unsupported usage-based realization run schema level: %d", dbRun.SchemaLevel)
	}

	var priorRunID *usagebased.RealizationRunID
	if dbRun.PriorRunID != nil {
		if *dbRun.PriorRunID == dbRun.ID {
			return usagebased.RealizationRunBase{}, fmt.Errorf("usage-based realization run cannot reference itself as prior run [id=%s]", dbRun.ID)
		}

		priorRunID = &usagebased.RealizationRunID{
			Namespace: dbRun.Namespace,
			ID:        *dbRun.PriorRunID,
		}
	}

	return usagebased.RealizationRunBase{
		ID: usagebased.RealizationRunID{
			Namespace: dbRun.Namespace,
			ID:        dbRun.ID,
		},
		ManagedModel: entutils.MapTimeMixinFromDB(dbRun),

		FeatureID:       dbRun.FeatureID,
		Type:            dbRun.Type,
		InitialType:     dbRun.InitialType,
		ServicePeriodTo: dbRun.ServicePeriodTo.UTC(),
		PriorRunID:      priorRunID,
		StoredAtLT:      dbRun.StoredAtLt.UTC(),
		MeteredQuantity: dbRun.MeteredQuantity,
		Totals:          totals.DeltaTotals{Totals: totals.FromDB(dbRun)},
	}, nil
}

func fromDBCreditThenInvoiceRun(dbRun *entdb.ChargeUsageBasedRuns, isCustomCurrency bool) (usagebased.CreditThenInvoiceRealizationRevenueRecord, error) {
	run, err := fromDBCreditThenInvoiceRunBase(dbRun)
	if err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), err
	}

	run.RecognizedRevenue.CreditsAllocated, err = creditrealization.FromDBRealizationsOrErr(dbRun.Edges.CreditAllocationsOrErr())
	if err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), fmt.Errorf("mapping credit realizations for usage based charge run [id=%s]: %w", dbRun.ID, err)
	}

	run.RealizationRun.FiatOverageCreditRealizations, err = creditrealization.FromDBRealizationsOrErr(dbRun.Edges.FiatOverageCreditAllocationsOrErr())
	if err != nil {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), fmt.Errorf("mapping fiat overage credit realizations for usage based charge run [id=%s]: %w", dbRun.ID, err)
	}

	dbInvoiceUsage, err := dbRun.Edges.InvoicedUsageOrErr()
	if _, ok := lo.ErrorsAs[*entdb.NotLoadedError](err); ok {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), fmt.Errorf("invoice usage not loaded for usage based charge run [id=%s]", dbRun.ID)
	}

	if dbInvoiceUsage != nil {
		invoiceUsage := lo.ToPtr(invoicedusage.MapAccruedUsageFromDB(dbInvoiceUsage))

		// TODO[revrecog-split]: one stored row backs both fields today, a custom-currency charge will need a row for each.
		if isCustomCurrency {
			run.RealizationRun.FiatOverageInvoiceUsage = invoiceUsage
		} else {
			run.RecognizedRevenue.InvoiceUsage = invoiceUsage
		}
	}

	dbPayment, err := dbRun.Edges.PaymentOrErr()
	if _, ok := lo.ErrorsAs[*entdb.NotLoadedError](err); ok {
		return lo.Empty[usagebased.CreditThenInvoiceRealizationRevenueRecord](), fmt.Errorf("payment not loaded for usage based charge run [id=%s]", dbRun.ID)
	}

	if dbPayment != nil {
		run.RealizationRun.Payment = lo.ToPtr(payment.MapInvoicedFromDB(dbPayment))
	}

	return run, nil
}

func fromDBCreditsOnlyRunBase(dbRun *entdb.ChargeUsageBasedRuns) (usagebased.CreditsOnlyRealizationRevenueRecord, error) {
	base, err := fromDBRunBase(dbRun)
	if err != nil {
		return usagebased.CreditsOnlyRealizationRevenueRecord{}, err
	}

	recognizedRevenue := fromDBRecognizedRevenueBase(base)
	base.IncludesRecognizedRevenueFrom = []usagebased.RecognizedRevenueID{recognizedRevenue.ID}

	return usagebased.CreditsOnlyRealizationRevenueRecord{
		RealizationRun: usagebased.CreditsOnlyRealizationRun{
			RealizationRunBase: base,
		},
		RecognizedRevenue: usagebased.CreditsOnlyRecognizedRevenue{
			// TODO[revrecog-split]: add missing fields
			RecognizedRevenueBase: recognizedRevenue,
		},
	}, nil
}

func fromDBCreditsOnlyRun(dbRun *entdb.ChargeUsageBasedRuns) (usagebased.CreditsOnlyRealizationRevenueRecord, error) {
	run, err := fromDBCreditsOnlyRunBase(dbRun)
	if err != nil {
		return lo.Empty[usagebased.CreditsOnlyRealizationRevenueRecord](), err
	}

	run.RecognizedRevenue.CreditsAllocated, err = creditrealization.FromDBRealizationsOrErr(dbRun.Edges.CreditAllocationsOrErr())
	if err != nil {
		return lo.Empty[usagebased.CreditsOnlyRealizationRevenueRecord](), fmt.Errorf("mapping credit realizations for usage based charge run [id=%s]: %w", dbRun.ID, err)
	}

	return run, nil
}
