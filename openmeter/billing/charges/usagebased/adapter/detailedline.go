package adapter

import (
	"context"
	"fmt"
	"slices"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/samber/mo"

	chargesmeta "github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditrealization"
	chargedetailedline "github.com/openmeterio/openmeter/openmeter/billing/charges/models/detailedline"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/billing/models/stddetailedline"
	entdb "github.com/openmeterio/openmeter/openmeter/ent/db"
	dbchargeusagebasedrundetailedline "github.com/openmeterio/openmeter/openmeter/ent/db/chargeusagebasedrundetailedline"
	dbchargeusagebasedruns "github.com/openmeterio/openmeter/openmeter/ent/db/chargeusagebasedruns"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
)

// Safety measure: only mark detailed lines as expanded when the persisted
// run records that detailed lines were written at least once (Present).
// Treating unknown detailed lines as an empty set can make late-event rating
// overcharge.
type detailedLinesMetadata struct {
	Present bool
}

func (a *adapter) FetchDetailedLines(ctx context.Context, charge usagebased.Charge) (usagebased.Charge, error) {
	mutableCharge, err := charge.AsMutableCharge()
	if err != nil {
		return charge, err
	}

	realizationRunBases := mutableCharge.GetRealizationsBases()
	if len(realizationRunBases) == 0 {
		return charge, nil
	}

	chargeID := mutableCharge.GetChargeID()
	runIDs := lo.Map(realizationRunBases, func(run usagebased.RealizationRunBase, _ int) string {
		return run.ID.ID
	})

	return entutils.TransactingRepo(ctx, a, func(ctx context.Context, tx *adapter) (usagebased.Charge, error) {
		dbLines, err := tx.db.ChargeUsageBasedRunDetailedLine.Query().
			Where(
				dbchargeusagebasedrundetailedline.NamespaceEQ(chargeID.Namespace),
				dbchargeusagebasedrundetailedline.ChargeIDEQ(chargeID.ID),
				dbchargeusagebasedrundetailedline.RunIDIn(runIDs...),
				dbchargeusagebasedrundetailedline.DeletedAtIsNil(),
			).
			All(ctx)
		if err != nil {
			return usagebased.Charge{}, err
		}

		// Refetch ensures that we have the DetailedLinesPresent field, as if it is false we
		// should set detailed lines to None as even if something is there, that's not intentionally
		// included in the run.
		dbRuns, err := tx.db.ChargeUsageBasedRuns.Query().
			Select(
				dbchargeusagebasedruns.FieldNamespace,
				dbchargeusagebasedruns.FieldID,
				dbchargeusagebasedruns.FieldDetailedLinesPresent,
			).
			Where(
				dbchargeusagebasedruns.NamespaceEQ(chargeID.Namespace),
				dbchargeusagebasedruns.ChargeIDEQ(chargeID.ID),
				dbchargeusagebasedruns.IDIn(runIDs...),
			).
			All(ctx)
		if err != nil {
			return usagebased.Charge{}, err
		}

		detailedLinesMetadataByRunID := make(map[string]detailedLinesMetadata, len(dbRuns))
		for _, dbRun := range dbRuns {
			detailedLinesMetadataByRunID[dbRun.ID] = detailedLinesMetadata{
				Present: dbRun.DetailedLinesPresent,
			}
		}

		linesByRunID := make(map[string]usagebased.DetailedLines, len(realizationRunBases))
		for _, dbLine := range dbLines {
			line, err := fromDBDetailedLine(dbLine)
			if err != nil {
				return usagebased.Charge{}, err
			}

			linesByRunID[dbLine.RunID] = append(linesByRunID[dbLine.RunID], line)
		}

		mutableCharge, err = mutableCharge.MapRealizationRunBases(func(run usagebased.MutableRealizationRun, _ int) (usagebased.MutableRealizationRun, error) {
			runId := run.GetID()
			lines := linesByRunID[runId]
			slices.SortStableFunc(lines, stddetailedline.Compare[usagebased.DetailedLine])

			metadata, found := detailedLinesMetadataByRunID[runId]
			if !found {
				return run.WithDetailedLines(mo.None[usagebased.DetailedLines]()), nil
			}

			detailedLines, err := populateRunDetailedLines(mutableCharge, run, lines, metadata)
			if err != nil {
				return nil, err
			}

			return run.WithDetailedLines(detailedLines), nil
		})
		if err != nil {
			return usagebased.Charge{}, err
		}

		return usagebased.Charge{}, fmt.Errorf("invalid charge settlement mode: %s", charge.SettlementMode())
	})
}

