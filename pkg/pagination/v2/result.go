package pagination

import "github.com/samber/lo"

// Result represents the response structure for cursor-based pagination
type Result[T any] struct {
	// The items returned. Services that support Before pages return them in the
	// requested list order, also for a Before page.
	Items []T `json:"items"`

	// Cursor for the next page. Services that fill PreviousCursor set it only
	// when items follow the last item in the list order.
	NextCursor *Cursor `json:"nextCursor"`

	// PreviousCursor is the cursor for the page before this one. It is opt-in:
	// NewResult never sets it. Services that support Before pages set it only
	// when items precede the first item in the list order.
	PreviousCursor *Cursor `json:"previousCursor,omitempty"`
}

// NewResult creates a new pagination result from an ordered list of items.
// T must implement the Item interface for cursor generation.
//
// It sets NextCursor from the last item whenever there are items, without
// checking that more items exist, and never sets PreviousCursor. Services that
// need exact next and previous cursors build the Result themselves.
func NewResult[T Item](items []T) Result[T] {
	result := Result[T]{
		Items: items,
	}

	// Generate next cursor from the last item if there are any items
	if len(items) > 0 {
		lastItem := items[len(items)-1]
		result.NextCursor = lo.ToPtr(lastItem.Cursor())
	}

	return result
}
