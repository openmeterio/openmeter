package charges

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	"github.com/openmeterio/openmeter/api/v3/filters"
	"github.com/openmeterio/openmeter/api/v3/handlers/billingcommon"
	"github.com/openmeterio/openmeter/api/v3/handlers/billinginvoices"
	"github.com/openmeterio/openmeter/api/v3/handlers/customers"
	"github.com/openmeterio/openmeter/api/v3/handlers/features"
	"github.com/openmeterio/openmeter/api/v3/handlers/plans"
	"github.com/openmeterio/openmeter/api/v3/handlers/subscriptions"
	"github.com/openmeterio/openmeter/api/v3/labels"
	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	"github.com/openmeterio/openmeter/api/v3/request"
	"github.com/openmeterio/openmeter/api/v3/response"
	"github.com/openmeterio/openmeter/openmeter/billing"
	billingcharges "github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/costbasis"
	chargedetailedline "github.com/openmeterio/openmeter/openmeter/billing/charges/models/detailedline"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/payment"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/billing/models/creditsapplied"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/subscription"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
	"github.com/openmeterio/openmeter/pkg/slicesx"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// FromAPICustomerChargesSortField validates a v3 (snake_case) customer charges
// sort field, returning it unchanged because the charges adapter matches these
// wire strings directly. Returns a 400 for any unsupported field.
func FromAPICustomerChargesSortField(ctx context.Context, field string) (string, error) {
	switch field {
	case "id", "created_at", "service_period.from", "billing_period.from":
		return field, nil
	default:
		return "", apierrors.NewUnsupportedSortFieldError(
			ctx, field, "id", "created_at", "service_period.from", "billing_period.from",
		)
	}
}

// ConvertMetadataToLabels converts domain metadata to API labels.
var ConvertMetadataToLabels = labels.FromMetadata[models.Metadata]

// convertFlatFeeChargeToAPI maps the flat-fee branch of a CustomerCharge to
// the API representation. Expanded entities select the full union branches,
// references are used otherwise.
func convertFlatFeeChargeToAPI(charge billingcharges.CustomerCharge, expands meta.Expands) (apiv3models.BillingChargeFlatFee, error) {
	flatFee, err := charge.AsFlatFeeCharge()
	if err != nil {
		return apiv3models.BillingChargeFlatFee{}, fmt.Errorf("converting flat fee charge: %w", err)
	}

	// The domain status carries detailed sub-states (e.g.
	// "active.realization.processing") that the API enum does not admit; map
	// to the coarse charge status like the usage-based branch does.
	status, err := flatFee.Status.ToMetaChargeStatus()
	if err != nil {
		return apiv3models.BillingChargeFlatFee{}, fmt.Errorf("converting flat fee charge status: %w", err)
	}

	intent := flatFee.ChargeBase.Intent.GetEffectiveIntent()

	price := apiv3models.BillingPriceFlat{
		Amount: intent.AmountBeforeProration.String(),
		Type:   apiv3models.BillingPriceFlatTypeFlat,
	}

	feature, err := convertExpandedChargeFeatureToAPI(flatFee.State.FeatureID, charge.Feature)
	if err != nil {
		return apiv3models.BillingChargeFlatFee{}, err
	}

	customer, err := convertChargeCustomerToAPI(flatFee.ChargeBase.Intent.GetCustomerID(), charge.Customer)
	if err != nil {
		return apiv3models.BillingChargeFlatFee{}, err
	}

	subscription, err := convertChargeSubscriptionToAPI(flatFee.ChargeBase.Intent.GetSubscription(), charge.Subscription)
	if err != nil {
		return apiv3models.BillingChargeFlatFee{}, err
	}

	realizations, err := convertFlatFeeRealizationsToAPI(charge.FlatFeeRealizations, expands)
	if err != nil {
		return apiv3models.BillingChargeFlatFee{}, fmt.Errorf("converting realizations: %w", err)
	}

	resolvedCostBasisState, err := charge.GetResolvedCostBasis()
	if err != nil {
		return apiv3models.BillingChargeFlatFee{}, fmt.Errorf("resolving cost basis: %w", err)
	}

	resolvedCostBasis, err := toAPIChargeResolvedCostBasis(flatFee.ChargeBase.Intent.GetCostBasisIntent(), resolvedCostBasisState)
	if err != nil {
		return apiv3models.BillingChargeFlatFee{}, fmt.Errorf("converting resolved cost basis: %w", err)
	}

	return apiv3models.BillingChargeFlatFee{
		AdvanceAfter:           flatFee.State.AdvanceAfter,
		AmountAfterProration:   ConvertDecimalToCurrencyAmount(flatFee.ChargeBase.State.AmountAfterProration, flatFee.ChargeBase.Intent.GetCurrency().GetCode()),
		BillingPeriod:          ConvertClosedPeriodToAPI(intent.BillingPeriod),
		CreatedAt:              flatFee.ChargeBase.ManagedResource.ManagedModel.CreatedAt,
		Currency:               apiv3models.CurrencyCode(flatFee.ChargeBase.Intent.GetCurrency().GetCode()),
		Customer:               customer,
		DeletedAt:              flatFee.ChargeBase.ManagedResource.ManagedModel.DeletedAt,
		Description:            intent.Description,
		Discounts:              convertFlatFeeDiscounts(intent.PercentageDiscounts),
		Feature:                feature,
		FullServicePeriod:      ConvertClosedPeriodToAPI(intent.FullServicePeriod),
		Id:                     flatFee.ChargeBase.ManagedResource.ID,
		InvoiceAt:              intent.InvoiceAt,
		Labels:                 ConvertMetadataToLabels(intent.Metadata),
		LifecycleController:    ConvertLifecycleControllerToAPI(intent.ManagedBy, WithManualOverride(flatFee.ChargeBase.Intent.HasOverrideLayer())),
		Name:                   intent.Name,
		PaymentTerm:            apiv3models.BillingPricePaymentTerm(intent.PaymentTerm),
		Price:                  price,
		ProrationConfiguration: ConvertProRatingConfigToAPI(intent.ProRating),
		Realizations:           realizations,
		ResolvedCostBasis:      resolvedCostBasis,
		ServicePeriod:          ConvertClosedPeriodToAPI(intent.ServicePeriod),
		SettlementMode:         apiv3models.BillingSettlementMode(flatFee.ChargeBase.Intent.GetSettlementMode()),
		Status:                 apiv3models.BillingChargeStatus(status),
		Subscription:           subscription,
		SystemIntent:           toAPIBillingChargeFlatFeeSystemIntent(flatFee.ChargeBase.Intent),
		TaxConfig:              convertTaxCodeConfigToAPI(intent.TaxConfig),
		Type:                   apiv3models.BillingChargeFlatFeeTypeFlatFee,
		UniqueReferenceId:      flatFee.ChargeBase.Intent.GetUniqueReferenceID(),
		UpdatedAt:              flatFee.ChargeBase.ManagedResource.ManagedModel.UpdatedAt,
		ValidationIssues:       billingcommon.ToAPIValidationIssues(flatFee.ValidationIssues),
	}, nil
}

