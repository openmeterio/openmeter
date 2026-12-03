package notification

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/notification"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// eventCreationFailureService injects notification write failures while keeping
// rule matching, deduplication, and successful writes backed by the real service.
type eventCreationFailureService struct {
	notification.Service
	failures map[notification.EventType]error
	attempts []notification.EventType
}

func (s *eventCreationFailureService) CreateEvent(ctx context.Context, input notification.CreateEventInput) (*notification.Event, error) {
	s.attempts = append(s.attempts, input.Type)
	if err := s.failures[input.Type]; err != nil {
		return nil, err
	}

	return s.Service.CreateEvent(ctx, input)
}

func (s *EntitlementResetHandlerTestSuite) TestIndependentSnapshotHandling(t *testing.T) {
	thresholdErr := errors.New("threshold event write failed")
	resetErr := errors.New("reset event write failed")

	for _, test := range []struct {
		name             string
		thresholdFailure error
		resetFailure     error
		persistedTypes   []notification.EventType
	}{
		{
			name:             "threshold failure still creates reset event",
			thresholdFailure: thresholdErr,
			persistedTypes:   []notification.EventType{notification.EventTypeEntitlementReset},
		},
		{
			name:           "reset failure preserves threshold event",
			resetFailure:   resetErr,
			persistedTypes: []notification.EventType{notification.EventTypeBalanceThreshold},
		},
		{
			name:             "both failures are returned",
			thresholdFailure: thresholdErr,
			resetFailure:     resetErr,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()

			// given a reset snapshot that matches both notification types and selected write failures
			s.setupResetNamespace(ctx, t, 1)
			service := &eventCreationFailureService{
				Service: s.Env.Notification(),
				failures: map[notification.EventType]error{
					notification.EventTypeBalanceThreshold: test.thresholdFailure,
					notification.EventTypeEntitlementReset: test.resetFailure,
				},
			}
			s.handler.Notification = service

			event := s.newResetSnapshot(s.feature, ulid.Make().String(), timeutil.ClosedPeriod{
				From: time.Now().Add(-time.Minute).Truncate(time.Second),
				To:   time.Now().Add(24 * time.Hour).Truncate(time.Second),
			})
			event.Value.Balance = lo.ToPtr(4.0)
			event.Value.Usage = lo.ToPtr(96.0)

			// when the consumer handles the snapshot
			err := s.handler.Handle(ctx, event)

			// then each handler is attempted and every failure remains available for retry
			require.Error(t, err)
			if test.thresholdFailure != nil {
				require.ErrorIs(t, err, test.thresholdFailure)
			}

			if test.resetFailure != nil {
				require.ErrorIs(t, err, test.resetFailure)
			}

			require.Equal(t, []notification.EventType{
				notification.EventTypeBalanceThreshold,
				notification.EventTypeEntitlementReset,
			}, service.attempts)

			persisted, err := s.Env.Notification().ListEvents(ctx, notification.ListEventsInput{
				Namespaces: []string{s.namespace},
			})
			require.NoError(t, err)
			require.ElementsMatch(t, test.persistedTypes, lo.Map(persisted.Items, func(event notification.Event, _ int) notification.EventType {
				return event.Type
			}))

			// when the source snapshot is retried after the write failures recover
			service.failures = nil
			service.attempts = nil
			require.NoError(t, s.handler.Handle(ctx, event))

			// then both events exist, without recreating the event from a successful first attempt
			retried, err := s.Env.Notification().ListEvents(ctx, notification.ListEventsInput{
				Namespaces: []string{s.namespace},
			})
			require.NoError(t, err)
			require.ElementsMatch(t, []notification.EventType{
				notification.EventTypeBalanceThreshold,
				notification.EventTypeEntitlementReset,
			}, lo.Map(retried.Items, func(event notification.Event, _ int) notification.EventType {
				return event.Type
			}))
			for _, existing := range persisted.Items {
				require.Contains(t, lo.Map(retried.Items, func(event notification.Event, _ int) string {
					return event.ID
				}), existing.ID)
			}

			require.Len(t, service.attempts, 2-len(persisted.Items))
		})
	}
}
