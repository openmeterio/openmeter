// Package metrics instruments grant balance snapshot decisions and replay.
package metrics

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/openmeterio/openmeter/pkg/models"
)

type LookupPurpose string

const (
	LookupPurposeBalance    LookupPurpose = "balance"
	LookupPurposeHistory    LookupPurpose = "history"
	LookupPurposeReset      LookupPurpose = "reset"
	LookupPurposeStandalone LookupPurpose = "standalone"
)

type LookupOutcome string

const (
	LookupOutcomeHit          LookupOutcome = "hit"
	LookupOutcomeMissing      LookupOutcome = "missing"
	LookupOutcomeIncompatible LookupOutcome = "incompatible"
	LookupOutcomeError        LookupOutcome = "error"
)

type WriteTrigger string

const (
	WriteTriggerBalance WriteTrigger = "balance"
	WriteTriggerReset   WriteTrigger = "reset"
)

type WriteOutcome string

const (
	WriteOutcomeSaved        WriteOutcome = "saved"
	WriteOutcomeNoBreakpoint WriteOutcome = "no_breakpoint"
	WriteOutcomeAfterCutoff  WriteOutcome = "after_cutoff"
	WriteOutcomeCachedUsage  WriteOutcome = "cached_usage"
	WriteOutcomeLockSkipped  WriteOutcome = "lock_skipped"
	WriteOutcomeError        WriteOutcome = "error"
	WriteOutcomeReadOnly     WriteOutcome = "read_only"
	WriteOutcomeUnsupported  WriteOutcome = "unsupported"
)

// Snapshots records one observation per opening decision, replay, or write decision.
// Each series identifies the metered entitlement whose grants were read.
type Snapshots struct {
	lookups   metric.Int64Counter
	replayAge metric.Float64Histogram
	writes    metric.Int64Counter
}

func NewSnapshots(meter metric.Meter) (*Snapshots, error) {
	if meter == nil {
		return nil, errors.New("metric meter is required")
	}

	lookups, err := meter.Int64Counter(
		"openmeter.credit.snapshot.lookups",
		metric.WithDescription("Grant balance snapshot selections by purpose and outcome"),
		metric.WithUnit("{lookup}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create snapshot lookup counter: %w", err)
	}

	const day = 24 * time.Hour
	replayAge, err := meter.Float64Histogram(
		"openmeter.credit.snapshot.replay_age",
		metric.WithDescription("Time from the selected opening to the requested balance calculation time"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0, 60, 3600, (6*time.Hour).Seconds(), day.Seconds(),
			(3*day).Seconds(), (7*day).Seconds(), (12*day).Seconds(), (30*day).Seconds(), (90*day).Seconds()),
	)
	if err != nil {
		return nil, fmt.Errorf("create snapshot replay age histogram: %w", err)
	}

	writes, err := meter.Int64Counter(
		"openmeter.credit.snapshot.writes",
		metric.WithDescription("Grant balance snapshot write decisions by trigger and outcome"),
		metric.WithUnit("{decision}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create snapshot write counter: %w", err)
	}

	return &Snapshots{lookups: lookups, replayAge: replayAge, writes: writes}, nil
}

// Lookup records whether credit accepted a persisted opening after validating it.
func (m *Snapshots) Lookup(ctx context.Context, owner models.NamespacedID, purpose LookupPurpose, outcome LookupOutcome) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("credit.snapshot.lookup.purpose", string(purpose)),
		attribute.String("credit.snapshot.lookup.outcome", string(outcome)),
	)
	if m != nil {
		m.lookups.Add(ctx, 1, snapshotAttributes(owner, attribute.String("purpose", string(purpose)), string(outcome)))
	}
}

// Replay measures the selected interval, which can span days even on a hit.
func (m *Snapshots) Replay(ctx context.Context, owner models.NamespacedID, purpose LookupPurpose, outcome LookupOutcome, age time.Duration) {
	if age < 0 {
		return
	}

	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("credit.snapshot.lookup.purpose", string(purpose)),
		attribute.String("credit.snapshot.lookup.outcome", string(outcome)),
		attribute.Float64("credit.snapshot.replay.seconds", age.Seconds()),
	)
	if m != nil {
		m.replayAge.Record(ctx, age.Seconds(), snapshotAttributes(owner, attribute.String("purpose", string(purpose)), string(outcome)))
	}
}

func (m *Snapshots) Write(ctx context.Context, owner models.NamespacedID, trigger WriteTrigger, outcome WriteOutcome) {
	if m != nil {
		m.writes.Add(ctx, 1, snapshotAttributes(owner, attribute.String("trigger", string(trigger)), string(outcome)))
	}
}

func snapshotAttributes(owner models.NamespacedID, operation attribute.KeyValue, outcome string) metric.MeasurementOption {
	return metric.WithAttributes(
		attribute.String("entitlement_id", owner.ID),
		attribute.String("owner_namespace", owner.Namespace),
		operation,
		attribute.String("outcome", outcome),
	)
}
