package service

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/costbasis"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/slicesx"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func (s *service) Create(ctx context.Context, input usagebased.CreateInput) ([]usagebased.ChargeWithGatheringLine, error) {
	input.Intents = slices.Clone(input.Intents)
	for idx := range input.Intents {
		input.Intents[idx].Discounts = input.Intents[idx].Discounts.UpsertCorrelationIDs()
	}

	if err := input.Validate(); err != nil {
		return nil, err
	}

	if len(input.Intents) == 0 {
		return nil, nil
	}

	featureMeters, err := s.featureMeterResolver.Resolve(ctx, input.Namespace, input.Intents.AsIntents()...)
	if err != nil {
		return nil, err
	}

	return transaction.Run(ctx, s.adapter, func(ctx context.Context) ([]usagebased.ChargeWithGatheringLine, error) {
		now := clock.Now().UTC()
		createIntents, err := slicesx.MapWithErr(input.Intents, func(createIntent usagebased.CreateIntent) (usagebased.CreateIntentAdapterInput, error) {
			chargeIntent := createIntent.Intent.Normalized()
			chargeIntent.Discounts = chargeIntent.Discounts.UpsertCorrelationIDs()

			var resolvedCostBasis *costbasis.State
			if chargeIntent.CostBasis != nil {
				var err error

				resolvedCostBasis, err = s.costbasisResolver.ResolveInitialState(ctx, costbasis.ResolveInitialStateInput{
					CurrencyID:        chargeIntent.Currency.NamespacedID,
					Intent:            *chargeIntent.CostBasis,
					ResolvedAt:        now,
					ServicePeriodFrom: chargeIntent.ServicePeriod.From,
				})
				if err != nil {
					return usagebased.CreateIntentAdapterInput{}, fmt.Errorf("resolving cost basis: %w", err)
				}
			}

			featureMeter, err := featureMeters.Get(chargeIntent)
			var validationIssues billing.ValidationIssues
			if err != nil {
				if !billing.IsValidationIssueOnly(err) {
					return usagebased.CreateIntentAdapterInput{}, fmt.Errorf("resolve usage based feature %+v: %w", chargeIntent.GetFeatureRef(), err)
				}

				if !createIntent.Options.BypassFeatureMeterValidation {
					return usagebased.CreateIntentAdapterInput{}, fmt.Errorf("resolve usage based feature %+v: %w", chargeIntent.GetFeatureRef(), err)
				}

				validationIssues, _ = billing.ToValidationIssues(
					billing.ValidationWithComponent(billing.ValidationComponentProductCatalog, err),
				)
			}

			if featureMeter.Feature.ID != "" && chargeIntent.FeatureID != "" && chargeIntent.FeatureKey != "" && chargeIntent.FeatureKey != featureMeter.Feature.Key {
				return usagebased.CreateIntentAdapterInput{}, models.NewGenericValidationError(fmt.Errorf(
					"feature key %q does not match key %q resolved from feature id %q",
					chargeIntent.FeatureKey,
					featureMeter.Feature.Key,
					chargeIntent.FeatureID,
				))
			}

			featureID := chargeIntent.FeatureID
			if featureMeter.Feature.ID != "" {
				chargeIntent.FeatureKey = featureMeter.Feature.Key
			}

			if chargeIntent.FeatureID != "" && featureMeter.Feature.ID != "" {
				featureID = featureMeter.Feature.ID
			}

			return usagebased.CreateIntentAdapterInput{
				Intent:              chargeIntent.AsOverridableIntent(),
				Annotations:         chargeIntent.Annotations,
				FeatureID:           featureID,
				RatingEngine:        s.rater.GetPreferredRatingEngineFor(chargeIntent),
				ResolvedCostBasis:   resolvedCostBasis,
				ValidationIssues:    validationIssues,
				InitialAdvanceAfter: initialAdvanceAfter(chargeIntent),
			}, nil
		})
		if err != nil {
			return nil, err
		}

		charges, err := s.adapter.CreateCharges(ctx, usagebased.CreateChargesAdapterInput{
			Namespace: input.Namespace,
			Intents:   createIntents,
		})
		if err != nil {
			return nil, err
		}

		return slicesx.MapWithErr(charges, func(charge usagebased.Charge) (usagebased.ChargeWithGatheringLine, error) {
			// For credit only flat fees we are not relying on the invoicing stack at all, so we can return early.
			if charge.SettlementMode() == productcatalog.CreditOnlySettlementMode {
				return usagebased.ChargeWithGatheringLine{
					Charge: charge,
				}, nil
			}

			creditThenInvoiceCharge, err := charge.AsCreditThenInvoice()
			if err != nil {
				return usagebased.ChargeWithGatheringLine{}, err
			}

			return gatheringLineFromUsageBasedChargeForPeriod(
				creditThenInvoiceCharge,
				creditThenInvoiceCharge.Intent.GetEffectiveServicePeriod(),
				creditThenInvoiceCharge.Intent.GetEffectiveInvoiceAt(),
			)
		})
	})
}

