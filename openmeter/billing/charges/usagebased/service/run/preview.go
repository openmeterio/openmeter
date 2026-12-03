package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/samber/lo"
	"github.com/samber/mo"

	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased"
	usagebasedrating "github.com/openmeterio/openmeter/openmeter/billing/charges/usagebased/service/rating"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/billing/models/totals"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
)

type BuildCreditThenInvoiceGatheringPreviewRunInput struct {
	Charge                 usagebased.Charge
	CustomerBillingProfile billing.CustomerBillingProfile
	FeatureMeter           billingfeaturemeter.FeatureMeter
	Type                   usagebased.RealizationRunType
	StoredAtLT             time.Time
	ServicePeriodTo        time.Time
	LineID                 string
	InvoiceID              string
	CurrencyCalculator     currencyx.Currency
}

func (i BuildCreditThenInvoiceGatheringPreviewRunInput) Validate() error {
	var errs []error

	if err := i.Charge.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("charge: %w", err))
	}

	if i.Charge.Intent.GetSettlementMode() != productcatalog.CreditThenInvoiceSettlementMode {
		errs = append(errs, fmt.Errorf("unsupported settlement mode for gathering preview: %s", i.Charge.Intent.GetSettlementMode()))
	}

	if i.CustomerBillingProfile.Customer == nil {
		errs = append(errs, errors.New("expanded customer is required"))
	}

	if i.FeatureMeter.Meter == nil {
		errs = append(errs, errors.New("feature meter is required"))
	}

	if i.FeatureMeter.Feature.ID == "" {
		errs = append(errs, errors.New("feature id is required"))
	}

	if err := i.Type.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("type: %w", err))
	}

	if i.StoredAtLT.IsZero() {
		errs = append(errs, errors.New("stored at lt is required"))
	}

	if i.ServicePeriodTo.IsZero() {
		errs = append(errs, errors.New("service period to is required"))
	}

	if i.LineID == "" {
		errs = append(errs, errors.New("line id is required"))
	}

	if i.InvoiceID == "" {
		errs = append(errs, errors.New("invoice id is required"))
	}

	if i.CurrencyCalculator == nil {
		return fmt.Errorf("currency calculator is required")
	}

	if i.CurrencyCalculator != nil {
		if err := i.CurrencyCalculator.Validate(); err != nil {
			return fmt.Errorf("currency calculator: %w", err)
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type BuildCreditThenInvoiceGatheringPreviewRunResult struct {
	usagebased.RealizationRunRecords
	// Charge is the input charge with the preview run's records added, so the
	// preview can be mapped to a line like a persisted run.
	Charge usagebased.Charge
}

// BuildCreditThenInvoiceGatheringPreviewRun creates the charge run shape needed
// to map a gathering invoice preview line without persisting realization state.
// Preview intentionally does not allocate credits: get/list expansion must stay
// side-effect-free, so returned standard lines show charge-rated totals before
// charge credit allocation.
func (s *Service) BuildCreditThenInvoiceGatheringPreviewRun(ctx context.Context, in BuildCreditThenInvoiceGatheringPreviewRunInput) (BuildCreditThenInvoiceGatheringPreviewRunResult, error) {
	if err := in.Validate(); err != nil {
		return BuildCreditThenInvoiceGatheringPreviewRunResult{}, err
	}

	recorder := billing.ValidationIssueRecorder{}
	ratingResult, err := s.rater.GetDetailedRatingForUsage(ctx, usagebasedrating.GetDetailedRatingForUsageInput{
		Charge:          in.Charge,
		StoredAtLT:      in.StoredAtLT,
		ServicePeriodTo: in.ServicePeriodTo,
		Customer:        in.CustomerBillingProfile,
		FeatureMeter:    in.FeatureMeter,
	})
	if err := recorder.RecordWarnings(err); err != nil {
		return BuildCreditThenInvoiceGatheringPreviewRunResult{}, fmt.Errorf("get detailed rating for usage: %w", err)
	}

	runTotals := ratingResult.Totals.RoundToPrecision(in.CurrencyCalculator)
	if runTotals.Total.IsNegative() {
		return BuildCreditThenInvoiceGatheringPreviewRunResult{}, usagebased.ErrChargeTotalIsNegative.
			WithAttrs(models.Attributes{
				"total":     runTotals.Total.String(),
				"charge_id": in.Charge.ID,
			})
	}

	previewRun := usagebased.StoredRealizationRun{
		RealizationRunRow: usagebased.RealizationRunRow{
			ID: usagebased.RealizationRunID{
				Namespace: in.Charge.Namespace,
				ID:        fmt.Sprintf("preview-%s", in.LineID),
			},
			FeatureID:                 in.FeatureMeter.Feature.ID,
			Type:                      in.Type,
			InitialType:               in.Type,
			StoredAtLT:                in.StoredAtLT,
			ServicePeriodTo:           in.ServicePeriodTo,
			PriorRunID:                (*usagebased.RealizationRunID)(in.Charge.Realizations.PriorRunIDForNextRun()),
			LineID:                    lo.ToPtr(in.LineID),
			InvoiceID:                 lo.ToPtr(in.InvoiceID),
			MeteredQuantity:           ratingResult.Quantity,
			Totals:                    totals.DeltaTotals{Totals: runTotals},
			NoFiatTransactionRequired: runTotals.Total.IsZero(),
		},
		DetailedLines: mo.Some(ratingResult.DetailedLines),
	}

	previewRecords, err := previewRun.Records(in.Charge.Intent.GetSettlementMode())
	if err != nil {
		return BuildCreditThenInvoiceGatheringPreviewRunResult{}, fmt.Errorf("build preview run records: %w", err)
	}

	// Clone the collections so the preview never leaks into the caller's charge.
	previewCharge := in.Charge
	previewCharge.Realizations = append(slices.Clone(in.Charge.Realizations), previewRecords.Run)
	previewCharge.RevenueRecognitions = append(slices.Clone(in.Charge.RevenueRecognitions), previewRecords.RecognizedRevenue)

	return BuildCreditThenInvoiceGatheringPreviewRunResult{
		RealizationRunRecords: previewRecords,
		Charge:                previewCharge,
	}, recorder.ErrorsOrNil()
}
