package adapter

import (
	"context"
	"fmt"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	metaadapter "github.com/openmeterio/openmeter/openmeter/billing/charges/meta/adapter"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/chargemeta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/costbasis"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/ent/db"
	dbchargeusagebased "github.com/openmeterio/openmeter/openmeter/ent/db/chargeusagebased"
	dbchargeusagebasedruns "github.com/openmeterio/openmeter/openmeter/ent/db/chargeusagebasedruns"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/convert"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/slicesx"
)

var _ usagebased.ChargeAdapter = (*adapter)(nil)

func (a *adapter) UpdateCharge(ctx context.Context, charge usagebased.ChargeBase) (usagebased.ChargeBase, error) {
	if err := charge.Validate(); err != nil {
		return usagebased.ChargeBase{}, err
	}

	return entutils.TransactingRepo(ctx, a, func(ctx context.Context, tx *adapter) (usagebased.ChargeBase, error) {
		metaStatus, err := charge.Status.ToMetaChargeStatus()
		if err != nil {
			return usagebased.ChargeBase{}, err
		}

		baseIntent := charge.Intent.GetBaseIntent()
		// Note: this is just a defensive mechanism to ensure that if the DB has invalid entities (e.g. ones missing the correlation ID),
		// we backfill the correlation ID.
		baseIntent.Discounts = baseIntent.Discounts.UpsertCorrelationIDs()

		update := tx.db.ChargeUsageBased.UpdateOneID(charge.ID).
			Where(dbchargeusagebased.NamespaceEQ(charge.Namespace)).
			SetDiscounts(&baseIntent.Discounts).
			SetOrClearFeatureID(lo.EmptyableToPtr(charge.State.FeatureID)).
			SetOrClearIntentDeletedAt(convert.TimePtrIn(baseIntent.IntentDeletedAt, time.UTC)).
			SetInvoiceAt(meta.NormalizeTimestamp(baseIntent.InvoiceAt).In(time.UTC)).
			SetPrice(&baseIntent.Price).
			SetRatingEngine(charge.State.RatingEngine).
			SetStatus(metaStatus).
			SetStatusDetailed(charge.Status).
			SetOrClearCurrentRealizationRunID(charge.State.CurrentRealizationRunID)

		if baseIntent.UnitConfig != nil {
			update = update.SetUnitConfig(baseIntent.UnitConfig)
		} else {
			update = update.ClearUnitConfig()
		}

		update, err = chargemeta.Update(update, chargemeta.UpdateInput{
			ManagedResource:     charge.ManagedResource,
			Intent:              baseIntent.Intent,
			IntentMutableFields: baseIntent.IntentMutableFields.IntentMutableFields,
			Status:              metaStatus,
			AdvanceAfter:        meta.NormalizeOptionalTimestamp(charge.State.AdvanceAfter),
			ValidationIssues:    charge.ValidationIssues,
		})
		if err != nil {
			return usagebased.ChargeBase{}, err
		}

		update = update.SetOrClearDeletedAt(convert.TimePtrIn(charge.GetIntentDeletedAt(), time.UTC))

		dbUpdatedChargeBase, err := update.Save(ctx)
		if err != nil {
			return usagebased.ChargeBase{}, err
		}

		if err := tx.loadCostBasisEdge(ctx, dbUpdatedChargeBase); err != nil {
			return usagebased.ChargeBase{}, err
		}

		if overrideLayer := charge.Intent.GetOverrideLayerMutableFields(); overrideLayer != nil {
			intentOverride, err := tx.updateIntentOverride(ctx, charge.GetChargeID(), overrideLayer)
			if err != nil {
				return usagebased.ChargeBase{}, fmt.Errorf("updating usage based charge override: %w", err)
			}

			dbUpdatedChargeBase.Edges.IntentOverride = intentOverride
		}

		return fromDBBaseWithCurrency(dbUpdatedChargeBase, baseIntent.Currency)
	})
}

func (a *adapter) UpdateSubscriptionReference(ctx context.Context, input meta.UpdateSubscriptionReferenceInput) error {
	return entutils.TransactingRepoWithNoValue(ctx, a, func(ctx context.Context, tx *adapter) error {
		return chargemeta.UpdateSubscriptionReference(
			ctx,
			tx.db.ChargeUsageBased.Update(),
			input,
		)
	})
}

