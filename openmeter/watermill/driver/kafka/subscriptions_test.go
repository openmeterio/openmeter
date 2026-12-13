package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/IBM/sarama"
	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/stretchr/testify/require"
)

func TestSubscriptionStatusWaitsForEveryAssignedPartition(t *testing.T) {
	// Given an empty topic with four assigned partitions and no consumed messages.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	session := &subscriptionTestSession{ctx: ctx, claims: map[string][]int32{"events": {0, 1, 2, 3}}}
	status := NewSubscriptionStatus([]string{"events"})
	delegate := &subscriptionTestHandler{started: make(chan int32, 4)}
	handler := (subscriptionObserver{status: status}).WrapConsumerGroupHandler(delegate)
	require.False(t, status.Snapshot().Ready)
	require.NoError(t, handler.Setup(session))
	require.False(t, status.Snapshot().Ready, "group setup happens before offset selection")

	// When only three partition claims have started, the endpoint must stay unready.
	finished := make(chan error, 4)
	for partition := range int32(3) {
		go func() {
			finished <- handler.ConsumeClaim(session, subscriptionTestClaim{topic: "events", partition: partition})
		}()
		<-delegate.started
	}

	response := httptest.NewRecorder()
	status.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz/subscriptions", nil))
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	var partial SubscriptionSnapshot
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &partial))
	require.Equal(t, []int32{0, 1, 2, 3}, partial.Assigned["events"])
	require.Equal(t, []int32{0, 1, 2}, partial.Initialized["events"])

	go func() {
		finished <- handler.ConsumeClaim(session, subscriptionTestClaim{topic: "events", partition: 3})
	}()
	<-delegate.started

	// Then readiness passes without waiting for the first message or backlog processing.
	response = httptest.NewRecorder()
	status.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz/subscriptions", nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, "application/json", response.Header().Get("Content-Type"))
	var ready SubscriptionSnapshot
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &ready))
	require.True(t, ready.Ready)
	require.Equal(t, ready.Assigned, ready.Initialized)

	// Snapshot callers cannot mutate the tracker's assignment or initialized state.
	snapshot := status.Snapshot()
	snapshot.Assigned["events"][0] = 99
	snapshot.Initialized["events"][0] = 99
	require.Equal(t, []int32{0, 1, 2, 3}, status.Snapshot().Assigned["events"])
	require.Equal(t, []int32{0, 1, 2, 3}, status.Snapshot().Initialized["events"])

	cancel()
	require.False(t, status.Snapshot().Ready)
	for range 4 {
		require.NoError(t, <-finished)
	}

	require.NoError(t, handler.Cleanup(session))
	require.False(t, status.Snapshot().Ready)
}

func TestSubscriptionStatusWaitsForEveryTopic(t *testing.T) {
	// Given a worker that will subscribe to multiple topics.
	status := NewSubscriptionStatus([]string{"system", "ingest", "balance"})
	observer := subscriptionObserver{status: status}
	var handlers []sarama.ConsumerGroupHandler
	var sessions []*subscriptionTestSession
	for range 3 {
		handlers = append(handlers, observer.WrapConsumerGroupHandler(&subscriptionTestHandler{}))
		sessions = append(sessions, &subscriptionTestSession{ctx: t.Context()})
	}

	// When the first two subscriptions join with no assigned partitions, the worker is still unready.
	require.NoError(t, handlers[0].Setup(sessions[0]))
	require.False(t, status.Snapshot().Ready)
	require.NoError(t, handlers[1].Setup(sessions[1]))
	require.False(t, status.Snapshot().Ready)

	// Then all configured subscriptions must join, including idle subscriptions.
	require.NoError(t, handlers[2].Setup(sessions[2]))
	require.True(t, status.Snapshot().Ready)
	require.NoError(t, handlers[1].Cleanup(sessions[1]))
	require.False(t, status.Snapshot().Ready)
	require.NoError(t, handlers[1].Setup(sessions[1]))
	require.True(t, status.Snapshot().Ready)
}

