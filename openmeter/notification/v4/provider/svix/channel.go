package svix

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/samber/lo"
	svix "github.com/svix/svix-webhooks/v2/go"
	svixutils "github.com/svix/svix-webhooks/v2/go/utils"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	v4 "github.com/openmeterio/openmeter/openmeter/notification/v4"
	notificationprovider "github.com/openmeterio/openmeter/openmeter/notification/v4/provider"
	webhooksecret "github.com/openmeterio/openmeter/openmeter/notification/webhook/secret"
	tracexv2 "github.com/openmeterio/openmeter/pkg/framework/tracex/v2"
)

const providerDataEndpointID = "endpoint_id"

// No Notification message uses this channel, so it blocks initial delivery.
const nullChannel = "__null_channel"

func (p *Provider) GetChannel(ctx context.Context, input notificationprovider.GetChannelInput) (*notificationprovider.GetChannelResult, error) {
	fn := func(ctx context.Context) (*notificationprovider.GetChannelResult, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf(
				"invalid get endpoint input [svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		endpoint, err := p.client.Endpoint().Get(ctx, input.Namespace, input.ChannelID)
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				err = normalizeError(err)
			}

			return nil, fmt.Errorf(
				"failed to get endpoint [svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		result, err := fromAPIEndpointOut(endpoint)
		if err != nil {
			return nil, fmt.Errorf(
				"invalid get endpoint response [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				lo.FromPtr(endpoint).Id,
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		trace.SpanFromContext(ctx).SetAttributes(
			attribute.String("svix.endpoint.id", endpoint.Id),
		)

		return result, nil
	}

	return tracexv2.NewSpan(
		p.tracer,
		"notification.provider.svix.get_channel",
		trace.WithAttributes(
			attribute.String("svix.application.uid", input.Namespace),
			attribute.String("svix.endpoint.uid", input.ChannelID),
		),
	).Do2(ctx, fn)
}

func (p *Provider) CreateChannel(ctx context.Context, input notificationprovider.CreateChannelInput[v4.WebhookConfig]) (*notificationprovider.CreateChannelResult, error) {
	fn := func(ctx context.Context) (*notificationprovider.CreateChannelResult, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf(
				"invalid create endpoint input [svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		config := input.Config
		eventTypes := make([]string, 0, len(input.EventTypes))

		for _, eventType := range input.EventTypes {
			eventTypes = append(eventTypes, eventType.String())
		}

		var channels []string
		if len(eventTypes) == 0 {
			channels = []string{nullChannel}
		}

		headers := config.CustomHeaders
		if headers == nil {
			headers = map[string]string{}
		}

		endpointInput := svix.EndpointIn{
			Uid:         &input.ChannelID,
			Description: &input.Name,
			Url:         config.URL,
			Disabled:    &input.Disabled,
			EventTypes:  eventTypes,
			Channels:    channels,
			Headers:     &headers,
			Secret:      lo.EmptyableToPtr(config.SigningSecret),
		}
		options := &svix.EndpointCreateOptions{IdempotencyKey: input.IdempotencyKey}
		endpoint, err := p.client.Endpoint().Create(ctx, input.Namespace, endpointInput, options)

		var svixErr *svix.Error

		if errors.As(err, &svixErr) && svixErr.Status() == http.StatusNotFound {
			// Get-or-create preserves existing metadata when Channels race to
			// provision their shared application. No namespace lookup is needed.
			if _, namespaceErr := p.CreateNamespace(ctx, notificationprovider.CreateNamespaceInput{
				Namespace: notificationprovider.Namespace{
					ID:   input.Namespace,
					Name: input.Namespace,
				},
			}); namespaceErr != nil {
				return nil, fmt.Errorf("failed to ensure endpoint application [svix.application.uid=%s]: %w", input.Namespace, namespaceErr)
			}

			endpoint, err = p.client.Endpoint().Create(ctx, input.Namespace, endpointInput, options)
		}

		if errors.As(err, &svixErr) && svixErr.Status() == http.StatusConflict {
			// UID uniqueness survives lost responses and the provider's idempotency
			// window. Finish reconciliation when an earlier create already succeeded.
			config := input.Config
			if config.SigningSecret == "" {
				// Creation may delegate secret generation to Svix. On replay,
				// keep that generated secret while reconciling all other settings.
				secret, err := p.client.Endpoint().GetSecret(ctx, input.Namespace, input.ChannelID)
				if err != nil {
					if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
						err = normalizeError(err)
					}

					return nil, fmt.Errorf(
						"failed to get endpoint secret [svix.endpoint.uid=%s svix.application.uid=%s]: %w",
						input.ChannelID,
						input.Namespace,
						err,
					)
				}

				if secret == nil || secret.Key == "" {
					return nil, fmt.Errorf(
						"invalid endpoint secret response [svix.endpoint.uid=%s svix.application.uid=%s]: missing key",
						input.ChannelID,
						input.Namespace,
					)
				}

				config.SigningSecret = secret.Key
			}

			result, err := p.UpdateChannel(ctx, notificationprovider.UpdateChannelInput[v4.WebhookConfig]{
				Namespace:    input.Namespace,
				ChannelID:    input.ChannelID,
				Name:         input.Name,
				Config:       config,
				Disabled:     input.Disabled,
				EventTypes:   input.EventTypes,
				ProviderData: input.ProviderData,
			})
			if err != nil {
				return nil, err
			}

			trace.SpanFromContext(ctx).SetAttributes(
				attribute.String("svix.endpoint.id", result.ProviderData[providerDataEndpointID]),
			)

			return result, nil
		}

		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				err = normalizeError(err)
			}

			return nil, fmt.Errorf(
				"failed to create endpoint [svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		result, err := fromAPIEndpointOut(endpoint)
		if err != nil {
			return nil, fmt.Errorf(
				"invalid create endpoint response [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				lo.FromPtr(endpoint).Id,
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		trace.SpanFromContext(ctx).SetAttributes(
			attribute.String("svix.endpoint.id", endpoint.Id),
		)

		// Some Svix servers ignore headers in the create request. Apply them
		// explicitly before reporting provisioning complete, including on retries.
		if err := p.client.Endpoint().SetHeaders(ctx, input.Namespace, input.ChannelID, svix.EndpointHeadersIn{Headers: headers}); err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				err = normalizeError(err)
			}

			return nil, fmt.Errorf(
				"failed to set endpoint headers [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				endpoint.Id,
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		return result, nil
	}

	return tracexv2.NewSpan(
		p.tracer,
		"notification.provider.svix.create_channel",
		trace.WithAttributes(
			attribute.String("svix.application.uid", input.Namespace),
			attribute.String("svix.endpoint.uid", input.ChannelID),
		),
	).Do2(ctx, fn)
}

func (p *Provider) UpdateChannel(ctx context.Context, input notificationprovider.UpdateChannelInput[v4.WebhookConfig]) (*notificationprovider.UpdateChannelResult, error) {
	fn := func(ctx context.Context) (*notificationprovider.UpdateChannelResult, error) {
		if err := input.Validate(); err != nil {
			return nil, fmt.Errorf(
				"invalid update endpoint input [svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		config := input.Config
		if config.SigningSecret == "" {
			return nil, &notificationprovider.ProviderError{
				Kind: notificationprovider.ProviderErrorKindConfiguration,
				Code: notificationprovider.ProviderErrorCodeConfigurationInvalid,
				Err: fmt.Errorf(
					"invalid desired endpoint configuration [svix.endpoint.uid=%s svix.application.uid=%s]: signing secret is required",
					input.ChannelID,
					input.Namespace,
				),
			}
		}

		appID := input.Namespace
		endpointID := input.ChannelID
		endpoints := p.client.Endpoint()

		endpoint, err := endpoints.Get(ctx, appID, endpointID)
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				err = normalizeError(err)
			}

			return nil, fmt.Errorf(
				"failed to get endpoint [svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		result, err := fromAPIEndpointOut(endpoint)
		if err != nil {
			return nil, fmt.Errorf(
				"invalid get endpoint response [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				lo.FromPtr(endpoint).Id,
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		trace.SpanFromContext(ctx).SetAttributes(
			attribute.String("svix.endpoint.id", endpoint.Id),
		)

		// Read every managed setting before mutation. Failed observations must
		// not be treated as empty values that could clear remote configuration.
		actualHeaders, err := endpoints.GetHeaders(ctx, appID, endpointID)
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				err = normalizeError(err)
			}

			return nil, fmt.Errorf(
				"failed to get endpoint headers [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				endpoint.Id,
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		if actualHeaders == nil || actualHeaders.Headers == nil {
			return nil, fmt.Errorf(
				"invalid endpoint headers response [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: missing headers",
				endpoint.Id,
				input.ChannelID,
				input.Namespace,
			)
		}

		secret, err := endpoints.GetSecret(ctx, appID, endpointID)
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				err = normalizeError(err)
			}

			return nil, fmt.Errorf(
				"failed to get endpoint secret [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				endpoint.Id,
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		if secret == nil || secret.Key == "" {
			return nil, &notificationprovider.ProviderError{
				Kind: notificationprovider.ProviderErrorKindTerminal,
				Code: notificationprovider.ProviderErrorCodeRequestFailed,
				Err: fmt.Errorf(
					"invalid endpoint secret response [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: missing key",
					endpoint.Id,
					input.ChannelID,
					input.Namespace,
				),
			}
		}

		var patch svix.EndpointPatch
		endpointChanged := false

		if endpoint.Description != input.Name {
			patch.Description = new(input.Name)
			endpointChanged = true
		}

		if !equalURL(endpoint.Url, config.URL) {
			patch.Url = new(config.URL)
			endpointChanged = true
		}

		if lo.FromPtr(endpoint.Disabled) != input.Disabled {
			patch.Disabled = new(input.Disabled)
			endpointChanged = true
		}

		eventTypes := make([]string, 0, len(input.EventTypes))
		desiredTypes := make(map[string]struct{}, len(input.EventTypes))
		for _, eventType := range input.EventTypes {
			name := eventType.String()
			if _, exists := desiredTypes[name]; !exists {
				eventTypes = append(eventTypes, name)
				desiredTypes[name] = struct{}{}
			}
		}

		actualTypes := make(map[string]struct{}, len(endpoint.EventTypes))
		for _, eventType := range endpoint.EventTypes {
			actualTypes[eventType] = struct{}{}
		}

		routingMatches := maps.Equal(desiredTypes, actualTypes)
		switch {
		case len(eventTypes) == 0:
			routingMatches = routingMatches && hasNoForwardingFilter(endpoint.Channels)
		default:
			routingMatches = routingMatches && len(endpoint.Channels) == 0
		}

		if !routingMatches {
			// Clear legacy Rule restrictions and use the sentinel for no forwarding.
			// Svix rejects [] on PATCH, so empty filters are sent as null.
			patch.EventTypes = svixutils.NewNullableFromPtr[[]string](nil)
			patch.Channels = svixutils.NewNullableFromPtr[[]string](nil)

			switch {
			case len(eventTypes) == 0:
				patch.Channels = svixutils.NewNullable([]string{nullChannel})
			default:
				patch.EventTypes = svixutils.NewNullable(eventTypes)
			}

			endpointChanged = true
		}

		if endpointChanged {
			updated, err := endpoints.Patch(ctx, appID, endpointID, patch)
			if err != nil {
				if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					err = normalizeError(err)
				}

				return nil, fmt.Errorf(
					"failed to update endpoint [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: %w",
					endpoint.Id,
					input.ChannelID,
					input.Namespace,
					err,
				)
			}

			result, err = fromAPIEndpointOut(updated)
			if err != nil {
				return nil, fmt.Errorf(
					"invalid update endpoint response [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: %w",
					endpoint.Id,
					input.ChannelID,
					input.Namespace,
					err,
				)
			}
		}

		// Sensitive values cannot be compared. Replace them with the authoritative
		// desired headers rather than assuming that a redacted value matches.
		if len(actualHeaders.Sensitive) != 0 || !maps.Equal(actualHeaders.Headers, config.CustomHeaders) {
			headers := maps.Clone(config.CustomHeaders)
			if headers == nil {
				headers = map[string]string{}
			}

			err := endpoints.SetHeaders(ctx, appID, endpointID, svix.EndpointHeadersIn{
				Headers: headers,
			})
			if err != nil {
				if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					err = normalizeError(err)
				}

				return nil, fmt.Errorf(
					"failed to set endpoint headers [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: %w",
					endpoint.Id,
					input.ChannelID,
					input.Namespace,
					err,
				)
			}
		}

		// Compare normalized keys so retries do not restart the rotation grace period.
		if strings.TrimPrefix(secret.Key, webhooksecret.SigningSecretPrefix) != strings.TrimPrefix(config.SigningSecret, webhooksecret.SigningSecretPrefix) {
			_, err := endpoints.RotateSecret(ctx, appID, endpointID, svix.EndpointSecretRotateIn{
				Key: new(config.SigningSecret),
			}, nil)
			if err != nil {
				if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					err = normalizeError(err)
				}

				return nil, fmt.Errorf(
					"failed to rotate endpoint secret [svix.endpoint.id=%s svix.endpoint.uid=%s svix.application.uid=%s]: %w",
					endpoint.Id,
					input.ChannelID,
					input.Namespace,
					err,
				)
			}
		}

		return result, nil
	}

	return tracexv2.NewSpan(
		p.tracer,
		"notification.provider.svix.update_channel",
		trace.WithAttributes(
			attribute.String("svix.application.uid", input.Namespace),
			attribute.String("svix.endpoint.uid", input.ChannelID),
		),
	).Do2(ctx, fn)
}

func (p *Provider) DeleteChannel(ctx context.Context, input notificationprovider.DeleteChannelInput) error {
	fn := func(ctx context.Context) error {
		if err := input.Validate(); err != nil {
			return fmt.Errorf(
				"invalid delete endpoint input [svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		err := p.client.Endpoint().Delete(ctx, input.Namespace, input.ChannelID)

		var svixErr *svix.Error

		if errors.As(err, &svixErr) && svixErr.Status() == http.StatusNotFound {
			return nil
		}

		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				err = normalizeError(err)
			}

			return fmt.Errorf(
				"failed to delete endpoint [svix.endpoint.uid=%s svix.application.uid=%s]: %w",
				input.ChannelID,
				input.Namespace,
				err,
			)
		}

		return nil
	}

	return tracexv2.NewSpan(
		p.tracer,
		"notification.provider.svix.delete_channel",
		trace.WithAttributes(
			attribute.String("svix.application.uid", input.Namespace),
			attribute.String("svix.endpoint.uid", input.ChannelID),
		),
	).Do(ctx, fn)
}

// hasNoForwardingFilter identifies the sentinel restriction that blocks initial routing.
// Additional channels would allow messages through and must not be treated as disabled routing.
func hasNoForwardingFilter(channels []string) bool {
	return len(channels) == 1 && channels[0] == nullChannel
}

// equalURL accounts for Svix adding a root slash to an empty path.
// Nonempty paths, escaping and query parameters remain significant.
func equalURL(actual, desired string) bool {
	if actual == desired {
		return true
	}

	actualURL, err := url.Parse(actual)
	if err != nil {
		return false
	}

	desiredURL, err := url.Parse(desired)
	if err != nil {
		return false
	}

	if actualURL.Path == "" {
		actualURL.Path = "/"
	}

	if desiredURL.Path == "" {
		desiredURL.Path = "/"
	}

	return actualURL.String() == desiredURL.String()
}

func fromAPIEndpointOut(endpoint *svix.EndpointOut) (*notificationprovider.ChannelOperationResult, error) {
	if endpoint == nil || endpoint.Id == "" || endpoint.Uid == nil || *endpoint.Uid == "" {
		return nil, &notificationprovider.ProviderError{
			Kind: notificationprovider.ProviderErrorKindTerminal,
			Code: notificationprovider.ProviderErrorCodeRequestFailed,
			Err:  errors.New("invalid endpoint response: missing ID or UID"),
		}
	}

	return &notificationprovider.ChannelOperationResult{
		State: notificationprovider.ChannelOperationStateInSync,
		ProviderData: map[string]string{
			providerDataEndpointID: endpoint.Id,
		},
	}, nil
}
