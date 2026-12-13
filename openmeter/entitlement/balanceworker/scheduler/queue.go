package scheduler

import (
	"context"

	"github.com/google/btree"

	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/events"
	"github.com/openmeterio/openmeter/openmeter/watermill/driver/kafka"
	"github.com/openmeterio/openmeter/pkg/models"
)

const recalculationTreeDegree = 32

type partitionKey struct {
	topic     string
	partition int32
}

type partitionQueue struct {
	claim           kafka.PartitionClaim
	ctx             context.Context
	cancel          context.CancelFunc
	queue           *btree.BTreeG[*recalculation]
	warnedQueueFull bool
	entries         map[models.NamespacedID]*recalculation
}

func (p *partitionQueue) stop() {
	p.cancel()
	// A running calculation may still reference this partition after ownership
	// is lost. Free its pending schedules now, without waiting for it to finish.
	p.queue.Clear(false)
	p.entries = nil
}

type recalculation struct {
	event events.ScheduleRecalculationEvent
	// Keep running calculations in the map so duplicate messages cannot start them again.
	inFlight bool
	next     *events.ScheduleRecalculationEvent
}

func (r *recalculation) less(other *recalculation) bool {
	if order := r.event.RecalculateAt.Compare(other.event.RecalculateAt); order != 0 {
		return order < 0
	}

	// The tree treats equal keys as the same entry. Keep different entitlements
	// with the same due time distinct, including IDs reused across namespaces.
	if r.event.Entitlement.Namespace != other.event.Entitlement.Namespace {
		return r.event.Entitlement.Namespace < other.event.Entitlement.Namespace
	}

	return r.event.Entitlement.ID < other.event.Entitlement.ID
}