// convertUsageBasedChargeToAPI maps the usage-based branch of a CustomerCharge
// to the API representation. Expanded entities select the full union branches,
// references are used otherwise.
func convertUsageBasedChargeToAPI(charge billingcharges.CustomerCharge, expands meta.Expands) (apiv3models.BillingChargeUsageBased, error) {
	usageBasedFee, err := charge.AsUsageBasedCharge()
	if err != nil {
		return apiv3models.BillingChargeUsageBased{}, fmt.Errorf("converting usage based charge: %w", err)
	}

	usageBased, err := usageBasedFee.AsChargeAccessor()
	if err != nil {
		return apiv3models.BillingChargeUsageBased{}, fmt.Errorf("converting usage based charge: %w", err)
	}

	status, err := ConvertUsageBasedStatusToAPI(usageBased.GetStatus())
	if err != nil {
		return apiv3models.BillingChargeUsageBased{}, fmt.Errorf("converting usage based charge status: %w", err)
	}

	layeredIntent := usageBased.GetIntent()
	intent := layeredIntent.GetEffectiveIntent()
	state := usageBased.GetState()
	managedModel := usageBased.GetManagedModel()

	ratingConfiguration, err := toAPIBillingUsageBasedRatingConfiguration(intent.IntentMutableFields)
	if err != nil {
		return apiv3models.BillingChargeUsageBased{}, fmt.Errorf("converting rating configuration: %w", err)
	}

	systemIntent, err := toAPIBillingChargeUsageBasedSystemIntent(layeredIntent)
	if err != nil {
		return apiv3models.BillingChargeUsageBased{}, fmt.Errorf("converting system intent: %w", err)
	}

	feature, err := convertExpandedChargeFeatureToAPI(&state.FeatureID, charge.Feature)
	if err != nil {
		return apiv3models.BillingChargeUsageBased{}, err
	}

	if feature == nil {
		return apiv3models.BillingChargeUsageBased{}, fmt.Errorf("feature reference is required for usage-based charges")
	}

	customer, err := convertChargeCustomerToAPI(layeredIntent.GetCustomerID(), charge.Customer)
	if err != nil {
		return apiv3models.BillingChargeUsageBased{}, err
	}

	subscription, err := convertChargeSubscriptionToAPI(layeredIntent.GetSubscription(), charge.Subscription)
	if err != nil {
		return apiv3models.BillingChargeUsageBased{}, err
	}

	realizations, err := convertUsageBasedRealizationsToAPI(charge.UsageBasedRealizations, usageBased.GetSettlementMode(), expands)
	if err != nil {
		return apiv3models.BillingChargeUsageBased{}, fmt.Errorf("converting realizations: %w", err)
	}

	resolvedCostBasisState, err := charge.GetResolvedCostBasis()
	if err != nil {
		return apiv3models.BillingChargeUsageBased{}, fmt.Errorf("resolving cost basis: %w", err)
	}

	resolvedCostBasis, err := toAPIChargeResolvedCostBasis(layeredIntent.GetCostBasisIntent(), resolvedCostBasisState)
	if err != nil {
		return apiv3models.BillingChargeUsageBased{}, fmt.Errorf("converting resolved cost basis: %w", err)
	}

	// The contract promises the charge-level usage under the real_time_usage
	// expand; the domain carries the live cumulative read alongside the rated
	// realtime totals.
	var usage *apiv3models.Numeric
	if realtimeQuantity := usageBased.GetExpands().RealtimeQuantity; realtimeQuantity != nil {
		usage = lo.ToPtr(realtimeQuantity.String())
	}

	return apiv3models.BillingChargeUsageBased{
		AdvanceAfter:        state.AdvanceAfter,
		BillingPeriod:       ConvertClosedPeriodToAPI(intent.BillingPeriod),
		Commitments:         ratingConfiguration.Commitments,
		CreatedAt:           managedModel.CreatedAt,
		Currency:            apiv3models.CurrencyCode(usageBased.GetCurrency().GetCode()),
		Customer:            customer,
		DeletedAt:           managedModel.DeletedAt,
		Description:         intent.Description,
		Discounts:           convertUsageBasedDiscounts(intent.Discounts),
		Feature:             lo.FromPtr(feature),
		FullServicePeriod:   ConvertClosedPeriodToAPI(intent.FullServicePeriod),
		Id:                  usageBased.GetChargeID().ID,
		InvoiceAt:           intent.InvoiceAt,
		Labels:              ConvertMetadataToLabels(intent.Metadata),
		LifecycleController: ConvertLifecycleControllerToAPI(intent.ManagedBy, WithManualOverride(layeredIntent.HasOverrideLayer())),
		Name:                intent.Name,
		Price:               ratingConfiguration.Price,
		Realizations:        realizations,
		ResolvedCostBasis:   resolvedCostBasis,
		ServicePeriod:       ConvertClosedPeriodToAPI(intent.ServicePeriod),
		SettlementMode:      apiv3models.BillingSettlementMode(layeredIntent.GetSettlementMode()),
		Status:              lo.FromPtr(status),
		Subscription:        subscription,
		SystemIntent:        systemIntent,
		TaxConfig:           convertTaxCodeConfigToAPI(intent.TaxConfig),
		Totals:              convertUsageBasedChargeTotals(usageBased),
		Type:                apiv3models.BillingChargeUsageBasedTypeUsageBased,
		UnitConfig:          ratingConfiguration.UnitConfig,
		UniqueReferenceId:   layeredIntent.GetUniqueReferenceID(),
		UpdatedAt:           managedModel.UpdatedAt,
		Usage:               usage,
		ValidationIssues:    billingcommon.ToAPIValidationIssues(usageBased.GetValidationIssues()),
	}, nil
}

// toAPIChargeResolvedCostBasis pairs the resolved state with the fiat
// currency of the write-only intent, as the intent itself is not exposed on
// read.
func toAPIChargeResolvedCostBasis(intent *costbasis.Intent, state *costbasis.State) (*apiv3models.BillingChargeResolvedCostBasis, error) {
	if state == nil {
		return nil, nil
	}

	if intent == nil {
		return nil, errors.New("resolved cost basis without a cost basis intent")
	}

	fiat, err := intent.GetFiatCurrency()
	if err != nil {
		return nil, err
	}

	return billingcommon.ToAPIChargeResolvedCostBasis(fiat, state)
}

