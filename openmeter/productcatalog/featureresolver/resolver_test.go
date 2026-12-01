package featureresolver_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/meter"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/featureresolver"
	pctestutils "github.com/openmeterio/openmeter/openmeter/productcatalog/testutils"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination"
)

func Test_NamespacedFeatureResolver(t *testing.T) {
	// Setup test environment
	env := pctestutils.NewTestEnv(t)
	t.Cleanup(func() {
		env.Close(t)
	})

	// Run database migrations

	// Get new namespace ID
	namespace := pctestutils.NewTestNamespace(t)

	// Setup meter repository
	err := env.Meter.ReplaceMeters(t.Context(), pctestutils.NewTestMeters(t, namespace))
	require.NoError(t, err, "replacing meters must not fail")

	result, err := env.Meter.ListMeters(t.Context(), meter.ListMetersParams{
		Page: pagination.Page{
			PageSize:   1000,
			PageNumber: 1,
		},
		Namespace: namespace,
	})
	require.NoErrorf(t, err, "listing meters must not fail")

	meters := result.Items
	require.NotEmptyf(t, meters, "list of Meters must not be empty")

	// Set a feature for each meter
	features := make([]feature.Feature, 0, len(meters))
	for _, m := range meters {
		input := pctestutils.NewTestFeatureFromMeter(t, &m)

		feat, err := env.Feature.CreateFeature(t.Context(), input)
		require.NoErrorf(t, err, "creating feature must not fail")
		require.NotNil(t, feat, "feature must not be empty")

		features = append(features, feat)
	}

	require.NotEmptyf(t, features, "list of Features must not be empty")
	require.Lenf(t, features, len(meters), "list of Features must have the same length as the list of Meters")

	resolver, err := featureresolver.New(env.Feature)
	require.NoError(t, err, "creating feature resolver must not fail")

	namespacedResolver := resolver.WithNamespace(namespace)

	t.Run("Resolve", func(t *testing.T) {
		tests := []struct {
			name       string
			featureID  *string
			featureKey *string

			expectedError error
		}{
			{
				name:          "nil",
				featureID:     nil,
				featureKey:    nil,
				expectedError: errors.New("feature id or key is required"),
			},
			{
				name:          "by id",
				featureID:     &features[0].ID,
				featureKey:    nil,
				expectedError: nil,
			},
			{
				name:          "by key",
				featureID:     nil,
				featureKey:    &features[0].Key,
				expectedError: nil,
			},
			{
				name:          "by both id and key",
				featureID:     &features[0].ID,
				featureKey:    &features[0].Key,
				expectedError: nil,
			},
			{
				name:          "by non-existing id",
				featureID:     lo.ToPtr("abracadabraId"),
				featureKey:    nil,
				expectedError: new(models.GenericNotFoundError),
			},
			{
				name:          "by non-existing key",
				featureID:     nil,
				featureKey:    lo.ToPtr("abracadabraKey"),
				expectedError: new(models.GenericNotFoundError),
			},
			{
				name:          "by non-existing id and key",
				featureID:     lo.ToPtr("abracadabraId"),
				featureKey:    lo.ToPtr("abracadabraKey"),
				expectedError: new(models.GenericNotFoundError),
			},
			{
				name:          "mismatched id and key",
				featureID:     &features[0].ID,
				featureKey:    &features[1].Key,
				expectedError: new(models.GenericConflictError),
			},
			{
				name:          "id is actually a key",
				featureID:     &features[0].Key,
				featureKey:    nil,
				expectedError: new(models.GenericConflictError),
			},
			{
				name:          "key is actually an id",
				featureID:     nil,
				featureKey:    &features[0].ID,
				expectedError: new(models.GenericConflictError),
			},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				var f *feature.Feature

				f, err = namespacedResolver.Resolve(t.Context(), feature.FeatureReference{ID: test.featureID, Key: test.featureKey})
				if test.expectedError != nil {
					assert.ErrorAsf(t, err, &test.expectedError, "expected error %v", test.expectedError)
				} else {
					require.NoErrorf(t, err, "expected no error: %v", err)

					if test.featureID != nil {
						assert.Equalf(t, *test.featureID, f.ID, "resolved feature id must be equal to the one we set")
					}

					if test.featureKey != nil {
						assert.Equalf(t, *test.featureKey, f.Key, "resolved feature key must be equal to the one we set")
					}
				}
			})
		}
	})

	t.Run("BatchResolve", func(t *testing.T) {
		testBatch := map[string]*feature.Feature{
			features[0].ID:  &features[0],
			features[0].Key: &features[0],
			features[1].ID:  &features[1],
			features[1].Key: &features[1],
			features[2].ID:  &features[2],
			features[2].Key: &features[2],
			"abracadabra":   nil,
		}

		idOrKeys := lo.MapToSlice(testBatch, func(key string, _ *feature.Feature) string {
			return key
		})

		var resolved map[string]*feature.Feature

		resolved, err = namespacedResolver.BatchResolve(t.Context(), idOrKeys...)
		require.NoErrorf(t, err, "expected no error: %v", err)

		for k, f := range testBatch {
			if f != nil {
				assert.NotNilf(t, resolved[k], "resolved feature must not be nil")
				assert.Equalf(t, f.ID, resolved[k].ID, "resolved feature id must be equal to the one we set")
				assert.Equalf(t, f.Key, resolved[k].Key, "resolved feature key must be equal to the one we set")
			} else {
				assert.Nilf(t, resolved[k], "resolved feature must be nil")
			}
		}
	})

	t.Run("BatchResolve above PostgreSQL parameter limit", func(t *testing.T) {
		// Given more identifiers than a single ID-or-key query can bind, with
		// real Features at both ends of the input and missing references between.
		identifiers := make([]string, 32769)
		for i := range identifiers {
			identifiers[i] = fmt.Sprintf("missing-feature-%d", i)
		}

		identifiers[0] = features[0].ID
		identifiers[len(identifiers)-1] = features[1].Key

		// When the real resolver queries PostgreSQL, all chunks must be combined.
		resolved, err := namespacedResolver.BatchResolve(t.Context(), identifiers...)
		require.NoError(t, err)

		// Then valid references resolve across chunks and missing ones stay nil.
		require.Len(t, resolved, len(identifiers))
		require.NotNil(t, resolved[features[0].ID])
		require.Equal(t, features[0].ID, resolved[features[0].ID].ID)

		require.NotNil(t, resolved[features[1].Key])
		require.Equal(t, features[1].ID, resolved[features[1].Key].ID)

		require.Nil(t, resolved[identifiers[1000]])
	})
}

