package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/creditpurchase"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/taxcode"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/slicesx"
)

type chargesWithInvoiceNowActions struct {
	charges                          charges.Charges
	collectionAlignmentBypassedLines []invoicePendingLinesInput
	pendingLineResults               []*billing.CreatePendingInvoiceLinesResult
}

// applyDefaultTaxCodes snapshots the customer's billing-profile tax code before falling
// back to the organization invoicing default for flat-fee and usage-based intents.
// Explicit intent tax-code IDs take precedence. Credit purchases use the organization
// credit-grant default. Profile lookup failures abort creation so an unavailable
// profile cannot silently select another code.
func (s *service) applyDefaultTaxCodes(ctx context.Context, namespace string, intents charges.CreateChargeIntents) (charges.CreateChargeIntents, error) {
	getDefaultTaxCodes := sync.OnceValues(func() (taxcode.OrganizationDefaultTaxCodes, error) {
		return s.taxCodeService.GetOrganizationDefaultTaxCodes(ctx, taxcode.GetOrganizationDefaultTaxCodesInput{
			Namespace: namespace,
		})
	})

	profileTaxCodeIDs := make(map[string]*string)

	return slicesx.MapWithErr(intents, func(createIntent charges.CreateChargeIntent) (charges.CreateChargeIntent, error) {
		taxCodeID, err := createIntent.TaxCodeID()
		if err != nil {
			return charges.CreateChargeIntent{}, err
		}

		if taxCodeID != "" {
			return createIntent, nil
		}

		if createIntent.Type() != meta.ChargeTypeCreditPurchase {
			customerID, err := createIntent.GetCustomerID()
			if err != nil {
				return charges.CreateChargeIntent{}, err
			}

			profileTaxCodeID, cached := profileTaxCodeIDs[customerID]
			if !cached {
				customerOverride, err := s.billingService.GetCustomerBillingProfile(ctx, billing.GetCustomerBillingProfileInput{
					Customer: customer.CustomerID{
						Namespace: namespace,
						ID:        customerID,
					},
				})
				if err != nil {
					return charges.CreateChargeIntent{}, fmt.Errorf("getting customer billing profile: %w", err)
				}

				profileTaxCodeID = lo.EmptyableToPtr(customerOverride.EffectiveProfile.WorkflowConfig.Invoicing.DefaultTaxCodeID())

				profileTaxCodeIDs[customerID] = profileTaxCodeID
			}

			if profileTaxCodeID != nil {
				return createIntent.WithTaxCodeID(*profileTaxCodeID)
			}
		}

		defaultTaxCodes, err := getDefaultTaxCodes()
		if err != nil {
			return charges.CreateChargeIntent{}, err
		}

		// credit purchases use the credit-grant default; flat-fee and usage-based use the invoicing default
		defaultID := defaultTaxCodes.InvoicingTaxCodeID
		if createIntent.Type() == meta.ChargeTypeCreditPurchase {
			defaultID = defaultTaxCodes.CreditGrantTaxCodeID
		}

		return createIntent.WithTaxCodeID(defaultID)
	})
}

// validateTaxCodesExist verifies every distinct non-empty tax code referenced by the intents
// exists. Deleted Tax Codes pass: IDs from the request were already rejected by
// validateRequestTaxCodes, and inherited ones (stamped defaults, sync creates) may point at a
// code deleted since.
func (s *service) validateTaxCodesExist(ctx context.Context, namespace string, intents charges.CreateChargeIntents) error {
	// Keep the first-seen order so errors are reported in intent order.
	var taxCodeIDs []string
	seen := make(map[string]struct{}, len(intents))
	for _, createIntent := range intents {
		taxCodeID, err := createIntent.TaxCodeID()
		if err != nil {
			return err
		}

		if taxCodeID == "" {
			continue
		}

		if _, ok := seen[taxCodeID]; ok {
			continue
		}

		seen[taxCodeID] = struct{}{}
		taxCodeIDs = append(taxCodeIDs, taxCodeID)
	}

	if len(taxCodeIDs) == 0 {
		return nil
	}

	taxCodes, err := s.taxCodeResolver.BatchResolve(ctx, namespace, taxCodeIDs...)
	if err != nil {
		return fmt.Errorf("resolving tax codes: %w", err)
	}

	var errs []error
	for _, taxCodeID := range taxCodeIDs {
		if _, ok := taxCodes.Get(taxCodeID); ok {
			continue
		}

		errs = append(errs, models.NewGenericValidationError(
			models.NewValidationError("tax_code_not_found", fmt.Sprintf("referenced tax code %q does not exist", taxCodeID)).
				WithPathString("tax_config", "tax_code"),
		))
	}

	return errors.Join(errs...)
}

