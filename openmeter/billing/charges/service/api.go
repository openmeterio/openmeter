package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/subscription"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
)

func (s *service) CreateCustomerCharge(ctx context.Context, input charges.CreateCustomerChargeInput) (charges.CustomerCharge, error) {
	if err := input.Validate(); err != nil {
		return charges.CustomerCharge{}, err
	}

	if err := s.validateNamespaceLockdown(input.Namespace); err != nil {
		return charges.CustomerCharge{}, err
	}

	currency, err := s.currencyResolver.ResolveCurrency(ctx, input.Namespace, currencies.CurrencyRef{
		Code: input.CurrencyCode,
	})
	if err != nil {
		return charges.CustomerCharge{}, fmt.Errorf("resolving currency: %w", err)
	}

	intent := meta.Intent{
		ManagedBy:         billing.ManuallyManagedLine,
		CustomerID:        input.CustomerID,
		Currency:          *currency,
		TaxConfig:         input.TaxConfig.Clone(),
		UniqueReferenceID: input.UniqueReferenceID,
	}

	var chargeIntent charges.ChargeIntent
	switch {
	case input.FlatFee != nil:
		chargeIntent = charges.NewChargeIntent(flatfee.Intent{
			Intent:              intent,
			IntentMutableFields: input.FlatFee.IntentMutableFields,
			FeatureID:           input.FlatFee.FeatureID,
			SettlementMode:      input.FlatFee.SettlementMode,
			CostBasis:           input.CostBasis,
		})
	case input.UsageBased != nil:
		chargeIntent = charges.NewChargeIntent(usagebased.Intent{
			Intent:              intent,
			IntentMutableFields: input.UsageBased.IntentMutableFields,
			FeatureID:           input.UsageBased.FeatureID,
			SettlementMode:      input.UsageBased.SettlementMode,
			CostBasis:           input.CostBasis,
		})
	}

	created, err := s.Create(ctx, charges.CreateInput{
		Namespace: input.Namespace,
		Intents:   charges.NewCreateChargeIntents(chargeIntent),

		// The caller sent this tax config, so a deleted Tax Code ID is rejected.
		ChangeSource: billing.ChangeSourceAPIRequest,
	})
	if err != nil {
		return charges.CustomerCharge{}, err
	}

	if len(created) != 1 {
		return charges.CustomerCharge{}, fmt.Errorf("expected one created charge, got %d", len(created))
	}

	// The API response includes the realization view (the whole service period
	// is outstanding on a fresh charge), so it is built here just like on the
	// list path. No expands apply on the create path.
	return s.buildCustomerCharge(ctx, created[0], customerChargeEntities{}, meta.ExpandNone)
}

func (s *service) DeleteCustomerCharge(ctx context.Context, input charges.DeleteCustomerChargeInput) error {
	if err := input.Validate(); err != nil {
		return err
	}

	if err := s.validateNamespaceLockdown(input.Namespace); err != nil {
		return err
	}

	policy, err := resolveDeletePolicy(input.PaymentAdjustment)
	if err != nil {
		return err
	}

	patch, err := meta.NewPatchDelete(meta.NewPatchDeleteInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
		Policy:       policy,
	})
	if err != nil {
		return fmt.Errorf("creating charge delete patch: %w", err)
	}

	return s.ApplyPatches(ctx, charges.ApplyPatchesInput{
		CustomerID: customer.CustomerID{
			Namespace: input.Namespace,
			ID:        input.CustomerID,
		},
		PatchesByChargeID: map[string]charges.Patch{
			input.ChargeID: patch,
		},
	})
}

func resolveDeletePolicy(adjustment charges.PaymentAdjustment) (meta.PatchDeletePolicy, error) {
	switch adjustment {
	case charges.PaymentAdjustmentNone:
		return meta.PatchDeletePolicy{
			CreditRefundPolicy:  meta.CreditRefundPolicyIgnore,
			InvoiceRefundPolicy: meta.InvoiceRefundPolicyIgnore,
		}, nil
	default:
		return meta.PatchDeletePolicy{}, fmt.Errorf("unsupported payment adjustment: %s", adjustment)
	}
}

