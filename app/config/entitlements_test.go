package config

import (
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestEntitlementUsageCacheRefreshBounds(t *testing.T) {
	// Given the registered defaults, both new settings must reach the decoded config.
	v := viper.New()
	ConfigureEntitlements(v, pflag.NewFlagSet("test", pflag.ContinueOnError))
	var configured struct{ Entitlements EntitlementsConfiguration }
	require.NoError(t, v.Unmarshal(&configured, viper.DecodeHook(DecodeHook())))
	require.Equal(t, 24*time.Hour, configured.Entitlements.UsageCache.MinRefreshInterval)
	require.Equal(t, 72*time.Hour, configured.Entitlements.UsageCache.MaxRefreshInterval)
	require.False(t, v.IsSet("entitlements.usageCache.refreshInterval"))

	// When deployments override the bounds, neither value is replaced by a default.
	v.Set("entitlements.usageCache.enabled", true)
	v.Set("entitlements.usageCache.minRefreshInterval", "12h")
	v.Set("entitlements.usageCache.maxRefreshInterval", "48h")
	require.NoError(t, v.Unmarshal(&configured, viper.DecodeHook(DecodeHook())))
	require.Equal(t, 12*time.Hour, configured.Entitlements.UsageCache.MinRefreshInterval)
	require.Equal(t, 48*time.Hour, configured.Entitlements.UsageCache.MaxRefreshInterval)
	require.NoError(t, configured.Entitlements.UsageCache.Validate())
}

func TestEntitlementUsageCacheConfigurationValidate(t *testing.T) {
	for _, tc := range []struct {
		name          string
		setup         func(*EntitlementUsageCacheConfiguration)
		errorContains string
	}{
		{name: "disabled needs no settings", setup: func(c *EntitlementUsageCacheConfiguration) { *c = EntitlementUsageCacheConfiguration{} }},
		{name: "enabled with valid settings", setup: func(*EntitlementUsageCacheConfiguration) {}},
		{name: "equal bounds disable jitter", setup: func(c *EntitlementUsageCacheConfiguration) { c.MaxRefreshInterval = c.MinRefreshInterval }},
		{name: "negative minimum refresh interval", setup: func(c *EntitlementUsageCacheConfiguration) { c.MinRefreshInterval = -time.Second }, errorContains: "minimum refresh interval must be positive"},
		{name: "missing refresh interval", setup: func(c *EntitlementUsageCacheConfiguration) { c.MinRefreshInterval = 0 }, errorContains: "minimum refresh interval must be positive"},
		{name: "missing visibility delay", setup: func(c *EntitlementUsageCacheConfiguration) { c.VisibilityDelay = 0 }, errorContains: "visibility delay must be positive"},
		{name: "equal durations", setup: func(c *EntitlementUsageCacheConfiguration) { c.VisibilityDelay = c.MinRefreshInterval }, errorContains: "visibility delay must be shorter than minimum refresh interval"},
		{name: "visibility delay exceeds refresh interval", setup: func(c *EntitlementUsageCacheConfiguration) { c.VisibilityDelay = 2 * c.MinRefreshInterval }, errorContains: "visibility delay must be shorter than minimum refresh interval"},
		{name: "zero maximum refresh interval", setup: func(c *EntitlementUsageCacheConfiguration) { c.MaxRefreshInterval = 0 }, errorContains: "maximum refresh interval must be positive"},
		{name: "negative maximum refresh interval", setup: func(c *EntitlementUsageCacheConfiguration) { c.MaxRefreshInterval = -time.Second }, errorContains: "maximum refresh interval must be positive"},
		{name: "reversed refresh bounds", setup: func(c *EntitlementUsageCacheConfiguration) { c.MinRefreshInterval = c.MaxRefreshInterval + time.Second }, errorContains: "minimum refresh interval must not exceed maximum refresh interval"},
		{name: "zero minimum period", setup: func(c *EntitlementUsageCacheConfiguration) { c.MinimumCachePeriod = 0 }, errorContains: "minimum cache period must be positive"},
		{name: "negative minimum period", setup: func(c *EntitlementUsageCacheConfiguration) { c.MinimumCachePeriod = -time.Second }, errorContains: "minimum cache period must be positive"},
		{name: "zero timeout", setup: func(c *EntitlementUsageCacheConfiguration) { c.RefreshTimeout = 0 }, errorContains: "refresh timeout must be positive"},
		{name: "negative timeout", setup: func(c *EntitlementUsageCacheConfiguration) { c.RefreshTimeout = -time.Second }, errorContains: "refresh timeout must be positive"},
		{name: "zero workers", setup: func(c *EntitlementUsageCacheConfiguration) { c.RefreshWorkers = 0 }, errorContains: "refresh workers must be positive"},
		{name: "negative workers", setup: func(c *EntitlementUsageCacheConfiguration) { c.RefreshWorkers = -1 }, errorContains: "refresh workers must be positive"},
		{name: "zero queue size", setup: func(c *EntitlementUsageCacheConfiguration) { c.RefreshQueueSize = 0 }, errorContains: "refresh queue size must be positive"},
		{name: "negative queue size", setup: func(c *EntitlementUsageCacheConfiguration) { c.RefreshQueueSize = -1 }, errorContains: "refresh queue size must be positive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := EntitlementUsageCacheConfiguration{
				Enabled:            true,
				MinRefreshInterval: time.Hour,
				MaxRefreshInterval: time.Hour,
				VisibilityDelay:    time.Minute,
				MinimumCachePeriod: 24 * time.Hour,
				RefreshTimeout:     time.Minute,
				RefreshWorkers:     16,
				RefreshQueueSize:   8192,
			}
			tc.setup(&config)
			err := config.Validate()
			if tc.errorContains != "" {
				require.ErrorContains(t, err, tc.errorContains)
				return
			}

			require.NoError(t, err)
		})
	}
}