// validateRequestTaxCodes rejects Tax Code IDs the caller sent in this request when they
// reference a missing or deleted Tax Code. It runs before applyDefaultTaxCodes so stamped
// defaults, which may be deleted, are not checked. Each failing intent gets its own issue.
func (s *service) validateRequestTaxCodes(ctx context.Context, input charges.CreateInput) error {
	refs := make([]billing.RequestTaxCodeRef, 0, len(input.Intents))
	for idx, createIntent := range input.Intents {
		taxCodeID, err := createIntent.TaxCodeID()
		if err != nil {
			return err
		}

		if taxCodeID == "" {
			continue
		}

		fieldPath := "tax_config/tax_code"
		if input.RequestListFieldPath != "" {
			fieldPath = fmt.Sprintf("%s/%d/%s", input.RequestListFieldPath, idx, fieldPath)
		}

		refs = append(refs, billing.RequestTaxCodeRef{
			TaxCodeID: taxCodeID,
			FieldPath: fieldPath,
		})
	}

	if len(refs) == 0 {
		return nil
	}

	if err := billing.ValidateRequestTaxCodeIDs(ctx, billing.ValidateRequestTaxCodeIDsInput{
		Namespace:  input.Namespace,
		Resolver:   s.taxCodeResolver,
		References: refs,
	}); err != nil {
		return err
	}

	return nil
}

func (s *service) Create(ctx context.Context, input charges.CreateInput) (charges.Charges, error) {
	result, err := s.create(ctx, input)
	if err != nil {
		return nil, err
	}

	if result == nil {
		return nil, fmt.Errorf("result is nil")
	}

	// TODO: once we have proper state machine for credit purchases, we can remove this and make the
	// autoAdvanceCreatedCharges handle the invoice now actions.
	if len(result.collectionAlignmentBypassedLines) > 0 {
		if err := s.invokeInvoiceNowOnCreate(ctx, result.collectionAlignmentBypassedLines); err != nil {
			return nil, fmt.Errorf("invoking invoice now on create: %w", err)
		}
	}

	return s.autoAdvanceCreatedCharges(ctx, result.charges)
}