// withCreditThenInvoiceDetailedLines returns the run with its stored detailed
// lines, and with the credit allocations applied to them when the stored lines
// do not include them yet.
func populateRunDetailedLines(
	charge usagebased.GenericCharge,
	run usagebased.MutableRealizationRun,
	lines usagebased.DetailedLines,
	metadata detailedLinesMetadata,
) (usagebased.MutableRealizationRun, error) {
	// Safety measure: only mark detailed lines as expanded when the persisted
	// run records that detailed lines were written at least once. Treating
	// unknown detailed lines as an empty set can make
	// late-event rating overcharge.
	if !metadata.Present {
		return run.WithDetailedLines(mo.None[usagebased.DetailedLines]()), nil
	}

	if charge.GetSettlementMode() != productcatalog.CreditThenInvoiceSettlementMode {
		return run.WithDetailedLines(mo.Some(lines)), nil
	}

	// In case of CTI we had an issue that we did not backfill yet. The credit allocations were
	// missing from the detailed lines, so we need to emulate the behavior.

	ctiRunAccessor, ok := run.(usagebased.CreditThenInvoiceRealizationRunAccessor)
	if !ok {
		return nil, fmt.Errorf(
			"run is not a CreditThenInvoiceRealizationRunAccessor [run_id=%s]",
			run.GetID(),
		)
	}

	if ctiRunAccessor.GetDetailedLinesIncludeCreditAllocations() {
		run = run.WithDetailedLines(mo.Some(lines))

		return run, nil
	}

	// Previously credit then invoice would not store credit allocations, but due to custom currency support
	// and consistency's sake, we should now start storing them.
	//
	// We are applying the credit allocations to the detailed lines dynamically here, once all data has been
	// migrated we can get rid of this code.
	//
	// The credit allocations live on the recognized revenue records the run
	// includes. A run without a loaded record must fail: returning its gross
	// lines marked as including credits would overcharge.

	includesRevenueFrom := run.GetIncludesRecognizedRevenueFrom()
	if len(includesRevenueFrom) == 0 {
		return nil, fmt.Errorf(
			"legacy run includes no recognized revenue to read credit allocations from [run_id=%s]",
			run.GetID(),
		)
	}

	revenueRecognitions := charge.GetRevenueRecognitionsBase()

	creditsAllocated, err := lo.FlatMapErr(includesRevenueFrom, func(revenueID usagebased.RecognizedRevenueID, _ int) ([]creditrealization.Realization, error) {
		revenue, found := lo.Find(revenueRecognitions, func(revenue usagebased.RecognizedRevenueBase) bool {
			return revenue.ID == revenueID
		})
		if !found {
			return nil, fmt.Errorf(
				"recognized revenue %s of legacy run is not loaded on the charge [run_id=%s]",
				revenueID.ID,
				run.GetID(),
			)
		}
		return revenue.CreditsAllocated, nil
	})
	if err != nil {
		return nil, err
	}

	creditsApplied, err := creditrealization.Realizations(creditsAllocated).AsCreditsApplied()
	if err != nil {
		return nil, fmt.Errorf(
			"mapping legacy run credit allocations to detailed lines [run_id=%s]: %w",
			run.GetID(),
			err,
		)
	}

	lines, err = lines.WithCreditsApplied(creditsApplied, charge.GetCurrency())
	if err != nil {
		return nil, fmt.Errorf(
			"applying legacy run credit allocations to detailed lines [run_id=%s]: %w",
			run.GetID(),
			err,
		)
	}

	return run.
		SetDetailedLinesIncludeCreditAllocations(true).
		WithDetailedLines(mo.Some(lines)), nil
}