func (a *adapter) UpdateChargeValidationIssues(ctx context.Context, input usagebased.UpdateChargeValidationIssuesInput) error {
	if err := input.Validate(); err != nil {
		return err
	}

	return entutils.TransactingRepoWithNoValue(ctx, a, func(ctx context.Context, tx *adapter) error {
		update := tx.db.ChargeUsageBased.UpdateOneID(input.ChargeID.ID).
			Where(dbchargeusagebased.NamespaceEQ(input.ChargeID.Namespace))

		if len(input.ValidationIssues) == 0 {
			update = update.ClearValidationIssues()
		} else {
			update = update.SetValidationIssues(input.ValidationIssues)
		}

		if _, err := update.Save(ctx); err != nil {
			return fmt.Errorf("updating validation issues for usage based charge[%s]: %w", input.ChargeID.ID, err)
		}

		return nil
	})
}

func (a *adapter) DeleteCharge(ctx context.Context, charge usagebased.Charge) error {
	if err := charge.ManagedModel.Validate(); err != nil {
		return err
	}

	if err := charge.Validate(); err != nil {
		return err
	}

	return entutils.TransactingRepoWithNoValue(ctx, a, func(ctx context.Context, tx *adapter) error {
		if charge.Intent.GetDeletedAt() == nil {
			if err := charge.Intent.MutateEffective(func(intentMutableFields *usagebased.IntentMutableFields) error {
				intentMutableFields.IntentDeletedAt = lo.ToPtr(clock.Now())
				return nil
			}); err != nil {
				return err
			}
		}

		charge.DeletedAt = charge.GetIntentDeletedAt()
		charge.Status = usagebased.StatusDeleted

		metaStatus, err := charge.Status.ToMetaChargeStatus()
		if err != nil {
			return err
		}

		baseIntent := charge.Intent.GetBaseIntent()

		update := tx.db.ChargeUsageBased.UpdateOneID(charge.ID).
			Where(dbchargeusagebased.NamespaceEQ(charge.Namespace)).
			SetStatus(metaStatus).
			SetStatusDetailed(charge.Status)

		update, err = chargemeta.Update(update, chargemeta.UpdateInput{
			ManagedResource:     charge.ManagedResource,
			Intent:              baseIntent.Intent,
			IntentMutableFields: baseIntent.IntentMutableFields.IntentMutableFields,
			Status:              metaStatus,
			AdvanceAfter:        charge.State.AdvanceAfter,
			ValidationIssues:    charge.ValidationIssues,
		})
		if err != nil {
			return err
		}

		update = update.
			SetOrClearIntentDeletedAt(convert.TimePtrIn(baseIntent.IntentDeletedAt, time.UTC)).
			SetOrClearDeletedAt(convert.TimePtrIn(charge.GetIntentDeletedAt(), time.UTC))

		if _, err := update.Save(ctx); err != nil {
			return err
		}

		if overrideLayer := charge.Intent.GetOverrideLayerMutableFields(); overrideLayer != nil {
			if _, err := tx.updateIntentOverride(ctx, charge.GetChargeID(), overrideLayer); err != nil {
				return fmt.Errorf("updating usage based intent override: %w", err)
			}
		}

		return tx.metaAdapter.DeleteRegisteredCharge(ctx, charge.GetChargeID())
	})
}

