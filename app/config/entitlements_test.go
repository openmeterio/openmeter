package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEntitlementUsageCacheConfigurationValidate(t *testing.T) {
	for _, tc := range []struct {
		name          string
		setup         func(*EntitlementUsageCacheConfiguration)
		errorContains string
	}{
		{name: "disabled needs no settings", setup: func(c *EntitlementUsageCacheConfiguration) { *c = EntitlementUsageCacheConfiguration{} }},
		{name: "enabled with valid settings", setup: func(*EntitlementUsageCacheConfiguration) {}},
		{name: "missing refresh interval", setup: func(c *EntitlementUsageCacheConfiguration) { c.RefreshInterval = 0 }, errorContains: "refresh interval must be positive"},
		{name: "missing visibility delay", setup: func(c *EntitlementUsageCacheConfiguration) { c.VisibilityDelay = 0 }, errorContains: "visibility delay must be positive"},
		{name: "equal durations", setup: func(c *EntitlementUsageCacheConfiguration) { c.VisibilityDelay = c.RefreshInterval }, errorContains: "visibility delay must be shorter than refresh interval"},
		{name: "visibility delay exceeds refresh interval", setup: func(c *EntitlementUsageCacheConfiguration) { c.VisibilityDelay = 2 * c.RefreshInterval }, errorContains: "visibility delay must be shorter than refresh interval"},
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
				RefreshInterval:    time.Hour,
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
