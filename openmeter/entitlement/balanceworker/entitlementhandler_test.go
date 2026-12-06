package balanceworker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	metricnoop "go.opentelemetry.io/otel/metric/noop"

	"github.com/openmeterio/openmeter/openmeter/customer"
	"github.com/openmeterio/openmeter/openmeter/entitlement"
	"github.com/openmeterio/openmeter/openmeter/entitlement/balanceworker/filters"
	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/registry"
	"github.com/openmeterio/openmeter/openmeter/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
	pkgmodels "github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
)

type fakeEntitlementService struct {
	entitlement.Service
	ent entitlement.Entitlement
}

func (s *fakeEntitlementService) ListEntitlements(ctx context.Context, params entitlement.ListEntitlementsParams) (pagination.Result[entitlement.Entitlement], error) {
	return pagination.Result[entitlement.Entitlement]{Items: []entitlement.Entitlement{s.ent}, TotalCount: 1}, nil
}

type fakeFeatureConnector struct {
	feature.FeatureConnector
}

func (f *fakeFeatureConnector) GetFeature(ctx context.Context, namespace string, idOrKey string, includeArchived feature.IncludeArchivedFeature) (*feature.Feature, error) {
	return &feature.Feature{Namespace: namespace, ID: idOrKey}, nil
}

type fakeCustomerService struct {
	customer.Service
}

func (c *fakeCustomerService) GetCustomer(ctx context.Context, input customer.GetCustomerInput) (*customer.Customer, error) {
	return &customer.Customer{}, nil
}

type failingOncePublisher struct {
	failures  int
	published []marshaler.Event
}

func (p *failingOncePublisher) Publish(ctx context.Context, event marshaler.Event) error {
	if event == nil {
		return nil
	}

	if p.failures > 0 {
		p.failures--
		return errors.New("publish failed")
	}

	p.published = append(p.published, event)
	return nil
}

func (p *failingOncePublisher) WithContext(ctx context.Context) eventbus.ContextPublisher {
	return failingOnceContextPublisher{publisher: p, ctx: ctx}
}

func (p *failingOncePublisher) Marshaler() marshaler.Marshaler {
	return nil
}

type failingOnceContextPublisher struct {
	publisher *failingOncePublisher
	ctx       context.Context
}

func (p failingOnceContextPublisher) PublishIfNoError(event marshaler.Event, err error) error {
	if err != nil {
		return err
	}

	return p.publisher.Publish(p.ctx, event)
}

func TestDeleteSnapshotIsPublishedOnRetryAfterPublishFailure(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	ent := entitlement.Entitlement{
		GenericProperties: entitlement.GenericProperties{
			NamespacedModel: pkgmodels.NamespacedModel{Namespace: "ns"},
			ManagedModel: pkgmodels.ManagedModel{
				CreatedAt: now.Add(-time.Hour),
				UpdatedAt: now,
				DeletedAt: lo.ToPtr(now),
			},
			ID:         "ent-1",
			FeatureID:  "feat-1",
			CustomerID: "cust-1",
		},
	}

	hwm, err := filters.NewHighWatermarkCache(10)
	require.NoError(t, err)

	entFilters, err := EntitlementFilters{filters: []filters.NamedFilter{hwm}}.WithMetrics(metricnoop.NewMeterProvider().Meter("test"))
	require.NoError(t, err)

	publisher := &failingOncePublisher{failures: 1}

	w := &Worker{
		opts: WorkerOptions{
			EventBus: publisher,
			Entitlement: &registry.Entitlement{
				Entitlement: &fakeEntitlementService{ent: ent},
				Feature:     &fakeFeatureConnector{},
			},
			Customer: &fakeCustomerService{},
			Logger:   testutils.NewLogger(t),
		},
		filters: entFilters,
	}

	opts := []handleOption{
		WithSource("test"),
		WithEventAt(now),
		WithSourceOperation(snapshot.ValueOperationDelete),
	}

	// First delivery: the broker rejects the publish
	err = w.publishEntitlementEvent(ctx, pkgmodels.NamespacedID{Namespace: "ns", ID: "ent-1"}, opts...)
	require.Error(t, err)
	require.Empty(t, publisher.published)

	// Redelivery: the delete snapshot must be published
	err = w.publishEntitlementEvent(ctx, pkgmodels.NamespacedID{Namespace: "ns", ID: "ent-1"}, opts...)
	require.NoError(t, err)
	require.Len(t, publisher.published, 1)
}
