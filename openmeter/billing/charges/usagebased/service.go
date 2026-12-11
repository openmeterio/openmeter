package usagebased

import (
	"context"
	"errors"
	"fmt"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/meta"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/pkg/models"
)

type Service interface {
	UsageBasedService
	GetLineEngine() billing.LineEngine
}

type UsageBasedService interface {
	// Create returns one result for each input intent, preserving input order.
	// Pending gathering-line creation relies on this to pair charge targets with
	// their source intents.
	Create(ctx context.Context, input CreateInput) ([]ChargeWithGatheringLine, error)
	// GetByIDs loads usage-based charges. Request realization expansions when
	// callers need run, detailed-line, or credit-allocation state.
	GetByIDs(ctx context.Context, input GetByIDsInput) ([]Charge, error)
	// ListByCustomer loads non-deleted usage-based charges for one customer in
	// creation order. It reads the charge table directly so balance hot paths
	// do not have to scan the charges search view. Request realization
	// expansions when callers need run, detailed-line, or credit-allocation
	// state.
	ListByCustomer(ctx context.Context, input ListByCustomerInput) ([]Charge, error)
	// AdvanceCharge drives one charge until invoice patches are emitted or its
	// lifecycle becomes stable. Callers must apply returned invoice patches
	// before resuming when CanAdvance is true.
	AdvanceCharge(ctx context.Context, input AdvanceChargeInput) (meta.TriggerPatchResult[Charge], error)
	// TriggerPatch applies an explicit base/override target patch and advances
	// until invoice patches are emitted or the lifecycle becomes stable. Callers
	// that apply returned invoice patches must resume with AdvanceCharge.
	TriggerPatch(ctx context.Context, charge meta.ChargeID, patch meta.Patch) (meta.TriggerPatchResult[Charge], error)
	// GetCurrentTotals calculates the current customer-facing totals from the
	// effective intent and non-voided realization history.
	GetCurrentTotals(ctx context.Context, input GetCurrentTotalsInput) (GetCurrentTotalsResult, error)
}

type CreateInput struct {
	Namespace string
	Intents   CreateIntents
}

type CreateIntent struct {
	Intent
	Options meta.CreateOptions
}

type CreateIntents []CreateIntent

func NewCreateIntents(intents ...Intent) CreateIntents {
	return lo.Map(intents, func(intent Intent, _ int) CreateIntent {
		return CreateIntent{Intent: intent}
	})
}

func (i CreateIntents) Validate() error {
	errs := lo.Map(i, func(intent CreateIntent, idx int) error {
		if err := intent.Intent.Validate(); err != nil {
			return fmt.Errorf("[%d]: %w", idx, err)
		}

		return nil
	})

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (i CreateIntents) AsIntents() []Intent {
	return lo.Map(i, func(intent CreateIntent, _ int) Intent {
		return intent.Intent
	})
}

func (i CreateInput) Validate() error {
	var errs []error
	if i.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if err := i.Intents.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("intents: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ChargeWithGatheringLine struct {
	Charge                Charge
	GatheringLineToCreate *billing.GatheringLine
}

type GetByIDsInput struct {
	Namespace string
	IDs       []string
	Expands   meta.Expands
}

func (i GetByIDsInput) Validate() error {
	var errs []error

	if i.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if err := validateExpands(i.Expands); err != nil {
		errs = append(errs, fmt.Errorf("expands: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type AdvanceChargeInput struct {
	ChargeID meta.ChargeID
	// CustomerBillingProfile is an authoritative optional resolution hint. None lets
	// the service resolve the assigned billing profile or namespace default;
	// Some uses only the supplied snapshot.
	CustomerBillingProfile mo.Option[billing.CustomerBillingProfile]
	// FeatureMeters is an authoritative optional resolution hint. None lets the
	// service resolve the required feature meter; Some resolves exclusively from
	// the supplied collection and returns an error when the feature is absent.
	FeatureMeters mo.Option[billingfeaturemeter.FeatureMeters]
}

func (i AdvanceChargeInput) Validate() error {
	var errs []error
	if err := i.ChargeID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge ID: %w", err))
	}

	if customerOverride, ok := i.CustomerBillingProfile.Get(); ok {
		if customerOverride.Customer == nil {
			errs = append(errs, errors.New("expanded customer is required"))
		}

		if err := customerOverride.EffectiveProfile.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("merged profile is required: %w", err))
		}
	}

	if featureMeters, ok := i.FeatureMeters.Get(); ok && featureMeters == nil {
		errs = append(errs, errors.New("feature meters cannot be nil when provided"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type ListByCustomerInput struct {
	Namespace   string
	CustomerID  string
	StatusNotIn []meta.ChargeStatus

	Expands meta.Expands
}

func (i ListByCustomerInput) Validate() error {
	var errs []error

	if i.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if i.CustomerID == "" {
		errs = append(errs, errors.New("customer ID is required"))
	}

	if err := validateExpands(i.Expands); err != nil {
		errs = append(errs, fmt.Errorf("expands: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type GetByIDInput struct {
	ChargeID meta.ChargeID
	Expands  meta.Expands
}

func (i GetByIDInput) Validate() error {
	var errs []error
	if err := i.ChargeID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge ID: %w", err))
	}

	if err := validateExpands(i.Expands); err != nil {
		errs = append(errs, fmt.Errorf("expands: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type GetCurrentTotalsInput struct {
	ChargeID meta.ChargeID
}

func (i GetCurrentTotalsInput) Validate() error {
	if err := i.ChargeID.Validate(); err != nil {
		return models.NewGenericValidationError(fmt.Errorf("charge ID: %w", err))
	}

	return nil
}

type GetCurrentTotalsResult struct {
	Charge    Charge
	DueTotals totals.Totals
	// MeteredQuantity is the cumulative live metered quantity the due totals
	// were rated from.
	MeteredQuantity alpacadecimal.Decimal
	// ValidationIssues are non-blocking issues from this live rating, not persisted charge issues.
	ValidationIssues billing.ValidationIssues
}

func validateExpands(expands meta.Expands) error {
	if err := expands.Validate(); err != nil {
		return err
	}

	if expands.Has(meta.ExpandDetailedLines) && !expands.Has(meta.ExpandRealizations) {
		return fmt.Errorf("%q requires %q", meta.ExpandDetailedLines, meta.ExpandRealizations)
	}

	if expands.Has(meta.ExpandDeletedRealizations) && !expands.Has(meta.ExpandRealizations) {
		return fmt.Errorf("%q requires %q", meta.ExpandDeletedRealizations, meta.ExpandRealizations)
	}

	return nil
}