func toAPIBillingChargeFlatFeeSystemIntent(intent flatfee.OverridableIntent) *apiv3models.BillingChargeFlatFeeSystemIntent {
	if !intent.HasOverrideLayer() || intent.GetBaseManagedBy() == billing.ManuallyManagedLine {
		return nil
	}

	baseIntent := intent.GetBaseIntent()

	return &apiv3models.BillingChargeFlatFeeSystemIntent{
		AmountBeforeProration:  ConvertDecimalToCurrencyAmount(baseIntent.AmountBeforeProration, baseIntent.Currency.GetCode()),
		BillingPeriod:          ConvertClosedPeriodToAPI(baseIntent.BillingPeriod),
		DeletedAt:              baseIntent.IntentDeletedAt,
		Description:            baseIntent.Description,
		Discounts:              convertFlatFeeDiscounts(baseIntent.PercentageDiscounts),
		FullServicePeriod:      ConvertClosedPeriodToAPI(baseIntent.FullServicePeriod),
		InvoiceAt:              baseIntent.InvoiceAt,
		Labels:                 ConvertMetadataToLabels(baseIntent.Metadata),
		Name:                   baseIntent.Name,
		PaymentTerm:            apiv3models.BillingPricePaymentTerm(baseIntent.PaymentTerm),
		ProrationConfiguration: ConvertProRatingConfigToAPI(baseIntent.ProRating),
		ServicePeriod:          ConvertClosedPeriodToAPI(baseIntent.ServicePeriod),
	}
}

func toAPIBillingChargeUsageBasedSystemIntent(intent usagebased.OverridableIntent) (*apiv3models.BillingChargeUsageBasedSystemIntent, error) {
	if !intent.HasOverrideLayer() || intent.GetBaseManagedBy() == billing.ManuallyManagedLine {
		return nil, nil
	}

	baseIntent := intent.GetBaseIntent()

	ratingConfiguration, err := toAPIBillingUsageBasedRatingConfiguration(baseIntent.IntentMutableFields)
	if err != nil {
		return nil, fmt.Errorf("converting rating configuration: %w", err)
	}

	return &apiv3models.BillingChargeUsageBasedSystemIntent{
		BillingPeriod:     ConvertClosedPeriodToAPI(baseIntent.BillingPeriod),
		Commitments:       ratingConfiguration.Commitments,
		DeletedAt:         baseIntent.IntentDeletedAt,
		Description:       baseIntent.Description,
		Discounts:         convertUsageBasedDiscounts(baseIntent.Discounts),
		FullServicePeriod: ConvertClosedPeriodToAPI(baseIntent.FullServicePeriod),
		InvoiceAt:         baseIntent.InvoiceAt,
		Labels:            ConvertMetadataToLabels(baseIntent.Metadata),
		Name:              baseIntent.Name,
		Price:             ratingConfiguration.Price,
		ServicePeriod:     ConvertClosedPeriodToAPI(baseIntent.ServicePeriod),
		UnitConfig:        ratingConfiguration.UnitConfig,
	}, nil
}

func convertFeatureIDToReference(id *string) *apiv3models.FeatureReference {
	if id == nil {
		return nil
	}

	return &apiv3models.FeatureReference{
		Id: *id,
	}
}

func convertSubscriptionToReference(source *meta.SubscriptionReference) (*apiv3models.SubscriptionOrReference, error) {
	if source == nil {
		return nil, nil
	}

	var result apiv3models.SubscriptionOrReference
	if err := result.FromBillingSubscriptionReference(ConvertSubscriptionRefToAPI(*source)); err != nil {
		return nil, fmt.Errorf("converting subscription reference: %w", err)
	}

	return &result, nil
}

func convertChargeSubscriptionToAPI(source *meta.SubscriptionReference, expanded *subscription.Subscription) (*apiv3models.SubscriptionOrReference, error) {
	if source == nil {
		return nil, nil
	}

	if expanded != nil {
		var out apiv3models.SubscriptionOrReference

		sub := subscriptions.ToAPIBillingSubscriptionWithoutView(*expanded)

		if err := out.FromBillingSubscription(sub); err != nil {
			return nil, fmt.Errorf("setting subscription union: %w", err)
		}

		return &out, nil
	}

	return convertSubscriptionToReference(source)
}

func convertChargeCustomerToAPI(id string, expanded *customer.Customer) (apiv3models.CustomerOrReference, error) {
	if expanded != nil {
		var out apiv3models.CustomerOrReference
		if err := out.FromBillingCustomer(customers.ToAPIBillingCustomer(*expanded)); err != nil {
			return out, fmt.Errorf("setting customer union: %w", err)
		}

		return out, nil
	}

	return convertCustomerIDToReference(id)
}

func convertExpandedChargeFeatureToAPI(featureID *string, expanded *feature.Feature) (*apiv3models.FeatureOrReference, error) {
	var feature apiv3models.FeatureOrReference

	if expanded != nil {
		apiFeature, err := features.ConvertFeatureToAPI(*expanded)
		if err != nil {
			return nil, fmt.Errorf("converting feature: %w", err)
		}

		if err := feature.FromFeature(apiFeature); err != nil {
			return nil, fmt.Errorf("feature mapping failed: %w", err)
		}
	} else if ref := convertFeatureIDToReference(featureID); ref != nil {
		if err := feature.FromFeatureReference(*ref); err != nil {
			return nil, fmt.Errorf("feature mapping failed: %w", err)
		}
	} else {
		return nil, nil
	}

	return &feature, nil
}

func convertFlatFeeRealizationsToAPI(realizations []billingcharges.CustomerChargeFlatFeeRealization, expands meta.Expands) ([]apiv3models.BillingChargeRealization, error) {
	out := make([]apiv3models.BillingChargeRealization, 0, len(realizations))

	for _, resolved := range realizations {
		if resolved.Run == nil {
			// The outstanding entry is not a persisted run, so it has no ID,
			// invoice, line, or payment. Flat fees are not metered, so no entry
			// carries usage.
			out = append(out, apiv3models.BillingChargeRealization{
				ServicePeriod: ConvertClosedPeriodToAPI(resolved.ServicePeriod),
				Type:          apiv3models.BillingChargeRealizationTypeOutstanding,
			})

			continue
		}

		run := resolved.Run

		realizationType, err := convertFlatFeeRealizationTypeToAPI(run.Type, resolved.Voided)
		if err != nil {
			return nil, fmt.Errorf("realization run %s: %w", run.ID.ID, err)
		}

		invoice, err := convertRealizationInvoiceToAPI(run.InvoiceID, resolved.Invoice)
		if err != nil {
			return nil, fmt.Errorf("realization run %s: %w", run.ID.ID, err)
		}

		detailedLines, err := convertFlatFeeDetailedLinesToAPI(run.DetailedLines)
		if err != nil {
			return nil, fmt.Errorf("realization run %s: %w", run.ID.ID, err)
		}

		realization := apiv3models.BillingChargeRealization{
			DetailedLines: detailedLines,
			Id:            lo.ToPtr(run.ID.ID),
			Invoice:       invoice,
			LineId:        run.LineID,
			Payment:       convertRealizationPaymentToAPI(run.Payment),
			ServicePeriod: ConvertClosedPeriodToAPI(resolved.ServicePeriod),
			Type:          realizationType,
		}

		if expands.Has(meta.ExpandRealizationTotals) {
			realization.Totals = lo.ToPtr(ToAPIBillingTotals(run.Totals))
		}

		out = append(out, realization)
	}

	return out, nil
}

