package lockr

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/openmeterio/openmeter/pkg/clock"
	"github.com/openmeterio/openmeter/pkg/framework/pgdriver"
)

var (
	// ErrSessionLost means the PostgreSQL session ended. Stop work protected
	// by any of its locks, even if the operation also reports cancellation.
	ErrSessionLost = errors.New("postgres session lost")

	ErrNoLockAcquired    = errors.New("lock could not be acquired")
	ErrNoLockReleased    = errors.New("lock could not be released")
	ErrSessionLockerDone = errors.New("session locker is already closed")
	ErrSessionLockerBusy = errors.New("session locker is blocked by another lock request")
)

type Releaser func(context.Context) error

type releaser struct {
	mu     sync.Mutex
	done   bool
	locker *SessionLocker
	key    Key
}

func (r *releaser) release(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.done {
		return nil
	}

	rErr := r.locker.release(ctx, r.key)
	if rErr != nil {
		if !errors.Is(rErr, ErrNoLockReleased) && !errors.Is(rErr, ErrSessionLockerDone) {
			return rErr
		}
	}

	r.done = true

	// Release references to locker and key so they can be GC'd
	r.locker = nil
	r.key = nil

	return rErr
}

type SessionLockerConfig struct {
	Logger         *slog.Logger
	PostgresDriver *pgdriver.Driver
}

// SessionLocker holds advisory locks on one PostgreSQL session from Start to Close.
// Cancellation of a blocked query can disconnect the session and release all its
// locks. Only the operation that detects the loss wraps its cause together
// with ErrSessionLost. Later calls report ErrSessionLost without inheriting
// another caller's cancellation or deadline. The locker never reconnects.
type SessionLocker struct {
	logger *slog.Logger
	db     *sql.DB

	conn *sql.Conn

	terminalErr error
	cleanupDone <-chan struct{}
	closer      func()

	mu sync.Mutex
}

func NewSessionLockr(config SessionLockerConfig) (*SessionLocker, error) {
	if config.Logger == nil {
		return nil, errors.New("logger is required")
	}

	if config.PostgresDriver == nil {
		return nil, errors.New("postgres driver is required")
	}

	id := clock.Now().UTC().UnixNano()

	logger := config.Logger.With("component", "session-lockr", "id", id)

	return &SessionLocker{
		logger: logger,
		db:     config.PostgresDriver.DB(),
	}, nil
}

func (l *SessionLocker) Start(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.terminalErr != nil {
		return l.terminalErr
	}

	if l.conn != nil {
		return nil
	}

	conn, err := l.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to get postgres connection: %w", err)
	}

	l.conn = conn
	l.closer = func() {
		l.cleanup(ctx)
	}

	return nil
}

func (l *SessionLocker) cleanup(ctx context.Context) {
	// A canceled job still needs to release its locks.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if l.conn != nil {
		if err := l.releaseSessionLocks(cleanupCtx); err != nil && !errors.Is(err, sql.ErrConnDone) {
			l.logger.Error("failed to release session-level advisory locks", "error", err)
		}

		l.closeConn()
	}

	// pgx marks a canceled session closed before its backend has exited.
	// Wait here so the canceled operation itself can return immediately.
	if l.cleanupDone != nil {
		select {
		case <-l.cleanupDone:
		case <-cleanupCtx.Done():
			l.logger.Warn("timed out waiting for postgres session cleanup", "error", cleanupCtx.Err())
		}

		l.cleanupDone = nil
	}
}

func (l *SessionLocker) closeConn() {
	if err := l.conn.Close(); err != nil && !errors.Is(err, sql.ErrConnDone) {
		l.logger.Error("failed to close postgres connection", "error", err)
	}

	l.conn = nil
}

// Keep pgx operations inside Raw so the stdlib adapter cannot map an
// interrupted operation to driver.ErrBadConn and release a locked session.
func (l *SessionLocker) withSession(fn func(*pgx.Conn) error) error {
	return l.conn.Raw(func(raw any) error {
		// pgdriver wraps the pgx connector with otelsql.
		if wrapped, ok := raw.(interface{ Raw() driver.Conn }); ok {
			raw = wrapped.Raw()
		}

		pg, ok := raw.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("unexpected postgres connection type %T", raw)
		}

		session := pg.Conn()
		var err error
		if !session.IsClosed() {
			err = fn(session)
		}

		if session.IsClosed() {
			l.cleanupDone = session.PgConn().CleanupDone()
		}

		return err
	})
}

