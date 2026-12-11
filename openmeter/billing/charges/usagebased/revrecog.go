package usagebased

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/creditrealization"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/models/invoicedusage"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/pkg/models"
)

type RecognizedRevenueID models.NamespacedID

func (i RecognizedRevenueID) Validate() error {
	return models.NamespacedID(i).Validate()
}

// RecognizedRevenueBase holds the fields every recognized revenue record has:
// what was rated and booked up to a service period end.
type RecognizedRevenueBase struct {
	ID RecognizedRevenueID
	models.ManagedModel
	FeatureID string `json:"featureId"`

	CreditsAllocated creditrealization.Realizations `json:"creditsAllocated"`

	// DetailedLines excludes taxes. Credit-then-invoice runs include credit
	// allocations, while credits-only runs retain their gross rated details.
	DetailedLines mo.Option[DetailedLines] `json:"detailedLines,omitzero"`
	Totals        totals.DeltaTotals       `json:"totals"` // maybe ommit (as delta rating needs the detailed liens)

	ServicePeriodTo          time.Time `json:"servicePeriodTo"`
	PriorRecognizedRevenueID *RecognizedRevenueID
	// RealizationRunID is the realization run that includes this record.
	// It is nil while no realization run has reported the record yet.
	RealizationRunID *RealizationRunID

	// StoredAtLT and MeteredQuantity are the usage snapshot behind this record,
	// taken when the revenue was recognized. The realization run keeps its own
	// pair for what was reported to the customer. The difference to the
	// previous record's quantity is the usage since the last recognition; on a
	// realization run it is the usage since the last run.
	//
	// StoredAtLT is the snapshot's cutoff: only events stored before it count.
	StoredAtLT time.Time `json:"storedAtLT"`
	// MeteredQuantity is the metered quantity for time IN [intent.servicePeriod.from, servicePeriodTo) capped by stored_at < StoredAtLT.
	// Warning: this raw value can be negative. Rating clamps negative cumulative
	// quantities to zero before deriving billable usage.
	MeteredQuantity alpacadecimal.Decimal `json:"meteredQuantity"`
}