func convertUsageBasedRealizationsToAPI(realizations []billingcharges.CustomerChargeUsageBasedRealization, settlementMode productcatalog.SettlementMode, expands meta.Expands) ([]apiv3models.BillingChargeRealization, error) {
	out := make([]apiv3models.BillingChargeRealization, 0, len(realizations))

	for _, resolved := range realizations {
		var usage *apiv3models.Numeric
		if resolved.Quantity != nil {
			usage = lo.ToPtr(resolved.Quantity.String())
		}

		if resolved.Run == nil {
			// The outstanding entry is not a persisted run, so it has no ID,
			// invoice, line, or payment.
			out = append(out, apiv3models.BillingChargeRealization{
				ServicePeriod: ConvertClosedPeriodToAPI(resolved.ServicePeriod),
				Type:          apiv3models.BillingChargeRealizationTypeOutstanding,
				Usage:         usage,
			})

			continue
		}

		run := resolved.Run

		realizationType, err := convertUsageBasedRealizationTypeToAPI(run.GetType(), resolved.Voided)
		if err != nil {
			return nil, fmt.Errorf("realization run %s: %w", run.GetID(), err)
		}

		// Only a credit-then-invoice run has an invoice line and a payment.
		var (
			lineID     *string
			invoiceID  *string
			runPayment *payment.Invoiced
		)

		if settlementMode == productcatalog.CreditThenInvoiceSettlementMode {
			creditThenInvoiceRun, err := run.AsCreditThenInvoice()
			if err != nil {
				return nil, err
			}

			lineID = creditThenInvoiceRun.LineID
			invoiceID = creditThenInvoiceRun.InvoiceID
			runPayment = creditThenInvoiceRun.Payment
		}

		invoice, err := convertRealizationInvoiceToAPI(invoiceID, resolved.Invoice)
		if err != nil {
			return nil, fmt.Errorf("realization run %s: %w", run.GetID(), err)
		}

		detailedLines, err := convertUsageBasedDetailedLinesToAPI(run.GetDetailedLines())
		if err != nil {
			return nil, fmt.Errorf("realization run %s: %w", run.GetID(), err)
		}

		realization := apiv3models.BillingChargeRealization{
			DetailedLines: detailedLines,
			Id:            lo.ToPtr(run.GetID()),
			Invoice:       invoice,
			LineId:        lineID,
			Payment:       convertRealizationPaymentToAPI(runPayment),
			ServicePeriod: ConvertClosedPeriodToAPI(resolved.ServicePeriod),
			Type:          realizationType,
			Usage:         usage,
		}

		if expands.Has(meta.ExpandRealizationTotals) {
			realization.Totals = lo.ToPtr(ToAPIBillingTotals(run.GetTotals().Totals))
		}

		out = append(out, realization)
	}

	return out, nil
}

// convertFlatFeeRealizationTypeToAPI maps a flat fee run type to the API enum.
func convertFlatFeeRealizationTypeToAPI(t flatfee.RealizationRunType, voided bool) (apiv3models.BillingChargeRealizationType, error) {
	if voided {
		return apiv3models.BillingChargeRealizationTypeVoided, nil
	}

	switch t {
	case flatfee.RealizationRunTypeFinalRealization:
		return apiv3models.BillingChargeRealizationTypeFinalRealization, nil
	default:
		return "", fmt.Errorf("unsupported flat fee realization run type: %s", t)
	}
}

// convertUsageBasedRealizationTypeToAPI maps a usage-based run type to the API
// enum.
func convertUsageBasedRealizationTypeToAPI(t usagebased.RealizationRunType, voided bool) (apiv3models.BillingChargeRealizationType, error) {
	if voided {
		return apiv3models.BillingChargeRealizationTypeVoided, nil
	}

	switch t {
	case usagebased.RealizationRunTypeFinalRealization:
		return apiv3models.BillingChargeRealizationTypeFinalRealization, nil
	case usagebased.RealizationRunTypePartialInvoice:
		return apiv3models.BillingChargeRealizationTypePartialInvoice, nil
	default:
		return "", fmt.Errorf("unsupported usage based realization run type: %s", t)
	}
}

func convertRealizationInvoiceToAPI(invoiceID *string, expanded *billing.StandardInvoice) (*apiv3models.ChargeRealizationInvoiceOrReference, error) {
	if invoiceID == nil {
		return nil, nil
	}

	if expanded != nil {
		apiInvoice, err := billinginvoices.ToAPIChargeRealizationInvoice(*expanded)
		if err != nil {
			return nil, fmt.Errorf("converting invoice: %w", err)
		}

		var out apiv3models.ChargeRealizationInvoiceOrReference
		if err := out.FromBillingChargeRealizationInvoice(apiInvoice); err != nil {
			return nil, fmt.Errorf("setting invoice union: %w", err)
		}

		return &out, nil
	}

	return convertInvoiceIDToReference(invoiceID)
}

func convertInvoiceIDToReference(invoiceID *string) (*apiv3models.ChargeRealizationInvoiceOrReference, error) {
	if invoiceID == nil {
		return nil, nil
	}

	var invoice apiv3models.ChargeRealizationInvoiceOrReference
	if err := invoice.FromChargeRealizationInvoiceReference(apiv3models.ChargeRealizationInvoiceReference{Id: *invoiceID}); err != nil {
		return nil, fmt.Errorf("converting invoice reference: %w", err)
	}

	return &invoice, nil
}

func convertRealizationPaymentToAPI(p *payment.Invoiced) *apiv3models.BillingChargeRealizationPayment {
	if p == nil {
		return nil
	}

	return &apiv3models.BillingChargeRealizationPayment{
		Status: apiv3models.BillingChargeRealizationPaymentStatus(p.Status),
	}
}

func convertFlatFeeDetailedLinesToAPI(source mo.Option[flatfee.DetailedLines]) (*[]apiv3models.BillingChargeRealizationDetailedLine, error) {
	if !source.IsPresent() {
		return nil, nil
	}

	lines := make([]apiv3models.BillingChargeRealizationDetailedLine, 0, len(source.OrEmpty()))
	for _, line := range source.OrEmpty() {
		var out apiv3models.BillingChargeRealizationDetailedLine
		if err := out.FromBillingChargeRealizationDetailedLineFlatFee(apiv3models.BillingChargeRealizationDetailedLineFlatFee{
			AmountDiscounts: convertRealizationAmountDiscountsToAPI(line.AmountDiscounts),
			Category:        apiv3models.BillingChargeRealizationDetailedLineCategory(line.Category),
			CreatedAt:       line.CreatedAt,
			CreditsApplied:  convertRealizationCreditsAppliedToAPI(line.CreditsApplied),
			DeletedAt:       line.DeletedAt,
			Id:              line.ID,
			ServicePeriod:   ConvertClosedPeriodToAPI(line.ServicePeriod),
			Totals:          ToAPIBillingTotals(line.Totals),
			Type:            apiv3models.BillingChargeRealizationDetailedLineFlatFeeTypeFlatFee,
			UnitPrice:       line.PerUnitAmount.String(),
			UpdatedAt:       line.UpdatedAt,
		}); err != nil {
			return nil, fmt.Errorf("setting flat fee detailed line union: %w", err)
		}

		lines = append(lines, out)
	}

	return &lines, nil
}

