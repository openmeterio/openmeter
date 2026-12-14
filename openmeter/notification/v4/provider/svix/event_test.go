package svix

import (
	"maps"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	notificationprovider "github.com/openmeterio/openmeter/openmeter/notification/v4/provider"
)

func TestResolveResendBaseline(t *testing.T) {
	const previous = "2026-10-22T00:00:00.123456789Z"
	const latest = "2026-10-22T00:01:00Z"

	type test struct {
		name       string
		generation int
		data       map[string]string
		baseline   string
		wantError  string
	}

	cases := []test{
		{
			name:       "previous generation observation",
			generation: 2,
			data: map[string]string{
				providerDataDispatchGeneration:    "1",
				providerDataLastObservedAttemptAt: previous,
			},
			baseline: previous,
		},
		{
			name:       "same generation preserves baseline",
			generation: 2,
			data: map[string]string{
				providerDataDispatchGeneration:    "2",
				providerDataLastObservedAttemptAt: latest,
				providerDataResendBaselineAt:      previous,
			},
			baseline: previous,
		},
		{
			name:       "next generation uses latest observation",
			generation: 3,
			data: map[string]string{
				providerDataDispatchGeneration:    "2",
				providerDataLastObservedAttemptAt: latest,
				providerDataResendBaselineAt:      previous,
			},
			baseline: latest,
		},
		{
			name:       "maximum generation",
			generation: math.MaxInt32,
			data: map[string]string{
				providerDataDispatchGeneration:    "2147483646",
				providerDataLastObservedAttemptAt: previous,
			},
			baseline: previous,
		},
		{
			name:       "offset normalized to UTC",
			generation: 2,
			data: map[string]string{
				providerDataDispatchGeneration:    "1",
				providerDataLastObservedAttemptAt: "2026-10-22T01:01:00+01:00",
			},
			baseline: latest,
		},
		{
			name:       "negative generation",
			generation: -1,
			wantError:  "invalid resend generation",
		},
		{
			name:       "overflow generation",
			generation: math.MaxInt32 + 1,
			wantError:  "invalid resend generation",
		},
		{
			name:      "zero generation",
			wantError: "invalid resend generation",
		},
		{
			name:       "initial generation",
			generation: 1,
			wantError:  "invalid resend generation",
		},
		{
			name:       "missing generation",
			generation: 2,
			wantError:  "invalid observation generation",
		},
		{
			name:       "stale generation",
			generation: 3,
			data:       map[string]string{providerDataDispatchGeneration: "1"},
			wantError:  "invalid observation generation",
		},
		{
			name:       "future generation",
			generation: 2,
			data:       map[string]string{providerDataDispatchGeneration: "3"},
			wantError:  "invalid observation generation",
		},
		{
			name:       "missing observation",
			generation: 2,
			data:       map[string]string{providerDataDispatchGeneration: "1"},
			wantError:  "invalid resend baseline",
		},
		{
			name:       "missing baseline does not fall back to observation",
			generation: 2,
			data: map[string]string{
				providerDataDispatchGeneration:    "2",
				providerDataLastObservedAttemptAt: latest,
			},
			wantError: "invalid resend baseline",
		},
		{
			name:       "malformed timestamp",
			generation: 2,
			data: map[string]string{
				providerDataDispatchGeneration:    "1",
				providerDataLastObservedAttemptAt: "not a timestamp",
			},
			wantError: "invalid resend baseline",
		},
		{
			name:       "zero timestamp",
			generation: 2,
			data: map[string]string{
				providerDataDispatchGeneration:    "1",
				providerDataLastObservedAttemptAt: "0001-01-01T00:00:00Z",
			},
			wantError: "invalid resend baseline",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := maps.Clone(tc.data)

			baseline, err := resolveResendBaseline(notificationprovider.GetEventDestination{
				DispatchGeneration:              tc.generation,
				EventDeliveryStatusProviderData: tc.data,
			})
			require.Equal(t, original, tc.data)

			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.True(t, baseline.IsZero())

				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.baseline, baseline.Format(time.RFC3339Nano))
		})
	}
}