func (s *service) SetCustomerChargeOverride(ctx context.Context, input charges.SetCustomerChargeOverrideInput) (charges.Charge, error) {
	if err := input.Validate(); err != nil {
		return charges.Charge{}, err
	}

	if err := s.validateNamespaceLockdown(input.Namespace); err != nil {
		return charges.Charge{}, err
	}

	chargeID := meta.ChargeID{
		Namespace: input.Namespace,
		ID:        input.ChargeID,
	}

	existing, err := s.GetByID(ctx, charges.GetByIDInput{ChargeID: chargeID})
	if err != nil {
		return charges.Charge{}, err
	}

	customerID, err := existing.GetCustomerID()
	if err != nil {
		return charges.Charge{}, fmt.Errorf("getting charge customer: %w", err)
	}

	if customerID.ID != input.CustomerID {
		return charges.Charge{}, models.NewGenericNotFoundError(errors.New("charge not found"))
	}

	var patch charges.Patch
	switch existing.Type() {
	case meta.ChargeTypeFlatFee:
		if input.FlatFee == nil {
			return charges.Charge{}, models.NewGenericValidationError(fmt.Errorf("flat fee override fields are required for flat fee charge %s", input.ChargeID))
		}

		patch, err = meta.NewPatchSetOverride(flatfee.NewPatchSetOverrideInput{
			ChangeSource:        billing.ChangeSourceAPIRequest,
			IntentMutableFields: *input.FlatFee,
		})
	case meta.ChargeTypeUsageBased:
		if input.UsageBased == nil {
			return charges.Charge{}, models.NewGenericValidationError(fmt.Errorf("usage based override fields are required for usage based charge %s", input.ChargeID))
		}

		patch, err = meta.NewPatchSetOverride(usagebased.NewPatchSetOverrideInput{
			ChangeSource:        billing.ChangeSourceAPIRequest,
			IntentMutableFields: *input.UsageBased,
		})
	case meta.ChargeTypeCreditPurchase:
		return charges.Charge{}, models.NewGenericValidationError(errors.New("setting overrides for credit purchase charges is not supported"))
	default:
		return charges.Charge{}, fmt.Errorf("unsupported charge type: %s", existing.Type())
	}

	if err != nil {
		return charges.Charge{}, fmt.Errorf("creating charge override patch: %w", err)
	}

	if err := s.ApplyPatches(ctx, charges.ApplyPatchesInput{
		CustomerID: customerID,
		PatchesByChargeID: map[string]charges.Patch{
			input.ChargeID: patch,
		},
	}); err != nil {
		return charges.Charge{}, err
	}

	return s.GetByID(ctx, charges.GetByIDInput{ChargeID: chargeID})
}

func (s *service) ClearCustomerChargeOverride(ctx context.Context, input charges.ClearCustomerChargeOverrideInput) (charges.Charge, error) {
	if err := input.Validate(); err != nil {
		return charges.Charge{}, err
	}

	if err := s.validateNamespaceLockdown(input.Namespace); err != nil {
		return charges.Charge{}, err
	}

	chargeID := meta.ChargeID{
		Namespace: input.Namespace,
		ID:        input.ChargeID,
	}

	existing, err := s.GetByID(ctx, charges.GetByIDInput{ChargeID: chargeID})
	if err != nil {
		return charges.Charge{}, err
	}

	customerID, err := existing.GetCustomerID()
	if err != nil {
		return charges.Charge{}, fmt.Errorf("getting charge customer: %w", err)
	}

	if customerID.ID != input.CustomerID {
		return charges.Charge{}, models.NewGenericNotFoundError(errors.New("charge not found"))
	}

	switch existing.Type() {
	case meta.ChargeTypeFlatFee, meta.ChargeTypeUsageBased:
	case meta.ChargeTypeCreditPurchase:
		return charges.Charge{}, models.NewGenericValidationError(errors.New("clearing overrides for credit purchase charges is not supported"))
	default:
		return charges.Charge{}, fmt.Errorf("unsupported charge type: %s", existing.Type())
	}

	patch, err := meta.NewPatchClearOverride(meta.NewPatchClearOverrideInput{
		ChangeSource: billing.ChangeSourceAPIRequest,
	})
	if err != nil {
		return charges.Charge{}, fmt.Errorf("creating charge clear override patch: %w", err)
	}

	if err := s.ApplyPatches(ctx, charges.ApplyPatchesInput{
		CustomerID: customerID,
		PatchesByChargeID: map[string]charges.Patch{
			input.ChargeID: patch,
		},
	}); err != nil {
		return charges.Charge{}, err
	}

	return s.GetByID(ctx, charges.GetByIDInput{ChargeID: chargeID})
}