func convertUsageBasedDetailedLinesToAPI(source mo.Option[usagebased.DetailedLines]) (*[]apiv3models.BillingChargeRealizationDetailedLine, error) {
	if !source.IsPresent() {
		return nil, nil
	}

	lines := make([]apiv3models.BillingChargeRealizationDetailedLine, 0, len(source.OrEmpty()))
	for _, line := range source.OrEmpty() {
		var out apiv3models.BillingChargeRealizationDetailedLine
		if err := out.FromBillingChargeRealizationDetailedLineUsageBased(apiv3models.BillingChargeRealizationDetailedLineUsageBased{
			AmountDiscounts: convertRealizationAmountDiscountsToAPI(line.AmountDiscounts),
			Category:        apiv3models.BillingChargeRealizationDetailedLineCategory(line.Category),
			CorrectsRunId:   line.CorrectsRunID,
			CreatedAt:       line.CreatedAt,
			CreditsApplied:  convertRealizationCreditsAppliedToAPI(line.CreditsApplied),
			DeletedAt:       line.DeletedAt,
			Id:              line.ID,
			Quantity:        line.Quantity.String(),
			ServicePeriod:   ConvertClosedPeriodToAPI(line.ServicePeriod),
			Totals:          ToAPIBillingTotals(line.Totals),
			Type:            apiv3models.BillingChargeRealizationDetailedLineUsageBasedTypeUsageBased,
			UnitPrice:       line.PerUnitAmount.String(),
			UpdatedAt:       line.UpdatedAt,
		}); err != nil {
			return nil, fmt.Errorf("setting usage based detailed line union: %w", err)
		}

		lines = append(lines, out)
	}

	return &lines, nil
}

func convertRealizationCreditsAppliedToAPI(source creditsapplied.CreditsApplied) *[]apiv3models.BillingChargeRealizationDetailedLineCreditApplied {
	if len(source) == 0 {
		return nil
	}

	credits := lo.Map(source, func(credit creditsapplied.CreditApplied, _ int) apiv3models.BillingChargeRealizationDetailedLineCreditApplied {
		out := apiv3models.BillingChargeRealizationDetailedLineCreditApplied{
			Amount:              credit.Amount.String(),
			CreditRealizationId: credit.CreditRealizationID,
		}

		if credit.Description != "" {
			out.Description = lo.ToPtr(credit.Description)
		}

		return out
	})

	return &credits
}

// convertRealizationAmountDiscountsToAPI maps the signed discount snapshots of a
// detailed line. Negative amounts reverse a previously realized discount.
func convertRealizationAmountDiscountsToAPI(source chargedetailedline.AmountDiscounts) []apiv3models.BillingChargeRealizationAmountDiscount {
	discounts := make([]apiv3models.BillingChargeRealizationAmountDiscount, 0, len(source))

	for _, discount := range source {
		out := apiv3models.BillingChargeRealizationAmountDiscount{
			Amount:                 discount.Amount.String(),
			ChildUniqueReferenceId: discount.ChildUniqueReferenceID,
			Description:            discount.Description,
			Reason:                 string(discount.Reason.Type()),
		}

		if !discount.RoundingAmount.IsZero() {
			out.RoundingAmount = lo.ToPtr(discount.RoundingAmount.String())
		}

		discounts = append(discounts, out)
	}

	return discounts
}

// convertChargeToAPI dispatches on charge type and maps to the API union
// type. Expanded entities are carried by the CustomerCharge; expands only
// gates the emission of realization totals.
func convertChargeToAPI(charge billingcharges.CustomerCharge, expands meta.Expands) (apiv3models.BillingCharge, error) {
	var out apiv3models.BillingCharge

	switch charge.Type() {
	case meta.ChargeTypeFlatFee:
		apiFF, err := convertFlatFeeChargeToAPI(charge, expands)
		if err != nil {
			return out, err
		}

		if err := out.FromBillingChargeFlatFee(apiFF); err != nil {
			return out, fmt.Errorf("setting flat fee charge union: %w", err)
		}

	case meta.ChargeTypeUsageBased:
		apiUB, err := convertUsageBasedChargeToAPI(charge, expands)
		if err != nil {
			return out, err
		}

		if err := out.FromBillingChargeUsageBased(apiUB); err != nil {
			return out, fmt.Errorf("setting usage based charge union: %w", err)
		}

	case meta.ChargeTypeCreditPurchase:
		// Credit purchases are excluded at the query level (ChargeTypes filter) and
		// should never reach this path. Return an error as a defensive measure.
		return out, fmt.Errorf("credit purchase charges are not supported in the charges API")

	default:
		return out, fmt.Errorf("unsupported charge type: %s", charge.Type())
	}

	return out, nil
}

// convertUsageBasedChargeTotals aggregates booked totals from persisted realization runs.
func convertUsageBasedChargeTotals(charge usagebased.ChargeAccessor) apiv3models.BillingChargeTotals {
	out := apiv3models.BillingChargeTotals{
		Booked: ToAPIBillingTotals(charge.GetRealizationBases().Sum()),
	}

	if realtimeUsage := charge.GetExpands().RealtimeUsage; realtimeUsage != nil {
		out.Realtime = lo.ToPtr(ToAPIBillingTotals(*realtimeUsage))
	}

	return out
}

// ToAPIBillingTotals maps a domain totals.Totals to the API BillingTotals type.
// Shared with the invoice handlers through billingcommon; the alias keeps the
// exported surface and in-package call sites unchanged.
var ToAPIBillingTotals = billingcommon.ToAPIBillingTotals

type apiUsageBasedRatingConfiguration struct {
	Price       apiv3models.BillingPriceUsageBased
	Commitments *apiv3models.BillingSpendCommitments
	UnitConfig  *apiv3models.BillingUnitConfig
}

// toAPIBillingUsageBasedRatingConfiguration maps the complete rating snapshot.
// Stored unit config takes precedence; legacy dynamic and package prices
// synthesize the same v3 unit-price representation used by plans and
// subscriptions. Commitments remain attached to the projected price semantics.
func toAPIBillingUsageBasedRatingConfiguration(intent usagebased.IntentMutableFields) (apiUsageBasedRatingConfiguration, error) {
	price, err := plans.ToAPIBillingPriceUsageBased(&intent.Price)
	if err != nil {
		return apiUsageBasedRatingConfiguration{}, fmt.Errorf("converting price: %w", err)
	}

	result := apiUsageBasedRatingConfiguration{
		Price:       price,
		Commitments: plans.ToAPIBillingSpendCommitments(intent.Price.GetCommitments()),
	}

	if intent.UnitConfig != nil {
		result.UnitConfig = lo.ToPtr(plans.ToAPIBillingUnitConfig(*intent.UnitConfig))

		return result, nil
	}

	legacyUnitConfig, err := plans.ToAPIBillingUnitConfigFromLegacyPrice(&intent.Price)
	if err != nil {
		return apiUsageBasedRatingConfiguration{}, fmt.Errorf("converting unit config: %w", err)
	}

	result.UnitConfig = legacyUnitConfig

	return result, nil
}

