package kafka

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/IBM/sarama"
	"github.com/ThreeDotsLabs/watermill/message"
)

// PartitionClaim identifies one local consumption lifetime, not a Kafka generation.
// Compare ID before removing partition-owned state: a delayed stop can belong to
// an earlier claim of the same topic and partition. IDs are unique within this process.
type PartitionClaim struct {
	Topic     string
	Partition int32
	ID        uint64
}

// PartitionObserver receives synchronous notifications outside the readiness lock.
// Different claims can invoke it concurrently. Callbacks must return promptly to
// avoid delaying consumption or exceeding Sarama's rebalance timeout.
type PartitionObserver interface {
	// ClaimStarted runs before the delegated consume loop. Its context is canceled
	// when the session ends or the loop returns; it outlives individual messages.
	ClaimStarted(context.Context, PartitionClaim)
	// ClaimStopped runs after the consume loop returns, with its claim context
	// already canceled. It also runs on consume errors and individual cooperative
	// revocations, which do not necessarily end the session or call Cleanup.
	ClaimStopped(PartitionClaim)
}

var partitionClaimIDs atomic.Uint64

// SubscriptionStatus observes the configured topic subscriptions. Its zero value is unready.
// It is separate from process health: rebalances can temporarily make it unready.
type SubscriptionStatus struct {
	mu       sync.RWMutex
	topics   []string
	sessions map[*subscriptionHandler]*subscriptionSession
	closed   bool
}

func NewSubscriptionStatus(topics []string) *SubscriptionStatus {
	configuredTopics := slices.Clone(topics)
	slices.Sort(configuredTopics)

	return &SubscriptionStatus{
		topics:   slices.Compact(configuredTopics),
		sessions: make(map[*subscriptionHandler]*subscriptionSession),
	}
}

type subscriptionSession struct {
	session     sarama.ConsumerGroupSession
	initialized map[string]map[int32]uint64
}

type SubscriptionSnapshot struct {
	Ready       bool               `json:"ready"`
	Assigned    map[string][]int32 `json:"assigned"`
	Initialized map[string][]int32 `json:"initialized"`
}

func (s *SubscriptionStatus) Snapshot() SubscriptionSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	status := SubscriptionSnapshot{
		Assigned:    make(map[string][]int32),
		Initialized: make(map[string][]int32),
	}
	if s.closed {
		return status
	}

	// Watermill creates one consumer-group session per subscribed topic.
	// Knowing the full topic list prevents readiness passing after just the first subscription.
	status.Ready = len(s.topics) > 0 && len(s.sessions) == len(s.topics)
	for _, observed := range s.sessions {
		if observed.session.Context().Err() != nil {
			status.Ready = false
			continue
		}

		// Claims can change within a session during cooperative rebalances.
		for topic, partitions := range observed.session.Claims() {
			if !slices.Contains(s.topics, topic) {
				status.Ready = false
			}

			status.Assigned[topic] = append(status.Assigned[topic], partitions...)
			if status.Initialized[topic] == nil {
				status.Initialized[topic] = make([]int32, 0, len(partitions))
			}

			for _, partition := range partitions {
				if _, ok := observed.initialized[topic][partition]; ok {
					status.Initialized[topic] = append(status.Initialized[topic], partition)
				} else {
					status.Ready = false
				}
			}
		}
	}

	for topic := range status.Assigned {
		slices.Sort(status.Assigned[topic])
		slices.Sort(status.Initialized[topic])
	}

	return status
}

func (s *SubscriptionStatus) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	status := s.Snapshot()
	w.Header().Set("Content-Type", "application/json")
	if !status.Ready {
		w.WriteHeader(http.StatusServiceUnavailable)
	}

	_ = json.NewEncoder(w).Encode(status)
}

// Watermill exposes consumer-group handler decoration through its tracer hook.
// The other methods pass through unchanged to preserve the subscriber's tracing behavior.
type subscriptionObserver struct {
	status     *SubscriptionStatus
	partitions PartitionObserver
}