type batchFeatureConnector struct {
	feature.FeatureConnector
	list func(context.Context, feature.ListFeaturesParams) (pagination.Result[feature.Feature], error)
}

func (c batchFeatureConnector) ListFeatures(ctx context.Context, params feature.ListFeaturesParams) (pagination.Result[feature.Feature], error) {
	return c.list(ctx, params)
}

func TestBatchResolveChunks(t *testing.T) {
	tests := []struct {
		name       string
		count      int
		duplicates bool
		wantChunks int
	}{
		{
			name: "empty",
		},
		{
			name:       "below boundary",
			count:      999,
			wantChunks: 1,
		},
		{
			name:       "at boundary",
			count:      1000,
			wantChunks: 1,
		},
		{
			name:       "above boundary",
			count:      1001,
			wantChunks: 2,
		},
		{
			name:       "multiple chunks",
			count:      2001,
			wantChunks: 3,
		},
		{
			name:       "duplicates do not add chunks",
			count:      1000,
			duplicates: true,
			wantChunks: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Given paginated Features and one missing reference in each input.
			identifiers := make([]string, tt.count)
			for i := range identifiers {
				identifiers[i] = fmt.Sprintf("feature-%d", i)
			}

			if tt.duplicates {
				identifiers = append(identifiers, identifiers...)
			}

			original := slices.Clone(identifiers)
			var batches [][]string
			var pages []int
			connector := batchFeatureConnector{list: func(ctx context.Context, params feature.ListFeaturesParams) (pagination.Result[feature.Feature], error) {
				require.Equal(t, t.Context(), ctx)
				require.Equal(t, "namespace", params.Namespace)
				require.False(t, params.IncludeArchived)
				require.LessOrEqual(t, len(params.IDsOrKeys), 1000)

				if params.Page.PageNumber == 1 {
					batches = append(batches, slices.Clone(params.IDsOrKeys))
					pages = append(pages, 0)
				}

				pages[len(pages)-1]++
				require.Equal(t, pages[len(pages)-1], params.Page.PageNumber)
				require.Equal(t, batches[len(batches)-1], params.IDsOrKeys)

				var items []feature.Feature
				for _, id := range params.IDsOrKeys {
					if id == "feature-0" {
						continue
					}

					items = append(items, feature.Feature{ID: id, Key: "key-" + id, Namespace: params.Namespace})
				}

				start := min(params.Page.Offset(), len(items))
				end := min(start+params.Page.PageSize, len(items))

				return pagination.Result[feature.Feature]{Page: params.Page, TotalCount: len(items), Items: items[start:end]}, nil
			}}
			resolver, err := featureresolver.New(connector)
			require.NoError(t, err)

			// When resolving, each chunk is paginated independently.
			resolved, err := resolver.BatchResolve(t.Context(), "namespace", identifiers...)
			require.NoError(t, err)

			// Then deduplicated inputs are queried once and every chunk contributes.
			require.Len(t, batches, tt.wantChunks)
			require.Len(t, resolved, tt.count)
			require.Equal(t, original, identifiers)

			if tt.count == 0 {
				require.Nil(t, resolved)

				return
			}

			require.Equal(t, lo.Uniq(identifiers), slices.Concat(batches...))
			require.Nil(t, resolved["feature-0"])

			for _, id := range identifiers[1:tt.count] {
				require.NotNil(t, resolved[id])
				require.Equal(t, id, resolved[id].ID)
			}
		})
	}
}