// convertFlatFeeDiscounts maps the optional percentage discount to the anonymous API struct.
func convertFlatFeeDiscounts(pd *billing.PercentageDiscount) *apiv3models.BillingChargeFlatFeeDiscounts {
	if pd == nil {
		return nil
	}

	pct := float32(pd.Percentage.InexactFloat64())

	return &apiv3models.BillingChargeFlatFeeDiscounts{Percentage: &pct}
}

// convertUsageBasedDiscounts maps usage-based discounts to the API type.
func convertUsageBasedDiscounts(d billing.Discounts) *apiv3models.BillingRateCardDiscounts {
	if d.Percentage == nil && d.Usage == nil {
		return nil
	}

	result := &apiv3models.BillingRateCardDiscounts{}
	if d.Percentage != nil {
		pct := float32(d.Percentage.Percentage.InexactFloat64())
		result.Percentage = &pct
	}

	if d.Usage != nil {
		s := d.Usage.Quantity.String()
		result.Usage = &s
	}

	return result
}

// ConvertUsageBasedStatusToAPI maps usage-based substates to their top-level API status.
// For example, "active.final_realization.started" maps to "active".
func ConvertUsageBasedStatusToAPI(status usagebased.Status) (*apiv3models.BillingChargeStatus, error) {
	s, err := status.ToMetaChargeStatus()
	if err != nil {
		return nil, fmt.Errorf("converting usage-based status to charge status: %w", err)
	}

	return lo.ToPtr(apiv3models.BillingChargeStatus(s)), nil
}

// ConvertClosedPeriodToAPI maps a domain ClosedPeriod to the API type.
var ConvertClosedPeriodToAPI = billingcommon.ConvertClosedPeriodToAPI

// ConvertDecimalToCurrencyAmount wraps a decimal amount and currency in a CurrencyAmount.
func ConvertDecimalToCurrencyAmount(d alpacadecimal.Decimal, currency currencyx.Code) apiv3models.BillingCurrencyAmount {
	return apiv3models.BillingCurrencyAmount{Amount: d.String(), Currency: apiv3models.BillingCurrencyCode(currency)}
}

func convertCustomerIDToReference(id string) (apiv3models.CustomerOrReference, error) {
	var customer apiv3models.CustomerOrReference
	if err := customer.FromCustomerReference(apiv3models.CustomerReference{Id: id}); err != nil {
		return customer, fmt.Errorf("converting customer reference: %w", err)
	}

	return customer, nil
}

// ConvertProRatingConfigToAPI maps a ProRatingConfig to the API proration configuration.
func ConvertProRatingConfigToAPI(c productcatalog.ProRatingConfig) apiv3models.BillingRateCardProrationConfiguration {
	if !c.Enabled {
		return apiv3models.BillingRateCardProrationConfiguration{
			Mode: apiv3models.BillingRateCardProrationModeNoProration,
		}
	}

	return apiv3models.BillingRateCardProrationConfiguration{
		Mode: apiv3models.BillingRateCardProrationMode(c.Mode),
	}
}

// ConvertSubscriptionRefToAPI maps a SubscriptionReference to the API type.
var ConvertSubscriptionRefToAPI = billingcommon.ConvertSubscriptionRefToAPI

// LifecycleControllerOption configures lifecycle controller conversion.
type LifecycleControllerOption = billingcommon.LifecycleControllerOption

// WithManualOverride marks the API lifecycle controller manual when a charge
// override exists even if the base intent remains subscription-owned for sync.
var WithManualOverride = billingcommon.WithManualOverride

// ConvertLifecycleControllerToAPI maps the internal lifecycle owner to the public
// lifecycle controller.
var ConvertLifecycleControllerToAPI = billingcommon.ConvertLifecycleControllerToAPI

// convertTaxCodeConfigToAPI maps a TaxCodeConfig (Behavior + TaxCodeID) to the API type.
func convertTaxCodeConfigToAPI(cfg productcatalog.TaxCodeConfig) *apiv3models.BillingTaxConfig {
	if lo.IsEmpty(cfg) {
		return nil
	}

	out := &apiv3models.BillingTaxConfig{
		Behavior: (*apiv3models.BillingTaxBehavior)(cfg.Behavior),
	}

	if cfg.TaxCodeID != "" {
		out.TaxCode = &apiv3models.TaxCodeReference{Id: cfg.TaxCodeID}
		out.TaxCodeId = lo.ToPtr(cfg.TaxCodeID)
	}

	return out
}

// convertAPIChargesExpand maps an API expand token to its service-side
// equivalent. The API's `realization.detailed_lines` maps onto the existing
// detailed-lines expand, which the adapters resolve while loading runs.
func convertAPIChargesExpand(e apiv3models.BillingChargesExpand) (meta.Expand, error) {
	switch e {
	case apiv3models.BillingChargesExpandRealTimeUsage:
		return meta.ExpandRealtimeUsage, nil
	case apiv3models.BillingChargesExpandCustomer:
		return meta.ExpandCustomer, nil
	case apiv3models.BillingChargesExpandFeature:
		return meta.ExpandFeature, nil
	case apiv3models.BillingChargesExpandSubscription:
		return meta.ExpandSubscription, nil
	case apiv3models.BillingChargesExpandRealizationInvoice:
		return meta.ExpandRealizationInvoice, nil
	case apiv3models.BillingChargesExpandRealizationTotals:
		return meta.ExpandRealizationTotals, nil
	case apiv3models.BillingChargesExpandRealizationDetailedLines:
		return meta.ExpandDetailedLines, nil
	default:
		return "", fmt.Errorf("unsupported expand: %s", e)
	}
}

func fromAPIChargesExpands(ctx context.Context, expand *[]apiv3models.BillingChargesExpand) (meta.Expands, error) {
	if expand == nil {
		return meta.ExpandNone, nil
	}

	expands, err := lo.MapErr(*expand, slicesx.WrapMapFn(convertAPIChargesExpand))
	if err != nil {
		return nil, newInvalidQueryParamError(ctx, "expand", err)
	}

	return meta.ExpandNone.With(expands...), nil
}

// billingTaxConfigFromAPIResult is a v3 charge tax config read without lookups.
type billingTaxConfigFromAPIResult struct {
	// TaxConfig holds the Tax Code reference the charge stores and the tax behavior.
	TaxConfig productcatalog.TaxCodeConfig
	// StripeCode is the deprecated stripe.code that still has to be resolved to a Tax Code. It is
	// empty when tax_code (or the deprecated tax_code_id) is set, because the ID wins, and when
	// no Stripe code was sent.
	StripeCode string
}

