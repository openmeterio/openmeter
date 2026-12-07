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
	Present                  bool
	IncludeCreditAllocations bool
}

func (a *adapter) FetchDetailedLines(ctx context.Context, charge usagebased.Charge) (usagebased.Charge, error) {
	genericCharge, err := charge.AsGenericCharge()
	if err != nil {
		return charge, err
	}

	runs := genericCharge.GetRealizationsBase()
	if len(runs) == 0 {
		return charge, nil
	}

	chargeID := genericCharge.GetChargeID()
	runIDs := lo.Map(runs, func(run usagebased.RealizationRunBase, _ int) string {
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

		dbRuns, err := tx.db.ChargeUsageBasedRuns.Query().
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
				Present:                  dbRun.DetailedLinesPresent,
				IncludeCreditAllocations: dbRun.DetailedLinesIncludeCreditAllocations,
			}
		}

		linesByRunID := make(map[string]usagebased.DetailedLines, len(runs))
		for _, dbLine := range dbLines {
			line, err := fromDBDetailedLine(dbLine)
			if err != nil {
				return usagebased.Charge{}, err
			}

			linesByRunID[dbLine.RunID] = append(linesByRunID[dbLine.RunID], line)
		}

		switch charge.SettlementMode() {
		case productcatalog.CreditThenInvoiceSettlementMode:
			creditThenInvoiceCharge, err := charge.AsCreditThenInvoice()
			if err != nil {
				return usagebased.Charge{}, err
			}

			for idx, run := range creditThenInvoiceCharge.Realizations {
				lines := linesByRunID[run.ID.ID]
				slices.SortStableFunc(lines, stddetailedline.Compare[usagebased.DetailedLine])

				metadata, found := detailedLinesMetadataByRunID[run.ID.ID]
				if !found {
					creditThenInvoiceCharge.Realizations[idx].DetailedLines = mo.None[usagebased.DetailedLines]()
					continue
				}

				creditThenInvoiceCharge.Realizations[idx], err = withCreditThenInvoiceDetailedLines(creditThenInvoiceCharge, run, lines, metadata)
				if err != nil {
					return usagebased.Charge{}, err
				}
			}

			return creditThenInvoiceCharge.AsCharge(), nil
		case productcatalog.CreditOnlySettlementMode:
			creditsOnlyCharge, err := charge.AsCreditsOnly()
			if err != nil {
				return usagebased.Charge{}, err
			}

			for idx, run := range creditsOnlyCharge.Realizations {
				lines := linesByRunID[run.ID.ID]
				slices.SortStableFunc(lines, stddetailedline.Compare[usagebased.DetailedLine])

				if !detailedLinesMetadataByRunID[run.ID.ID].Present {
					creditsOnlyCharge.Realizations[idx].DetailedLines = mo.None[usagebased.DetailedLines]()
					continue
				}

				creditsOnlyCharge.Realizations[idx].DetailedLines = mo.Some(lines)
			}

			return creditsOnlyCharge.AsCharge(), nil
		}

		return usagebased.Charge{}, fmt.Errorf("invalid charge settlement mode: %s", charge.SettlementMode())
	})
}

// withCreditThenInvoiceDetailedLines returns the run with its stored detailed
// lines, and with the credit allocations applied to them when the stored lines
// do not include them yet.
func withCreditThenInvoiceDetailedLines(
	charge usagebased.CreditThenInvoiceCharge,
	run usagebased.CreditThenInvoiceRealizationRun,
	lines usagebased.DetailedLines,
	metadata detailedLinesMetadata,
) (usagebased.CreditThenInvoiceRealizationRun, error) {
	run.DetailedLinesIncludeCreditAllocations = metadata.IncludeCreditAllocations

	// Safety measure: only mark detailed lines as expanded when the persisted
	// run records that detailed lines were written at least once. Treating
	// unknown detailed lines as an empty set can make
	// late-event rating overcharge.
	if !metadata.Present {
		run.DetailedLines = mo.None[usagebased.DetailedLines]()

		return run, nil
	}

	if metadata.IncludeCreditAllocations {
		run.DetailedLines = mo.Some(lines)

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
	if len(run.IncludesRecognizedRevenueFrom) == 0 {
		return usagebased.CreditThenInvoiceRealizationRun{}, fmt.Errorf(
			"legacy run includes no recognized revenue to read credit allocations from [run_id=%s]",
			run.ID.ID,
		)
	}

	creditsAllocated, err := lo.FlatMapErr(run.IncludesRecognizedRevenueFrom, func(revenueID usagebased.RecognizedRevenueID, _ int) ([]creditrealization.Realization, error) {
		revenue, found := lo.Find(charge.RevenueRecognitions, func(revenue usagebased.CreditThenInvoiceRecognizedRevenue) bool {
			return revenue.ID == revenueID
		})
		if !found {
			return nil, fmt.Errorf(
				"recognized revenue %s of legacy run is not loaded on the charge [run_id=%s]",
				revenueID.ID,
				run.ID.ID,
			)
		}
		return revenue.CreditsAllocated, nil
	})
	if err != nil {
		return usagebased.CreditThenInvoiceRealizationRun{}, err
	}

	creditsApplied, err := creditrealization.Realizations(creditsAllocated).AsCreditsApplied()
	if err != nil {
		return usagebased.CreditThenInvoiceRealizationRun{}, fmt.Errorf(
			"mapping legacy run credit allocations to detailed lines [run_id=%s]: %w",
			run.ID.ID,
			err,
		)
	}

	lines, err = lines.WithCreditsApplied(creditsApplied, charge.Intent.GetCurrency())
	if err != nil {
		return usagebased.CreditThenInvoiceRealizationRun{}, fmt.Errorf(
			"applying legacy run credit allocations to detailed lines [run_id=%s]: %w",
			run.ID.ID,
			err,
		)
	}

	run.DetailedLinesIncludeCreditAllocations = true
	run.DetailedLines = mo.Some(lines)

	return run, nil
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
