package pagination

import (
	"context"
	"errors"
	"fmt"

	"github.com/openmeterio/openmeter/pkg/models"
)

// Item is the interface that must be implemented by items used in cursor pagination.
// It provides access to the time and ID fields needed for cursor generation.
type Item interface {
	// Cursor returns the cursor used for cursor-based ordering
	Cursor() Cursor
}

type Paginator[T any] interface {
	Paginate(ctx context.Context, cursor *Cursor) (Result[T], error)
}

type paginator[T any] struct {
	fn func(ctx context.Context, cursor *Cursor) (Result[T], error)
}

var _ Paginator[any] = (*paginator[any])(nil)

func (p *paginator[T]) Paginate(ctx context.Context, cursor *Cursor) (Result[T], error) {
	return p.fn(ctx, cursor)
}

func NewPaginator[T any](fn func(ctx context.Context, cursor *Cursor) (Result[T], error)) Paginator[T] {
	return &paginator[T]{fn: fn}
}

var _ models.Validator = (*CursorPage)(nil)

// CursorPage selects one page of a list ordered by (time, id). After and Before
// are mutually exclusive.
type CursorPage struct {
	Size   int
	After  *Cursor
	Before *Cursor
}

func (p CursorPage) Validate() error {
	var errs []error

	if p.Size < 1 {
		errs = append(errs, fmt.Errorf("page size must be positive, got %d", p.Size))
	}

	if p.After != nil && p.Before != nil {
		errs = append(errs, errors.New("page after and before are mutually exclusive"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
