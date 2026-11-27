package channels

import (
	"context"
	"errors"
	"fmt"

	"github.com/oapi-codegen/nullable"
	"github.com/samber/lo"

	"github.com/openmeterio/openmeter/api/v3/apierrors"
	"github.com/openmeterio/openmeter/api/v3/labels"
	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	"github.com/openmeterio/openmeter/pkg/models"
)

func fromAPIChannelType(v string) (v4.ChannelType, error) {
	switch channelType := v4.ChannelType(v); channelType {
	case v4.ChannelTypeWebhook:
		return channelType, nil
	default:
		return "", fmt.Errorf("invalid notification channel type: %s", v)
	}
}

// fromAPIBillingNotificationChannelWebhookRequest narrows the body, shared by
// create and replace, to the webhook variant.
func fromAPIBillingNotificationChannelWebhookRequest(body apiv3models.BillingNotificationChannelRequest) (apiv3models.BillingNotificationChannelWebhookRequest, error) {
	discriminator, err := body.Discriminator()
	if err != nil {
		return apiv3models.BillingNotificationChannelWebhookRequest{}, models.NewGenericValidationError(fmt.Errorf("invalid notification channel type: %w", err))
	}

	channelType, err := fromAPIChannelType(discriminator)
	if err != nil {
		return apiv3models.BillingNotificationChannelWebhookRequest{}, models.NewGenericValidationError(err)
	}

	switch channelType {
	case v4.ChannelTypeWebhook:
		webhook, err := body.AsBillingNotificationChannelWebhookRequest()
		if err != nil {
			return apiv3models.BillingNotificationChannelWebhookRequest{}, models.NewGenericValidationError(fmt.Errorf("invalid webhook channel: %w", err))
		}

		return webhook, nil
	default:
		return apiv3models.BillingNotificationChannelWebhookRequest{}, models.NewGenericValidationError(fmt.Errorf("invalid notification channel type: %s", discriminator))
	}
}

func fromAPIChannelMetadata(ctx context.Context, l *apiv3models.Labels) (models.Metadata, error) {
	metadata, err := labels.ToMetadata(l)
	if err != nil {
		return nil, apierrors.NewBadRequestError(ctx, err, apierrors.InvalidParameters{
			{Field: "labels", Reason: err.Error(), Source: apierrors.InvalidParamSourceBody},
		})
	}

	return metadata, nil
}

// fromAPIBillingNotificationChannelRequest reads the body of a create.
func fromAPIBillingNotificationChannelRequest(ctx context.Context, body apiv3models.BillingNotificationChannelRequest) (v4.ChannelSpec, error) {
	webhook, err := fromAPIBillingNotificationChannelWebhookRequest(body)
	if err != nil {
		return v4.ChannelSpec{}, err
	}

	eventTypeFilter, err := fromAPIEventTypeFilter(ctx, webhook.EventTypeFilter)
	if err != nil {
		return v4.ChannelSpec{}, err
	}

	metadata, err := fromAPIChannelMetadata(ctx, webhook.Labels)
	if err != nil {
		return v4.ChannelSpec{}, err
	}

	return v4.ChannelSpec{
		Type:     v4.ChannelTypeWebhook,
		Name:     webhook.Name,
		Disabled: lo.FromPtr(webhook.Disabled),
		Config: v4.WebhookConfig{
			URL:           webhook.Config.Url,
			CustomHeaders: lo.FromPtr(webhook.Config.CustomHeaders),
			// An omitted secret is empty: the service generates one on create.
			SigningSecret: lo.FromPtr(webhook.Config.SigningSecret),
		},
		EventTypeFilter: eventTypeFilter,
		Metadata:        metadata,
	}, nil
}

// fromAPIBillingNotificationChannelReplaceRequest reads the body of a replace.
// The URL and custom headers are always supplied, so they replace the stored
// values; an omitted signing secret stays nil and keeps the stored one.
func fromAPIBillingNotificationChannelReplaceRequest(ctx context.Context, id models.NamespacedID, body apiv3models.BillingNotificationChannelRequest) (v4.ReplaceChannelInput, error) {
	webhook, err := fromAPIBillingNotificationChannelWebhookRequest(body)
	if err != nil {
		return v4.ReplaceChannelInput{}, err
	}

	eventTypeFilter, err := fromAPIEventTypeFilter(ctx, webhook.EventTypeFilter)
	if err != nil {
		return v4.ReplaceChannelInput{}, err
	}

	metadata, err := fromAPIChannelMetadata(ctx, webhook.Labels)
	if err != nil {
		return v4.ReplaceChannelInput{}, err
	}

	return v4.ReplaceChannelInput{
		NamespacedID: id,
		Type:         v4.ChannelTypeWebhook,
		Name:         webhook.Name,
		Disabled:     lo.FromPtr(webhook.Disabled),
		Config: v4.WebhookConfigUpdate{
			URL:           &webhook.Config.Url,
			CustomHeaders: lo.ToPtr(lo.Assign(map[string]string{}, lo.FromPtr(webhook.Config.CustomHeaders))),
			SigningSecret: webhook.Config.SigningSecret,
		},
		EventTypeFilter: eventTypeFilter,
		Metadata:        metadata,
	}, nil
}

