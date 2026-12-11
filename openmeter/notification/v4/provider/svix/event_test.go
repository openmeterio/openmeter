package svix

import (
	"encoding/json"
	"maps"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	svixmodels "github.com/svix/svix-webhooks/v2/go/models"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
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

func TestGetEventResendTimestampBoundary(t *testing.T) {
	boundary := time.Date(2026, time.October, 22, 0, 0, 0, 123456000, time.UTC)

	type test struct {
		name                string
		offsets             []time.Duration
		persistedGeneration string
		wantState           v4.EventDeliveryStatusState
	}

	cases := []test{
		{
			name:                "empty observation remains sending",
			persistedGeneration: "2",
			wantState:           v4.EventDeliveryStatusStateSending,
		},
		{
			name:                "older and equal timestamps cannot complete resend",
			offsets:             []time.Duration{-time.Second, 0, 0},
			persistedGeneration: "2",
			wantState:           v4.EventDeliveryStatusStateSending,
		},
		{
			name:                "strictly newer timestamp completes resend regardless of list order",
			offsets:             []time.Duration{time.Microsecond, -time.Second, 0},
			persistedGeneration: "2",
			wantState:           v4.EventDeliveryStatusStateSuccess,
		},
		{
			name:                "lost resend response uses previous observation",
			offsets:             []time.Duration{0, time.Second},
			persistedGeneration: "1",
			wantState:           v4.EventDeliveryStatusStateSuccess,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Given a terminal previous dispatch and its persisted provider timestamp.
			fixture := newEventCancellationFixture(t, ulid.Make().String())
			destination := fixture.destinations[0]
			destination.DispatchGeneration = 2
			destination.EventDeliveryStatusProviderData = map[string]string{
				providerDataDispatchGeneration:    tc.persistedGeneration,
				providerDataLastObservedAttemptAt: boundary.Format(time.RFC3339Nano),
			}
			if tc.persistedGeneration == "2" {
				destination.EventDeliveryStatusProviderData[providerDataResendBaselineAt] = boundary.Format(time.RFC3339Nano)
			}

			original := maps.Clone(destination.EventDeliveryStatusProviderData)
			attempts := svixmodels.ListResponseMessageAttemptOut{Done: true}
			latest := boundary

			for _, offset := range tc.offsets {
				timestamp := boundary.Add(offset)
				if timestamp.After(latest) {
					latest = timestamp
				}

				attempts.Data = append(attempts.Data, svixmodels.MessageAttemptOut{
					Id:                 ulid.Make().String(),
					MsgId:              "msg_test",
					EndpointId:         "ep_a",
					Status:             svixmodels.MESSAGESTATUS_SUCCESS,
					StatusText:         svixmodels.MESSAGESTATUSTEXT_SUCCESS,
					Timestamp:          timestamp,
					ResponseStatusCode: http.StatusNoContent,
					Url:                "https://example.com/a",
				})
			}

			encoded, err := json.Marshal(attempts)
			require.NoError(t, err)

			transport := &cancellationTransport{
				responses: []cancellationResponse{
					fixture.message,
					fixture.endpoints,
					{
						status: http.StatusOK,
						body:   string(encoded),
					},
				},
			}
			p := newCancellationTestProvider(t, transport)

			// When observing the resend, keep history but classify only strictly newer attempts.
			result, err := p.GetEvent(t.Context(), notificationprovider.GetEventInput{
				Event:        fixture.event,
				Destinations: []notificationprovider.GetEventDestination{destination},
			})
			require.NoError(t, err)
			require.Len(t, result.Destinations, 1)

			// Then the boundary remains fixed, even when newer attempts are observed.
			actual := result.Destinations[0]
			require.NoError(t, actual.Error)
			require.Equal(t, tc.wantState, actual.State)
			require.Len(t, actual.Attempts, len(tc.offsets))
			require.Equal(t, map[string]string{
				providerDataDispatchGeneration:    "2",
				providerDataLastObservedAttemptAt: latest.Format(time.RFC3339Nano),
				providerDataResendBaselineAt:      boundary.Format(time.RFC3339Nano),
			}, actual.EventDeliveryStatusProviderData)
			require.Equal(t, original, destination.EventDeliveryStatusProviderData)
		})
	}
}
