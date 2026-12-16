package v4_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestEventTypeFilterValidate(t *testing.T) {
	tests := []struct {
		name    string
		filter  v4.EventTypeFilter
		invalid bool
	}{
		{
			name: "nil filter",
		},
		{
			name:   "empty filter",
			filter: v4.EventTypeFilter{},
		},
		{
			name:   "resource event",
			filter: v4.EventTypeFilter{"v1.invoice.created"},
		},
		{
			name:   "subsystem event",
			filter: v4.EventTypeFilter{"v2.billing.invoice.created"},
		},
		{
			name:    "future type wildcard",
			filter:  v4.EventTypeFilter{"v3.future_resource.*"},
			invalid: true,
		},
		{
			name:    "version wildcard",
			filter:  v4.EventTypeFilter{"v1.*"},
			invalid: true,
		},
		{
			name:   "mixed entries",
			filter: v4.EventTypeFilter{"v1.billing.invoice.created", "v1.invoice.created"},
		},
		{
			name:    "missing version",
			filter:  v4.EventTypeFilter{"invoice.created"},
			invalid: true,
		},
		{
			name:    "zero version",
			filter:  v4.EventTypeFilter{"v0.invoice.created"},
			invalid: true,
		},
		{
			name:    "noncanonical version",
			filter:  v4.EventTypeFilter{"v01.invoice.created"},
			invalid: true,
		},
		{
			name:    "missing operation",
			filter:  v4.EventTypeFilter{"v1.invoice"},
			invalid: true,
		},
		{
			name:    "middle wildcard",
			filter:  v4.EventTypeFilter{"v1.*.created"},
			invalid: true,
		},
		{
			name:    "partial segment wildcard",
			filter:  v4.EventTypeFilter{"v1.billing.inv*"},
			invalid: true,
		},
		{
			name:    "uppercase",
			filter:  v4.EventTypeFilter{"v1.Billing.*"},
			invalid: true,
		},
		{
			name:    "unversioned catch-all",
			filter:  v4.EventTypeFilter{"*"},
			invalid: true,
		},
		{
			name:    "blank entry",
			filter:  v4.EventTypeFilter{""},
			invalid: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.filter.Validate()

			switch {
			case tt.invalid:
				require.ErrorContains(t, err, "filter[0]")
				require.True(t, models.IsGenericValidationError(err))
			default:
				require.NoError(t, err)
			}
		})
	}
}

func TestEventTypeFilterMatches(t *testing.T) {
	tests := []struct {
		name    string
		filter  v4.EventTypeFilter
		matches bool
	}{
		{
			name: "nil filter",
		},
		{
			name:   "empty filter",
			filter: v4.EventTypeFilter{},
		},
		{
			name:    "resolved set",
			filter:  v4.EventTypeFilter{"v1.invoice.updated", "v1.invoice.created"},
			matches: true,
		},
		{
			name:   "different type",
			filter: v4.EventTypeFilter{"v1.invoice.updated"},
		},
		{
			name:   "different version",
			filter: v4.EventTypeFilter{"v2.invoice.created"},
		},
		{
			name:   "no prefix expansion",
			filter: v4.EventTypeFilter{"v1.invoice.*"},
		},
		{
			name:   "no version expansion",
			filter: v4.EventTypeFilter{"v1.*"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.matches, tc.filter.Matches(v4.EventType{
				Name:    "invoice.created",
				Version: 1,
			}))
		})
	}
}

// metadataOnlyChannel proves the base contract does not require persistence or event publication.
type metadataOnlyChannel struct {
	meta v4.ChannelMeta
}

func (c metadataOnlyChannel) AsMeta() v4.ChannelMeta {
	return c.meta
}

func TestChannelAsMeta(t *testing.T) {
	meta := v4.ChannelMeta{
		Type:            v4.ChannelTypeWebhook,
		Name:            "billing",
		Disabled:        true,
		EventTypeFilter: v4.EventTypeFilter{"v1.invoice.created"},
		Metadata:        models.Metadata{"owner": "billing"},
		Annotations:     models.Annotations{"source": "test"},
	}

	type test struct {
		name    string
		channel v4.Channel
	}

	cases := []test{
		{
			name:    "metadata only",
			channel: metadataOnlyChannel{meta: meta},
		},
		{
			name: "webhook",
			channel: &v4.WebhookChannel{
				ChannelMeta: meta,
				Config: v4.WebhookConfig{
					URL: "https://example.com",
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			actual := tc.channel.AsMeta()

			require.Equal(t, meta, actual)

			// Scalar fields are copied; maps and slices are a read-only view.
			actual.Name = "changed"
			actual.Disabled = false

			require.Equal(t, meta, tc.channel.AsMeta())
		})
	}
}

func (metadataOnlyChannel) GetConfig() v4.ChannelConfig {
	return v4.WebhookConfig{}
}

// Embedded methods satisfy the closed configuration contracts while retaining a distinct concrete type.
type otherChannelConfig struct {
	v4.WebhookConfig
}

func TestToChannelConfig(t *testing.T) {
	type test struct {
		name      string
		config    v4.ChannelConfig
		wantError bool
	}

	cases := []test{
		{
			name:   "MatchingTypeWithoutContentValidation",
			config: v4.WebhookConfig{},
		},
		{
			name:      "MissingConfiguration",
			config:    nil,
			wantError: true,
		},
		{
			name:      "PointerInsteadOfValue",
			config:    &v4.WebhookConfig{},
			wantError: true,
		},
		{
			name:      "TypedNilInsteadOfValue",
			config:    (*v4.WebhookConfig)(nil),
			wantError: true,
		},
		{
			name:      "DifferentConcreteType",
			config:    otherChannelConfig{},
			wantError: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config, err := v4.ToChannelConfig[v4.WebhookConfig](tc.config)

			if tc.wantError {
				require.ErrorContains(t, err, "invalid channel configuration type")
				require.Zero(t, config)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.config, config)
			}
		})
	}
}