// fromAPIBillingTaxConfig reads a v3 charge tax config without lookups.
//
// stripe.code is format-checked even when the ID wins: the API always rejected malformed codes.
func fromAPIBillingTaxConfig(in *apiv3models.BillingTaxConfig) (billingTaxConfigFromAPIResult, error) {
	if in == nil {
		return billingTaxConfigFromAPIResult{}, nil
	}

	stripeCode := lo.FromPtr(in.Stripe).Code
	if err := (&productcatalog.StripeTaxConfig{Code: stripeCode}).Validate(); err != nil {
		return billingTaxConfigFromAPIResult{}, models.ErrorWithFieldPrefix(
			models.NewFieldSelectorGroup(models.NewFieldSelector("stripe"), models.NewFieldSelector("code")),
			err,
		)
	}

	out := productcatalog.TaxCodeConfig{
		Behavior: (*productcatalog.TaxBehavior)(in.Behavior),
	}

	switch {
	case in.TaxCode != nil:
		out.TaxCodeID = in.TaxCode.Id
	case in.TaxCodeId != nil:
		out.TaxCodeID = *in.TaxCodeId
	}

	// An explicit empty ID was always rejected; don't let it fall through to the Stripe code.
	if (in.TaxCode != nil || in.TaxCodeId != nil) && out.TaxCodeID == "" {
		return billingTaxConfigFromAPIResult{}, models.NewGenericValidationError(errors.New("tax code id must not be empty"))
	}

	if out.TaxCodeID != "" {
		stripeCode = ""
	}

	return billingTaxConfigFromAPIResult{TaxConfig: out, StripeCode: stripeCode}, nil
}

func fromAPICreateChargeFlatFeeRequest(namespace, customerID string, flatFee apiv3models.CreateChargeFlatFeeRequest) (billingcharges.CreateCustomerChargeInput, error) {
	var zero billingcharges.CreateCustomerChargeInput

	if flatFee.AmountBeforeProration.Currency != flatFee.Currency {
		return zero, models.NewGenericValidationError(errors.New("currency mismatch, amount_before_proration.currency should match currency field"))
	}

	amountBeforeProration, err := alpacadecimal.NewFromString(flatFee.AmountBeforeProration.Amount)
	if err != nil {
		return zero, models.NewGenericValidationError(errors.New("invalid amount_before_proration.amount, must be a valid decimal string"))
	}

	var metadata models.Metadata
	if flatFee.Labels != nil {
		metadata = models.Metadata(*flatFee.Labels)
	}

	var percentageDiscount *productcatalog.PercentageDiscount
	if flatFee.Discounts != nil && flatFee.Discounts.Percentage != nil {
		percentageDiscount = &productcatalog.PercentageDiscount{
			Percentage: models.NewPercentage(float64(lo.FromPtr(flatFee.Discounts.Percentage))),
		}
	}

	billingDiscount := billing.PercentageDiscountFromProductCatalog(percentageDiscount)

	var proRating productcatalog.ProRatingConfig
	if flatFee.ProrationConfiguration.Mode == apiv3models.BillingRateCardProrationModeProratePrices {
		proRating = productcatalog.ProRatingConfig{
			Enabled: true,
			Mode:    productcatalog.ProRatingModeProratePrices,
		}
	} else {
		proRating = productcatalog.ProRatingConfig{
			Enabled: false,
		}
	}

	var featureID *string
	if flatFee.Feature != nil {
		featureID = lo.ToPtr(flatFee.Feature.Id)
	}

	costBasis, err := billingcommon.FromAPIChargeCostBasis(flatFee.CostBasis)
	if err != nil {
		return zero, err
	}

	return billingcharges.CreateCustomerChargeInput{
		Namespace:         namespace,
		CustomerID:        customerID,
		CurrencyCode:      currencyx.Code(flatFee.Currency),
		CostBasis:         costBasis,
		UniqueReferenceID: flatFee.UniqueReferenceId,
		FlatFee: &billingcharges.CreateCustomerChargeFlatFeeInput{
			IntentMutableFields: flatfee.IntentMutableFields{
				IntentMutableFields: meta.IntentMutableFields{
					Name:              flatFee.Name,
					Description:       flatFee.Description,
					Metadata:          metadata,
					ServicePeriod:     timeutil.ClosedPeriod(flatFee.ServicePeriod),
					FullServicePeriod: timeutil.ClosedPeriod(lo.FromPtrOr(flatFee.FullServicePeriod, flatFee.ServicePeriod)),
					BillingPeriod:     timeutil.ClosedPeriod(lo.FromPtrOr(flatFee.BillingPeriod, flatFee.ServicePeriod)),
				},
				InvoiceAt:             flatFee.InvoiceAt,
				PaymentTerm:           productcatalog.PaymentTermType(flatFee.PaymentTerm),
				PercentageDiscounts:   billingDiscount,
				ProRating:             proRating,
				AmountBeforeProration: amountBeforeProration,
			},
			FeatureID:      featureID,
			SettlementMode: productcatalog.SettlementMode(flatFee.SettlementMode),
		},
	}, nil
}

func fromAPICreateChargeUsageBasedRequest(namespace, customerID string, usageBasedFee apiv3models.CreateChargeUsageBasedRequest) (billingcharges.CreateCustomerChargeInput, error) {
	var zero billingcharges.CreateCustomerChargeInput

	var metadata models.Metadata
	if usageBasedFee.Labels != nil {
		metadata = models.Metadata(*usageBasedFee.Labels)
	}

	var discounts productcatalog.Discounts
	if usageBasedFee.Discounts != nil {
		if usageBasedFee.Discounts.Percentage != nil {
			discounts.Percentage = &productcatalog.PercentageDiscount{
				Percentage: models.NewPercentage(float64(lo.FromPtr(usageBasedFee.Discounts.Percentage))),
			}
		}

		if usageBasedFee.Discounts.Usage != nil {
			quantity, err := alpacadecimal.NewFromString(lo.FromPtr(usageBasedFee.Discounts.Usage))
			if err != nil {
				return zero, fmt.Errorf("invalid usage discount quantity: %w", err)
			}

			discounts.Usage = &productcatalog.UsageDiscount{
				Quantity: quantity,
			}
		}
	}

	billingDiscounts := billing.DiscountsFromProductCatalog(discounts)

	price, err := plans.FromAPIBillingPriceUsageBased(usageBasedFee.Price, usageBasedFee.Commitments)
	if err != nil {
		return zero, fmt.Errorf("invalid price: %w", err)
	}

	var unitConfig *productcatalog.UnitConfig
	if usageBasedFee.UnitConfig != nil {
		unitConfig, err = plans.FromAPIBillingUnitConfig(*usageBasedFee.UnitConfig)
		if err != nil {
			return zero, fmt.Errorf("invalid unit config: %w", err)
		}
	}

	costBasis, err := billingcommon.FromAPIChargeCostBasis(usageBasedFee.CostBasis)
	if err != nil {
		return zero, err
	}

	return billingcharges.CreateCustomerChargeInput{
		Namespace:         namespace,
		CustomerID:        customerID,
		CurrencyCode:      currencyx.Code(usageBasedFee.Currency),
		CostBasis:         costBasis,
		UniqueReferenceID: usageBasedFee.UniqueReferenceId,
		UsageBased: &billingcharges.CreateCustomerChargeUsageBasedInput{
			IntentMutableFields: usagebased.IntentMutableFields{
				IntentMutableFields: meta.IntentMutableFields{
					Name:              usageBasedFee.Name,
					Description:       usageBasedFee.Description,
					Metadata:          metadata,
					ServicePeriod:     timeutil.ClosedPeriod(usageBasedFee.ServicePeriod),
					FullServicePeriod: timeutil.ClosedPeriod(lo.FromPtrOr(usageBasedFee.FullServicePeriod, usageBasedFee.ServicePeriod)),
					BillingPeriod:     timeutil.ClosedPeriod(lo.FromPtrOr(usageBasedFee.BillingPeriod, usageBasedFee.ServicePeriod)),
				},
				InvoiceAt:  usageBasedFee.InvoiceAt,
				Price:      *price,
				Discounts:  billingDiscounts,
				UnitConfig: unitConfig,
			},
			FeatureID:      usageBasedFee.Feature.Id,
			SettlementMode: productcatalog.SettlementMode(usageBasedFee.SettlementMode),
		},
	}, nil
}