func TestBatchResolveErrors(t *testing.T) {
	lookupErr := errors.New("lookup failed")
	tests := []struct {
		name        string
		cancelFirst bool
		cancelAfter bool
		wantCalls   int
		wantError   error
	}{
		{
			name:        "already canceled",
			cancelFirst: true,
			wantError:   context.Canceled,
		},
		{
			name:        "canceled between chunks",
			cancelAfter: true,
			wantCalls:   1,
			wantError:   context.Canceled,
		},
		{
			name:      "lookup fails after a successful chunk",
			wantCalls: 2,
			wantError: lookupErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Given enough identifiers for two chunks and a failure before completion.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			identifiers := make([]string, 1001)
			for i := range identifiers {
				identifiers[i] = fmt.Sprintf("feature-%d", i)
			}

			calls := 0
			connector := batchFeatureConnector{list: func(gotCtx context.Context, params feature.ListFeaturesParams) (pagination.Result[feature.Feature], error) {
				require.Equal(t, ctx, gotCtx)

				calls++
				if calls == 2 {
					return pagination.Result[feature.Feature]{}, lookupErr
				}

				if tt.cancelAfter {
					cancel()
				}

				return pagination.Result[feature.Feature]{Items: []feature.Feature{{ID: params.IDsOrKeys[0]}}}, nil
			}}
			resolver, err := featureresolver.New(connector)
			require.NoError(t, err)

			if tt.cancelFirst {
				cancel()
			}

			// When a chunk fails, no partial resolution should escape to the caller.
			resolved, err := resolver.BatchResolve(ctx, "namespace", identifiers...)

			// Then the original cause survives and no later chunk runs.
			require.ErrorIs(t, err, tt.wantError)
			require.Nil(t, resolved)
			require.Equal(t, tt.wantCalls, calls)
		})
	}
}