func (a *adapter) CreateCharges(ctx context.Context, in usagebased.CreateChargesAdapterInput) ([]usagebased.Charge, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}

	return entutils.TransactingRepo(ctx, a, func(ctx context.Context, tx *adapter) ([]usagebased.Charge, error) {
		type preparedCreate struct {
			costBasis *db.ChargeUsageBasedCostBasisCreate
			charge    *db.ChargeUsageBasedCreate
		}

		preparedCreates := make([]preparedCreate, 0, len(in.Intents))
		for _, intent := range in.Intents {
			chargeCreate, err := tx.buildCreateUsageBasedCharge(ctx, in.Namespace, intent)
			if err != nil {
				return nil, err
			}

			var costBasisCreate *db.ChargeUsageBasedCostBasisCreate
			baseIntent := intent.Intent.GetBaseIntent()
			if baseIntent.CostBasis != nil {
				costBasisCreate, err = costbasis.Create(tx.db.ChargeUsageBasedCostBasis.Create(), costbasis.CreateInput{
					NamespacedID: models.NamespacedID{
						Namespace: in.Namespace,
						ID:        ulid.Make().String(),
					},
					CurrencyID: baseIntent.Currency.ID,
					Intent:     *baseIntent.CostBasis,
					State:      intent.ResolvedCostBasis,
				})
				if err != nil {
					return nil, fmt.Errorf("building usage based cost basis: %w", err)
				}
			}

			preparedCreates = append(preparedCreates, preparedCreate{
				costBasis: costBasisCreate,
				charge:    chargeCreate,
			})
		}

		costBasisCreates := lo.Filter(preparedCreates, func(create preparedCreate, _ int) bool {
			return create.costBasis != nil
		})

		var createdCostBases []*db.ChargeUsageBasedCostBasis
		if len(costBasisCreates) > 0 {
			var err error
			createdCostBases, err = tx.db.ChargeUsageBasedCostBasis.CreateBulk(
				lo.Map(costBasisCreates, func(create preparedCreate, _ int) *db.ChargeUsageBasedCostBasisCreate {
					return create.costBasis
				})...,
			).Save(ctx)
			if err != nil {
				return nil, fmt.Errorf("creating usage based cost bases: %w", err)
			}

			lo.ForEach(costBasisCreates, func(create preparedCreate, idx int) {
				create.charge.SetCostBasisID(createdCostBases[idx].ID)
			})
		}

		chargeCreates := lo.Map(preparedCreates, func(create preparedCreate, _ int) *db.ChargeUsageBasedCreate {
			return create.charge
		})
		entities, err := tx.db.ChargeUsageBased.CreateBulk(chargeCreates...).Save(ctx)
		if err != nil {
			return nil, metaadapter.MapChargeConstraintError(err)
		}

		err = tx.metaAdapter.RegisterCharges(ctx, meta.RegisterChargesInput{
			Namespace: in.Namespace,
			Type:      meta.ChargeTypeUsageBased,
			Charges: lo.Map(entities, func(entity *db.ChargeUsageBased, _ int) meta.RegisteredCharge {
				return meta.RegisteredCharge{
					ID:                entity.ID,
					CustomerID:        entity.CustomerID,
					UniqueReferenceID: entity.UniqueReferenceID,
				}
			}),
		})
		if err != nil {
			return nil, err
		}

		costBasisByID := lo.SliceToMap(createdCostBases, func(entity *db.ChargeUsageBasedCostBasis) (string, *db.ChargeUsageBasedCostBasis) {
			return entity.ID, entity
		})

		return lo.MapErr(entities, func(entity *db.ChargeUsageBased, idx int) (usagebased.Charge, error) {
			if entity.CostBasisID != nil {
				createdCostBasis, ok := costBasisByID[*entity.CostBasisID]
				if !ok {
					return usagebased.Charge{}, fmt.Errorf("created usage based cost basis %s not found", *entity.CostBasisID)
				}

				entity.Edges.CostBasis = createdCostBasis
			}

			return FromDBWithCurrency(entity, in.Intents[idx].Intent.GetBaseIntent().Currency, meta.ExpandNone)
		})
	})
}