// maxListChargesPageSize bounds a single page: every listed charge loads its
// full run history, and expands add per-row live rating and full invoice
// hydration on top.
const maxListChargesPageSize = 1000

func fromAPIListChargesParams(ctx context.Context, namespace string, pageQuery *apiv3models.PagePaginationQuery, sortQuery *apiv3models.SortQuery, expand *[]apiv3models.BillingChargesExpand) (billingcharges.ListCustomerChargesInput, error) {
	page := pagination.NewPage(1, 20)
	if pageQuery != nil {
		page = pagination.NewPage(
			lo.FromPtrOr(pageQuery.Number, 1),
			lo.FromPtrOr(pageQuery.Size, 20),
		)
	}

	if err := page.Validate(); err != nil {
		return billingcharges.ListCustomerChargesInput{}, newInvalidQueryParamError(ctx, "page", err)
	}

	if page.PageSize > maxListChargesPageSize {
		return billingcharges.ListCustomerChargesInput{}, newInvalidQueryParamError(ctx, "page[size]",
			fmt.Errorf("page size must not exceed %d", maxListChargesPageSize))
	}

	expands, err := fromAPIChargesExpands(ctx, expand)
	if err != nil {
		return billingcharges.ListCustomerChargesInput{}, err
	}

	req := billingcharges.ListCustomerChargesInput{
		ListChargesInput: billingcharges.ListChargesInput{
			Page:      page,
			Namespace: namespace,
			// Credit purchases are served by the credit grants API; exclude them here.
			ChargeTypes: []meta.ChargeType{meta.ChargeTypeFlatFee, meta.ChargeTypeUsageBased},
			Expands:     expands,
		},
	}

	if sortQuery != nil {
		sort, err := request.ParseSortBy(*sortQuery)
		if err != nil {
			return billingcharges.ListCustomerChargesInput{}, newInvalidQueryParamError(ctx, "sort", err)
		}

		orderBy, err := FromAPICustomerChargesSortField(ctx, sort.Field)
		if err != nil {
			return billingcharges.ListCustomerChargesInput{}, err
		}

		req.OrderBy = orderBy
		req.Order = sort.Order.ToSortxOrder()
	}

	return req, nil
}

func fromAPIListChargesParamsFilter(ctx context.Context, f *apiv3models.ListChargesParamsFilter, req *billingcharges.ListCustomerChargesInput) error {
	customerID, err := filters.FromAPIFilterULID(f.CustomerId)
	if err != nil {
		return newInvalidQueryParamError(ctx, "filter[customer_id]", err)
	}

	req.CustomerID = customerID

	subscriptionID, err := filters.FromAPIFilterULID(f.SubscriptionId)
	if err != nil {
		return newInvalidQueryParamError(ctx, "filter[subscription_id]", err)
	}

	req.SubscriptionID = subscriptionID

	status, err := filters.FromAPIFilterStringExact(f.Status)
	if err != nil {
		return newInvalidQueryParamError(ctx, "filter[status]", err)
	}

	req.Status = status

	// The search adapter hides deleted charges unless the request opts in,
	// so a status filter positively selecting "deleted" (eq/oeq) must lift
	// that guard; neq never unhides them.
	if f.Status != nil {
		// FIXME: we should create a general solution for this
		operands := append(slices.Clone(f.Status.Oeq), lo.Compact([]string{lo.FromPtr(f.Status.Eq), lo.FromPtr(f.Status.Neq)})...)
		for _, operand := range operands {
			if err := meta.ChargeStatus(operand).Validate(); err != nil {
				return newInvalidQueryParamError(ctx, "filter[status]", err)
			}
		}

		deleted := string(meta.ChargeStatusDeleted)
		req.IncludeDeleted = lo.FromPtr(f.Status.Eq) == deleted || lo.Contains(f.Status.Oeq, deleted)
	}

	featureID, err := filters.FromAPIFilterULID(f.FeatureId)
	if err != nil {
		return newInvalidQueryParamError(ctx, "filter[feature_id]", err)
	}

	req.FeatureID = featureID

	featureKey, err := filters.FromAPIFilterStringExact(f.FeatureKey)
	if err != nil {
		return newInvalidQueryParamError(ctx, "filter[feature_key]", err)
	}

	req.FeatureKey = featureKey

	servicePeriodFrom, err := filters.FromAPIFilterDateTime(f.ServicePeriodFrom)
	if err != nil {
		return newInvalidQueryParamError(ctx, "filter[service_period_from]", err)
	}

	req.ServicePeriodFrom = servicePeriodFrom

	servicePeriodTo, err := filters.FromAPIFilterDateTime(f.ServicePeriodTo)
	if err != nil {
		return newInvalidQueryParamError(ctx, "filter[service_period_to]", err)
	}

	req.ServicePeriodTo = servicePeriodTo

	return nil
}

func newInvalidQueryParamError(ctx context.Context, field string, err error) error {
	return apierrors.NewBadRequestError(ctx, err, apierrors.InvalidParameters{
		{
			Field:  field,
			Reason: err.Error(),
			Source: apierrors.InvalidParamSourceQuery,
		},
	})
}

func toAPIListChargesResponse(result billingcharges.ListCustomerChargesResult, page pagination.Page) (ListChargesResponse, error) {
	charges, err := slicesx.MapWithErr(result.Charges.Items, func(charge billingcharges.CustomerCharge) (apiv3models.BillingCharge, error) {
		return convertChargeToAPI(charge, result.Expands)
	})
	if err != nil {
		return ListChargesResponse{}, fmt.Errorf("converting charge: %w", err)
	}

	return response.NewPagePaginationResponse(charges, response.PageMetaPage{
		Size:   page.PageSize,
		Number: page.PageNumber,
		Total:  lo.ToPtr(result.Charges.TotalCount),
	}), nil
}