func (s *service) create(ctx context.Context, input charges.CreateInput) (*chargesWithInvoiceNowActions, error) {
	if input.Namespace == "" {
		return nil, fmt.Errorf("namespace is required")
	}

	if err := s.validateNamespaceLockdown(input.Namespace); err != nil {
		return nil, err
	}

	// Checked before the full Validate below: an unset source would silently skip the request
	// Tax Code check, and Validate only runs once defaults are applied.
	if err := input.ChangeSource.Validate(); err != nil {
		return nil, models.NewGenericValidationError(fmt.Errorf("change source: %w", err))
	}

	// Only API requests carry Tax Code IDs the caller sent.
	if input.ChangeSource == billing.ChangeSourceAPIRequest {
		if err := s.validateRequestTaxCodes(ctx, input); err != nil {
			return nil, err
		}
	}

	intentsWithDefaults, err := s.applyDefaultTaxCodes(ctx, input.Namespace, input.Intents)
	if err != nil {
		return nil, err
	}

	input.Intents = intentsWithDefaults

	if err := input.Validate(); err != nil {
		return nil, err
	}

	if err := s.validateTaxCodesExist(ctx, input.Namespace, input.Intents); err != nil {
		return nil, err
	}

	result, err := transaction.Run(ctx, s.adapter, func(ctx context.Context) (*chargesWithInvoiceNowActions, error) {
		intentsByType, err := input.Intents.AsChargeIntents().ByType()
		if err != nil {
			return nil, err
		}

		createdCharges := make([]charges.WithIndex[charges.Charge], 0, len(input.Intents))
		gatheringLinesToCreate := make([]gatheringLineWithCustomerID, 0, len(input.Intents))

		// Let's create all the flat fee charges in bulk and record any gathering lines to create
		flatFees, err := s.flatFeeService.Create(ctx, flatfee.CreateInput{
			Namespace: input.Namespace,
			Intents: lo.Map(intentsByType.FlatFee, func(intent charges.WithIndex[flatfee.Intent], _ int) flatfee.Intent {
				return intent.Value
			}),
		})
		if err != nil {
			return nil, err
		}

		createdCharges = append(
			createdCharges,
			lo.Map(flatFees, func(fee flatfee.ChargeWithGatheringLine, idx int) charges.WithIndex[charges.Charge] {
				return charges.WithIndex[charges.Charge]{
					Index: intentsByType.FlatFee[idx].Index,
					Value: charges.NewCharge(fee.Charge),
				}
			})...,
		)

		for _, fee := range flatFees {
			if fee.GatheringLineToCreate != nil {
				gatheringLinesToCreate = append(gatheringLinesToCreate, gatheringLineWithCustomerID{
					gatheringLine: *fee.GatheringLineToCreate,
					customerID:    fee.Charge.GetCustomerID(),
				})
			}
		}

		// Let's create all the usage based charges in bulk and record any gathering lines to create.
		usageBasedCharges, err := s.usageBasedService.Create(ctx, usagebased.CreateInput{
			Namespace: input.Namespace,
			Intents: lo.Map(intentsByType.UsageBased, func(intent charges.WithIndex[usagebased.Intent], _ int) usagebased.CreateIntent {
				return usagebased.CreateIntent{
					Intent:  intent.Value,
					Options: input.Intents[intent.Index].Options,
				}
			}),
		})
		if err != nil {
			return nil, err
		}

		createdCharges = append(
			createdCharges,
			lo.Map(usageBasedCharges, func(charge usagebased.ChargeWithGatheringLine, idx int) charges.WithIndex[charges.Charge] {
				return charges.WithIndex[charges.Charge]{
					Index: intentsByType.UsageBased[idx].Index,
					Value: charges.NewCharge(charge.Charge),
				}
			})...,
		)

		for idx, charge := range usageBasedCharges {
			if charge.GatheringLineToCreate != nil {
				usageBased, err := charge.Charge.AsChargeAccessor()
				if err != nil {
					return nil, err
				}

				createIntent := input.Intents[intentsByType.UsageBased[idx].Index]
				gatheringLinesToCreate = append(gatheringLinesToCreate, gatheringLineWithCustomerID{
					gatheringLine:                *charge.GatheringLineToCreate,
					customerID:                   usageBased.GetCustomerID(),
					bypassFeatureMeterValidation: createIntent.Options.BypassFeatureMeterValidation,
				})
			}
		}

		// Let's create all the credit purchase charges
		for _, intent := range intentsByType.CreditPurchase {
			result, err := s.creditPurchaseService.Create(ctx, creditpurchase.CreateInput{
				Namespace: input.Namespace,
				Intent:    intent.Value,
			})
			if err != nil {
				return nil, err
			}

			// For invoice settlement, prepare the gathering line (actual invoicing happens after TX commits)
			if result.GatheringLineToCreate != nil {
				bypassCollectionAlignment := false
				if !result.Charge.Intent.ServicePeriod.From.After(clock.Now()) {
					// Credit purchases are not standard invoices, so for now we bypass the collection
					// period here to make sure they are billed immediately once effective. Gathering
					// line collection will not behave the same way. If we get customer feedback, we can
					// later fine-tune this behavior.
					bypassCollectionAlignment = true
				}

				gatheringLinesToCreate = append(gatheringLinesToCreate, gatheringLineWithCustomerID{
					gatheringLine:             *result.GatheringLineToCreate,
					customerID:                result.Charge.GetCustomerID(),
					bypassCollectionAlignment: bypassCollectionAlignment,
				})
			}

			createdCharges = append(createdCharges, charges.WithIndex[charges.Charge]{
				Index: intent.Index,
				Value: charges.NewCharge(result.Charge),
			})
		}

		// Let's generate the gathering lines for the flat fees
		gatheringLineResult, err := s.createGatheringLines(ctx, gatheringLinesToCreate)
		if err != nil {
			return nil, err
		}

		// Let's map the created charges to the original intents
		result := make([]charges.Charge, len(input.Intents))
		for _, createdCharge := range createdCharges {
			result[createdCharge.Index] = createdCharge.Value
		}

		if err := s.recognizeCreatedCreditPurchaseEarnings(ctx, result); err != nil {
			return nil, err
		}

		if s.rteSourcePublisherWithMetrics != nil {
			owners := make([]customer.CustomerID, 0, len(result))
			for _, charge := range result {
				owner, err := charge.GetCustomerID()
				if err != nil {
					s.logger.WarnContext(ctx, "cannot identify customer for charge change notification", "error", err)
					continue
				}

				owners = append(owners, owner)
			}

			s.publishCustomerChargesChanged(ctx, owners)
		}

		return &chargesWithInvoiceNowActions{
			charges:                          result,
			collectionAlignmentBypassedLines: gatheringLineResult.collectionAlignmentBypassedLines,
			pendingLineResults:               gatheringLineResult.pendingLineResults,
		}, nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// autoAdvanceCreatedCharges post-processes newly created charges
// it handles credit-only usage-based and flat fee charges whose next advancement is already due.
// a separate transaction is used to make sure that we persist the creation state even if the advancing fails (as
// a worker will try to advance the charges again).
func (s *service) autoAdvanceCreatedCharges(ctx context.Context, created charges.Charges) (charges.Charges, error) {
	// Collect unique customer IDs that have newly created charges due for advancement.
	customerIDs := make([]customer.CustomerID, 0)
	for _, c := range created {
		switch c.Type() {
		case meta.ChargeTypeUsageBased:
			ub, err := c.AsUsageBasedCharge()
			if err != nil {
				return nil, err
			}

			usageBased, err := ub.AsChargeAccessor()
			if err != nil {
				return nil, err
			}

			if !isAdvanceDue(usageBased.GetState().AdvanceAfter) {
				continue
			}

			customerIDs = append(customerIDs, usageBased.GetCustomerID())

		case meta.ChargeTypeFlatFee:
			ff, err := c.AsFlatFeeCharge()
			if err != nil {
				return nil, err
			}

			if ff.Intent.GetSettlementMode() != productcatalog.CreditOnlySettlementMode {
				continue
			}

			if !isAdvanceDue(ff.State.AdvanceAfter) {
				continue
			}

			customerIDs = append(customerIDs, ff.GetCustomerID())
		}
	}

	customerIDs = lo.Uniq(customerIDs)

	if len(customerIDs) == 0 {
		return created, nil
	}

	advancedByID := make(map[string]charges.Charge)
	for _, custID := range customerIDs {
		advancedCharges, err := s.AdvanceCharges(ctx, charges.AdvanceChargesInput{
			Customer: custID,
		})
		if err != nil {
			return nil, fmt.Errorf("auto-advance charges for customer %s: %w", custID.ID, err)
		}

		for _, advanced := range advancedCharges {
			chargeID, err := advanced.GetChargeID()
			if err != nil {
				return nil, err
			}

			advancedByID[chargeID.ID] = advanced
		}
	}

	if len(advancedByID) == 0 {
		return created, nil
	}

	out := make(charges.Charges, len(created))
	for i, c := range created {
		chargeID, err := c.GetChargeID()
		if err != nil {
			return nil, err
		}

		if advanced, ok := advancedByID[chargeID.ID]; ok {
			out[i] = advanced
		} else {
			out[i] = c
		}
	}

	return out, nil
}

func isAdvanceDue(advanceAfter *time.Time) bool {
	return advanceAfter == nil || !clock.Now().Before(*advanceAfter)
}

type currencyAndCustomerID struct {
	currency   currencies.Currency
	customerID customer.CustomerID
}

type currencyCodeAndCustomerID struct {
	currency   currencyx.FiatCode
	customerID customer.CustomerID
}

type gatheringLineWithCustomerID struct {
	gatheringLine                billing.GatheringLine
	customerID                   customer.CustomerID
	bypassCollectionAlignment    bool
	bypassFeatureMeterValidation bool
}

func (s *service) invokeInvoiceNowOnCreate(ctx context.Context, invoiceNowLines []invoicePendingLinesInput) error {
	if len(invoiceNowLines) == 0 {
		return nil
	}

	invoiceNowArgs := lo.GroupByMap(invoiceNowLines, func(item invoicePendingLinesInput) (customer.CustomerID, string) {
		return item.CustomerID, item.LineID
	})

	for customerID, lines := range invoiceNowArgs {
		if _, err := s.billingService.InvoicePendingLines(
			ctx,
			billing.InvoicePendingLinesInput{
				Customer:            customerID,
				IncludePendingLines: mo.Some(lines),
				AsOf:                lo.ToPtr(clock.Now()),
			},
			billing.WithBypassCollectionAlignment(),
		); err != nil {
			if errors.Is(err, billing.ErrInvoiceCreateAllLinesGated) {
				continue
			}

			return fmt.Errorf("invoking invoice now on create: %w", err)
		}
	}

	return nil
}

type invoicePendingLinesInput struct {
	CustomerID customer.CustomerID
	LineID     string
}

type createGatheringLinesResult struct {
	collectionAlignmentBypassedLines []invoicePendingLinesInput
	pendingLineResults               []*billing.CreatePendingInvoiceLinesResult
}

func (s *service) createGatheringLines(ctx context.Context, gatheringLinesToCreate []gatheringLineWithCustomerID) (createGatheringLinesResult, error) {
	if len(gatheringLinesToCreate) == 0 {
		return createGatheringLinesResult{}, nil
	}

	gatheringLinesByCurrencyAndCustomer := lo.GroupBy(gatheringLinesToCreate, func(item gatheringLineWithCustomerID) currencyCodeAndCustomerID {
		return currencyCodeAndCustomerID{
			currency:   item.gatheringLine.Currency,
			customerID: item.customerID,
		}
	})

	out := createGatheringLinesResult{
		collectionAlignmentBypassedLines: make([]invoicePendingLinesInput, 0, len(gatheringLinesToCreate)),
		pendingLineResults:               make([]*billing.CreatePendingInvoiceLinesResult, 0, len(gatheringLinesByCurrencyAndCustomer)),
	}

	for custAndCurrency, lines := range gatheringLinesByCurrencyAndCustomer {
		// Let's create the gathering invoice on invoicing side
		result, err := s.billingService.CreatePendingInvoiceLines(ctx, billing.CreatePendingInvoiceLinesInput{
			Customer: custAndCurrency.customerID,
			Currency: custAndCurrency.currency,
			Lines: lo.Map(lines, func(item gatheringLineWithCustomerID, _ int) billing.CreatePendingInvoiceLine {
				return billing.CreatePendingInvoiceLine{
					GatheringLine:                item.gatheringLine,
					BypassFeatureMeterValidation: item.bypassFeatureMeterValidation,
				}
			}),
			// The charge intents were already validated; the lines' Tax Code IDs are
			// copied from them.
			ChangeSource: billing.ChangeSourceSystem,
		})
		if err != nil {
			return createGatheringLinesResult{}, fmt.Errorf("creating pending invoice lines for charges: %w", err)
		}

		if result == nil {
			return createGatheringLinesResult{}, fmt.Errorf("creating pending invoice lines for charges: result is nil")
		}

		out.pendingLineResults = append(out.pendingLineResults, result)

		// Correlate the returned lines back to their inputs by charge ID rather than by
		// position: billing may drop lines (e.g. zero-amount lines), which would make
		// index-based correlation silently read bypassCollectionAlignment from the wrong line.
		bypassChargeIDs := make(map[string]struct{}, len(lines))
		for _, line := range lines {
			if !line.bypassCollectionAlignment {
				continue
			}

			if line.gatheringLine.ChargeID == nil {
				return createGatheringLinesResult{}, fmt.Errorf("creating pending invoice lines for charges: bypass collection alignment requested for line without charge ID")
			}

			bypassChargeIDs[*line.gatheringLine.ChargeID] = struct{}{}
		}

		for _, line := range result.Lines {
			if line.ChargeID == nil {
				continue
			}

			if _, ok := bypassChargeIDs[*line.ChargeID]; ok {
				out.collectionAlignmentBypassedLines = append(out.collectionAlignmentBypassedLines, invoicePendingLinesInput{
					CustomerID: custAndCurrency.customerID,
					LineID:     line.ID,
				})
			}
		}
	}

	return out, nil
}
