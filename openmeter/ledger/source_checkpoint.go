package ledger

import (
	"time"

	"github.com/alpacahq/alpacadecimal"
)

// SourceCheckpoint keeps the signed booked balance and the largest cumulative
// decrease from zero in this source's eligible future postings. Spendability
// can change when a posting is appended or when the next booking takes effect.
type SourceCheckpoint struct {
	SourceBooking
	Drawdown alpacadecimal.Decimal `json:"drawdown"`
}

// CanReuseDrawdown checks the future schedule independently of the booked
// amount. Before its first booking takes effect the old schedule can only grow,
// so an unchanged count proves no entries were added to it.
func (s SourceCheckpoint) CanReuseDrawdown(at time.Time, booking SourceBooking) bool {
	return s.SourceKey == booking.SourceKey && s.FutureCount == booking.FutureCount &&
		(s.ExpiresAt == nil || at.Before(*s.ExpiresAt))
}
