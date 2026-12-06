package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEntitlementUsageCacheConfigurationValidate(t *testing.T) {
	for _, tc := range []struct {
		name          string
		config        EntitlementUsageCacheConfiguration
		errorContains string
	}{
		{
			name: "disabled needs no durations",
		},
		{
			name: "enabled with valid durations",
			config: EntitlementUsageCacheConfiguration{
				Enabled:         true,
				RefreshInterval: time.Hour,
				VisibilityDelay: time.Minute,
			},
		},
		{
			name: "missing refresh interval",
			config: EntitlementUsageCacheConfiguration{
				Enabled:         true,
				VisibilityDelay: time.Minute,
			},
			errorContains: "refresh interval must be positive",
		},
		{
			name: "missing visibility delay",
			config: EntitlementUsageCacheConfiguration{
				Enabled:         true,
				RefreshInterval: time.Hour,
			},
			errorContains: "visibility delay must be positive",
		},
		{
			name: "equal durations",
			config: EntitlementUsageCacheConfiguration{
				Enabled:         true,
				RefreshInterval: time.Hour,
				VisibilityDelay: time.Hour,
			},
			errorContains: "visibility delay must be shorter than refresh interval",
		},
		{
			name: "visibility delay exceeds refresh interval",
			config: EntitlementUsageCacheConfiguration{
				Enabled:         true,
				RefreshInterval: time.Minute,
				VisibilityDelay: time.Hour,
			},
			errorContains: "visibility delay must be shorter than refresh interval",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.config.Validate()
			if tc.errorContains != "" {
				require.ErrorContains(t, err, tc.errorContains)
				return
			}

			require.NoError(t, err)
		})
	}
}
