package rte

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"time"
)

// Checkpoint is working data a calculator saved at one point in time so a
// later calculation can start from it. Only that calculator reads Data, which
// must hold enough for it to check the checkpoint is still correct.
type Checkpoint struct {
	At   time.Time       `json:"at"`
	Data json.RawMessage `json:"data"`
}

type Checkpoints []Checkpoint

// Keep a few recent checkpoints and skip any that are too large to be worth
// storing. A balance can always be calculated without one.
const (
	maxCheckpoints    = 4
	maxCheckpointSize = 64 << 10
)

// Candidates returns the usable checkpoints at or before the requested time,
// newest first, one per time. Later ones can exist: a retry or a clock change
// may ask for a time before the newest stored checkpoint.
func (history Checkpoints) Candidates(at time.Time) Checkpoints {
	var candidates Checkpoints
	for _, cp := range history {
		if cp.At.IsZero() || cp.At.After(at) {
			continue
		}

		// PostgreSQL adds whitespace when returning jsonb. Apply the admission
		// limit to the same compact payload that was accepted on write.
		if len(cp.Data) > maxCheckpointSize {
			var compact bytes.Buffer
			if err := json.Compact(&compact, cp.Data); err != nil || compact.Len() > maxCheckpointSize {
				continue
			}

			cp.Data = compact.Bytes()
		} else if !json.Valid(cp.Data) {
			continue
		}

		candidates = append(candidates, cp)
	}

	slices.SortStableFunc(candidates, func(a, b Checkpoint) int { return b.At.Compare(a.At) })
	candidates = slices.CompactFunc(candidates, func(a, b Checkpoint) bool { return a.At.Equal(b.At) })

	return candidates[:min(len(candidates), maxCheckpoints)]
}

// IncrementalCalculator can reuse part of an earlier calculation after verifying
// its inputs. Each candidate is independent. A missing or incompatible checkpoint
// must still produce the same value as Calculate.
type IncrementalCalculator[K Key, V any] interface {
	Calculator[K, V]
	CalculateIncremental(context.Context, CalculateInput[K], []Checkpoint) (IncrementalResult[V], error)
}

type CheckpointUse uint8

const (
	CheckpointUseUnused CheckpointUse = iota
	CheckpointUseReused
	CheckpointUseAdvanced
)

type IncrementalResult[V any] struct {
	Value V

	// Checkpoint is optional. A calculation that reused a saved checkpoint as it
	// was has nothing new to save.
	Checkpoint *Checkpoint

	// Use distinguishes reuse of an unchanged input from advancing an opening
	// balance through later source movements.
	Use CheckpointUse
}