func TestSubscriptionStatusSessionLifecycle(t *testing.T) {
	t.Run("joined replica with no assignments is ready", func(t *testing.T) {
		status := NewSubscriptionStatus([]string{"events"})
		handler := (subscriptionObserver{status: status}).WrapConsumerGroupHandler(&subscriptionTestHandler{})
		require.NoError(t, handler.Setup(&subscriptionTestSession{ctx: t.Context()}))
		require.True(t, status.Snapshot().Ready)
	})

	t.Run("failed setup is not ready", func(t *testing.T) {
		status := NewSubscriptionStatus([]string{"events"})
		setupErr := errors.New("setup failed")
		handler := (subscriptionObserver{status: status}).WrapConsumerGroupHandler(&subscriptionTestHandler{setupErr: setupErr})
		require.ErrorIs(t, handler.Setup(&subscriptionTestSession{ctx: t.Context()}), setupErr)
		require.False(t, status.Snapshot().Ready)
	})

	t.Run("claim failure clears readiness and preserves the error", func(t *testing.T) {
		status := NewSubscriptionStatus([]string{"events"})
		claimErr := errors.New("claim failed")
		handler := (subscriptionObserver{status: status}).WrapConsumerGroupHandler(&subscriptionTestHandler{claimErr: claimErr})
		session := &subscriptionTestSession{ctx: t.Context(), claims: map[string][]int32{"events": {0}}}
		require.NoError(t, handler.Setup(session))
		require.ErrorIs(t, handler.ConsumeClaim(session, subscriptionTestClaim{topic: "events"}), claimErr)
		require.False(t, status.Snapshot().Ready)
	})

	t.Run("old session callbacks cannot change a replacement session", func(t *testing.T) {
		// Given an initialized claim from a session that is being replaced.
		oldCtx, cancelOld := context.WithCancel(t.Context())
		defer cancelOld()
		status := NewSubscriptionStatus([]string{"events"})
		delegate := &subscriptionTestHandler{started: make(chan int32, 1)}
		handler := (subscriptionObserver{status: status}).WrapConsumerGroupHandler(delegate)
		oldSession := &subscriptionTestSession{ctx: oldCtx, claims: map[string][]int32{"events": {0}}}
		require.NoError(t, handler.Setup(oldSession))
		finished := make(chan error, 2)
		go func() {
			finished <- handler.ConsumeClaim(oldSession, subscriptionTestClaim{topic: "events"})
		}()
		<-delegate.started
		require.True(t, status.Snapshot().Ready)

		// When a new session is ready, the old claim may still be draining.
		newCtx, cancelNew := context.WithCancel(t.Context())
		defer cancelNew()
		newSession := &subscriptionTestSession{ctx: newCtx, claims: map[string][]int32{"events": {0}}}
		require.NoError(t, handler.Setup(newSession))
		require.False(t, status.Snapshot().Ready)
		go func() {
			finished <- handler.ConsumeClaim(newSession, subscriptionTestClaim{topic: "events"})
		}()
		<-delegate.started
		require.True(t, status.Snapshot().Ready)
		cancelOld()
		require.NoError(t, <-finished)
		require.NoError(t, handler.Cleanup(oldSession))

		// Then old-session cleanup does not reset the new session.
		require.True(t, status.Snapshot().Ready)
		cancelNew()
		require.NoError(t, <-finished)
		require.NoError(t, handler.Cleanup(newSession))
		require.False(t, status.Snapshot().Ready)
	})

	t.Run("cooperative assignment changes require newly added claims", func(t *testing.T) {
		status := NewSubscriptionStatus([]string{"events"})
		session := &subscriptionTestSession{ctx: t.Context()}
		handler := (subscriptionObserver{status: status}).WrapConsumerGroupHandler(&subscriptionTestHandler{})
		require.NoError(t, handler.Setup(session))
		require.True(t, status.Snapshot().Ready)
		session.claims = map[string][]int32{"events": {7}}
		require.False(t, status.Snapshot().Ready)
		session.claims = nil
		require.True(t, status.Snapshot().Ready)
	})

	t.Run("subscriber shutdown immediately clears readiness", func(t *testing.T) {
		status := NewSubscriptionStatus([]string{"events"})
		handler := (subscriptionObserver{status: status}).WrapConsumerGroupHandler(&subscriptionTestHandler{})
		require.NoError(t, handler.Setup(&subscriptionTestSession{ctx: t.Context()}))
		require.True(t, status.Snapshot().Ready)
		closeErr := errors.New("close failed")
		subscriber := &observedSubscriber{Subscriber: &subscriptionTestSubscriber{closeErr: closeErr}, status: status}
		require.ErrorIs(t, subscriber.Close(), closeErr)
		require.False(t, status.Snapshot().Ready)
		require.NoError(t, handler.Setup(&subscriptionTestSession{ctx: t.Context()}))
		require.False(t, status.Snapshot().Ready, "late callbacks cannot revive a closed subscriber")
	})
}

