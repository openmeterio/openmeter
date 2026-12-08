package streaming

import (
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
)

type QueryParams struct {
	ClientID       *string
	From           *time.Time
	To             *time.Time
	FilterCustomer []Customer
	FilterSubject  []string
	FilterGroupBy  map[string]filter.FilterString
	FilterStoredAt *filter.FilterTimeUnix
	GroupBy        []string
	WindowSize     *meter.WindowSize
	WindowTimeZone *time.Location

	// UniqueCountAt makes a UNIQUE_COUNT query return one row per boundary, in
	// order: the distinct count of [From, boundary) with the boundary as WindowEnd.
	UniqueCountAt []time.Time
}

// Clone copies query bounds, slices and filter trees so queries can be adjusted
// independently. Customer objects and the immutable time zone remain shared.
func (p QueryParams) Clone() QueryParams {
	if p.ClientID != nil {
		p.ClientID = lo.ToPtr(*p.ClientID)
	}

	if p.From != nil {
		p.From = lo.ToPtr(*p.From)
	}

	if p.To != nil {
		p.To = lo.ToPtr(*p.To)
	}

	if p.WindowSize != nil {
		p.WindowSize = lo.ToPtr(*p.WindowSize)
	}

	if p.FilterStoredAt != nil {
		p.FilterStoredAt = &filter.FilterTimeUnix{FilterTime: p.FilterStoredAt.FilterTime.Clone()}
	}

	p.FilterCustomer = slices.Clone(p.FilterCustomer)
	p.FilterSubject = slices.Clone(p.FilterSubject)
	p.UniqueCountAt = slices.Clone(p.UniqueCountAt)
	p.GroupBy = slices.Clone(p.GroupBy)
	p.FilterGroupBy = maps.Clone(p.FilterGroupBy)
	for key, value := range p.FilterGroupBy {
		p.FilterGroupBy[key] = value.Clone()
	}

	return p
}

// Validate validates query params focusing on `from` and `to` being aligned with query and meter window sizes
func (p *QueryParams) Validate() error {
	var errs []error

	// If provided, cannot be an empty string
	if p.ClientID != nil && len(*p.ClientID) == 0 {
		errs = append(errs, errors.New("client id cannot be empty"))
	}

	// Check that from and to are consistent
	if p.From != nil && p.To != nil {
		if p.From.Equal(*p.To) {
			errs = append(errs, errors.New("from and to cannot be equal"))
		}

		if p.From.After(*p.To) {
			errs = append(errs, errors.New("from must be before to"))
		}
	}

	if len(p.UniqueCountAt) > 0 {
		switch {
		case p.From == nil || p.To == nil || p.WindowSize != nil || len(p.GroupBy) > 0:
			errs = append(errs, errors.New("distinct count boundaries require a bounded, ungrouped query"))
		case !slices.IsSortedFunc(p.UniqueCountAt, time.Time.Compare) || p.UniqueCountAt[0].Before(*p.From) || p.UniqueCountAt[len(p.UniqueCountAt)-1].After(*p.To):
			errs = append(errs, errors.New("distinct count boundaries must be ordered and within the query period"))
		}
	}

	// This is required because otherwise the response would be ambiguous
	if len(p.FilterSubject) > 1 && !slices.Contains(p.GroupBy, "subject") {
		errs = append(errs, errors.New("multiple subject filters are only allowed with subject group by"))
	}

	// This is required because otherwise the response would be ambiguous
	if len(p.FilterCustomer) > 1 && !slices.Contains(p.GroupBy, "customer_id") {
		errs = append(errs, errors.New("multiple customer filters are only allowed with customer_id group by"))
	}

	// This is required for now because we don't support customer_id without a filter
	// To support this we need to map all subjects to customer_ids
	if slices.Contains(p.GroupBy, "customer_id") && len(p.FilterCustomer) == 0 {
		errs = append(errs, errors.New("customer filter is required with customer_id group by"))
	}

	if err := errors.Join(lo.Map(p.FilterCustomer, func(c Customer, _ int) error {
		return c.GetUsageAttribution().Validate()
	})...); err != nil {
		errs = append(errs, err)
	}

	// Validate the group by filters
	for _, filter := range p.FilterGroupBy {
		if err := filter.Validate(); err != nil {
			errs = append(errs, err)
		}
	}

	if p.FilterStoredAt != nil {
		if err := p.FilterStoredAt.Validate(); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return models.NewNillableGenericValidationError(errors.Join(errs...))
	}

	return nil
}