func (a *adapter) UpsertRunDetailedLines(
	ctx context.Context,
	input usagebased.UpsertRunDetailedLinesInput,
) error {
	if err := input.Validate(); err != nil {
		return err
	}

	return entutils.TransactingRepoWithNoValue(ctx, a, func(ctx context.Context, tx *adapter) error {
		createBuilders := make([]*entdb.ChargeUsageBasedRunDetailedLineCreate, 0, len(input.DetailedLines))

		for _, line := range input.DetailedLines {
			lineToPersist := line.Clone()
			lineToPersist.Namespace = input.RunID.Namespace
			lineToPersist.DeletedAt = nil

			create, err := buildDetailedLineCreate(tx.db, input.ChargeID, input.RunID, lineToPersist)
			if err != nil {
				return err
			}

			createBuilders = append(createBuilders, create)
		}

		now := clock.Now().In(time.UTC)
		deleteQuery := tx.db.ChargeUsageBasedRunDetailedLine.Update().
			Where(
				dbchargeusagebasedrundetailedline.NamespaceEQ(input.RunID.Namespace),
				dbchargeusagebasedrundetailedline.ChargeIDEQ(input.ChargeID.ID),
				dbchargeusagebasedrundetailedline.RunIDEQ(input.RunID.ID),
				dbchargeusagebasedrundetailedline.DeletedAtIsNil(),
			).
			SetDeletedAt(now)

		childRefsToKeep := lo.FilterMap(input.DetailedLines, func(line usagebased.DetailedLine, _ int) (string, bool) {
			if line.ChildUniqueReferenceID == "" {
				return "", false
			}

			return line.ChildUniqueReferenceID, true
		})
		if len(childRefsToKeep) > 0 {
			deleteQuery = deleteQuery.Where(
				dbchargeusagebasedrundetailedline.ChildUniqueReferenceIDNotIn(childRefsToKeep...),
			)
		}

		if _, err := deleteQuery.Save(ctx); err != nil {
			return err
		}

		if _, err := tx.db.ChargeUsageBasedRuns.Update().
			Where(
				dbchargeusagebasedruns.NamespaceEQ(input.RunID.Namespace),
				dbchargeusagebasedruns.ChargeIDEQ(input.ChargeID.ID),
				dbchargeusagebasedruns.ID(input.RunID.ID),
			).
			SetDetailedLinesPresent(true).
			SetDetailedLinesIncludeCreditAllocations(input.DetailedLinesIncludeCreditAllocations).
			Save(ctx); err != nil {
			return err
		}

		if len(createBuilders) == 0 {
			return nil
		}

		return tx.db.ChargeUsageBasedRunDetailedLine.CreateBulk(createBuilders...).
			OnConflict(
				sql.ConflictColumns(
					dbchargeusagebasedrundetailedline.FieldNamespace,
					dbchargeusagebasedrundetailedline.FieldChargeID,
					dbchargeusagebasedrundetailedline.FieldRunID,
					dbchargeusagebasedrundetailedline.FieldChildUniqueReferenceID,
				),
				sql.ConflictWhere(sql.IsNull(dbchargeusagebasedrundetailedline.FieldDeletedAt)),
				sql.ResolveWithNewValues(),
				sql.ResolveWith(func(u *sql.UpdateSet) {
					u.SetIgnore(dbchargeusagebasedrundetailedline.FieldCreatedAt)
					u.SetIgnore(dbchargeusagebasedrundetailedline.FieldID)
				}),
			).
			UpdateDescription().
			UpdateIndex().
			UpdatePricerReferenceID().
			UpdateCorrectsRunID().
			UpdateDeletedAt().
			UpdateInvoicingAppExternalID().
			UpdateChildUniqueReferenceID().
			UpdateCreditsApplied().
			UpdateAmountDiscounts().
			UpdateAnnotations().
			UpdateMetadata().
			Exec(ctx)
	})
}

func buildDetailedLineCreate(db *entdb.Client, chargeID chargesmeta.ChargeID, runID usagebased.RealizationRunID, line usagebased.DetailedLine) (*entdb.ChargeUsageBasedRunDetailedLineCreate, error) {
	if line.ID == "" {
		line.ID = ulid.Make().String()
	}

	create := db.ChargeUsageBasedRunDetailedLine.Create().
		SetID(line.ID).
		SetNamespace(runID.Namespace).
		SetChargeID(chargeID.ID).
		SetRunID(runID.ID).
		SetPricerReferenceID(lo.CoalesceOrEmpty(line.PricerReferenceID, line.ChildUniqueReferenceID)).
		SetNillableCorrectsRunID(line.CorrectsRunID)

	create = chargedetailedline.Create(create, line.Base)

	if len(line.CreditsApplied) > 0 {
		create = create.SetCreditsApplied(&line.CreditsApplied)
	}

	return create, nil
}

func fromDBDetailedLine(dbLine *entdb.ChargeUsageBasedRunDetailedLine) (usagebased.DetailedLine, error) {
	line := usagebased.DetailedLine{
		Base:              chargedetailedline.FromDB(dbLine),
		PricerReferenceID: dbLine.PricerReferenceID,
		CorrectsRunID:     dbLine.CorrectsRunID,
	}

	return line, line.Validate()
}
