package scheduler

import (
	"context"

	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/events"
	"github.com/openmeterio/openmeter/openmeter/watermill/driver/kafka"
	"github.com/openmeterio/openmeter/pkg/models"
)

type partitionKey struct {
	topic     string
	partition int32
}

type partitionQueue struct {
	claim   kafka.PartitionClaim
	ctx     context.Context
	cancel  context.CancelFunc
	queue   recalculationHeap
	entries map[models.NamespacedID]*recalculation
}

func (p *partitionQueue) stop() {
	p.cancel()
	// A running calculation may still reference this partition after ownership
	// is lost. Free its pending schedules now, without waiting for it to finish.
	p.queue = nil
	p.entries = nil
}

type recalculation struct {
	event events.ScheduleRecalculationEvent
	index int
	// Keep running calculations in the map so duplicate messages cannot start them again.
	inFlight bool
	next     *events.ScheduleRecalculationEvent
}

type recalculationHeap []*recalculation

func (h recalculationHeap) Len() int { return len(h) }

func (h recalculationHeap) Less(i, j int) bool {
	return h[i].event.RecalculateAt.Before(h[j].event.RecalculateAt)
}

func (h recalculationHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *recalculationHeap) Push(value any) {
	entry := value.(*recalculation)
	entry.index = len(*h)
	*h = append(*h, entry)
}

func (h *recalculationHeap) Pop() any {
	last := len(*h) - 1
	entry := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	entry.index = -1

	return entry
}