// Nothing else activates a credit_then_invoice charge at its service period
// start: the advance job only visits customers with a scheduled advance_after.
// credit_only charges keep nil and are activated by create-time auto-advance.
func initialAdvanceAfter(intent usagebased.Intent) *time.Time {
	if intent.SettlementMode != productcatalog.CreditThenInvoiceSettlementMode {
		return nil
	}

	return lo.ToPtr(meta.NormalizeTimestamp(intent.ServicePeriod.From))
}

func gatheringLineFromUsageBasedChargeForPeriod(charge usagebased.CreditThenInvoiceCharge, servicePeriod timeutil.ClosedPeriod, invoiceAt time.Time) (usagebased.ChargeWithGatheringLine, error) {
	intent := charge.Intent.GetEffectiveIntent()

	var subscription *billing.SubscriptionReference
	if intent.Subscription != nil {
		subscription = &billing.SubscriptionReference{
			SubscriptionID: intent.Subscription.SubscriptionID,
			PhaseID:        intent.Subscription.PhaseID,
			ItemID:         intent.Subscription.ItemID,
			BillingPeriod: timeutil.ClosedPeriod{
				From: intent.BillingPeriod.From,
				To:   intent.BillingPeriod.To,
			},
		}
	}

	clonedAnnotations, err := intent.Annotations.Clone()
	if err != nil {
		return usagebased.ChargeWithGatheringLine{}, fmt.Errorf("cloning annotations: %w", err)
	}

	if intent.Currency.IsCustom() {
		// TODO: This should be a different typed gathering line, but for now we don't have that.
		if clonedAnnotations == nil {
			clonedAnnotations = models.Annotations{}
		}

		clonedAnnotations[billing.AnnotationKeyReason] = lo.ToPtr(billing.AnnotationValueReasonOveragePlaceholder)
	}

	var unitConfig *productcatalog.UnitConfig
	if intent.UnitConfig != nil {
		unitConfig = lo.ToPtr(intent.UnitConfig.Clone())
	}

	invoiceCurrency, err := charge.GetInvoiceCurrency()
	if err != nil {
		return usagebased.ChargeWithGatheringLine{}, fmt.Errorf("getting invoice currency: %w", err)
	}

	gatheringLine := billing.GatheringLine{
		GatheringLineBase: billing.GatheringLineBase{
			ManagedResource: models.NewManagedResource(models.ManagedResourceInput{
				Namespace:   charge.Namespace,
				Name:        intent.Name,
				Description: intent.Description,
			}),

			Metadata:    intent.Metadata.Clone(),
			Annotations: clonedAnnotations,
			ManagedBy:   intent.ManagedBy,

			Price:      intent.Price,
			FeatureKey: intent.FeatureKey,
			UnitConfig: unitConfig,

			Currency:      invoiceCurrency,
			ServicePeriod: servicePeriod,
			InvoiceAt:     invoiceAt,

			TaxConfig: intent.TaxConfig.EmptyAsNilPtr(),

			ChargeID:     lo.ToPtr(charge.ID),
			Engine:       billing.LineEngineTypeChargeUsageBased,
			Subscription: subscription,

			RateCardDiscounts: intent.Discounts.Clone(),
		},
	}

	return usagebased.ChargeWithGatheringLine{
		Charge:                charge.AsCharge(),
		GatheringLineToCreate: &gatheringLine,
	}, nil
}
