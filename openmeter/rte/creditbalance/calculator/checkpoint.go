package calculator

import (
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	"github.com/openmeterio/openmeter/openmeter/ledger/customerbalance"
	"github.com/openmeterio/openmeter/openmeter/rte"
	"github.com/openmeterio/openmeter/openmeter/rte/creditbalance"
	"github.com/openmeterio/openmeter/pkg/models"
)

// Version 3 saves FBO postings in one route. Older formats counted multiple
// accounts and included advance debt, which we now read on every refresh.
const checkpointVersion = 3

// checkpointScope says which balance a checkpoint was saved for. A checkpoint
// is only reused for the same account, currency and feature scope.
type checkpointScope struct {
	Account      models.NamespacedID `json:"account"`
	Currency     string              `json:"currency"`
	FeatureScope string              `json:"featureScope"`
}

func newCheckpointScope(key creditbalance.Key, account models.NamespacedID) (checkpointScope, error) {
	// A resolved custom currency reads its exact persisted precision, while
	// an unresolved reference matches all postings under the currency prefix.
	serialize := key.Currency.MarshalText
	if !key.Currency.IsResolved() {
		serialize = key.Currency.MarshalTextPrefix
	}

	currency, err := serialize()
	if err != nil {
		return checkpointScope{}, err
	}

	return checkpointScope{
		Account:      account,
		Currency:     string(currency),
		FeatureScope: key.FeatureScope(),
	}, nil
}

// fboCheckpoint is what we save about the customer's FBO account at one
// booking cutoff: how many entries were booked by then, and each funding
// source's amounts.
type fboCheckpoint struct {
	Version     int                `json:"version"`
	Scope       checkpointScope    `json:"scope"`
	At          time.Time          `json:"at"`
	BookedCount int                `json:"bookedCount"`
	Sources     []sourceCheckpoint `json:"sources"`
}

// sourceCheckpoint holds one funding source's booked amount at the cutoff and
// how far its future bookings pull the balance below that amount.
type sourceCheckpoint struct {
	ledger.SourceKey
	Booked      ledger.Balance       `json:"booked"`
	Drawdown    ledger.Balance       `json:"drawdown"`
	FutureCount int                  `json:"futureCount"`
	NextBooking time.Time            `json:"nextBooking,omitzero"`
	Filters     ledger.CreditFilters `json:"filters"`
	Priority    *int                 `json:"priority,omitempty"`
}

// Zero is a valid booked balance or drawdown. A missing amount must discard
// the checkpoint instead of turning an incomplete record into usable credit.
func (s *sourceCheckpoint) UnmarshalJSON(data []byte) error {
	type fields sourceCheckpoint
	decoded := struct {
		*fields
		Booked   *ledger.Balance `json:"booked"`
		Drawdown *ledger.Balance `json:"drawdown"`
	}{fields: (*fields)(s)}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}

	if decoded.Booked == nil || decoded.Drawdown == nil {
		return errors.New("source checkpoint requires booked balance and drawdown")
	}

	s.Booked = *decoded.Booked
	s.Drawdown = *decoded.Drawdown

	return nil
}

// minimum is the lowest balance the source reaches from the cutoff onward.
func (s sourceCheckpoint) minimum() ledger.Balance {
	return s.Booked.Sub(s.Drawdown)
}

// setRoute copies the spending rules from the route of the bucket's subaccount.
func (s *sourceCheckpoint) setRoute(bucket ledger.BalanceBucket) {
	route := bucket.Address.Route().Route()
	s.Filters = route.Filters
	s.Priority = route.CreditPriority
}

// decodeCheckpoints returns the saved checkpoints this calculator can use for
// the requested balance and cutoff. Anything it can't read is skipped: the
// balance can always be calculated without a checkpoint.
func decodeCheckpoints(history []rte.Checkpoint, scope checkpointScope, at time.Time) []fboCheckpoint {
	var candidates []fboCheckpoint
	for _, stored := range history {
		var cp fboCheckpoint
		if err := json.Unmarshal(stored.Data, &cp); err != nil {
			continue
		}

		if cp.Version != checkpointVersion || cp.Scope != scope {
			continue
		}

		// The payload must agree with the time it was stored under.
		if !cp.At.Equal(stored.At) || cp.At.After(at) {
			continue
		}

		if cp.valid() {
			candidates = append(candidates, cp)
		}
	}

	return candidates
}