type subscriptionTestSession struct {
	sarama.ConsumerGroupSession
	ctx    context.Context
	claims map[string][]int32
}

func (s *subscriptionTestSession) Context() context.Context   { return s.ctx }
func (s *subscriptionTestSession) Claims() map[string][]int32 { return s.claims }

type subscriptionTestClaim struct {
	sarama.ConsumerGroupClaim
	topic     string
	partition int32
	messages  chan *sarama.ConsumerMessage
}

func (c subscriptionTestClaim) Topic() string                            { return c.topic }
func (c subscriptionTestClaim) Partition() int32                         { return c.partition }
func (c subscriptionTestClaim) Messages() <-chan *sarama.ConsumerMessage { return c.messages }

type subscriptionTestHandler struct {
	started  chan int32
	setupErr error
	claimErr error
	drain    <-chan struct{}
}

func (h *subscriptionTestHandler) Setup(sarama.ConsumerGroupSession) error   { return h.setupErr }
func (h *subscriptionTestHandler) Cleanup(sarama.ConsumerGroupSession) error { return nil }
func (h *subscriptionTestHandler) ConsumeClaim(session sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	if h.claimErr != nil {
		return h.claimErr
	}

	h.started <- claim.Partition()
	select {
	case <-session.Context().Done():
	case <-claim.Messages():
	}

	if h.drain != nil {
		<-h.drain
	}

	return nil
}

type subscriptionTestSubscriber struct {
	message.Subscriber
	closeErr error
}

func (s *subscriptionTestSubscriber) Close() error { return s.closeErr }

func TestPartitionObserverClaimLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status *SubscriptionStatus
	}{
		{name: "with readiness", status: NewSubscriptionStatus([]string{"events"})},
		{name: "without readiness"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given two active claims sharing a session and lifecycle observer.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			session := &subscriptionTestSession{ctx: ctx, claims: map[string][]int32{"events": {0, 1}}}
			observer := newSubscriptionTestPartitionObserver(tc.status)
			delegate := &subscriptionTestHandler{started: make(chan int32, 2)}
			handler := (subscriptionObserver{status: tc.status, partitions: observer}).WrapConsumerGroupHandler(delegate)
			require.NoError(t, handler.Setup(session))
			claims := []subscriptionTestClaim{
				{topic: "events", partition: 0, messages: make(chan *sarama.ConsumerMessage)},
				{topic: "events", partition: 1, messages: make(chan *sarama.ConsumerMessage)},
			}
			finished := make(chan error, 2)
			var started []subscriptionTestClaimObservation
			for _, claim := range claims {
				go func() { finished <- handler.ConsumeClaim(session, claim) }()
				started = append(started, <-observer.started)
				<-delegate.started
			}

			require.Equal(t, "events", started[0].claim.Topic)
			require.Equal(t, int32(0), started[0].claim.Partition)
			require.NotZero(t, started[0].claim.ID)
			require.NotEqual(t, started[0].claim.ID, started[1].claim.ID)
			if tc.status != nil {
				require.True(t, tc.status.Snapshot().Ready)
			}

			// When cooperative revocation closes just one claim's message stream.
			close(claims[0].messages)
			stopped := <-observer.stopped
			require.NoError(t, <-finished)

			// Then its context is canceled before notification; the retained claim stays live.
			require.Equal(t, started[0].claim, stopped.claim)
			require.ErrorIs(t, stopped.contextErr, context.Canceled)
			require.NoError(t, ctx.Err())
			require.NoError(t, started[1].ctx.Err())
			require.Equal(t, []PartitionClaim{started[1].claim}, observer.activeClaims())
			if tc.status != nil {
				require.Equal(t, []int32{1}, tc.status.Snapshot().Initialized["events"])
			}

			// When the session shuts down, the remaining claim is stopped exactly once.
			cancel()
			stopped = <-observer.stopped
			require.NoError(t, <-finished)
			require.Equal(t, started[1].claim, stopped.claim)
			require.ErrorIs(t, stopped.contextErr, context.Canceled)
			require.NoError(t, handler.Cleanup(session))
			require.Empty(t, observer.activeClaims())
			require.Empty(t, observer.stopped, "session cleanup must not repeat claim notifications")
		})
	}
}

