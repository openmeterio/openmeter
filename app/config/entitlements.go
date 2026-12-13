package config

import (
	"errors"
	"log/slog"
	"time"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/openmeterio/openmeter/pkg/datetime"
	"github.com/openmeterio/openmeter/pkg/models"
)

type EntitlementsConfiguration struct {
	// GracePeriod represents a period of time in the current usage period during which values will not be snapshotted.
	// This in effect results in late events being included during this period.
	GracePeriod datetime.ISODurationString
	UsageCache  EntitlementUsageCacheConfiguration
}

type EntitlementUsageCacheConfiguration struct {
	Enabled            bool
	MinimumCachePeriod time.Duration
	MinRefreshInterval time.Duration
	MaxRefreshInterval time.Duration
	VisibilityDelay    time.Duration
	RefreshTimeout     time.Duration
	RefreshWorkers     int
	RefreshQueueSize   int
}

func (c EntitlementUsageCacheConfiguration) Validate() error {
	if !c.Enabled {
		return nil
	}

	var errs []error
	if c.MinimumCachePeriod <= 0 {
		errs = append(errs, errors.New("usage cache minimum cache period must be positive"))
	}

	if c.MinRefreshInterval <= 0 {
		errs = append(errs, errors.New("usage cache minimum refresh interval must be positive"))
	}

	if c.MaxRefreshInterval <= 0 {
		errs = append(errs, errors.New("usage cache maximum refresh interval must be positive"))
	}

	if c.MinRefreshInterval > c.MaxRefreshInterval {
		errs = append(errs, errors.New("usage cache minimum refresh interval must not exceed maximum refresh interval"))
	}

	if c.VisibilityDelay <= 0 {
		errs = append(errs, errors.New("usage cache visibility delay must be positive"))
	}

	if c.VisibilityDelay >= c.MinRefreshInterval {
		errs = append(errs, errors.New("usage cache visibility delay must be shorter than minimum refresh interval"))
	}

	if c.RefreshTimeout <= 0 {
		errs = append(errs, errors.New("usage cache refresh timeout must be positive"))
	}

	if c.RefreshWorkers <= 0 {
		errs = append(errs, errors.New("usage cache refresh workers must be positive"))
	}

	if c.RefreshQueueSize <= 0 {
		errs = append(errs, errors.New("usage cache refresh queue size must be positive"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

// Validate validates the configuration.
func (c EntitlementsConfiguration) Validate() error {
	if c.GracePeriod == "" {
		return errors.New("gracePeriod is required")
	}

	if p, err := c.GracePeriod.Parse(); err != nil {
		return errors.New("gracePeriod is invalid")
	} else if p.Sign() != 1 {
		return errors.New("gracePeriod must be positive")
	}

	return c.UsageCache.Validate()
}

func (c *EntitlementsConfiguration) GetGracePeriod() datetime.ISODuration {
	gracePeriod, err := c.GracePeriod.Parse()
	if err != nil {
		slog.Error("failed to parse grace period, using default of 1 day", "error", err)
		return datetime.NewISODuration(0, 0, 0, 1, 0, 0, 0)
	}

	return gracePeriod
}

func ConfigureEntitlements(v *viper.Viper, flags *pflag.FlagSet) {
	// Let's set the default grace period to 1 day so late events can arrive up to a day late and be included in balance calculations
	v.SetDefault("entitlements.gracePeriod", "P1D")
	v.SetDefault("entitlements.usageCache.enabled", false)
	v.SetDefault("entitlements.usageCache.minimumCachePeriod", 4*time.Hour)
	v.SetDefault("entitlements.usageCache.minRefreshInterval", 24*time.Hour)
	v.SetDefault("entitlements.usageCache.maxRefreshInterval", 72*time.Hour)
	v.SetDefault("entitlements.usageCache.visibilityDelay", 5*time.Minute)
	v.SetDefault("entitlements.usageCache.refreshTimeout", time.Minute)
	v.SetDefault("entitlements.usageCache.refreshWorkers", 16)
	v.SetDefault("entitlements.usageCache.refreshQueueSize", 8192)
}
