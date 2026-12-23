package balanceworker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
)

func TestDeleteSnapshotIsPublishedOnRetryAfterPublishFailure(t *testing.T) {
	// Given a deleted entitlement whose first snapshot publication fails.
	f := newScheduledWorkerFixture(t)
	f.entitlements.entity.DeletedAt = lo.ToPtr(time.Now())
	f.transport.beforePublish = func(_ context.Context, attempt int32) error {
		if attempt == 1 {
			return errors.New("temporary publish failure")
		}

		return nil
	}
	opts := []handleOption{
		WithSnapshotSource("test"),
		WithEventAt(time.Now()),
		WithSourceOperation(snapshot.ValueOperationDelete),
	}

	// When the first delivery fails, nothing is published.
	require.ErrorContains(t, f.worker.handleEntitlementEvent(t.Context(), f.id, opts...), "temporary publish failure")
	require.Empty(t, f.snapshots(t))

	// Then the redelivery still publishes the delete snapshot.
	require.NoError(t, f.worker.handleEntitlementEvent(t.Context(), f.id, opts...))
	snapshots := f.snapshots(t)
	require.Len(t, snapshots, 1)
	require.Equal(t, snapshot.ValueOperationDelete, snapshots[0].Operation)
}
