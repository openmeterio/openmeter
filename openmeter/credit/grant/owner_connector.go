package grant

import (
	"context"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/unitconfig"
	"github.com/openmeterio/openmeter/openmeter/streaming"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// OwnerPeriods resolves boundaries from the loaded owner without another storage read.
type OwnerPeriods interface {
	ResetCount() int
	GetUsagePeriodStartAt(at time.Time) (time.Time, error)
	GetResetTimelineInclusive(period timeutil.ClosedPeriod) (timeutil.SimpleTimeline, error)
}

type Owner struct {
	models.NamespacedID
	Meter              meter.Meter
	DefaultQueryParams streaming.QueryParams
	ResetBehavior      ResetBehavior
	StreamingCustomer  streaming.Customer
	MeasureUsageFrom   time.Time
	Periods            OwnerPeriods
	// UsageCacheIdentifier identifies whose usage is cached, e.g. entitlements/<id>.
	// An empty identifier disables caching for this owner. The cache key also
	// includes the customer's subjects, meter query, and phase start.
	UsageCacheIdentifier string

	// UnitConfig, when set, is the rate card's UnitConfig snapshotted onto this
	// owner's entitlement. ConvertUsage uses it to map raw metered usage into the
	// unit the entitlement's limit and grants are authored in. Nil means identity
	// (no unit_config, or the unitConfig feature is disabled), so balances are
	// byte-identical to pre-UnitConfig behavior. It is the leaf unitconfig DTO, not
	// productcatalog, so credit can reference it without an import cycle.
	UnitConfig *unitconfig.UnitConfig
}

// ConvertUsage maps a raw metered usage value into the owner's billing unit using
// its UnitConfig — conversion only, no rounding, so balance checks always use the
// precise value. Returns the raw value unchanged when the owner has no UnitConfig.
func (o Owner) ConvertUsage(rawUsage float64) float64 {
	if o.UnitConfig == nil {
		return rawUsage
	}

	converted, _ := o.UnitConfig.Apply(alpacadecimal.NewFromFloat(rawUsage))

	return converted.InexactFloat64()
}

type EndCurrentUsagePeriodParams struct {
	At           time.Time
	RetainAnchor bool
}

type OwnerMeter struct {
	Meter         meter.Meter
	DefaultParams streaming.QueryParams
}

type ResetBehavior struct {
	PreserveOverage bool
}

type OwnerConnector interface {
	CountResets(context.Context, models.NamespacedID) (int, error)
	DescribeOwner(ctx context.Context, id models.NamespacedID) (Owner, error)
	// Returns all manual and programmatic reset times effective for any time in the period (start and end inclusive)
	// "reset times effective" means that:
	// let LR(t Time) be the last reset time before t
	// GetResetTimelineInclusive(period) = for t in [period.From, period.To]: LR(t)
	// This means, the first time can be before the input period (except if the start of the period is a reset itself)
	GetResetTimelineInclusive(ctx context.Context, id models.NamespacedID, period timeutil.ClosedPeriod) (timeutil.SimpleTimeline, error)
	GetUsagePeriodStartAt(ctx context.Context, id models.NamespacedID, at time.Time) (time.Time, error)
	GetStartOfMeasurement(ctx context.Context, id models.NamespacedID) (time.Time, error)

	EndCurrentUsagePeriod(ctx context.Context, id models.NamespacedID, params EndCurrentUsagePeriodParams) error
	LockOwnerForTx(ctx context.Context, id models.NamespacedID, wait bool) error
}

type OwnerNotFoundError struct {
	Owner          models.NamespacedID
	AttemptedOwner string
}

func (e OwnerNotFoundError) Error() string {
	return fmt.Sprintf("Owner %s not found in namespace %s, attempted to find as %s", e.Owner.ID, e.Owner.Namespace, e.AttemptedOwner)
}

func NewOwnerNotFoundError(owner models.NamespacedID, attemptedOwner string) error {
	return models.NewGenericNotFoundError(OwnerNotFoundError{
		Owner:          owner,
		AttemptedOwner: attemptedOwner,
	})
}
