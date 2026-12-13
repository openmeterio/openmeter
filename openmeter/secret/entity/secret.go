package secretentity

import (
	"errors"
	"fmt"

	"github.com/openmeterio/openmeter/openmeter/app"
	"github.com/openmeterio/openmeter/pkg/models"
)

// InitialSecretGeneration is the generation of a secret reference whose value was never replaced.
const InitialSecretGeneration = 1

// SecretID represents a secret identifier.
type SecretID struct {
	models.NamespacedID
	AppID app.AppID
	Key   string
	// Generation is bumped each time the secret's value is replaced. Stores that overwrite in place
	// keep the ID, so cache by ID and generation. Whoever persists the reference owns it; stores
	// return InitialSecretGeneration on create and their input's generation otherwise.
	Generation int
}

func NewSecretID(appID app.AppID, id string, key string, generation int) SecretID {
	return SecretID{
		NamespacedID: models.NamespacedID{
			Namespace: appID.Namespace,
			ID:        id,
		},
		AppID:      appID,
		Key:        key,
		Generation: generation,
	}
}

func (i SecretID) Validate() error {
	if err := i.NamespacedID.Validate(); err != nil {
		return models.NewGenericValidationError(
			fmt.Errorf("secret: %w", err),
		)
	}

	if err := i.AppID.Validate(); err != nil {
		return models.NewGenericValidationError(
			fmt.Errorf("secret app id: %w", err),
		)
	}

	if i.Namespace != i.AppID.Namespace {
		return models.NewGenericValidationError(
			errors.New("secret and app must be in the same namespace"),
		)
	}

	if i.Key == "" {
		return models.NewGenericValidationError(
			errors.New("secret key is required"),
		)
	}

	// A zero generation means the reference was built without one. Reject it here: a consumer
	// caching by generation would otherwise keep serving the old value after a rotation.
	if i.Generation < InitialSecretGeneration {
		return models.NewGenericValidationError(
			fmt.Errorf("secret generation must be at least %d", InitialSecretGeneration),
		)
	}

	return nil
}

// Secret represents a secret with a value.
type Secret struct {
	SecretID SecretID
	Value    string
}

func (s Secret) Validate() error {
	if err := s.SecretID.Validate(); err != nil {
		return models.NewGenericValidationError(
			fmt.Errorf("secret %w", err),
		)
	}

	if s.Value == "" {
		return models.NewGenericValidationError(
			errors.New("secret value is required"),
		)
	}

	return nil
}