func (s *service) GetCustomerCharge(ctx context.Context, input charges.GetByIDInput) (charges.CustomerCharge, error) {
	input.Expands = withCustomerChargeRealizations(input.Expands)
	charge, err := s.GetByID(ctx, input)
	if err != nil {
		return charges.CustomerCharge{}, err
	}

	switch charge.Type() {
	case meta.ChargeTypeFlatFee, meta.ChargeTypeUsageBased:
	default:
		return charges.CustomerCharge{}, charges.NewChargeNotFoundError(input.ChargeID.Namespace, input.ChargeID.ID)
	}

	refs, err := collectCustomerChargeReferences(charges.Charges{charge})
	if err != nil {
		return charges.CustomerCharge{}, err
	}

	entities, err := s.loadCustomerChargeEntities(ctx, input.ChargeID.Namespace, refs, input.Expands)
	if err != nil {
		return charges.CustomerCharge{}, err
	}

	return s.buildCustomerCharge(ctx, charge, entities, input.Expands)
}

func (s *service) ListCustomerCharges(ctx context.Context, input charges.ListCustomerChargesInput) (charges.ListCustomerChargesResult, error) {
	if err := input.Validate(); err != nil {
		return charges.ListCustomerChargesResult{}, err
	}

	listInput := input.ListChargesInput
	listInput.Expands = withCustomerChargeRealizations(listInput.Expands)

	listed, err := s.ListCharges(ctx, listInput)
	if err != nil {
		return charges.ListCustomerChargesResult{}, err
	}

	refs, err := collectCustomerChargeReferences(listed.Items)
	if err != nil {
		return charges.ListCustomerChargesResult{}, err
	}

	entities, err := s.loadCustomerChargeEntities(ctx, input.Namespace, refs, listInput.Expands)
	if err != nil {
		return charges.ListCustomerChargesResult{}, err
	}

	customerCharges, err := lo.MapErr(listed.Items, func(charge charges.Charge, _ int) (charges.CustomerCharge, error) {
		return s.buildCustomerCharge(ctx, charge, entities, listInput.Expands)
	})
	if err != nil {
		return charges.ListCustomerChargesResult{}, err
	}

	return charges.ListCustomerChargesResult{
		Charges: pagination.Result[charges.CustomerCharge]{
			Page:       listed.Page,
			TotalCount: listed.TotalCount,
			Items:      customerCharges,
		},
		Expands: listInput.Expands,
	}, nil
}

// Booked totals and the realization view depend on persisted runs. Load deleted
// runs as well so voided history is visible in the API.
func withCustomerChargeRealizations(expands meta.Expands) meta.Expands {
	return expands.With(meta.ExpandRealizations, meta.ExpandDeletedRealizations)
}

