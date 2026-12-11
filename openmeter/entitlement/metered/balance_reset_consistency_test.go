package meteredentitlement_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/openmeterio/openmeter/openmeter/credit"
	"github.com/openmeterio/openmeter/openmeter/credit/balance"
	"github.com/openmeterio/openmeter/openmeter/credit/grant"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/framework/transaction"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestBalanceReadOverlappingReset(t *testing.T) {
	for _, tc := range []struct {
		name     string
		callerTx bool
	}{
		{"standalone read keeps its pre-reset view", false},
		{"caller transaction retries with the reset opening", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &balanceReadProbe{}
			_, deps := setupConnectorWithReadProbes(t, noop.NewTracerProvider().Tracer("test"), nil, probe)
			defer deps.Teardown()
			ctx := t.Context()
			now := clock.Now().UTC().Truncate(time.Minute)
			start := now.AddDate(0, 0, -12)
			resetAt := start.Add(time.Hour)
			grantAt := resetAt.Add(time.Hour)
			at := grantAt.Add(time.Hour)
			owner := createBalanceSnapshotOwner(t, deps, start)

			// Given 100 units of uncovered usage and a later grant that creates
			// a checkpoint-eligible breakpoint after the reset.
			deps.streamingConnector.AddSimpleEvent(meterSlug, 100, start.Add(time.Minute))
			_, err := deps.grantRepo.CreateGrant(ctx, grant.RepoCreateInput{Namespace: owner.Namespace, OwnerID: owner.ID, Amount: 10, EffectiveAt: grantAt})
			require.NoError(t, err)
			before, err := deps.creditConnector.GetBalanceAt(credit.WithoutBalanceSnapshotWrites(ctx), owner, at)
			require.NoError(t, err)
			require.Equal(t, 90.0, before.Snapshot.Overage)

			probe.afterSnapshot = func() {
				// Commit on a second connection after the reader selects its opening.
				reset, err := deps.creditConnector.ResetUsageForOwner(ctx, owner, credit.ResetUsageForOwnerParams{At: resetAt, PreserveOverage: true})
				require.NoError(t, err)
				require.Equal(t, 100.0, reset.Overage)
			}

			read := func(ctx context.Context) (credit.BalanceAtResult, error) {
				return deps.creditConnector.GetBalanceAt(ctx, owner, at)
			}
			var result credit.BalanceAtResult
			if tc.callerTx {
				result, err = transaction.Run(ctx, deps.grantRepo, read)
			} else {
				result, err = read(ctx)
			}

			require.NoError(t, err)
			require.Nil(t, probe.afterSnapshot)

			// Then the overage survives in either consistent view. A pre-reset read
			// must also leave the reset's checkpoint as the latest one.
			require.Equal(t, 90.0, result.Snapshot.Overage)
			saved, err := deps.balanceSnapshotService.GetLatestValidAt(ctx, owner, at)
			require.NoError(t, err)
			if tc.callerTx {
				require.True(t, result.PeriodStart.Equal(resetAt))
				require.True(t, saved.At.Equal(grantAt))
			} else {
				require.True(t, result.PeriodStart.Equal(start))
				require.True(t, saved.At.Equal(resetAt))
			}

			after, err := deps.creditConnector.GetBalanceAt(credit.WithoutBalanceSnapshotWrites(ctx), owner, at)
			require.NoError(t, err)
			require.True(t, after.PeriodStart.Equal(resetAt))
			require.Equal(t, 90.0, after.Snapshot.Overage)
			require.Zero(t, after.Snapshot.UsageSnapshot.Usage)
		})
	}
}

// Ent's transaction clients don't inherit root-client interceptors, so the test
// observes repository calls directly.
type balanceReadProbe struct {
	entitlements, grants, snapshots int
	snapshotErr                     error
	afterEntitlement, afterSnapshot func()
}

type observedEntitlementRepo struct {
	entitlement.EntitlementRepo
	probe *balanceReadProbe
}

func (r *observedEntitlementRepo) GetEntitlement(ctx context.Context, id models.NamespacedID) (*entitlement.Entitlement, error) {
	r.probe.entitlements++
	value, err := r.EntitlementRepo.GetEntitlement(ctx, id)
	if after := r.probe.afterEntitlement; err == nil && after != nil {
		r.probe.afterEntitlement = nil
		after()
	}

	return value, err
}

type observedGrantRepo struct {
	grant.Repo
	probe *balanceReadProbe
}

func (r *observedGrantRepo) Self() grant.Repo { return r }
func (r *observedGrantRepo) WithTx(ctx context.Context, tx *entutils.TxDriver) grant.Repo {
	return &observedGrantRepo{r.Repo.WithTx(ctx, tx), r.probe}
}

func (r *observedGrantRepo) ListActiveGrantsBetween(ctx context.Context, id models.NamespacedID, from, to time.Time) ([]grant.Grant, error) {
	r.probe.grants++
	return r.Repo.ListActiveGrantsBetween(ctx, id, from, to)
}

type observedSnapshots struct {
	balance.SnapshotService
	probe *balanceReadProbe
}

func (s *observedSnapshots) GetLatestValidAt(ctx context.Context, id models.NamespacedID, at time.Time) (balance.Snapshot, error) {
	s.probe.snapshots++
	if s.probe.snapshotErr != nil {
		return balance.Snapshot{}, s.probe.snapshotErr
	}

	opening, err := s.SnapshotService.GetLatestValidAt(ctx, id, at)
	if after := s.probe.afterSnapshot; after != nil {
		s.probe.afterSnapshot = nil
		after()
	}

	return opening, err
}
