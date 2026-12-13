package v4_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/models"
)

func TestManagedChannelFields(t *testing.T) {
	now := time.Now().UTC()
	channel := &v4.WebhookChannel{
		NamespacedID: models.NamespacedID{
			Namespace: "ns",
			ID:        "channel",
		},
		ManagedModel: models.ManagedModel{
			CreatedAt: now.Add(-time.Hour),
			UpdatedAt: now,
			DeletedAt: new(now),
		},
		ChannelMeta: v4.ChannelMeta{
			Type:            v4.ChannelTypeWebhook,
			Name:            "billing webhook",
			Disabled:        true,
			EventTypeFilter: v4.EventTypeFilter{"v1.invoice.created"},
		},
	}

	var managed v4.ManagedChannel = channel
	var common v4.Channel = channel

	fields := managed.ManagedFields()
	meta := common.AsMeta()

	require.Equal(t, channel.NamespacedID, fields.NamespacedID)
	require.Equal(t, channel.ManagedModel, fields.ManagedModel)
	require.Equal(t, channel.ChannelMeta, meta)
	require.True(t, meta.Disabled)

	// Changing accessor results must not mutate persisted resource state in memory.
	*fields.DeletedAt = now.Add(time.Hour)
	meta.Name = "changed name"

	require.Equal(t, now, *channel.DeletedAt)
	require.Equal(t, "billing webhook", channel.Name)
}

func TestChannelEventNilResources(t *testing.T) {
	type test struct {
		name     string
		resource v4.ManagedChannel
	}

	cases := []test{
		{
			name:     "nil",
			resource: nil,
		},
		{
			name:     "typed nil",
			resource: (*v4.WebhookChannel)(nil),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v4.NewChannelCreateEvent(t.Context(), tc.resource)
			require.Error(t, err)

			_, err = v4.NewChannelUpdateEvent(t.Context(), tc.resource)
			require.Error(t, err)

			_, err = v4.NewChannelDeleteEvent(t.Context(), tc.resource)
			require.Error(t, err)
		})
	}
}
