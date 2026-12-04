package historical

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"

	"github.com/openmeterio/openmeter/openmeter/ledger"
	"github.com/openmeterio/openmeter/openmeter/ledger/checkpoint"
	"github.com/openmeterio/openmeter/pkg/framework/entutils"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
)

type Repo interface {
	checkpoint.Reader
	entutils.TxCreator

	// Create a transaction group
	CreateTransactionGroup(ctx context.Context, transactionGroup CreateTransactionGroupInput) (TransactionGroupData, error)

	// Get a transaction group with hydrated transactions and entries.
	GetTransactionGroup(ctx context.Context, id models.NamespacedID) (*TransactionGroup, error)

	// Book a transaction
	BookTransaction(ctx context.Context, groupID models.NamespacedID, transaction ledger.TransactionInput) (*Transaction, error)

	// Sum ledger entries for a query result set
	SumEntries(ctx context.Context, query ledger.Query) (alpacadecimal.Decimal, error)

	GetBalancesAtBoundaries(ctx context.Context, input ledger.GetBalancesAtBoundariesInput) ([]ledger.Balance, error)

	// Get balance buckets grouped by sub-account and requested dimensions.
	GetBalanceBuckets(ctx context.Context, query ledger.BalanceBucketQuery) ([]ledger.BalanceBucket, error)
	GetMinimumBalanceBuckets(ctx context.Context, query ledger.MinimumBalanceBucketQuery) ([]ledger.BalanceBucket, error)

	// List transactions with pagination
	ListTransactions(ctx context.Context, input ledger.ListTransactionsInput) (ledger.ListTransactionsResult, error)
}

// ----------------------------------------------------------------------------
// Parameter types
// ----------------------------------------------------------------------------

type ListEntriesInput struct {
	Cursor *pagination.Cursor
	Limit  int

	Filters ledger.Filters
	Expand  EntryExpand
}

type EntryExpand struct {
	Route bool
}

// ----------------------------------------------------------------------------
// Input and output types
// ----------------------------------------------------------------------------

type CreateTransactionInput struct {
	Namespace string
	// Annotations models.Annotations

	GroupID  string
	BookedAt time.Time
}

type CreateTransactionGroupInput struct {
	ID        string
	Namespace string

	Annotations models.Annotations
}

func (i CreateTransactionGroupInput) Validate() error {
	var errs []error
	if i.Namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	if err := ledger.ValidateAssignedID(i.ID); err != nil {
		errs = append(errs, fmt.Errorf("ID: %w", err))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}

type TransactionGroupData struct {
	ID        string
	Namespace string
	CreatedAt time.Time

	Annotations models.Annotations
}

type TransactionData struct {
	GroupID     string
	ID          string
	Namespace   string
	Annotations models.Annotations
	CreatedAt   time.Time

	BookedAt time.Time
}