func (o subscriptionObserver) WrapConsumer(c sarama.Consumer) sarama.Consumer {
	return c
}

func (o subscriptionObserver) WrapPartitionConsumer(c sarama.PartitionConsumer) sarama.PartitionConsumer {
	return c
}

func (o subscriptionObserver) WrapSyncProducer(_ *sarama.Config, p sarama.SyncProducer) sarama.SyncProducer {
	return p
}

func (o subscriptionObserver) WrapConsumerGroupHandler(handler sarama.ConsumerGroupHandler) sarama.ConsumerGroupHandler {
	return &subscriptionHandler{
		ConsumerGroupHandler: handler,
		status:               o.status,
		partitions:           o.partitions,
	}
}

type subscriptionHandler struct {
	sarama.ConsumerGroupHandler
	status     *SubscriptionStatus
	partitions PartitionObserver
}

func (h *subscriptionHandler) Setup(session sarama.ConsumerGroupSession) error {
	if err := h.ConsumerGroupHandler.Setup(session); err != nil {
		return err
	}

	if h.status == nil {
		return nil
	}

	h.status.mu.Lock()
	defer h.status.mu.Unlock()
	if h.status.sessions == nil {
		h.status.sessions = make(map[*subscriptionHandler]*subscriptionSession)
	}

	h.status.sessions[h] = &subscriptionSession{
		session:     session,
		initialized: make(map[string]map[int32]uint64),
	}

	return nil
}

func (h *subscriptionHandler) Cleanup(session sarama.ConsumerGroupSession) error {
	if h.status != nil {
		h.status.mu.Lock()
		if observed := h.status.sessions[h]; observed != nil && observed.session == session {
			delete(h.status.sessions, h)
		}

		h.status.mu.Unlock()
	}

	return h.ConsumerGroupHandler.Cleanup(session)
}

func (h *subscriptionHandler) ConsumeClaim(session sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	partition := PartitionClaim{
		Topic:     claim.Topic(),
		Partition: claim.Partition(),
		ID:        partitionClaimIDs.Add(1),
	}
	ctx, cancel := context.WithCancel(session.Context())
	defer h.claimStopped(session, partition)
	// Cancel claim-owned work before notifying the observer that the claim stopped.
	defer cancel()

	// Sarama selects the starting offset before calling ConsumeClaim, even when
	// the topic is empty. Setup alone is too early for newest-offset subscribers.
	if h.status != nil {
		h.status.mu.Lock()
		if observed := h.status.sessions[h]; observed != nil && observed.session == session {
			if observed.initialized[partition.Topic] == nil {
				observed.initialized[partition.Topic] = make(map[int32]uint64)
			}

			observed.initialized[partition.Topic][partition.Partition] = partition.ID
		}

		h.status.mu.Unlock()
	}

	if h.partitions != nil {
		h.partitions.ClaimStarted(ctx, partition)
	}

	return h.ConsumerGroupHandler.ConsumeClaim(session, claim)
}

func (h *subscriptionHandler) claimStopped(session sarama.ConsumerGroupSession, partition PartitionClaim) {
	if h.status != nil {
		h.status.mu.Lock()
		if observed := h.status.sessions[h]; observed != nil && observed.session == session {
			// A delayed stop must not clear a replacement claim for the same partition.
			if observed.initialized[partition.Topic][partition.Partition] == partition.ID {
				delete(observed.initialized[partition.Topic], partition.Partition)
			}
		}

		h.status.mu.Unlock()
	}

	// Observer callbacks may inspect readiness or acquire their own locks.
	if h.partitions != nil {
		h.partitions.ClaimStopped(partition)
	}
}

type observedSubscriber struct {
	message.Subscriber
	status *SubscriptionStatus
}

func (s *observedSubscriber) Close() error {
	s.status.mu.Lock()
	s.status.closed = true
	s.status.mu.Unlock()

	return s.Subscriber.Close()
}
