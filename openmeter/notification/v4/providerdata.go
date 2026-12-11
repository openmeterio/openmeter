package v4

import (
	"errors"
	"maps"
	"strings"

	"github.com/openmeterio/openmeter/pkg/models"
)

// ProviderName identifies an implementation, independently of its Channel type.
// Its lowercase string identifies the owner of persisted provider data.
type ProviderName string

var _ models.Validator = ProviderName("")

func (n ProviderName) Validate() error {
	if strings.TrimSpace(string(n)) == "" {
		return models.NewGenericValidationError(errors.New("provider name is required"))
	}

	return nil
}

// String returns the lowercase name used as a ProviderDataCollection key.
func (n ProviderName) String() string {
	return strings.ToLower(string(n))
}

// ProviderDataCollection stores operational metadata by provider implementation.
// The outer key is the lowercase Provider.Name().String(), such as "svix",
// not a Channel type.
// Each inner map contains that provider's opaque, unprefixed keys and values:
//
//	{
//	    "svix": {"message_id": "msg_123", "endpoint_id": "ep_456"},
//	    "other": {"resource_id": "resource_789"}
//	}
//
// Providers receive only their own inner map. WithProviderData replaces that
// provider's complete entry, or removes it for empty data, preserving other owners.
// Values must not contain secrets. Use Clone when crossing ownership boundaries;
// converting to or from Ent's nested map alone does not copy either map level.
type ProviderDataCollection map[string]map[string]string

func (d ProviderDataCollection) Clone() ProviderDataCollection {
	if d == nil {
		return nil
	}

	result := make(ProviderDataCollection, len(d))
	for name, data := range d {
		result[name] = maps.Clone(data)
	}

	return result
}

// ForProvider returns an isolated snapshot that the provider can safely modify.
func (d ProviderDataCollection) ForProvider(name ProviderName) map[string]string {
	return maps.Clone(d[name.String()])
}

// WithProviderData replaces one provider's complete snapshot, preserving all others.
// Empty data removes the provider entry; neither argument is mutated.
func (d ProviderDataCollection) WithProviderData(name ProviderName, data map[string]string) ProviderDataCollection {
	result := d.Clone()
	if len(data) == 0 {
		delete(result, name.String())
		return result
	}

	if result == nil {
		result = make(ProviderDataCollection)
	}

	result[name.String()] = maps.Clone(data)

	return result
}