func (cp fboCheckpoint) valid() bool {
	if cp.At.IsZero() || cp.BookedCount < 0 {
		return false
	}

	// A checkpoint without sources is saved as an empty list. Null means the
	// field is missing.
	if cp.Sources == nil {
		return false
	}

	// Every booked entry belongs to a source.
	if cp.BookedCount > 0 && len(cp.Sources) == 0 {
		return false
	}

	seen := make(map[ledger.SourceKey]struct{}, len(cp.Sources))
	for _, source := range cp.Sources {
		if _, duplicate := seen[source.SourceKey]; duplicate {
			return false
		}

		seen[source.SourceKey] = struct{}{}

		if !source.validIn(cp) {
			return false
		}
	}

	return true
}

func (s sourceCheckpoint) validIn(cp fboCheckpoint) bool {
	if s.SubAccountID == "" {
		return false
	}

	if id, ok := s.SourceChargeID.Get(); ok && id == "" {
		return false
	}

	if s.Filters.Version == 0 {
		return false
	}

	if s.Priority != nil && ledger.ValidateCreditPriority(*s.Priority) != nil {
		return false
	}

	// Without booked entries no source can hold a booked amount.
	if cp.BookedCount == 0 && !s.Booked.IsZero() {
		return false
	}

	if s.FutureCount < 0 || s.Drawdown.IsNegative() {
		return false
	}

	// Without future bookings there is nothing to draw down.
	if s.FutureCount == 0 {
		return s.NextBooking.IsZero() && s.Drawdown.IsZero()
	}

	// The next booking was still ahead when the checkpoint was taken.
	return s.NextBooking.After(cp.At)
}

// sameSchedule reports whether the source's future bookings are the ones the
// drawdown was calculated from. Bookings are append-only, so before the first
// one takes effect an equal count means nothing was added. After that, one
// booking may have matured while another was added, leaving the count the same.
func (s sourceCheckpoint) sameSchedule(at time.Time, current checkpoint.FutureBookings) bool {
	if s.FutureCount != current.Count {
		return false
	}

	if s.FutureCount == 0 {
		return true
	}

	return at.Before(s.NextBooking) && s.NextBooking.Equal(current.Next)
}

func (cp fboCheckpoint) sameSchedules(at time.Time, future map[ledger.SourceKey]checkpoint.FutureBookings) bool {
	withBookings := 0
	for _, source := range cp.Sources {
		if !source.sameSchedule(at, future[source.SourceKey]) {
			return false
		}

		if source.FutureCount > 0 {
			withBookings++
		}
	}

	// A source that only has future bookings may be missing from the checkpoint.
	return withBookings == len(future)
}

// ledgerInput turns the saved sources into the amounts customerbalance
// calculates from: the booked total and what each source can still spend.
// A source that ends up at or below zero supplies nothing.
func (cp fboCheckpoint) ledgerInput(request customerbalance.GetBalanceServiceInput) customerbalance.CalculateBalanceFromLedgerInput {
	input := customerbalance.CalculateBalanceFromLedgerInput{GetBalanceServiceInput: request}
	for _, source := range cp.Sources {
		input.BookedFBO = input.BookedFBO.Add(source.Booked)

		spendable := source.minimum()
		if !spendable.IsPositive() {
			continue
		}

		input.SpendableSources = append(input.SpendableSources, customerbalance.SpendableSource{
			SubAccountID:   source.SubAccountID,
			Filters:        source.Filters,
			CreditPriority: source.Priority,
			Amount:         spendable,
		})
	}

	return input
}

func (cp fboCheckpoint) hasOverdrawnSource() bool {
	return slices.ContainsFunc(cp.Sources, func(source sourceCheckpoint) bool {
		return source.minimum().IsNegative()
	})
}
