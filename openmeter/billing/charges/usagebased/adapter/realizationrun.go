package adapter

import (
	"context"
	"fmt"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	dbchargeusagebasedruns "github.com/openmeterio/openmeter/openmeter/ent/db/chargeusagebasedruns"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
)

var _ usagebased.RealizationRunAdapter = (*adapter)(nil)

func (a *adapter) CreateRealizationRun(ctx context.Context, chargeID meta.ChargeID, input usagebased.CreateRealizationRunAdapterInput) (usagebased.RealizationRevenueRecord, error) {
	if err := chargeID.Validate(); err != nil {
		return nil, err
	}

	if err := input.Validate(); err != nil {
		return nil, err
	}

	if input.PriorRunID != nil && input.PriorRunID.Namespace != chargeID.Namespace {
		return nil, fmt.Errorf("prior run namespace must match charge namespace")
	}

	return entutils.TransactingRepo(ctx, a, func(ctx context.Context, tx *adapter) (usagebased.RealizationRevenueRecord, error) {
		create := tx.db.ChargeUsageBasedRuns.Create().
			SetNamespace(chargeID.Namespace).
			SetChargeID(chargeID.ID).
			SetFeatureID(input.FeatureID).
			SetType(input.Type).
			SetInitialType(input.Type).
			SetStoredAtLt(meta.NormalizeTimestamp(input.StoredAtLT)).
			SetServicePeriodTo(meta.NormalizeTimestamp(input.ServicePeriodTo)).
			SetSchemaLevel(usagebased.CurrentRealizationRunSchemaLevel).
			SetDetailedLinesPresent(false).
			SetNillableBillingInvoiceLineID(input.LineID).
			SetNillableBillingInvoiceID(input.InvoiceID).
			SetMeteredQuantity(input.MeteredQuantity).
			SetNoFiatTransactionRequired(input.NoFiatTransactionRequired)

		if input.PriorRunID != nil {
			create = create.SetPriorRunID(input.PriorRunID.ID)
		}

		create = totals.Set(create, input.Totals.Totals)

		dbRun, err := create.Save(ctx)
		if err != nil {
			return nil, err
		}

		switch input.SettlementMode {
		case productcatalog.CreditThenInvoiceSettlementMode:
			record, err := fromDBCreditThenInvoiceRunBase(dbRun)
			if err != nil {
				return nil, err
			}

			return record, nil
		case productcatalog.CreditOnlySettlementMode:
			record, err := fromDBCreditsOnlyRunBase(dbRun)
			if err != nil {
				return nil, err
			}

			return record, nil
		}

		return nil, fmt.Errorf("invalid charge settlement mode: %s", input.SettlementMode)
	})
}

func (a *adapter) UpdateRealizationRun(ctx context.Context, input usagebased.UpdateRealizationRunInput) (usagebased.RealizationRunBase, error) {
	input = input.Normalized()

	if err := input.Validate(); err != nil {
		return usagebased.RealizationRunBase{}, err
	}

	return entutils.TransactingRepo(ctx, a, func(ctx context.Context, tx *adapter) (usagebased.RealizationRunBase, error) {
		update := tx.db.ChargeUsageBasedRuns.UpdateOneID(input.ID.ID).
			Where(dbchargeusagebasedruns.NamespaceEQ(input.ID.Namespace))

		if input.Type.IsPresent() {
			update = update.SetType(input.Type.OrEmpty())
		}

		if input.StoredAtLT.IsPresent() {
			update = update.SetStoredAtLt(input.StoredAtLT.OrEmpty())
		}

		if input.DeletedAt.IsPresent() {
			update = update.SetOrClearDeletedAt(input.DeletedAt.OrEmpty())
		}

		if input.LineID.IsPresent() {
			update = update.SetOrClearLineID(input.LineID.OrEmpty())
		}

		if input.MeteredQuantity.IsPresent() {
			update = update.SetMeteredQuantity(input.MeteredQuantity.OrEmpty())
		}

		if input.Totals.IsPresent() {
			update = totals.Set(update, input.Totals.OrEmpty().Totals)
		}

		if input.NoFiatTransactionRequired.IsPresent() {
			update = update.SetNoFiatTransactionRequired(input.NoFiatTransactionRequired.OrEmpty())
		}

		if input.Immutable.IsPresent() {
			update = update.SetImmutable(input.Immutable.OrEmpty())
		}

		if input.FiatOverageCreditAllocationCompleted.IsPresent() {
			update = update.SetFiatOverageCreditAllocationCompleted(input.FiatOverageCreditAllocationCompleted.OrEmpty())
		}

		dbRun, err := update.Save(ctx)
		if err != nil {
			return usagebased.RealizationRunBase{}, err
		}

		return fromDBRunBase(dbRun)
	})
}
