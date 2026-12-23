package lockr

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/pkg/framework/pgdriver"
)

func newTestSessionLocker(t *testing.T, dbConn string, opts ...pgdriver.Option) *SessionLocker {
	t.Helper()

	postgresDriver, err := pgdriver.NewPostgresDriver(t.Context(), dbConn, opts...)
	if err != nil {
		t.Fatalf("failed to get postgres driver: %s", err)
	}

	t.Cleanup(func() {
		if err := postgresDriver.Close(); err != nil {
			t.Errorf("failed to close postgres driver: %v", err)
		}
	})

	locker, err := NewSessionLockr(SessionLockerConfig{
		Logger:         testutils.NewLogger(t),
		PostgresDriver: postgresDriver,
	})
	require.NoError(t, err)

	return locker
}

func Test_SessionLocker(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEmpty)
	t.Cleanup(func() {
		testDB.Close(t)
	})

	t.Run("Lock and release", func(t *testing.T) {
		locker := newTestSessionLocker(t, testDB.URL)

		err := locker.Start(t.Context())
		require.NoError(t, err)
		defer locker.Close()

		k, err := NewKey("test", "lock-release")
		require.NoError(t, err)

		releaser, err := locker.Lock(t.Context(), k)
		require.NoError(t, err)
		require.NotNil(t, releaser)

		err = releaser(t.Context())
		require.NoError(t, err)
	})

	t.Run("TryLock and release", func(t *testing.T) {
		locker := newTestSessionLocker(t, testDB.URL)

		err := locker.Start(t.Context())
		require.NoError(t, err)
		defer locker.Close()

		k, err := NewKey("test", "trylock-release")
		require.NoError(t, err)

		releaser, err := locker.TryLock(t.Context(), k)
		require.NoError(t, err)
		require.NotNil(t, releaser)

		err = releaser(t.Context())
		require.NoError(t, err)
	})

	t.Run("Same session can acquire the same lock twice", func(t *testing.T) {
		locker := newTestSessionLocker(t, testDB.URL)

		err := locker.Start(t.Context())
		require.NoError(t, err)
		defer locker.Close()

		k, err := NewKey("test", "reentrant")
		require.NoError(t, err)

		releaser1, err := locker.Lock(t.Context(), k)
		require.NoError(t, err)

		releaser2, err := locker.Lock(t.Context(), k)
		require.NoError(t, err)

		// PostgreSQL session-level advisory locks are reentrant: each acquisition
		// increments a counter and requires a matching unlock to fully release.
		require.NoError(t, releaser2(t.Context()))
		require.NoError(t, releaser1(t.Context()))
	})

	t.Run("Close releases outstanding reentrant locks", func(t *testing.T) {
		// Given two independent sessions and a lock held twice by the first.
		holder := newTestSessionLocker(t, testDB.URL)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		require.NoError(t, holder.Start(ctx))
		defer holder.Close()

		contender := newTestSessionLocker(t, testDB.URL)
		require.NoError(t, contender.Start(t.Context()))
		defer contender.Close()

		key, err := NewKey("test", "close-reentrant")
		require.NoError(t, err)

		for range 2 {
			_, err := holder.Lock(ctx, key)
			require.NoError(t, err)
		}

		_, err = contender.TryLock(t.Context(), key)
		require.ErrorIs(t, err, ErrNoLockAcquired)

		// When the job is canceled and closes without calling either releaser.
		cancel()
		holder.Close()

		// Then the other session can acquire the key while the first pool is still open.
		release, err := contender.TryLock(t.Context(), key)
		require.NoError(t, err)

		require.NoError(t, release(t.Context()))
	})

	t.Run("Close after a canceled operation", func(t *testing.T) {
		type test struct {
			name    string
			release bool
		}

		cases := []test{
			{name: "release the held key", release: true},
			{name: "try to acquire another key", release: false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// Given a fresh session holding a lock and an independent contender.
				holder := newTestSessionLocker(t, testDB.URL)
				require.NoError(t, holder.Start(t.Context()))
				defer holder.Close()

				contender := newTestSessionLocker(t, testDB.URL)
				require.NoError(t, contender.Start(t.Context()))
				defer contender.Close()

				key, err := NewKey("test", "canceled-operation")
				require.NoError(t, err)

				release, err := holder.Lock(t.Context(), key)
				require.NoError(t, err)

				// When the first unlock or try-lock uses an already-canceled context.
				ctx, cancel := context.WithCancel(t.Context())
				cancel()

				if tc.release {
					err = release(ctx)
				} else {
					_, err = holder.TryLockWithScopes(ctx, "test", "another-key")
				}

				assert.ErrorIs(t, err, context.Canceled)

				// Then the original lock stays held until Close, even with the pool open.
				_, err = contender.TryLock(t.Context(), key)
				require.ErrorIs(t, err, ErrNoLockAcquired)

				holder.Close()

				unlock, err := contender.TryLock(t.Context(), key)
				require.NoError(t, err)

				require.NoError(t, unlock(t.Context()))
			})
		}
	})

	t.Run("Failed cleanup discards the locked session", func(t *testing.T) {
		// Given an active session holding a lock.
		holder := newTestSessionLocker(t, testDB.URL)
		require.NoError(t, holder.Start(t.Context()))
		defer holder.Close()

		key, err := NewKey("test", "cleanup-failure")
		require.NoError(t, err)

		_, err = holder.Lock(t.Context(), key)
		require.NoError(t, err)

		// When cleanup runs out of time before it can unlock the session.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err = holder.releaseSessionLocks(ctx)
		require.ErrorIs(t, err, context.Canceled)

		// Then PostgreSQL releases the lock even before the pool lease is returned.
		contender := newTestSessionLocker(t, testDB.URL)
		require.NoError(t, contender.Start(t.Context()))
		defer contender.Close()

		waitCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()

		release, err := contender.Lock(waitCtx, key)
		require.NoError(t, err)

		require.NoError(t, release(t.Context()))
	})

	t.Run("TryLock fails when lock is held by another session", func(t *testing.T) {
		locker1 := newTestSessionLocker(t, testDB.URL)

		err := locker1.Start(t.Context())
		require.NoError(t, err)
		defer locker1.Close()

		locker2 := newTestSessionLocker(t, testDB.URL)

		err = locker2.Start(t.Context())
		require.NoError(t, err)
		defer locker2.Close()

		k, err := NewKey("test", "trylock-contention")
		require.NoError(t, err)

		// Session 1 acquires the lock
		releaser, err := locker1.Lock(t.Context(), k)
		require.NoError(t, err)

		// Session 2 tries to acquire the same lock non-blocking
		_, err = locker2.TryLock(t.Context(), k)
		require.ErrorIs(t, err, ErrNoLockAcquired)

		// After session 1 releases, session 2 can acquire
		require.NoError(t, releaser(t.Context()))

		releaser2, err := locker2.TryLock(t.Context(), k)
		require.NoError(t, err)
		require.NoError(t, releaser2(t.Context()))
	})

	t.Run("Different keys do not conflict", func(t *testing.T) {
		locker1 := newTestSessionLocker(t, testDB.URL)

		err := locker1.Start(t.Context())
		require.NoError(t, err)
		defer locker1.Close()

		locker2 := newTestSessionLocker(t, testDB.URL)

		err = locker2.Start(t.Context())
		require.NoError(t, err)
		defer locker2.Close()

		key1, err := NewKey("test", "key-a")
		require.NoError(t, err)

		key2, err := NewKey("test", "key-b")
		require.NoError(t, err)

		// Both sessions acquire different locks concurrently
		releaser1, err := locker1.Lock(t.Context(), key1)
		require.NoError(t, err)

		releaser2, err := locker2.Lock(t.Context(), key2)
		require.NoError(t, err)

		require.NoError(t, releaser1(t.Context()))
		require.NoError(t, releaser2(t.Context()))
	})

	t.Run("Lock blocks until released by another session", func(t *testing.T) {
		locker1 := newTestSessionLocker(t, testDB.URL)

		err := locker1.Start(t.Context())
		require.NoError(t, err)
		defer locker1.Close()

		locker2 := newTestSessionLocker(t, testDB.URL)

		err = locker2.Start(t.Context())
		require.NoError(t, err)
		defer locker2.Close()

		k, err := NewKey("test", "blocking")
		require.NoError(t, err)

		// Session 1 acquires the lock
		releaser1, err := locker1.Lock(t.Context(), k)
		require.NoError(t, err)

		// Track ordering of operations
		events := make(chan string, 4)

		var wg sync.WaitGroup
		wg.Add(1)

		waitCh := make(chan int)

		// Session 2 blocks trying to acquire the same lock
		go func() {
			defer wg.Done()

			events <- "s2 waiting"
			time.Sleep(50 * time.Millisecond)
			close(waitCh)

			releaser2, err := locker2.Lock(t.Context(), k)
			assert.NoError(t, err)
			events <- "s2 acquired"

			if releaser2 != nil {
				assert.NoError(t, releaser2(t.Context()))
			}
		}()

		// Wait until session 2 is blocked
		assert.Eventually(t, func() bool {
			select {
			case <-waitCh:
				return true
			default:
				t.Log("waiting for session 2 to block")
				return false
			}
		}, time.Second, 10*time.Millisecond)

		events <- "s1 releasing"
		require.NoError(t, releaser1(t.Context()))

		wg.Wait()
		close(events)

		var results []string
		for e := range events {
			results = append(results, e)
		}

		require.Equal(t, []string{"s2 waiting", "s1 releasing", "s2 acquired"}, results)
	})

	t.Run("Lock respects context cancellation", func(t *testing.T) {
		locker1 := newTestSessionLocker(t, testDB.URL)

		err := locker1.Start(t.Context())
		require.NoError(t, err)

		defer locker1.Close()

		locker2 := newTestSessionLocker(t, testDB.URL)

		err = locker2.Start(t.Context())
		require.NoError(t, err)
		defer locker2.Close()

		k, err := NewKey("test", "ctx-cancel")
		require.NoError(t, err)

		// Session 1 holds the lock
		releaser, err := locker1.Lock(t.Context(), k)
		require.NoError(t, err)

		t.Cleanup(func() {
			_ = releaser(t.Context())
		})

		// Session 2 tries to acquire with a short-lived context
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()

		_, err = locker2.Lock(ctx, k)
		require.Error(t, err)
	})

	t.Run("Canceling a blocked wait reports loss of the entire session", func(t *testing.T) {
		// Given two sessions that each hold a different lock.
		holder := newTestSessionLocker(t, testDB.URL)
		require.NoError(t, holder.Start(t.Context()))
		defer holder.Close()

		blocker := newTestSessionLocker(t, testDB.URL)
		require.NoError(t, blocker.Start(t.Context()))
		defer blocker.Close()

		release, err := holder.LockWithScopes(t.Context(), "held")
		require.NoError(t, err)

		_, err = blocker.LockWithScopes(t.Context(), "blocked")
		require.NoError(t, err)

		var pid int
		err = holder.conn.QueryRowContext(t.Context(), "SELECT pg_backend_pid()").Scan(&pid)
		require.NoError(t, err)

		// When PostgreSQL confirms the second acquisition is blocked, cancel it.
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		result := make(chan error, 1)
		go func() {
			_, err := holder.LockWithScopes(ctx, "blocked")
			result <- err
		}()

		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var waiting bool
			err := blocker.conn.QueryRowContext(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1))", pid).Scan(&waiting)
			require.NoError(c, err)
			require.True(c, waiting)
		}, 5*time.Second, 10*time.Millisecond)

		cancel()
		err = <-result
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, ErrSessionLost)

		// Then Close waits for teardown. A blocking acquisition would mask the race.
		holder.Close()

		unlock, err := blocker.TryLockWithScopes(t.Context(), "held")
		require.NoError(t, err)

		// Only the interrupted call was canceled. Later callers see the session loss.
		err = release(t.Context())
		require.ErrorIs(t, err, ErrSessionLost)
		require.NotErrorIs(t, err, context.Canceled)

		err = holder.Start(t.Context())
		require.ErrorIs(t, err, ErrSessionLost)
		require.NotErrorIs(t, err, context.Canceled)

		_, err = holder.TryLockWithScopes(t.Context(), "new-key")
		require.ErrorIs(t, err, ErrSessionLost)
		require.NotErrorIs(t, err, context.Canceled)

		require.NoError(t, unlock(t.Context()))
	})

	t.Run("Lock timeout returns ErrLockTimeout", func(t *testing.T) {
		lockTimeout := 2 * time.Second
		opts := []pgdriver.Option{
			pgdriver.WithLockTimeout(lockTimeout),
		}

		locker1 := newTestSessionLocker(t, testDB.URL, opts...)

		err := locker1.Start(t.Context())
		require.NoError(t, err)
		defer locker1.Close()

		locker2 := newTestSessionLocker(t, testDB.URL, opts...)

		err = locker2.Start(t.Context())
		require.NoError(t, err)
		defer locker2.Close()

		k, err := NewKey("test", "timeout")
		require.NoError(t, err)

		// Session 1 holds the lock
		releaser, err := locker1.Lock(t.Context(), k)
		require.NoError(t, err)

		done := make(chan struct{})

		go func() {
			defer close(done)

			// Session 2 blocks and eventually times out via PostgreSQL lock_timeout
			_, err := locker2.Lock(t.Context(), k)
			assert.ErrorIs(t, err, ErrLockTimeout)
		}()

		// Wait for session 2 to time out, then release
		assert.Eventually(t, func() bool {
			select {
			case <-done:
				return true
			default:
				t.Log("waiting for session 2 to block")
				return false
			}
		}, 3*lockTimeout, lockTimeout)
		require.NoError(t, releaser(t.Context()))

		// A server-side lock timeout leaves the session usable.
		retry, err := locker2.TryLock(t.Context(), k)
		require.NoError(t, err)

		require.NoError(t, retry(t.Context()))
	})

	t.Run("Multiple locks held and released independently", func(t *testing.T) {
		locker := newTestSessionLocker(t, testDB.URL)

		err := locker.Start(t.Context())
		require.NoError(t, err)
		defer locker.Close()

		key1, err := NewKey("test", "multi-a")
		require.NoError(t, err)

		key2, err := NewKey("test", "multi-b")
		require.NoError(t, err)

		key3, err := NewKey("test", "multi-c")
		require.NoError(t, err)

		releaser1, err := locker.Lock(t.Context(), key1)
		require.NoError(t, err)

		releaser2, err := locker.Lock(t.Context(), key2)
		require.NoError(t, err)

		releaser3, err := locker.Lock(t.Context(), key3)
		require.NoError(t, err)

		// Release in different order than acquired
		require.NoError(t, releaser2(t.Context()))
		require.NoError(t, releaser1(t.Context()))
		require.NoError(t, releaser3(t.Context()))
	})

	t.Run("Releaser only releases lock once", func(t *testing.T) {
		locker1 := newTestSessionLocker(t, testDB.URL)

		err := locker1.Start(t.Context())
		require.NoError(t, err)
		defer locker1.Close()

		locker2 := newTestSessionLocker(t, testDB.URL)

		err = locker2.Start(t.Context())
		require.NoError(t, err)
		defer locker2.Close()

		k, err := NewKey("test", "release-once")
		require.NoError(t, err)

		// Session 1 acquires the lock twice (reentrant)
		releaser1a, err := locker1.Lock(t.Context(), k)
		require.NoError(t, err)

		releaser1b, err := locker1.Lock(t.Context(), k)
		require.NoError(t, err)

		// Release the second acquisition
		require.NoError(t, releaser1b(t.Context()))

		// Call releaser1b again — should be a no-op (sync.Once), so the first
		// acquisition still holds the lock and session 2 cannot acquire it.
		require.NoError(t, releaser1b(t.Context()))

		// Session 2 should still be unable to acquire because session 1's first
		// lock acquisition has not been released yet.
		_, err = locker2.TryLock(t.Context(), k)
		require.ErrorIs(t, err, ErrNoLockAcquired)

		// Now release the first acquisition
		require.NoError(t, releaser1a(t.Context()))

		// Session 2 can now acquire the lock
		releaser2, err := locker2.TryLock(t.Context(), k)
		require.NoError(t, err)
		require.NoError(t, releaser2(t.Context()))
	})

	t.Run("TryLock succeeds after blocking Lock is released", func(t *testing.T) {
		locker1 := newTestSessionLocker(t, testDB.URL)

		err := locker1.Start(t.Context())
		require.NoError(t, err)
		defer locker1.Close()

		locker2 := newTestSessionLocker(t, testDB.URL)

		err = locker2.Start(t.Context())
		require.NoError(t, err)
		defer locker2.Close()

		k, err := NewKey("test", "trylock-after-release")
		require.NoError(t, err)

		// Session 1 acquires with blocking Lock
		releaser, err := locker1.Lock(t.Context(), k)
		require.NoError(t, err)

		// Session 2 can't TryLock while held
		_, err = locker2.TryLock(t.Context(), k)
		require.ErrorIs(t, err, ErrNoLockAcquired)

		// Release and retry
		require.NoError(t, releaser(t.Context()))

		releaser2, err := locker2.TryLock(t.Context(), k)
		require.NoError(t, err)
		require.NoError(t, releaser2(t.Context()))
	})
}

func TestSessionLockerCleanupTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Given an interrupted job whose pgx teardown never completes.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		locker := &SessionLocker{
			logger:      testutils.NewLogger(t),
			terminalErr: ErrSessionLost,
			cleanupDone: make(chan struct{}),
		}

		// When cleanup starts, it has its own deadline despite the canceled job.
		start := time.Now()
		locker.cleanup(ctx)

		// Then it stops waiting at the deadline and retains no pending teardown.
		require.Equal(t, 5*time.Second, time.Since(start))
		require.Nil(t, locker.cleanupDone)
	})
}

type cancelOnDispatch struct {
	cancel context.CancelFunc
}

func (c *cancelOnDispatch) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}

	return ctx
}

func (*cancelOnDispatch) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestSessionLockerCancelAtDispatch(t *testing.T) {
	testDB := testutils.InitPostgresDB(t, testutils.PostgresDBStateEmpty)
	t.Cleanup(func() {
		testDB.Close(t)
	})

	type test struct {
		name      string
		hold      func(*SessionLocker, context.Context, Key) (Releaser, error)
		operation func(context.Context, *SessionLocker, Releaser) error
	}

	cases := []test{
		{
			name: "Lock",
			hold: (*SessionLocker).TryLock,
			operation: func(ctx context.Context, locker *SessionLocker, _ Releaser) error {
				_, err := locker.LockWithScopes(ctx, "another-key")

				return err
			},
		},
		{
			name: "TryLock",
			hold: (*SessionLocker).Lock,
			operation: func(ctx context.Context, locker *SessionLocker, _ Releaser) error {
				_, err := locker.TryLockWithScopes(ctx, "another-key")

				return err
			},
		},
		{
			name: "Release",
			hold: (*SessionLocker).Lock,
			operation: func(ctx context.Context, _ *SessionLocker, release Releaser) error {
				return release(ctx)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Given a pooled session holding a lock, cancel inside pgx after any caller-side checks.
			tracer := &cancelOnDispatch{}
			config, err := pgxpool.ParseConfig(testDB.URL)
			require.NoError(t, err)

			config.ConnConfig.Tracer = tracer
			pool, err := pgxpool.NewWithConfig(t.Context(), config)
			require.NoError(t, err)
			defer pool.Close()

			db := stdlib.OpenDBFromPool(pool)
			defer func() {
				assert.NoError(t, db.Close())
			}()

			holder := &SessionLocker{
				logger: testutils.NewLogger(t),
				db:     db,
			}
			require.NoError(t, holder.Start(t.Context()))
			defer holder.Close()

			key, err := NewKey("test", "dispatch")
			require.NoError(t, err)

			// Use a different statement so the operation under test starts with a cold cache.
			release, err := tc.hold(holder, t.Context(), key)
			require.NoError(t, err)

			// When pgx starts the next query, the cancellation must reach the caller.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			tracer.cancel = cancel
			err = tc.operation(ctx, holder, release)
			require.Nil(t, tracer.cancel)
			require.ErrorIs(t, err, context.Canceled)
			require.NotErrorIs(t, err, ErrSessionLost)

			// Then an independent session can acquire the original key only after Close.
			contender := newTestSessionLocker(t, testDB.URL)
			require.NoError(t, contender.Start(t.Context()))
			defer contender.Close()

			_, err = contender.TryLock(t.Context(), key)
			require.ErrorIs(t, err, ErrNoLockAcquired)

			holder.Close()

			unlock, err := contender.TryLock(t.Context(), key)
			require.NoError(t, err)

			require.NoError(t, unlock(t.Context()))
		})
	}
}