// buildCustomerCharge assembles the API-facing CustomerCharge from the
// domain charge, the entities loaded for the applied expands, and the
// resolved realization history of its type. Credit purchase charges only
// receive the customer.
func (s *service) buildCustomerCharge(ctx context.Context, charge charges.Charge, entities customerChargeEntities, expands meta.Expands) (charges.CustomerCharge, error) {
	out := charges.CustomerCharge{
		Charge: charge,
	}

	customerID, err := charge.GetCustomerID()
	if err != nil {
		return charges.CustomerCharge{}, fmt.Errorf("getting charge customer: %w", err)
	}

	if customer, ok := entities.customersByID[customerID.ID]; ok {
		out.Customer = lo.ToPtr(customer)
	}

	switch charge.Type() {
	case meta.ChargeTypeUsageBased:
		ub, err := charge.AsUsageBasedCharge()
		if err != nil {
			return charges.CustomerCharge{}, err
		}

		usageBased, err := ub.AsChargeAccessor()
		if err != nil {
			return charges.CustomerCharge{}, err
		}

		chargeID := usageBased.GetChargeID()

		resolved, err := resolveUsageBasedRealizations(ub, entities.invoiceLinesByID)
		if err != nil {
			return charges.CustomerCharge{}, fmt.Errorf("charge %s: resolving realizations: %w", chargeID.ID, err)
		}

		out.UsageBasedRealizations = resolved

		if entities.featureMeters != nil {
			featureMeter, err := entities.featureMeters.Get(billingfeaturemeter.WithoutMeters(usageBased))
			if err == nil {
				if usageBased.GetState().FeatureID == "" {
					// The feature ID is filled on a copy, so the loaded charge stays as it was read.
					withFeatureID, err := usageBased.AsCharge().AsMutableCharge()
					if err != nil {
						return charges.CustomerCharge{}, err
					}

					if _, err := withFeatureID.UpdateBase(func(base usagebased.ChargeBase) (usagebased.ChargeBase, error) {
						base.State.FeatureID = featureMeter.Feature.ID

						return base, nil
					}); err != nil {
						return charges.CustomerCharge{}, err
					}

					out.Charge = charges.NewCharge(withFeatureID.AsCharge())
				}

				if expands.Has(meta.ExpandFeature) {
					out.Feature = &featureMeter.Feature
				}
			} else {
				s.logger.WarnContext(ctx, "failed to resolve customer charge feature",
					slog.String("namespace", chargeID.Namespace),
					slog.String("charge_id", chargeID.ID),
					slog.String("error", err.Error()),
				)
			}
		}

		if sub := usageBased.GetIntent().GetSubscription(); sub != nil {
			if subEntity, ok := entities.subscriptionsByID[sub.SubscriptionID]; ok {
				out.Subscription = &subEntity
			}
		}
	case meta.ChargeTypeFlatFee:
		ff, err := charge.AsFlatFeeCharge()
		if err != nil {
			return charges.CustomerCharge{}, err
		}

		resolved, err := resolveFlatFeeRealizations(ff, entities.invoiceLinesByID)
		if err != nil {
			return charges.CustomerCharge{}, fmt.Errorf("charge %s: resolving realizations: %w", ff.ID, err)
		}

		out.FlatFeeRealizations = resolved

		if expands.Has(meta.ExpandFeature) && entities.featureMeters != nil && ff.GetFeatureMeterRef() != nil {
			featureMeter, err := entities.featureMeters.Get(billingfeaturemeter.WithoutMeters(ff))
			if err == nil {
				out.Feature = &featureMeter.Feature
			}
		}

		if sub := ff.Intent.GetSubscription(); sub != nil {
			if subEntity, ok := entities.subscriptionsByID[sub.SubscriptionID]; ok {
				out.Subscription = &subEntity
			}
		}
	}

	return out, nil
}

// customerChargeReferences collects the entity references a page of charges
// points at, so the facade bulk-loads each kind once.
type customerChargeReferences struct {
	customerIDs         []string
	featureReferences   []billingfeaturemeter.FeatureReferenceGetter
	hasMissingFeatureID bool
	subscriptionIDs     []string
	invoiceIDs          []string
}

