package rating

import (
	"context"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/billing"
	billingfeaturemeter "github.com/openmeterio/openmeter/openmeter/billing/featuremeter"
	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

type snapshotQuantityInput struct {
	Customer      streaming.Customer
	FeatureMeter  billingfeaturemeter.FeatureMeter
	ServicePeriod timeutil.ClosedPeriod
	StoredAtLT    time.Time
}

func (i snapshotQuantityInput) Validate() error {
	if i.FeatureMeter.Meter == nil {
		return fmt.Errorf("meter is required")
	}

	if err := i.ServicePeriod.Validate(); err != nil {
		return fmt.Errorf("service period: %w", err)
	}

	if i.StoredAtLT.IsZero() {
		return fmt.Errorf("stored at lt is required")
	}

	return nil
}

func (s *TotalsRater) snapshotQuantity(ctx context.Context, in snapshotQuantityInput) (alpacadecimal.Decimal, error) {
	if err := in.Validate(); err != nil {
		return alpacadecimal.Zero, billing.ValidationError{
			Err: err,
		}
	}

	meterQueryParams := streaming.QueryParams{
		FilterCustomer: []streaming.Customer{in.Customer},
		From:           &in.ServicePeriod.From,
		To:             &in.ServicePeriod.To,
		FilterGroupBy:  in.FeatureMeter.Feature.MeterGroupByFilters,
		FilterStoredAt: &filter.FilterTimeUnix{
			FilterTime: filter.FilterTime{
				Lt: &in.StoredAtLT,
			},
		},
	}

	res, err := s.streamingConnector.QueryMeter(ctx, in.FeatureMeter.Feature.Namespace, *in.FeatureMeter.Meter, meterQueryParams)
	if err != nil {
		return alpacadecimal.Zero, fmt.Errorf("querying meter: %w", err)
	}

	return summarizeMeterQueryRow(res), nil
}

func summarizeMeterQueryRow(in []meter.MeterQueryRow) alpacadecimal.Decimal {
	sum := alpacadecimal.Zero
	for _, row := range in {
		sum = sum.Add(alpacadecimal.NewFromFloat(row.Value))
	}

	return sum
}
