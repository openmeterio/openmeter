package productcatalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/pkg/models"
)

type validationFeatureResolver struct {
	productcatalog.FeatureResolver
	batch func(context.Context, string, ...string) (map[string]*feature.Feature, error)
}

func (r validationFeatureResolver) BatchResolve(ctx context.Context, namespace string, identifiers ...string) (map[string]*feature.Feature, error) {
	return r.batch(ctx, namespace, identifiers...)
}

func TestValidateFeatureReferences(t *testing.T) {
	now := time.Now().UTC()
	active := feature.Feature{
		Namespace: "namespace", ID: "feature-id", Key: "feature-key", Name: "Feature",
		CreatedAt: now, UpdatedAt: now,
	}
	archived := active
	archived.ArchivedAt = &now
	otherNamespace := active
	otherNamespace.Namespace = "other"
	otherFeature := active
	otherFeature.ID = "other-id"
	lookupErr := errors.New("database unavailable")

	tests := []struct {
		name        string
		namespace   string
		references  []feature.FeatureReference
		features    map[string]*feature.Feature
		identifiers []string
		lookupErr   error
		cancel      bool
		wantError   string
		wantCause   error
	}{
		{
			name:      "empty filter skips lookup",
			namespace: "namespace",
		},
		{
			name:      "missing namespace",
			wantError: "namespace is required",
		},
		{
			name:       "missing identity skips lookup",
			namespace:  "namespace",
			references: []feature.FeatureReference{{}},
			wantError:  "id or key is required",
		},
		{
			name:        "batch lookup deduplicates identifiers without changing references",
			namespace:   "namespace",
			references:  []feature.FeatureReference{{ID: new(active.ID)}, {Key: new(active.Key)}, {ID: new(active.ID), Key: new(active.Key)}},
			features:    map[string]*feature.Feature{active.ID: &active, active.Key: &active},
			identifiers: []string{active.ID, active.Key},
		},
		{
			name:        "missing feature",
			namespace:   "namespace",
			references:  []feature.FeatureReference{{ID: new(active.ID)}},
			identifiers: []string{active.ID},
			wantError:   "unavailable",
		},
		{
			name:        "archived feature",
			namespace:   "namespace",
			references:  []feature.FeatureReference{{ID: new(active.ID)}},
			features:    map[string]*feature.Feature{active.ID: &archived},
			identifiers: []string{active.ID},
			wantError:   "archived",
		},
		{
			name:        "other namespace",
			namespace:   "namespace",
			references:  []feature.FeatureReference{{ID: new(active.ID)}},
			features:    map[string]*feature.Feature{active.ID: &otherNamespace},
			identifiers: []string{active.ID},
			wantError:   "unavailable",
		},
		{
			name:        "key lookup cannot satisfy a different id",
			namespace:   "namespace",
			references:  []feature.FeatureReference{{ID: new(active.ID)}},
			features:    map[string]*feature.Feature{active.ID: &otherFeature},
			identifiers: []string{active.ID},
			wantError:   "id mismatch",
		},
		{
			name:        "both identities must exist",
			namespace:   "namespace",
			references:  []feature.FeatureReference{{ID: new(active.ID), Key: new(active.Key)}},
			features:    map[string]*feature.Feature{active.ID: &active},
			identifiers: []string{active.ID, active.Key},
			wantError:   "unavailable",
		},
		{
			name:        "both identities must identify the same feature",
			namespace:   "namespace",
			references:  []feature.FeatureReference{{ID: new(active.ID), Key: new(active.Key)}},
			features:    map[string]*feature.Feature{active.ID: &active, active.Key: &otherFeature},
			identifiers: []string{active.ID, active.Key},
			wantError:   "id mismatch",
		},
		{
			name:        "lookup failure remains operational",
			namespace:   "namespace",
			references:  []feature.FeatureReference{{ID: new(active.ID)}},
			identifiers: []string{active.ID},
			lookupErr:   lookupErr,
			wantError:   "failed to resolve features",
			wantCause:   lookupErr,
		},
		{
			name:        "cancellation during lookup retains cause",
			namespace:   "namespace",
			references:  []feature.FeatureReference{{ID: new(active.ID)}},
			identifiers: []string{active.ID},
			lookupErr:   context.Canceled,
			wantError:   "context canceled",
			wantCause:   context.Canceled,
		},
		{
			name:       "canceled context skips lookup",
			namespace:  "namespace",
			references: []feature.FeatureReference{{ID: new(active.ID)}},
			cancel:     true,
			wantError:  "context canceled",
			wantCause:  context.Canceled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			if tt.cancel {
				cancel()
			}

			calls := 0
			resolver := validationFeatureResolver{batch: func(gotContext context.Context, namespace string, identifiers ...string) (map[string]*feature.Feature, error) {
				calls++
				require.Equal(t, ctx, gotContext)
				require.Equal(t, tt.namespace, namespace)
				require.Equal(t, tt.identifiers, identifiers)

				return tt.features, tt.lookupErr
			}}

			before, err := json.Marshal(tt.references)
			require.NoError(t, err)

			err = productcatalog.ValidateFeatureReferences(ctx, resolver, tt.namespace, tt.references...)
			if tt.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantError)
				require.Equal(t, tt.wantCause == nil, models.IsGenericValidationError(err))
			}

			if tt.wantCause != nil {
				require.ErrorIs(t, err, tt.wantCause)
			}

			if len(tt.identifiers) == 0 {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}

			after, err := json.Marshal(tt.references)
			require.NoError(t, err)

			require.Equal(t, before, after)
			for _, reference := range tt.references {
				require.False(t, reference.IsResolved())
			}
		})
	}
}
