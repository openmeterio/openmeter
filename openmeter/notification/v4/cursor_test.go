package v4

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
)

func TestListItemsCursor(t *testing.T) {
	createdAt := time.Date(2026, 11, 20, 10, 0, 0, 0, time.FixedZone("CET", 3600))
	want := pagination.NewCursor(createdAt, "01J0000000000000000000ITEM")
	id := models.NamespacedID{Namespace: "ns", ID: "01J0000000000000000000ITEM"}

	assert.Equal(t, want, Rule{NamespacedID: id, ManagedModel: models.ManagedModel{CreatedAt: createdAt}}.Cursor())
	assert.Equal(t, want, Channel{NamespacedID: id, ManagedModel: models.ManagedModel{CreatedAt: createdAt}}.Cursor())
	assert.Equal(t, want, EventWithDeliverySummary{Event: Event{NamespacedID: id, CreatedAt: createdAt}}.Cursor())
}
