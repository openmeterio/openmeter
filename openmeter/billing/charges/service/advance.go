package service

import (
	"context"
	"fmt"
	"slices"

	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/flatfee"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/invoiceupdater"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	"github.com/openmeterio/openmeter/openmeter/currencies"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
)

func (s *service) AdvanceCharges(ctx context.Context, input charges.AdvanceChargesInput) (charges.Charges, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	if err := s.validateNamespaceLockdown(input.Customer.Namespace); err != nil {
		return nil, err
	}

	advancedCharges, err := transaction.Run(ctx, s.adapter, func(ctx context.Context) (charges.Charges, error) {
		inScopeCharges, err := s.ListCharges(ctx, charges.ListChargesInput{
			Namespace:   input.Customer.Namespace,
			Status:      &filter.FilterString{Nin: &[]string{string(meta.ChargeStatusFinal)}},
			CustomerIDs: []string{input.Customer.ID},
			Expands:     meta.Expands{meta.ExpandRealizations},
		})
		if err != nil {
			return nil, fmt.Errorf("list charges: %w", err)
		}

		chargesByType, err := chargesByType(inScopeCharges.Items)
		if err != nil {
			return nil, fmt.Errorf("get charges by type: %w", err)
		}

		if len(chargesByType.usageBased) == 0 && len(chargesByType.flatFees) == 0 {
			return charges.Charges{}, nil
		}

		advancedChargesByID := make(map[string]charges.Charge, len(chargesByType.usageBased)+len(chargesByType.flatFees))
		advancedChargeIDs := make([]string, 0, len(chargesByType.usageBased)+len(chargesByType.flatFees))
		var invoicePatches invoiceupdater.Patches
		pendingAdvancement := make(map[string]InvocableCharge, len(chargesByType.usageBased)+len(chargesByType.flatFees))

		for _, charge := range chargesByType.flatFees {
			result, err := s.flatFeeService.AdvanceCharge(ctx, flatfee.AdvanceChargeInput{
				ChargeID: charge.GetChargeID(),
			})
			if err != nil {
				return nil, fmt.Errorf("advance flat fee charge %s: %w", charge.ID, err)
			}

			mappedResult := mapTriggerPatchResult(result)
			if err := mappedResult.requireInvoicePatchesIfAdvanceable(); err != nil {
				return nil, fmt.Errorf("flat fee charge %s: %w", charge.ID, err)
			}

			if mappedResult.Charge != nil {
				advancedChargesByID[charge.ID] = *mappedResult.Charge
				advancedChargeIDs = append(advancedChargeIDs, charge.ID)
			}

			invoicePatches = append(invoicePatches, mappedResult.InvoicePatches...)

			if mappedResult.CanAdvance {
				pendingAdvancement[charge.ID] = &flatFeeInvocableCharge{
					chargeID:       charge.GetChargeID(),
					flatFeeService: s.flatFeeService,
				}
			}
		}

		// Advance usage-based charges
		if len(chargesByType.usageBased) > 0 {
			customerOverride, err := s.billingService.GetCustomerBillingProfile(ctx, billing.GetCustomerBillingProfileInput{
				Customer: input.Customer,
				Expand: billing.CustomerBillingProfileExpand{
					Customer: true,
				},
			})
			if err != nil {
				return nil, fmt.Errorf("get customer override: %w", err)
			}

			usageBasedCharges, err := chargesByType.usageBased.GetAccessors()
			if err != nil {
				return nil, err
			}

			featureMeters := s.featureMeterResolver.ResolveLazy(ctx, input.Customer.Namespace, usageBasedCharges...)

			for _, charge := range usageBasedCharges {
				chargeID := charge.GetChargeID()

				result, err := s.usageBasedService.AdvanceCharge(ctx, usagebased.AdvanceChargeInput{
					ChargeID:               chargeID,
					CustomerBillingProfile: mo.Some(customerOverride),
					FeatureMeters:          mo.Some(featureMeters),
				})
				if err != nil {
					if isPersistedProductCatalogValidationError(err, charge.GetValidationIssues()) {
						continue
					}

					return nil, fmt.Errorf("advance usage based charge %s: %w", chargeID.ID, err)
				}

				mappedResult := mapTriggerPatchResult(result)
				if err := mappedResult.requireInvoicePatchesIfAdvanceable(); err != nil {
					return nil, fmt.Errorf("usage based charge %s: %w", chargeID.ID, err)
				}

				if mappedResult.Charge != nil {
					advancedChargesByID[chargeID.ID] = *mappedResult.Charge
					advancedChargeIDs = append(advancedChargeIDs, chargeID.ID)
				}

				invoicePatches = append(invoicePatches, mappedResult.InvoicePatches...)

				if mappedResult.CanAdvance {
					pendingAdvancement[chargeID.ID] = &usageBasedInvocableCharge{
						chargeID:          chargeID,
						usageBasedService: s.usageBasedService,
						customerOverride:  mo.Some(customerOverride),
						featureMeters:     mo.Some(featureMeters),
					}
				}
			}
		}

		continuedResults, err := s.advanceChargesAndApplyInvoicePatches(ctx, input.Customer, pendingAdvancement, invoicePatches)
		if err != nil {
			return nil, err
		}

		for chargeID, result := range continuedResults {
			if result.Charge != nil {
				advancedChargesByID[chargeID] = *result.Charge
			}
		}

		advancedCharges := make(charges.Charges, 0, len(advancedChargeIDs))
		for _, chargeID := range advancedChargeIDs {
			advancedCharges = append(advancedCharges, advancedChargesByID[chargeID])
		}

		currencies, err := collectEarningsRecognitionCurrencies(advancedCharges)
		if err != nil {
			return nil, err
		}

		if err := s.recognizeCustomerEarnings(ctx, input.Customer, currencies...); err != nil {
			return nil, err
		}

		return advancedCharges, nil
	})
	if err != nil {
		return nil, err
	}

	return advancedCharges, nil
}

// isPersistedProductCatalogValidationError identifies dependency failures that
// are already represented by the charge's durable validation state. Returning
// them as operation failures would turn a stable blocked charge into worker
// retries even though there is no unrecorded failure to recover.
func isPersistedProductCatalogValidationError(err error, persisted billing.ValidationIssues) bool {
	if !billing.IsValidationIssueOnly(err) {
		return false
	}

	issues, systemErr := billing.ToValidationIssues(
		billing.ValidationWithComponent(billing.ValidationComponentProductCatalog, err),
	)
	if systemErr != nil || len(issues) == 0 {
		return false
	}

	return lo.EveryBy(issues, func(issue billing.ValidationIssue) bool {
		return issue.Code != "" && slices.ContainsFunc(persisted, func(persistedIssue billing.ValidationIssue) bool {
			return persistedIssue.Component == issue.Component && persistedIssue.Code == issue.Code
		})
	})
}

// collectEarningsRecognitionCurrencies resolves the native currency of every
// advanced charge. Credit-backed lineage and its accrued balance use that same
// currency for both fiat and custom-currency charges.
func collectEarningsRecognitionCurrencies(chargeList charges.Charges) ([]currencies.Currency, error) {
	out := make([]currencies.Currency, 0, len(chargeList))

	for _, c := range chargeList {
		chargeCurrency, err := c.GetCurrency()
		if err != nil {
			return nil, fmt.Errorf("get currency: %w", err)
		}

		out = append(out, chargeCurrency)
	}

	return lo.UniqByErr(out, func(c currencies.Currency) (string, error) {
		return c.Identity()
	})
}