func collectCustomerChargeReferences(items charges.Charges) (customerChargeReferences, error) {
	out := customerChargeReferences{}

	for _, item := range items {
		customerID, err := item.GetCustomerID()
		if err != nil {
			return customerChargeReferences{}, err
		}

		out.customerIDs = append(out.customerIDs, customerID.ID)

		if item.GetFeatureMeterRef() != nil {
			out.featureReferences = append(out.featureReferences, billingfeaturemeter.WithoutMeters(item))
		}

		switch item.Type() {
		case meta.ChargeTypeUsageBased:
			ub, err := item.AsUsageBasedCharge()
			if err != nil {
				return customerChargeReferences{}, err
			}

			usageBased, err := ub.AsChargeAccessor()
			if err != nil {
				return customerChargeReferences{}, err
			}

			if sub := usageBased.GetIntent().GetSubscription(); sub != nil {
				out.subscriptionIDs = append(out.subscriptionIDs, sub.SubscriptionID)
			}

			// When the charge is created with feature key only, we need to resolve the feature ID.
			if usageBased.GetState().FeatureID == "" {
				out.hasMissingFeatureID = true
			}

			// Only a credit-then-invoice charge has invoices.
			if ub.SettlementMode() == productcatalog.CreditThenInvoiceSettlementMode {
				creditThenInvoice, err := ub.AsCreditThenInvoice()
				if err != nil {
					return customerChargeReferences{}, err
				}

				for _, run := range creditThenInvoice.Realizations {
					if run.InvoiceID != nil {
						out.invoiceIDs = append(out.invoiceIDs, *run.InvoiceID)
					}
				}
			}
		case meta.ChargeTypeFlatFee:
			ff, err := item.AsFlatFeeCharge()
			if err != nil {
				return customerChargeReferences{}, err
			}

			if sub := ff.Intent.GetSubscription(); sub != nil {
				out.subscriptionIDs = append(out.subscriptionIDs, sub.SubscriptionID)
			}

			runs := ff.Realizations.PriorRuns
			if ff.Realizations.CurrentRun != nil {
				runs = append(slices.Clone(runs), *ff.Realizations.CurrentRun)
			}

			for _, run := range runs {
				if run.InvoiceID != nil {
					out.invoiceIDs = append(out.invoiceIDs, *run.InvoiceID)
				}
			}
		}
	}

	out.customerIDs = lo.Uniq(out.customerIDs)
	out.subscriptionIDs = lo.Uniq(out.subscriptionIDs)
	out.invoiceIDs = lo.Uniq(out.invoiceIDs)

	return out, nil
}

// customerChargeEntities holds the entities loaded for the applied expands;
// members of unapplied expands stay nil or empty.
type customerChargeEntities struct {
	customersByID     map[string]customer.Customer
	featureMeters     billingfeaturemeter.FeatureMeters
	subscriptionsByID map[string]subscription.Subscription
	invoiceLinesByID  map[string]billing.StandardInvoice
}

func (s *service) loadCustomerChargeEntities(ctx context.Context, namespace string, refs customerChargeReferences, expands meta.Expands) (customerChargeEntities, error) {
	entities := customerChargeEntities{}
	var err error

	if expands.Has(meta.ExpandCustomer) {
		entities.customersByID, err = s.listCustomerChargeCustomers(ctx, namespace, refs.customerIDs)
		if err != nil {
			return customerChargeEntities{}, fmt.Errorf("loading customers: %w", err)
		}
	}

	if expands.Has(meta.ExpandFeature) || refs.hasMissingFeatureID {
		entities.featureMeters, err = s.featureMeterResolver.Resolve(ctx, namespace, refs.featureReferences...)
		if err != nil {
			return customerChargeEntities{}, fmt.Errorf("loading features: %w", err)
		}
	}

	if expands.Has(meta.ExpandSubscription) {
		entities.subscriptionsByID, err = s.listCustomerChargeSubscriptions(ctx, namespace, refs.customerIDs, refs.subscriptionIDs)
		if err != nil {
			return customerChargeEntities{}, fmt.Errorf("loading subscriptions: %w", err)
		}
	}

	if expands.Has(meta.ExpandRealizationInvoice) {
		entities.invoiceLinesByID, err = s.listRealizationInvoiceLines(ctx, namespace, refs.customerIDs, refs.invoiceIDs)
		if err != nil {
			return customerChargeEntities{}, fmt.Errorf("loading realization invoices: %w", err)
		}
	}

	return entities, nil
}

