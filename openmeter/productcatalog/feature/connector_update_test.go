package feature_test

import (
	"context"
	"testing"

	"github.com/alpacahq/alpacadecimal"
	"github.com/stretchr/testify/require"

	productcatalogadapter "github.com/openmeterio/openmeter/openmeter/productcatalog/adapter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	pctestutils "github.com/openmeterio/openmeter/openmeter/productcatalog/testutils"
	"github.com/openmeterio/openmeter/openmeter/watermill/eventbus"
	"github.com/openmeterio/openmeter/openmeter/watermill/marshaler"
)

type recordingPublisher struct {
	eventbus.Publisher
	events []marshaler.Event
}

func (p *recordingPublisher) Publish(_ context.Context, event marshaler.Event) error {
	p.events = append(p.events, event)

	return nil
}

func TestUpdateFeatureWithoutUnitCostKeepsFeatureUnchanged(t *testing.T) {
	// given a feature with a manual unit cost
	env := pctestutils.NewTestEnv(t)
	t.Cleanup(func() {
		env.Close(t)
	})

	publisher := &recordingPublisher{Publisher: eventbus.NewMock(t)}
	features := feature.NewFeatureConnector(
		productcatalogadapter.NewPostgresFeatureRepo(env.Client, env.Logger), env.Meter, publisher,
	)

	input := pctestutils.NewTestFeature(t, pctestutils.NewTestNamespace(t))
	input.UnitCost = &feature.UnitCost{
		Type:   feature.UnitCostTypeManual,
		Manual: &feature.ManualUnitCost{Amount: alpacadecimal.NewFromFloat(0.05)},
	}

	created, err := features.CreateFeature(t.Context(), input)
	require.NoError(t, err)

	publisher.events = nil

	// when it is updated without a unit cost
	updated, err := features.UpdateFeature(t.Context(), feature.UpdateFeatureInputs{
		Namespace: input.Namespace,
		ID:        created.ID,
	})

	// then the stored feature is returned as it was and nothing is announced
	require.NoError(t, err)
	require.Equal(t, created.UpdatedAt, updated.UpdatedAt)
	require.NotNil(t, updated.UnitCost)
	require.Equal(t, 0.05, updated.UnitCost.Manual.Amount.InexactFloat64())
	require.Empty(t, publisher.events)
}