func (r RecognizedRevenueBase) Validate() error {
	var errs []error

	if err := r.ID.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("namespaced id: %w", err))
	}

	if err := r.ManagedModel.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("managed model: %w", err))
	}

	if r.FeatureID == "" {
		errs = append(errs, fmt.Errorf("feature id must be set"))
	}

	if err := r.CreditsAllocated.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("credits allocated: %w", err))
	}

	if r.DetailedLines.IsPresent() {
		if err := r.DetailedLines.OrEmpty().Validate(); err != nil {
			errs = append(errs, fmt.Errorf("detailed lines: %w", err))
		}
	}

	if err := r.Totals.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("totals: %w", err))
	}

	if r.ServicePeriodTo.IsZero() {
		errs = append(errs, fmt.Errorf("service period to must be set"))
	}

	if r.PriorRecognizedRevenueID != nil {
		if err := r.PriorRecognizedRevenueID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("prior recognized revenue id: %w", err))
		}

		if r.PriorRecognizedRevenueID.Namespace != r.ID.Namespace {
			errs = append(errs, fmt.Errorf("prior recognized revenue namespace must match recognized revenue namespace"))
		}

		if *r.PriorRecognizedRevenueID == r.ID {
			errs = append(errs, fmt.Errorf("prior recognized revenue id cannot reference the recognized revenue itself"))
		}
	}

	if r.RealizationRunID != nil {
		if err := r.RealizationRunID.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("realization run id: %w", err))
		}

		if r.RealizationRunID.Namespace != r.ID.Namespace {
			errs = append(errs, fmt.Errorf("realization run namespace must match recognized revenue namespace"))
		}
	}

	if r.StoredAtLT.IsZero() {
		errs = append(errs, fmt.Errorf("stored at lt must be set"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (r RecognizedRevenueBase) GetID() string {
	return r.ID.ID
}

func (r RecognizedRevenueBase) GetRecognizedRevenueID() RecognizedRevenueID {
	return r.ID
}

func (r RecognizedRevenueBase) GetRealizationRunID() *RealizationRunID {
	return r.RealizationRunID
}

type RecognizedRevenueBases []RecognizedRevenueBase

// GetByRealizationRun returns the recognized revenue record the run includes.
func (r RecognizedRevenueBases) GetByRealizationRun(run RealizationRunAccessor) (RecognizedRevenueBase, error) {
	revenue, found := lo.Find(r, func(revenue RecognizedRevenueBase) bool {
		return slices.Contains(run.GetIncludesRecognizedRevenueFrom(), revenue.ID)
	})
	if found {
		return revenue, nil
	}

	return RecognizedRevenueBase{}, fmt.Errorf("recognized revenue not found [realization_run_id=%s]", run.GetID())
}

// CreditThenInvoiceRecognizedRevenue is the recognized revenue of a credit-then-invoice
// charge.
type CreditThenInvoiceRecognizedRevenue struct {
	RecognizedRevenueBase

	// InvoiceUsage is the usage accrued in the charge currency for the invoice
	// line of a fiat charge. A custom-currency charge accrues the fiat overage
	// instead, which sits on the realization run as FiatOverageInvoiceUsage.
	InvoiceUsage *invoicedusage.AccruedUsage `json:"invoicedUsage"`
}

func (r CreditThenInvoiceRecognizedRevenue) Validate() error {
	var errs []error

	if err := r.RecognizedRevenueBase.Validate(); err != nil {
		errs = append(errs, err)
	}

	if r.InvoiceUsage != nil {
		if err := r.InvoiceUsage.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invoice usage: %w", err))
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

func (r *CreditThenInvoiceRecognizedRevenue) WithBase(base RecognizedRevenueBase) MutableRecognizedRevenue {
	r.RecognizedRevenueBase = base

	return r
}

type CreditThenInvoiceRecognizedRevenues []CreditThenInvoiceRecognizedRevenue

func (r CreditThenInvoiceRecognizedRevenues) GetByID(id string) (CreditThenInvoiceRecognizedRevenue, error) {
	for _, revenue := range r {
		if revenue.ID.ID == id {
			return revenue, nil
		}
	}

	return CreditThenInvoiceRecognizedRevenue{}, fmt.Errorf("recognized revenue not found [id=%s]", id)
}

// GetByRealizationRun returns the recognized revenue record the run includes.
// The invoice line reads the snapshot cutoff, the credits and the invoiced
// usage from it.
func (r CreditThenInvoiceRecognizedRevenues) GetByRealizationRun(run RealizationRunAccessor) (CreditThenInvoiceRecognizedRevenue, error) {
	revenue, found := lo.Find(r, func(revenue CreditThenInvoiceRecognizedRevenue) bool {
		return slices.Contains(run.GetIncludesRecognizedRevenueFrom(), revenue.ID)
	})
	if found {
		return revenue, nil
	}

	return CreditThenInvoiceRecognizedRevenue{}, fmt.Errorf("recognized revenue not found [realization_run_id=%s]", run.GetID())
}

func (r *CreditThenInvoiceRecognizedRevenues) SetRecognizedRevenue(updatedRevenue CreditThenInvoiceRecognizedRevenue) error {
	for idx, revenue := range *r {
		if revenue.ID == updatedRevenue.ID {
			(*r)[idx] = updatedRevenue
			return nil
		}
	}

	return fmt.Errorf("recognized revenue not found [id=%s]", updatedRevenue.ID.ID)
}

func (r CreditThenInvoiceRecognizedRevenues) Without(id RecognizedRevenueID) CreditThenInvoiceRecognizedRevenues {
	return lo.Filter(r, func(revenue CreditThenInvoiceRecognizedRevenue, _ int) bool {
		return revenue.ID != id
	})
}

// CreditsOnlyRecognizedRevenue is the recognized revenue of a credit-only
// charge. Credits cover the whole rated amount, so nothing is accrued in fiat.
type CreditsOnlyRecognizedRevenue struct {
	RecognizedRevenueBase
}

func (r CreditsOnlyRecognizedRevenue) Validate() error {
	return r.RecognizedRevenueBase.Validate()
}

func (r *CreditsOnlyRecognizedRevenue) WithBase(base RecognizedRevenueBase) MutableRecognizedRevenue {
	r.RecognizedRevenueBase = base

	return r
}