// fromAPIEventTypeFilter reads the exact Event types a Channel receives.
// Wildcards are rejected: clients find exact names through the Event type list.
// An empty list is rejected too: legacy Channels stored with [] receive every
// Event type, and new Channels must not get that catch-all.
func fromAPIEventTypeFilter(ctx context.Context, values []string) ([]v4.EventType, error) {
	if len(values) == 0 {
		err := errors.New("event_type_filter must list at least one event type")

		return nil, apierrors.NewBadRequestError(ctx, err, apierrors.InvalidParameters{
			{Field: "event_type_filter", Reason: err.Error(), Source: apierrors.InvalidParamSourceBody},
		})
	}

	eventTypes := make([]v4.EventType, 0, len(values))

	for idx, value := range values {
		eventType, err := v4.ParseEventType(value)
		if err != nil {
			return nil, apierrors.NewBadRequestError(ctx, err, apierrors.InvalidParameters{
				{Field: fmt.Sprintf("event_type_filter[%d]", idx), Reason: err.Error(), Source: apierrors.InvalidParamSourceBody},
			})
		}

		eventTypes = append(eventTypes, eventType)
	}

	return eventTypes, nil
}

func ToAPIBillingNotificationChannel(c v4.Channel) (apiv3models.BillingNotificationChannel, error) {
	status, err := toAPIBillingNotificationChannelStatus(c.Status)
	if err != nil {
		return apiv3models.BillingNotificationChannel{}, fmt.Errorf("status of notification channel %s: %w", c.ID, err)
	}

	eventTypeFilter := lo.Map(c.EventTypeFilter, func(t v4.EventType, _ int) string {
		return t.String()
	})

	deletedAt := nullable.NewNullNullable[apiv3models.DateTime]()
	if c.DeletedAt != nil {
		deletedAt = nullable.NewNullableWithValue(*c.DeletedAt)
	}

	var out apiv3models.BillingNotificationChannel

	switch c.Type {
	case v4.ChannelTypeWebhook:
		config, err := toAPIBillingNotificationChannelWebhookConfig(c.Config)
		if err != nil {
			return apiv3models.BillingNotificationChannel{}, fmt.Errorf("config of notification channel %s: %w", c.ID, err)
		}

		if err := out.FromBillingNotificationChannelWebhook(apiv3models.BillingNotificationChannelWebhook{
			Id:              c.ID,
			Type:            apiv3models.BillingNotificationChannelWebhookTypeWebhook,
			Name:            c.Name,
			Config:          config,
			Disabled:        c.Disabled,
			EventTypeFilter: eventTypeFilter,
			Labels:          labels.FromMetadataAnnotations(c.Metadata, c.Annotations),
			Status:          status,
			CreatedAt:       c.CreatedAt,
			UpdatedAt:       c.UpdatedAt,
			DeletedAt:       deletedAt,
		}); err != nil {
			return apiv3models.BillingNotificationChannel{}, fmt.Errorf("notification channel %s: %w", c.ID, err)
		}
	default:
		return apiv3models.BillingNotificationChannel{}, fmt.Errorf("invalid notification channel type: %s", c.Type)
	}

	return out, nil
}

// The signing secret is write-only: it is never mapped.
func toAPIBillingNotificationChannelWebhookConfig(config v4.ChannelConfig) (apiv3models.BillingNotificationChannelWebhookConfig, error) {
	var webhook v4.WebhookConfig

	switch c := config.(type) {
	case v4.WebhookConfig:
		webhook = c
	case *v4.WebhookConfig:
		if c == nil {
			return apiv3models.BillingNotificationChannelWebhookConfig{}, fmt.Errorf("missing webhook config")
		}

		webhook = *c
	default:
		return apiv3models.BillingNotificationChannelWebhookConfig{}, fmt.Errorf("unexpected webhook config type %T", config)
	}

	return apiv3models.BillingNotificationChannelWebhookConfig{
		Url:           webhook.URL,
		CustomHeaders: lo.Assign(map[string]string{}, webhook.CustomHeaders),
	}, nil
}

func toAPIBillingNotificationChannelStatus(s v4.ChannelStatus) (apiv3models.BillingNotificationChannelStatus, error) {
	state, err := toAPIBillingNotificationChannelState(s.State)
	if err != nil {
		return apiv3models.BillingNotificationChannelStatus{}, err
	}

	out := apiv3models.BillingNotificationChannelStatus{
		State:              state,
		DesiredGeneration:  int64(s.DesiredGeneration),
		ObservedGeneration: int64(s.ObservedGeneration),
		LastReconciledAt:   nullable.NewNullNullable[apiv3models.DateTime](),
		NextReconcileAt:    nullable.NewNullNullable[apiv3models.DateTime](),
		Error:              nullable.NewNullNullable[apiv3models.BillingNotificationChannelStatusError](),
	}

	if s.LastReconciledAt != nil {
		out.LastReconciledAt = nullable.NewNullableWithValue(*s.LastReconciledAt)
	}

	if s.NextReconcileAt != nil {
		out.NextReconcileAt = nullable.NewNullableWithValue(*s.NextReconcileAt)
	}

	if s.Error != nil {
		out.Error = nullable.NewNullableWithValue(apiv3models.BillingNotificationChannelStatusError{
			Code:    s.Error.Code,
			Message: s.Error.Message,
		})
	}

	return out, nil
}

func toAPIBillingNotificationChannelState(v v4.ChannelState) (apiv3models.BillingNotificationChannelState, error) {
	switch v {
	case v4.ChannelStatePending:
		return apiv3models.BillingNotificationChannelStatePending, nil
	case v4.ChannelStateInSync:
		return apiv3models.BillingNotificationChannelStateInSync, nil
	case v4.ChannelStateOutOfSync:
		return apiv3models.BillingNotificationChannelStateOutOfSync, nil
	case v4.ChannelStateFailed:
		return apiv3models.BillingNotificationChannelStateFailed, nil
	case v4.ChannelStateDeleting:
		return apiv3models.BillingNotificationChannelStateDeleting, nil
	default:
		return "", fmt.Errorf("invalid notification channel state: %s", v)
	}
}
