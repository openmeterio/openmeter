package calculator

import (
	"encoding/json"
	"errors"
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

	return checkpointScope{Account: account, Currency: string(currency), FeatureScope: key.FeatureScope()}, nil
}

type fboCheckpoint struct {
	Version     int                `json:"version"`
	Scope       checkpointScope    `json:"scope"`
	At          time.Time          `json:"at"`
	BookedCount int                `json:"bookedCount"`
	Sources     []sourceCheckpoint `json:"sources"`
}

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

	s.Booked, s.Drawdown = *decoded.Booked, *decoded.Drawdown

	return nil
}

func decodeCheckpoints(history []rte.Checkpoint, scope checkpointScope, at time.Time) []fboCheckpoint {
	var candidates []fboCheckpoint
	for _, stored := range history {
		var cp fboCheckpoint
		if err := json.Unmarshal(stored.Data, &cp); err != nil {
			continue
		}

		if cp.Version == checkpointVersion && cp.Scope == scope && cp.At.Equal(stored.At) && !cp.At.After(at) && cp.valid() {
			candidates = append(candidates, cp)
		}
	}

	return candidates
}

func (cp fboCheckpoint) valid() bool {
	if cp.At.IsZero() || cp.BookedCount < 0 || cp.Sources == nil || (cp.BookedCount > 0 && len(cp.Sources) == 0) {
		return false
	}

	seen := make(map[ledger.SourceKey]struct{}, len(cp.Sources))
	for _, source := range cp.Sources {
		if source.SubAccountID == "" || (source.SourceChargeID.IsPresent() && source.SourceChargeID.OrEmpty() == "") {
			return false
		}

		if source.Filters.Version == 0 || (source.Priority != nil && ledger.ValidateCreditPriority(*source.Priority) != nil) {
			return false
		}

		if cp.BookedCount == 0 && !source.Booked.IsZero() {
			return false
		}

		if source.FutureCount < 0 || source.Drawdown.IsNegative() ||
			(source.FutureCount == 0 && (!source.NextBooking.IsZero() || !source.Drawdown.IsZero())) ||
			(source.FutureCount > 0 && !source.NextBooking.After(cp.At)) {
			return false
		}

		if _, duplicate := seen[source.SourceKey]; duplicate {
			return false
		}

		seen[source.SourceKey] = struct{}{}
	}

	return true
}

// Before the first future booking takes effect, a source's append-only
// schedule can only grow. Once that time passes, two different schedules
// may have the same count.
func (s sourceCheckpoint) sameSchedule(at time.Time, current checkpoint.FutureBookings) bool {
	return s.FutureCount == current.Count && (s.FutureCount == 0 ||
		(at.Before(s.NextBooking) && s.NextBooking.Equal(current.Next)))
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

	// A future-only source may be entirely absent from the previous opening.
	return withBookings == len(future)
}

func (cp fboCheckpoint) ledgerInputs(request customerbalance.GetBalanceServiceInput) (customerbalance.CalculateBalanceFromLedgerInput, bool) {
	input := customerbalance.CalculateBalanceFromLedgerInput{GetBalanceServiceInput: request}
	var hasNegative bool
	for _, source := range cp.Sources {
		input.BookedFBO = input.BookedFBO.Add(source.Booked)
		minimum := source.Booked.Sub(source.Drawdown)
		if minimum.IsPositive() {
			input.SpendableSources = append(input.SpendableSources, customerbalance.SpendableSource{
				SubAccountID:   source.SubAccountID,
				Filters:        source.Filters,
				CreditPriority: source.Priority,
				Amount:         minimum,
			})
		} else if minimum.IsNegative() {
			hasNegative = true
		}
	}

	return input, hasNegative
}
