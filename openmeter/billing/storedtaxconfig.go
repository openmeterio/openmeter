package billing

import (
	"fmt"

	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/openmeter/taxcode"
	"github.com/openmeterio/openmeter/pkg/clone"
)

// StoredLineTaxConfig is the legacy tax config shape. It is only the payload of the
// `taxOverrides` field in invoice events; nothing stores it in the database anymore. Lines carry
// productcatalog.TaxCodeConfig, and renderers rebuild stripe.code and tax_code from the
// referenced Tax Code on the fly.
type StoredLineTaxConfig struct {
	Behavior  *productcatalog.TaxBehavior     `json:"behavior,omitempty"`
	Stripe    *productcatalog.StripeTaxConfig `json:"stripe,omitempty"`
	TaxCodeID *string                         `json:"tax_code_id,omitempty"`
	TaxCode   *taxcode.TaxCode                `json:"tax_code,omitempty"`
}

// The stored shape is built from the rendered legacy tax config (TaxCodeConfig.ToLegacyTaxConfig,
// StandardLine.LegacyTaxConfig), so it never reads an App Mapping itself. Standard lines also
// embed the referenced Tax Code; gathering lines never carried it.

// NewStoredGatheringLineTaxConfig builds the legacy tax config of a gathering line, which never
// embeds the Tax Code. A nil config yields nil.
func NewStoredGatheringLineTaxConfig(cfg *productcatalog.TaxCodeConfig, taxCodes productcatalog.TaxCodesByID) (*StoredLineTaxConfig, error) {
	if cfg == nil {
		return nil, nil
	}

	legacy, err := cfg.ToLegacyTaxConfig(taxCodes)
	if err != nil {
		return nil, err
	}

	return newStoredLineTaxConfig(legacy), nil
}

// newStoredStandardLineTaxConfig builds the legacy tax config of a standard line from the line's
// rendered Tax Config (StandardLine.LegacyTaxConfig), plus the full Tax Code. A nil rendered
// config yields nil.
func newStoredStandardLineTaxConfig(rendered *productcatalog.TaxConfig, taxCodes productcatalog.TaxCodesByID) (*StoredLineTaxConfig, error) {
	if rendered == nil {
		return nil, nil
	}

	out := newStoredLineTaxConfig(*rendered)

	if rendered.TaxCodeID != nil {
		tc, ok := taxCodes.Get(*rendered.TaxCodeID)
		if !ok {
			return nil, fmt.Errorf("tax code %s not found in taxCodes", *rendered.TaxCodeID)
		}

		out.TaxCode = tc
	}

	return out, nil
}

// newStoredLineTaxConfig copies a rendered Tax Config into the stored shape, without the Tax Code.
func newStoredLineTaxConfig(cfg productcatalog.TaxConfig) *StoredLineTaxConfig {
	out := &StoredLineTaxConfig{
		Behavior:  clone.CloneEnumPtr(cfg.Behavior),
		TaxCodeID: cfg.TaxCodeID,
	}

	if cfg.Stripe != nil {
		out.Stripe = &productcatalog.StripeTaxConfig{Code: cfg.Stripe.Code}
	}

	return out
}

// newStoredLineTaxConfigWithoutTaxCode copies only the behavior and the Tax Code ID, so it needs
// no Tax Code lookup.
func newStoredLineTaxConfigWithoutTaxCode(cfg *productcatalog.TaxCodeConfig) *StoredLineTaxConfig {
	if cfg == nil {
		return nil
	}

	// Clone the behavior so the copy doesn't share its pointer with the line.
	out := &StoredLineTaxConfig{Behavior: clone.CloneEnumPtr(cfg.Behavior)}

	if cfg.TaxCodeID != "" {
		out.TaxCodeID = lo.ToPtr(cfg.TaxCodeID)
	}

	return out
}