func (l *SessionLocker) releaseSessionLocks(ctx context.Context) error {
	return l.withSession(func(session *pgx.Conn) error {
		if _, err := session.Exec(ctx, "SELECT pg_catalog.pg_advisory_unlock_all()"); err != nil {
			// A session with unknown lock state must never be reused.
			return errors.Join(err, session.Close(ctx))
		}

		return nil
	})
}

// run executes under l.mu. Only a live session can still own the earlier locks.
func (l *SessionLocker) run(fn func(*pgx.Conn) error) error {
	if l.terminalErr != nil {
		return l.terminalErr
	}

	if l.conn == nil {
		return errors.New("session locker has not been started")
	}

	err := l.withSession(fn)
	if err != nil {
		err = checkForTimeout(err)
	}

	if l.cleanupDone != nil || errors.Is(err, sql.ErrConnDone) {
		// Release the pool lease after Raw returns. Only Close waits for teardown.
		l.terminalErr = ErrSessionLost
		l.closeConn()

		return errors.Join(ErrSessionLost, err)
	}

	return err
}

func (l *SessionLocker) lock(ctx context.Context, key Key, nonblocking bool) (Releaser, error) {
	id := int64(key.Hash64())
	var acquired bool

	err := l.run(func(session *pgx.Conn) error {
		if nonblocking {
			return session.QueryRow(ctx, "SELECT pg_catalog.pg_try_advisory_lock($1)", id).Scan(&acquired)
		}

		_, err := session.Exec(ctx, "SELECT pg_catalog.pg_advisory_lock($1)", id)

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to acquire session-level advisory lock: %w", err)
	}

	if nonblocking && !acquired {
		return nil, ErrNoLockAcquired
	}

	r := &releaser{
		locker: l,
		key:    key,
	}

	return r.release, nil
}

// TryLock returns ErrNoLockAcquired if another session holds the key, or
// ErrSessionLockerBusy if another operation is using this locker.
func (l *SessionLocker) TryLock(ctx context.Context, key Key) (Releaser, error) {
	mutexLocked := l.mu.TryLock()
	if !mutexLocked {
		return nil, ErrSessionLockerBusy
	}

	defer l.mu.Unlock()

	return l.lock(ctx, key, true)
}

func (l *SessionLocker) TryLockWithScopes(ctx context.Context, scopes ...string) (Releaser, error) {
	k, err := NewKey(scopes...)
	if err != nil {
		return nil, err
	}

	return l.TryLock(ctx, k)
}

// Lock waits for the key. If the wait is interrupted, check for ErrSessionLost
// before continuing work protected by other locks on this session.
func (l *SessionLocker) Lock(ctx context.Context, key Key) (Releaser, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.lock(ctx, key, false)
}

func (l *SessionLocker) LockWithScopes(ctx context.Context, scopes ...string) (Releaser, error) {
	k, err := NewKey(scopes...)
	if err != nil {
		return nil, err
	}

	return l.Lock(ctx, k)
}

func (l *SessionLocker) release(ctx context.Context, key Key) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	var lockReleased bool
	err := l.run(func(session *pgx.Conn) error {
		return session.QueryRow(ctx, "SELECT pg_catalog.pg_advisory_unlock($1)", int64(key.Hash64())).Scan(&lockReleased)
	})
	if err != nil {
		return fmt.Errorf("failed to release session-level advisory lock: %w", err)
	}

	if !lockReleased {
		return ErrNoLockReleased
	}

	return nil
}

// Close releases outstanding locks. If pgx disconnected asynchronously, Close
// waits for teardown within the same five-second cleanup budget.
func (l *SessionLocker) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.terminalErr == nil {
		l.terminalErr = ErrSessionLockerDone
	}

	if l.closer != nil {
		l.closer()
		l.closer = nil
	}
}