// Loads through ListCustomers rather than GetCustomer: charges outlive their
// customer, and deleted customers must still expand. Missing customers are
// absent from the map so the API falls back to the id reference.
func (s *service) listCustomerChargeCustomers(ctx context.Context, namespace string, ids []string) (map[string]customer.Customer, error) {
	if len(ids) == 0 {
		return map[string]customer.Customer{}, nil
	}

	listed, err := s.customerService.ListCustomers(ctx, customer.ListCustomersInput{
		Namespace:      namespace,
		Page:           pagination.NewPage(1, len(ids)),
		IncludeDeleted: true,
		CustomerIDs:    ids,
	})
	if err != nil {
		return nil, fmt.Errorf("listing customers: %w", err)
	}

	return lo.SliceToMap(listed.Items, func(item customer.Customer) (string, customer.Customer) {
		return item.ID, item
	}), nil
}

// The customer filter is defense-in-depth: an integrity bug must not expose a
// subscription of a customer that is not on this page. customerIDs is never
// empty when ids is not: every charge has a customer.
func (s *service) listCustomerChargeSubscriptions(ctx context.Context, namespace string, customerIDs, ids []string) (map[string]subscription.Subscription, error) {
	out := make(map[string]subscription.Subscription, len(ids))
	if len(ids) == 0 {
		return out, nil
	}

	listed, err := s.subscriptionService.List(ctx, subscription.ListSubscriptionsInput{
		Namespaces:     []string{namespace},
		Page:           pagination.NewPage(1, len(ids)),
		IncludeDeleted: true,
		ID:             filter.NewULIDEq(ids...),
		CustomerID:     filter.NewULIDEq(customerIDs...),
	})
	if err != nil {
		return nil, fmt.Errorf("listing subscriptions: %w", err)
	}

	for _, item := range listed.Items {
		out[item.ID] = item
	}

	return out, nil
}

// listRealizationInvoiceLines loads the invoices referenced by realization
// runs and indexes their header (without lines) by the ID of each line they
// carry, since runs book to a specific line. Without the expand there are no
// stubs; converters fall back to the run's invoice ID. The customer filter is
// defense-in-depth against a corrupted run reference exposing an invoice of
// a customer that is not on this page.
func (s *service) listRealizationInvoiceLines(ctx context.Context, namespace string, customerIDs, ids []string) (map[string]billing.StandardInvoice, error) {
	out := make(map[string]billing.StandardInvoice)
	if len(ids) == 0 {
		return out, nil
	}

	listed, err := s.billingService.ListInvoices(ctx, billing.ListInvoicesInput{
		Namespace:      namespace,
		Page:           pagination.NewPage(1, len(ids)),
		IncludeDeleted: true,
		IDs:            ids,
		CustomerID:     filter.NewULIDEq(customerIDs...),
		Expand:         billing.InvoiceExpandAll,
	})
	if err != nil {
		return nil, fmt.Errorf("listing invoices: %w", err)
	}

	for _, item := range listed.Items {
		// Realization runs only ever book to standard invoices; anything else
		// carries no bookable lines, so it cannot satisfy a run reference.
		if item.Type() != billing.InvoiceTypeStandard {
			continue
		}

		std, err := item.AsStandardInvoice()
		if err != nil {
			return nil, fmt.Errorf("reading invoice: %w", err)
		}

		header := std
		header.Lines = billing.StandardInvoiceLines{}

		for _, line := range std.Lines.OrEmpty() {
			if line == nil {
				continue
			}

			out[line.ID] = header
		}
	}

	return out, nil
}
