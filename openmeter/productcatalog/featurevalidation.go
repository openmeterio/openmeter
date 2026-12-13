package productcatalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/pkg/models"
)

// ValidateFeatureReferences checks that all references identify active Features in
// the namespace. It does not hydrate or rewrite the caller's references.
func ValidateFeatureReferences(ctx context.Context, resolver FeatureResolver, namespace string, references ...feature.FeatureReference) error {
	var errs []error
	if namespace == "" {
		errs = append(errs, errors.New("namespace is required"))
	}

	var identifiers []string
	for i, reference := range references {
		if err := reference.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("invalid features[%d]: %w", i, err))
		}

		if reference.ID != nil {
			identifiers = append(identifiers, *reference.ID)
		}

		if reference.Key != nil {
			identifiers = append(identifiers, *reference.Key)
		}
	}

	if err := models.NewNillableGenericValidationError(errors.Join(errs...)); err != nil {
		return err
	}

	if len(identifiers) == 0 {
		return nil
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	features, err := resolver.BatchResolve(ctx, namespace, lo.Uniq(identifiers)...)
	if err != nil {
		return fmt.Errorf("failed to resolve features: %w", err)
	}

	for i, reference := range references {
		// Check both lookups when both identities are supplied. BatchResolve is
		// keyed by IDs and keys, so finding one does not establish their agreement.
		for _, identifier := range []*string{reference.ID, reference.Key} {
			if identifier == nil {
				continue
			}

			resolved := features[*identifier]
			switch {
			case resolved == nil || resolved.Namespace != namespace:
				errs = append(errs, fmt.Errorf("invalid features[%d]: feature %q is unavailable", i, *identifier))
			case resolved.ArchivedAt != nil:
				errs = append(errs, fmt.Errorf("invalid features[%d]: feature %q is archived", i, *identifier))
			default:
				if _, err := reference.WithFeature(resolved); err != nil {
					errs = append(errs, fmt.Errorf("invalid features[%d]: %w", i, err))
				}
			}
		}
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
