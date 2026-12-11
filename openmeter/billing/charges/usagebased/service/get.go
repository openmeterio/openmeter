package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/samber/lo"
	"golang.org/x/sync/semaphore"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagebasedrating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
)

const (
	// defaultMaxParallelRatingsPerRequest is the number of workers to use for the rating (fetching from CH).
	defaultMaxParallelRatingsPerRequest = 5
)

func (s *service) GetByIDs(ctx context.Context, input usagebased.GetByIDsInput) ([]usagebased.Charge, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}

	// The realtime usage expansion queries ClickHouse per charge, so it runs
	// after the adapter read instead of inside the transaction: a remote call
	// must not pin the pooled Postgres connection. Callers that wrap this in
	// their own transaction hoist the expansion the same way.
	charges, err := transaction.Run(ctx, s.adapter, func(ctx context.Context) ([]usagebased.Charge, error) {
		return s.adapter.GetByIDs(ctx, input)
	})
	if err != nil {
		return nil, err
	}

	if input.Expands.Has(meta.ExpandRealtimeUsage) {
		charges, err = s.expandChargesUsage(ctx, input.Namespace, charges)
		if err != nil {
			return nil, err
		}
	}

	return charges, nil
}

func (s *service) GetByID(ctx context.Context, input usagebased.GetByIDInput) (usagebased.Charge, error) {
	if err := input.Validate(); err != nil {
		return usagebased.Charge{}, err
	}

	// The realtime totals read rates against ClickHouse, so it runs after
	// the adapter read instead of inside the transaction; see GetByIDs.
	charge, err := transaction.Run(ctx, s.adapter, func(ctx context.Context) (usagebased.Charge, error) {
		return s.adapter.GetByID(ctx, input)
	})
	if err != nil {
		return usagebased.Charge{}, err
	}

	if input.Expands.Has(meta.ExpandRealtimeUsage) {
		expanded, err := s.expandChargesUsage(ctx, input.ChargeID.Namespace, usagebased.Charges{charge})
		if err != nil {
			return usagebased.Charge{}, err
		}

		charge = expanded[0]
	}

	return charge, nil
}

func (s *service) expandChargesUsage(ctx context.Context, namespace string, charges usagebased.Charges) (usagebased.Charges, error) {
	storedAt := clock.Now()
	var eligible []usagebased.ChargeAccessor
	var eligibleIndexes []int
	for idx, charge := range charges {
		chargeAccessor, err := charge.AsChargeAccessor()
		if err != nil {
			return nil, err
		}

		chargeBase := chargeAccessor.GetBase()
		if chargeBase.GetIntentDeletedAt() != nil {
			continue
		}

		status, err := chargeBase.Status.ToMetaChargeStatus()
		if err != nil {
			return nil, fmt.Errorf("get status for charge %s: %w", chargeBase.ID, err)
		}

		if status == meta.ChargeStatusActive ||
			(status == meta.ChargeStatusCreated && chargeBase.Intent.GetEffectiveServicePeriod().Contains(storedAt)) {
			eligible = append(eligible, chargeAccessor)
			eligibleIndexes = append(eligibleIndexes, idx)
		}
	}

	if len(eligible) == 0 {
		return charges, nil
	}

	uniqueCustomers := lo.Uniq(lo.Map(eligible, func(charge usagebased.ChargeAccessor, _ int) customer.CustomerID {
		return charge.GetCustomerID()
	}))

	customerOverridesById := make(map[customer.CustomerID]billing.CustomerBillingProfile)
	for _, customerID := range uniqueCustomers {
		customerOverride, err := s.customerOverrideService.GetCustomerBillingProfile(ctx, billing.GetCustomerBillingProfileInput{
			Customer: customerID,
			Expand: billing.CustomerBillingProfileExpand{
				Customer: true,
			},
		})
		if err != nil {
			return nil, err
		}

		customerOverridesById[customerID] = customerOverride
	}

	// Fetch all referenced feature meters in bulk.
	featureMeters, err := s.featureMeterResolver.Resolve(ctx, namespace, lo.Map(eligible, func(charge usagebased.ChargeAccessor, _ int) usagebased.ChargeBase {
		return charge.GetBase()
	})...)
	if err != nil {
		return nil, err
	}

	sem := semaphore.NewWeighted(int64(defaultMaxParallelRatingsPerRequest))
	errCh := make(chan error, len(eligible))
	expanded := slices.Clone(charges)

	var wg sync.WaitGroup

	for idx, chargeAccessor := range eligible {
		chargeBase := chargeAccessor.GetBase()

		featureMeter, err := featureMeters.Get(chargeBase)
		if err != nil {
			errCh <- fmt.Errorf("resolving feature meter: %w", err)
			break
		}

		err = sem.Acquire(ctx, 1)
		if err != nil {
			// Clean up and stop the loop
			errCh <- fmt.Errorf("acquiring worker slot: %w", err)
			break
		}

		wg.Go(func() {
			defer sem.Release(1)
			var err error
			defer func() {
				if err != nil {
					errCh <- err
				}
			}()

			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("rating charge %s: %v", chargeBase.ID, r)
				}
			}()

			// The expanded charge is a copy, so the loaded charge stays as it was read.
			expandedCharge := chargeAccessor.AsCharge()

			ratedUsage, err := s.rater.GetTotalsForUsage(ctx, usagebasedrating.GetTotalsForUsageInput{
				Charge:                  expandedCharge,
				Customer:                customerOverridesById[chargeBase.GetCustomerID()],
				FeatureMeter:            featureMeter,
				StoredAtLT:              storedAt,
				IgnoreMinimumCommitment: storedAt.Before(chargeBase.Intent.GetEffectiveServicePeriod().To),
			})
			issues, err := billing.ToValidationIssues(err, billing.RequireWarningsOnly())
			if err != nil {
				err = fmt.Errorf("get totals for charge %s: %w", chargeBase.ID, err)
				return
			}

			mutableCharge, err := expandedCharge.AsMutableCharge()
			if err != nil {
				return
			}

			mutableCharge, err = mutableCharge.UpdateExpands(func(expands usagebased.Expands) (usagebased.Expands, error) {
				expands.RealtimeUsage = &ratedUsage.Totals
				expands.RealtimeQuantity = &ratedUsage.MeteredQuantity

				return expands, nil
			})
			if err != nil {
				return
			}

			mutableCharge, err = mutableCharge.UpdateBase(func(base usagebased.ChargeBase) (usagebased.ChargeBase, error) {
				return withRealtimeValidationIssues(base, issues), nil
			})
			if err != nil {
				return
			}

			expanded[eligibleIndexes[idx]] = mutableCharge.AsCharge()
		})
	}

	wg.Wait()

	close(errCh)

	var errs []error

	for err := range errCh {
		if err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	return expanded, nil
}

// Realtime warnings describe this read's metered snapshot, not persisted charge state.
func withRealtimeValidationIssues(charge usagebased.ChargeBase, issues billing.ValidationIssues) usagebased.ChargeBase {
	charge.ValidationIssues, _ = replaceValidationIssueComponent(
		charge.ValidationIssues,
		billing.ValidationComponentBillingRating,
		issues,
	)

	return charge
}