func TestPartitionObserverReplacementClaim(t *testing.T) {
	for _, tc := range []struct {
		name           string
		replaceSession bool
	}{
		{name: "replacement within session"},
		{name: "replacement session", replaceSession: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given a claim with partition-owned state that is still draining.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			status := NewSubscriptionStatus([]string{"events"})
			observer := newSubscriptionTestPartitionObserver(status)
			delegate := &subscriptionTestHandler{started: make(chan int32, 2)}
			handler := (subscriptionObserver{status: status, partitions: observer}).WrapConsumerGroupHandler(delegate)
			oldSession := &subscriptionTestSession{ctx: ctx, claims: map[string][]int32{"events": {0}}}
			require.NoError(t, handler.Setup(oldSession))
			oldClaim := subscriptionTestClaim{topic: "events", messages: make(chan *sarama.ConsumerMessage)}
			finished := make(chan error, 2)
			go func() { finished <- handler.ConsumeClaim(oldSession, oldClaim) }()
			oldStarted := <-observer.started
			<-delegate.started

			// When the same topic/partition is acquired again before old cleanup arrives.
			newSession := oldSession
			if tc.replaceSession {
				newSession = &subscriptionTestSession{ctx: ctx, claims: map[string][]int32{"events": {0}}}
				require.NoError(t, handler.Setup(newSession))
			}

			go func() { finished <- handler.ConsumeClaim(newSession, subscriptionTestClaim{topic: "events"}) }()
			newStarted := <-observer.started
			<-delegate.started
			require.NotEqual(t, oldStarted.claim.ID, newStarted.claim.ID)
			close(oldClaim.messages)
			oldStopped := <-observer.stopped
			require.NoError(t, <-finished)
			if tc.replaceSession {
				require.NoError(t, handler.Cleanup(oldSession))
			}

			// Then the old identity cannot clear readiness or the observer's replacement state.
			require.Equal(t, oldStarted.claim, oldStopped.claim)
			require.True(t, status.Snapshot().Ready)
			require.Equal(t, []PartitionClaim{newStarted.claim}, observer.activeClaims())
			require.NoError(t, newStarted.ctx.Err())
			cancel()
			require.Equal(t, newStarted.claim, (<-observer.stopped).claim)
			require.NoError(t, <-finished)
			require.NoError(t, handler.Cleanup(newSession))
		})
	}
}

func TestPartitionObserverClaimFailure(t *testing.T) {
	// Given an observer without readiness tracking and a failing delegated claim.
	observer := newSubscriptionTestPartitionObserver(nil)
	claimErr := errors.New("claim failed")
	handler := (subscriptionObserver{partitions: observer}).WrapConsumerGroupHandler(&subscriptionTestHandler{claimErr: claimErr})
	session := &subscriptionTestSession{ctx: t.Context()}
	require.NoError(t, handler.Setup(session))

	// When the delegate fails, preserve its error and release the claim's state.
	require.ErrorIs(t, handler.ConsumeClaim(session, subscriptionTestClaim{topic: "events", partition: 7}), claimErr)
	started := <-observer.started
	stopped := <-observer.stopped
	require.Equal(t, started.claim, stopped.claim)
	require.ErrorIs(t, stopped.contextErr, context.Canceled)
	require.Empty(t, observer.activeClaims())
	require.NoError(t, handler.Cleanup(session))
}