func (a *adapter) GetByIDs(ctx context.Context, input usagebased.GetByIDsInput) ([]usagebased.Charge, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	return entutils.TransactingRepo(ctx, a, func(ctx context.Context, tx *adapter) ([]usagebased.Charge, error) {
		query := tx.db.ChargeUsageBased.Query().
			Where(dbchargeusagebased.Namespace(input.Namespace)).
			Where(dbchargeusagebased.IDIn(input.IDs...)).
			WithIntentOverride().
			WithCustomCurrency().
			WithCostBasis()

		if input.Expands.Has(meta.ExpandRealizations) {
			query = expandRealizations(query, input.Namespace, input.Expands)
		}

		entities, err := query.All(ctx)
		if err != nil {
			return nil, err
		}

		entitiesInOrder, err := entutils.InIDOrder(input.Namespace, input.IDs, entities)
		if err != nil {
			return nil, err
		}

		out, err := slicesx.MapWithErr(entitiesInOrder, func(entity *db.ChargeUsageBased) (usagebased.Charge, error) {
			return FromDB(entity, input.Expands)
		})
		if err != nil {
			return nil, err
		}

		if input.Expands.Has(meta.ExpandDetailedLines) {
			out, err = slicesx.MapWithErr(out, func(charge usagebased.Charge) (usagebased.Charge, error) {
				return tx.FetchDetailedLines(ctx, charge)
			})
			if err != nil {
				return nil, err
			}
		}

		return out, nil
	})
}

// listByCustomerBatchSize bounds each ListByCustomer page so eager-loaded
// relations stay within PostgreSQL's query parameter limit.
const listByCustomerBatchSize = 100

func (a *adapter) ListByCustomer(ctx context.Context, input usagebased.ListByCustomerInput) ([]usagebased.Charge, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	return entutils.TransactingRepo(ctx, a, func(ctx context.Context, tx *adapter) ([]usagebased.Charge, error) {
		query := tx.db.ChargeUsageBased.Query().
			Where(dbchargeusagebased.Namespace(input.Namespace)).
			Where(dbchargeusagebased.CustomerID(input.CustomerID)).
			Where(dbchargeusagebased.DeletedAtIsNil()).
			WithIntentOverride().
			WithCustomCurrency().
			WithCostBasis().
			Order(dbchargeusagebased.ByCreatedAt(), dbchargeusagebased.ByID())

		if len(input.StatusNotIn) > 0 {
			query = query.Where(dbchargeusagebased.StatusNotIn(input.StatusNotIn...))
		}

		if input.Expands.Has(meta.ExpandRealizations) {
			query = expandRealizations(query, input.Namespace, input.Expands)
		}

		// Load charges in bounded batches. Ent eager-loads related rows
		// (runs, realizations) with one IN list over all loaded charge IDs,
		// so an unbounded read can exceed PostgreSQL's parameter limit for
		// customers with many charges. The previous search-view path paged
		// at 100 charges; keep the same bound here.
		//
		// Batches advance by a (created_at, id) keyset cursor, not an offset:
		// if a charge in an earlier batch leaves the filter (for example by
		// being finalized) between statements, offset paging would shift the
		// remaining rows and silently skip one live charge.
		entities := []*db.ChargeUsageBased{}
		var cursorCreatedAt time.Time
		var cursorID string
		for {
			batchQuery := query.Clone().Limit(listByCustomerBatchSize)
			if cursorID != "" {
				batchQuery = batchQuery.Where(dbchargeusagebased.Or(
					dbchargeusagebased.CreatedAtGT(cursorCreatedAt),
					dbchargeusagebased.And(
						dbchargeusagebased.CreatedAtEQ(cursorCreatedAt),
						dbchargeusagebased.IDGT(cursorID),
					),
				))
			}

			batch, err := batchQuery.All(ctx)
			if err != nil {
				return nil, err
			}

			entities = append(entities, batch...)
			if len(batch) < listByCustomerBatchSize {
				break
			}

			last := batch[len(batch)-1]
			cursorCreatedAt = last.CreatedAt
			cursorID = last.ID
		}

		out, err := slicesx.MapWithErr(entities, func(entity *db.ChargeUsageBased) (usagebased.Charge, error) {
			return FromDB(entity, input.Expands)
		})
		if err != nil {
			return nil, err
		}

		if input.Expands.Has(meta.ExpandDetailedLines) {
			return slicesx.MapWithErr(out, func(charge usagebased.Charge) (usagebased.Charge, error) {
				return tx.FetchDetailedLines(ctx, charge)
			})
		}

		return out, nil
	})
}

