package v4

import (
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"

	"github.com/openmeterio/openmeter/pkg/filter"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/pagination/v2"
	"github.com/openmeterio/openmeter/pkg/sortx"
)

func TestListInputsValidate(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	page := pagination.CursorPage{Size: 10}

	// Both operators set on one node is invalid for every filter type.
	badString := &filter.FilterString{Eq: lo.ToPtr("a"), Ne: lo.ToPtr("b")}
	badULID := &filter.FilterULID{FilterString: filter.FilterString{Eq: lo.ToPtr("a"), Ne: lo.ToPtr("b")}}
	badTime := &filter.FilterTime{Gt: &now, Gte: &now}

	for name, tc := range map[string]struct {
		validate func() error
		wantErr  string
	}{
		"channels valid":              {validate: ListChannelsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderDesc}.Validate},
		"channels order is required":  {validate: ListChannelsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page}.Validate, wantErr: "order must be"},
		"channels order is validated": {validate: ListChannelsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: "sideways"}.Validate, wantErr: "order must be"},
		"channels invalid id":         {validate: ListChannelsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderAsc, ID: badULID}.Validate, wantErr: "invalid id filter"},
		"channels invalid name":       {validate: ListChannelsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderAsc, Name: badString}.Validate, wantErr: "invalid name filter"},
		"channels invalid created_at": {validate: ListChannelsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderAsc, CreatedAt: badTime}.Validate, wantErr: "invalid created_at filter"},
		"channels invalid updated_at": {validate: ListChannelsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderAsc, UpdatedAt: badTime}.Validate, wantErr: "invalid updated_at filter"},
		"channels valid filters": {validate: ListChannelsInput{
			NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderAsc,
			ID:        &filter.FilterULID{FilterString: filter.FilterString{Eq: lo.ToPtr("01J0000000000000000000CHN1")}},
			Name:      &filter.FilterString{Like: lo.ToPtr("%hook%")},
			CreatedAt: &filter.FilterTime{Gte: &now},
			UpdatedAt: &filter.FilterTime{Lt: &now},
		}.Validate},

		"rules valid":              {validate: ListRulesInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderAsc}.Validate},
		"rules order is required":  {validate: ListRulesInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page}.Validate, wantErr: "order must be"},
		"rules order is validated": {validate: ListRulesInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: "sideways"}.Validate, wantErr: "order must be"},
		"rules invalid id":         {validate: ListRulesInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderAsc, ID: badULID}.Validate, wantErr: "invalid id filter"},
		"rules invalid name":       {validate: ListRulesInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderAsc, Name: badString}.Validate, wantErr: "invalid name filter"},
		"rules invalid created_at": {validate: ListRulesInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderAsc, CreatedAt: badTime}.Validate, wantErr: "invalid created_at filter"},
		"rules invalid updated_at": {validate: ListRulesInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderAsc, UpdatedAt: badTime}.Validate, wantErr: "invalid updated_at filter"},

		"namespace is required": {validate: ListEventsInput{Page: page, Order: sortx.OrderDesc}.Validate, wantErr: "namespace is required"},

		"events valid":              {validate: ListEventsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderDesc}.Validate},
		"events order is required":  {validate: ListEventsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page}.Validate, wantErr: "order must be"},
		"events order is validated": {validate: ListEventsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: "sideways"}.Validate, wantErr: "order must be"},
		"events delivery and annotation filters valid": {validate: ListEventsInput{
			NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderDesc,
			Delivery:    &EventDeliveryFilter{ChannelIDs: []string{"01J0000000000000000000CHN1"}, States: []EventDeliveryStatusState{EventDeliveryStatusStateFailed}},
			CustomerIDs: []string{"01J0000000000000000000CST1"},
			FeatureIDs:  []string{"01J0000000000000000000FTR1"},
		}.Validate},
		"events invalid channel id":     {validate: ListEventsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderDesc, Delivery: &EventDeliveryFilter{ChannelIDs: []string{"nope"}}}.Validate, wantErr: "invalid channel id filter [0]"},
		"events invalid delivery state": {validate: ListEventsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderDesc, Delivery: &EventDeliveryFilter{States: []EventDeliveryStatusState{"succeeded"}}}.Validate, wantErr: "invalid delivery state filter [0]"},
		"events invalid customer id":    {validate: ListEventsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderDesc, CustomerIDs: []string{"nope"}}.Validate, wantErr: "invalid customer id filter [0]"},
		"events invalid feature id":     {validate: ListEventsInput{NamespacedModel: models.NamespacedModel{Namespace: "ns"}, Page: page, Order: sortx.OrderDesc, FeatureIDs: []string{"nope"}}.Validate, wantErr: "invalid feature id filter [0]"},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.validate()

			if tc.wantErr == "" {
				assert.NoError(t, err)

				return
			}

			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestReplaceChannelInputValidate(t *testing.T) {
	valid := func() ReplaceChannelInput {
		return ReplaceChannelInput{
			NamespacedID: models.NamespacedID{Namespace: "ns", ID: "01J0000000000000000000CHN1"},
			Type:         ChannelTypeWebhook,
			Name:         "hooks",
			Config:       WebhookConfigUpdate{URL: lo.ToPtr("https://example.com/hook")},

			EventTypeFilter: []EventType{{Name: "billing.invoice.created", Version: 1}},
		}
	}

	for name, tc := range map[string]struct {
		modify  func(*ReplaceChannelInput)
		wantErr string
	}{
		"valid": {modify: func(*ReplaceChannelInput) {}},
		"valid without write-only fields": {
			modify: func(i *ReplaceChannelInput) {
				i.Config = WebhookConfigUpdate{URL: lo.ToPtr("https://example.com/hook"), CustomHeaders: lo.ToPtr(map[string]string{})}
			},
		},
		"type is required":   {modify: func(i *ReplaceChannelInput) { i.Type = "" }, wantErr: "type is required"},
		"name is required":   {modify: func(i *ReplaceChannelInput) { i.Name = " " }, wantErr: "name is required"},
		"config is required": {modify: func(i *ReplaceChannelInput) { i.Config = nil }, wantErr: "config is required"},
		"webhook url is required": {
			modify:  func(i *ReplaceChannelInput) { i.Config = WebhookConfigUpdate{SigningSecret: nil} },
			wantErr: "url is required",
		},
		"webhook url is validated": {
			modify:  func(i *ReplaceChannelInput) { i.Config = WebhookConfigUpdate{URL: lo.ToPtr("/hook")} },
			wantErr: "invalid endpoint URL",
		},
		"empty signing secret is invalid": {
			modify: func(i *ReplaceChannelInput) {
				i.Config = WebhookConfigUpdate{URL: lo.ToPtr("https://example.com/hook"), SigningSecret: lo.ToPtr("")}
			},
			wantErr: "invalid signing secret",
		},
		"event type filter is required": {
			modify:  func(i *ReplaceChannelInput) { i.EventTypeFilter = []EventType{} },
			wantErr: "event_type_filter must list at least one event type",
		},
		"event type filter is validated": {
			modify:  func(i *ReplaceChannelInput) { i.EventTypeFilter = []EventType{{}} },
			wantErr: "invalid event_type_filter[0]",
		},
		"event type filter rejects duplicates": {
			modify: func(i *ReplaceChannelInput) {
				eventType := EventType{Name: "billing.invoice.created", Version: 1}
				i.EventTypeFilter = []EventType{eventType, eventType}
			},
			wantErr: "invalid event_type_filter[1]: duplicate event type",
		},
	} {
		t.Run(name, func(t *testing.T) {
			input := valid()
			tc.modify(&input)

			err := input.Validate()

			if tc.wantErr == "" {
				assert.NoError(t, err)

				return
			}

			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}