// This observer models a consumer of partition-owned state, including identity-aware
// removal. Snapshot calls also verify that callbacks run outside the readiness lock.
type subscriptionTestPartitionObserver struct {
	mu       sync.Mutex
	status   *SubscriptionStatus
	active   map[subscriptionTestPartition]PartitionClaim
	contexts map[uint64]context.Context
	started  chan subscriptionTestClaimObservation
	stopped  chan subscriptionTestClaimObservation
}

type subscriptionTestPartition struct {
	topic     string
	partition int32
}

type subscriptionTestClaimObservation struct {
	claim      PartitionClaim
	ctx        context.Context
	contextErr error
}

func newSubscriptionTestPartitionObserver(status *SubscriptionStatus) *subscriptionTestPartitionObserver {
	return &subscriptionTestPartitionObserver{
		status:   status,
		active:   make(map[subscriptionTestPartition]PartitionClaim),
		contexts: make(map[uint64]context.Context),
		started:  make(chan subscriptionTestClaimObservation, 4),
		stopped:  make(chan subscriptionTestClaimObservation, 4),
	}
}

func (o *subscriptionTestPartitionObserver) ClaimStarted(ctx context.Context, claim PartitionClaim) {
	if o.status != nil {
		o.status.Snapshot()
	}

	o.mu.Lock()
	o.active[subscriptionTestPartition{topic: claim.Topic, partition: claim.Partition}] = claim
	o.contexts[claim.ID] = ctx
	o.mu.Unlock()
	o.started <- subscriptionTestClaimObservation{claim: claim, ctx: ctx}
}

func (o *subscriptionTestPartitionObserver) ClaimStopped(claim PartitionClaim) {
	if o.status != nil {
		o.status.Snapshot()
	}

	o.mu.Lock()
	key := subscriptionTestPartition{topic: claim.Topic, partition: claim.Partition}
	if o.active[key].ID == claim.ID {
		delete(o.active, key)
	}

	ctx := o.contexts[claim.ID]
	delete(o.contexts, claim.ID)
	o.mu.Unlock()
	o.stopped <- subscriptionTestClaimObservation{claim: claim, contextErr: ctx.Err()}
}

func (o *subscriptionTestPartitionObserver) activeClaims() []PartitionClaim {
	o.mu.Lock()
	defer o.mu.Unlock()
	claims := make([]PartitionClaim, 0, len(o.active))
	for _, claim := range o.active {
		claims = append(claims, claim)
	}

	return claims
}

func TestPartitionObserverSessionCancellationWhileDraining(t *testing.T) {
	// Given a delegated consume loop that needs time to drain after cancellation.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	drainCtx, finishDrain := context.WithCancel(t.Context())
	defer finishDrain()
	observer := newSubscriptionTestPartitionObserver(nil)
	delegate := &subscriptionTestHandler{started: make(chan int32, 1), drain: drainCtx.Done()}
	handler := (subscriptionObserver{partitions: observer}).WrapConsumerGroupHandler(delegate)
	session := &subscriptionTestSession{ctx: ctx}
	require.NoError(t, handler.Setup(session))
	finished := make(chan error, 1)
	go func() { finished <- handler.ConsumeClaim(session, subscriptionTestClaim{topic: "events"}) }()
	started := <-observer.started
	<-delegate.started

	// When the session ends, claim-owned work is canceled without waiting for draining.
	cancel()
	require.ErrorIs(t, started.ctx.Err(), context.Canceled)
	require.Empty(t, observer.stopped)

	// Then the stop callback follows the delegated loop's exit, exactly once.
	finishDrain()
	require.Equal(t, started.claim, (<-observer.stopped).claim)
	require.NoError(t, <-finished)
	require.NoError(t, handler.Cleanup(session))
	require.Empty(t, observer.stopped)
}