func (a *adapter) GetByID(ctx context.Context, input usagebased.GetByIDInput) (usagebased.Charge, error) {
	if err := input.Validate(); err != nil {
		return usagebased.Charge{}, err
	}

	return entutils.TransactingRepo(ctx, a, func(ctx context.Context, tx *adapter) (usagebased.Charge, error) {
		query := tx.db.ChargeUsageBased.Query().
			Where(dbchargeusagebased.Namespace(input.ChargeID.Namespace)).
			Where(dbchargeusagebased.ID(input.ChargeID.ID)).
			WithIntentOverride().
			WithCustomCurrency().
			WithCostBasis()

		if input.Expands.Has(meta.ExpandRealizations) {
			query = expandRealizations(query, input.ChargeID.Namespace, input.Expands)
		}

		entity, err := query.First(ctx)
		if err != nil {
			if db.IsNotFound(err) {
				return usagebased.Charge{}, models.NewGenericNotFoundError(fmt.Errorf("usage based charge [id=%s] not found", input.ChargeID))
			}

			return usagebased.Charge{}, fmt.Errorf("querying usage based charge [id=%s]: %w", input.ChargeID, err)
		}

		charge, err := FromDB(entity, input.Expands)
		if err != nil {
			return usagebased.Charge{}, err
		}

		if input.Expands.Has(meta.ExpandDetailedLines) {
			charge, err = tx.FetchDetailedLines(ctx, charge)
			if err != nil {
				return usagebased.Charge{}, err
			}
		}

		return charge, nil
	})
}

func expandRealizations(query *db.ChargeUsageBasedQuery, namespace string, expands meta.Expands) *db.ChargeUsageBasedQuery {
	return query.WithRuns(
		func(runs *db.ChargeUsageBasedRunsQuery) {
			// Ent loads runs in a separate query. Repeat the namespace filter so
			// PostgreSQL can use both keys of the (namespace, charge_id) index.
			runs.Where(dbchargeusagebasedruns.NamespaceEQ(namespace))

			if !expands.Has(meta.ExpandDeletedRealizations) {
				runs = runs.Where(dbchargeusagebasedruns.DeletedAtIsNil())
			}

			runs.WithCreditAllocations().
				WithFiatOverageCreditAllocations().
				WithInvoicedUsage().
				WithPayment()
		},
	)
}

func (a *adapter) buildCreateUsageBasedCharge(ctx context.Context, ns string, intent usagebased.CreateIntentAdapterInput) (*db.ChargeUsageBasedCreate, error) {
	baseIntent := intent.Intent.GetBaseIntent()
	baseIntent.Discounts = baseIntent.Discounts.UpsertCorrelationIDs()

	create := a.db.ChargeUsageBased.Create().
		SetNillableDeletedAt(convert.TimePtrIn(baseIntent.IntentDeletedAt, time.UTC)).
		SetNillableIntentDeletedAt(convert.TimePtrIn(baseIntent.IntentDeletedAt, time.UTC)).
		SetDiscounts(&baseIntent.Discounts).
		SetRatingEngine(intent.RatingEngine).
		SetPrice(&baseIntent.Price).
		SetStatusDetailed(usagebased.Status(meta.ChargeStatusCreated)).
		SetFeatureKey(baseIntent.FeatureKey).
		SetInvoiceAt(meta.NormalizeTimestamp(baseIntent.InvoiceAt).In(time.UTC)).
		SetSettlementMode(baseIntent.SettlementMode)

	if intent.FeatureID != "" {
		create = create.SetFeatureID(intent.FeatureID)
	}

	if baseIntent.UnitConfig != nil {
		create = create.SetUnitConfig(baseIntent.UnitConfig)
	}

	create, err := chargemeta.Create[*db.ChargeUsageBasedCreate](create, chargemeta.CreateInput{
		Namespace:           ns,
		Intent:              baseIntent.Intent,
		IntentMutableFields: baseIntent.IntentMutableFields.IntentMutableFields,
		Status:              meta.ChargeStatusCreated,
		AdvanceAfter:        meta.NormalizeOptionalTimestamp(intent.InitialAdvanceAfter),
		ValidationIssues:    intent.ValidationIssues,
	})
	if err != nil {
		return nil, err
	}

	return create, nil
}
