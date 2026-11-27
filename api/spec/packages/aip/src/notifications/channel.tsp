import "../shared/index.tsp";

namespace Notifications;

/**
 * The type of a notification channel.
 *
 * Currently the only supported channel type is `webhook`; the domain model
 * anticipates additional channel types (e.g. email, Slack) in the future, so this
 * is modeled as an enum rather than a boolean/constant even though it has a single
 * member today.
 */
@friendlyName("BillingNotificationChannelType")
enum NotificationChannelType {
  /**
   * A webhook channel delivers notification events as signed HTTP POST
   * requests to a configured URL.
   */
  Webhook: "webhook",
}

/**
 * The reconciliation state of a notification channel.
 */
@friendlyName("BillingNotificationChannelState")
enum NotificationChannelState {
  /**
   * The latest desired state has not been applied by the delivery provider yet.
   */
  Pending: "pending",

  /**
   * The delivery provider has confirmed the latest desired state.
   */
  InSync: "in_sync",

  /**
   * The delivery provider is behind or differs from the desired state.
   */
  OutOfSync: "out_of_sync",

  /**
   * Reconciliation failed. See the status error.
   */
  Failed: "failed",

  /**
   * The channel is being deleted. Deletion is final once `deleted_at` is set.
   */
  Deleting: "deleting",
}

/**
 * A sanitized, provider-neutral reconciliation error.
 */
@friendlyName("BillingNotificationChannelStatusError")
model NotificationChannelStatusError {
  /**
   * A machine-readable error code.
   */
  @visibility(Lifecycle.Read)
  code: string;

  /**
   * A human-readable description of the error.
   */
  @visibility(Lifecycle.Read)
  message: string;
}

/**
 * Read-only reconciliation state of a notification channel. Every change to the
 * desired state bumps `desired_generation`; `observed_generation` only advances
 * once the delivery provider confirms that exact generation, and only then is the
 * state `in_sync`.
 */
@friendlyName("BillingNotificationChannelStatus")
model NotificationChannelStatus {
  /**
   * The reconciliation state.
   */
  @visibility(Lifecycle.Read)
  state: NotificationChannelState;

  /**
   * The generation of the latest desired state.
   */
  @visibility(Lifecycle.Read)
  desired_generation: int64;

  /**
   * The latest generation the delivery provider has confirmed.
   */
  @visibility(Lifecycle.Read)
  observed_generation: int64;

  /**
   * When the channel was last reconciled. Null when it never was.
   */
  @visibility(Lifecycle.Read)
  last_reconciled_at: Shared.DateTime | null;

  /**
   * When the channel is reconciled next. Null when no reconciliation is scheduled.
   */
  @visibility(Lifecycle.Read)
  next_reconcile_at: Shared.DateTime | null;

  /**
   * The error of the last failed reconciliation. Null when there is none.
   */
  @visibility(Lifecycle.Read)
  error: NotificationChannelStatusError | null;
}

/**
 * The configuration of a webhook channel as returned in responses. The signing
 * secret is write-only and never returned.
 */
@friendlyName("BillingNotificationChannelWebhookConfig")
model NotificationChannelWebhookConfig {
  /**
   * The URL that webhook notification events are delivered to.
   */
  @visibility(Lifecycle.Read)
  url: string;

  /**
   * Custom HTTP headers to include on every webhook delivery request, keyed by
   * header name.
   */
  @visibility(Lifecycle.Read)
  custom_headers: Record<string>;
}

/**
 * The configuration of a webhook channel as accepted in requests.
 */
@friendlyName("BillingNotificationChannelWebhookConfigRequest")
model NotificationChannelWebhookConfigRequest {
  /**
   * The URL that webhook notification events are delivered to. It must be an
   * absolute http(s) URL.
   */
  url: string;

  /**
   * Custom HTTP headers to include on every webhook delivery request, keyed by
   * header name. Omitting it removes all custom headers.
   */
  custom_headers?: Record<string>;

  /**
   * Secret used to sign outgoing webhook payloads so recipients can verify their
   * authenticity. It is write-only and never returned. If omitted on create, a
   * secret is generated. If omitted on replace, the stored secret is kept.
   */
  signing_secret?: string;
}

// Not built on Shared.Resource: that template adds `description` and an optional
// `deleted_at`, while this resource has neither a description nor an omittable
// deletion time. Replace is a full PUT, so it has its own request model instead of
// the Create/Update lifecycle split, and `deleted_at` is required and nullable.
/**
 * The fields shared by every notification channel type in responses.
 */
model NotificationChannelBase<T extends NotificationChannelType> {
  /**
   * The unique identifier of the channel.
   */
  @visibility(Lifecycle.Read)
  id: Shared.ULID;

  /**
   * The type of the channel. Immutable after creation.
   */
  @visibility(Lifecycle.Read)
  type: T;

  /**
   * Display name of the channel.
   */
  @visibility(Lifecycle.Read)
  name: string;

  /**
   * Whether the channel is disabled. Disabled channels do not receive notification
   * events.
   */
  @visibility(Lifecycle.Read)
  disabled: boolean;

  /**
   * The event types the channel receives, as exact canonical event types, for
   * example `v1.billing.invoice.created`. Channels created before this API may
   * return an empty list; they receive every event type.
   */
  @visibility(Lifecycle.Read)
  event_type_filter: string[];

  /**
   * Labels attached to the channel. User labels are stored as written; system
   * annotations are returned with the `openmeter_` prefix.
   */
  @visibility(Lifecycle.Read)
  labels?: Common.Labels;

  /**
   * The reconciliation state of the channel.
   */
  @visibility(Lifecycle.Read)
  status: NotificationChannelStatus;

  /**
   * An ISO-8601 timestamp representation of entity creation date.
   */
  @visibility(Lifecycle.Read)
  created_at: Shared.DateTime;

  /**
   * An ISO-8601 timestamp representation of entity last update date.
   */
  @visibility(Lifecycle.Read)
  updated_at: Shared.DateTime;

  /**
   * An ISO-8601 timestamp representation of entity deletion date. Null until the
   * delivery provider has confirmed the deletion.
   */
  @visibility(Lifecycle.Read)
  deleted_at: Shared.DateTime | null;
}

/**
 * A webhook channel delivers notification events as signed HTTP POST requests to a
 * configured URL.
 */
@friendlyName("BillingNotificationChannelWebhook")
model NotificationChannelWebhook {
  ...NotificationChannelBase<NotificationChannelType.Webhook>;

  /**
   * The webhook configuration.
   */
  @visibility(Lifecycle.Read)
  config: NotificationChannelWebhookConfig;
}

/**
 * A notification channel is a destination that receives every notification event
 * whose type matches its filter. It holds the desired state; `status` reports how
 * far the delivery provider has caught up with it. The `type` selects the shape of
 * `config`.
 */
@friendlyName("BillingNotificationChannel")
@discriminated(#{ envelope: "none", discriminatorPropertyName: "type" })
union NotificationChannel {
  webhook: NotificationChannelWebhook,
}

/**
 * Request body for creating or replacing a webhook channel.
 */
@friendlyName("BillingNotificationChannelWebhookRequest")
model NotificationChannelWebhookRequest {
  /**
   * The type of the channel. Immutable after creation.
   */
  type: NotificationChannelType.Webhook;

  /**
   * Display name of the channel.
   */
  @minLength(1)
  @maxLength(256)
  name: string;

  /**
   * The webhook configuration.
   */
  config: NotificationChannelWebhookConfigRequest;

  /**
   * Whether the channel is disabled. Disabled channels do not receive notification
   * events.
   */
  disabled?: boolean = false;

  /**
   * The event types the channel receives, as exact canonical event types, for
   * example `v1.billing.invoice.created`. Wildcards are not accepted; list the
   * notification event types with `filter[type][contains]` to find exact names. At
   * least one event type is required.
   */
  @minItems(1)
  event_type_filter: string[];

  /**
   * Labels attached to the channel. Keys starting with `openmeter_` are reserved for
   * the system and ignored.
   */
  labels?: Common.Labels;
}

/**
 * Request body for creating or replacing a notification channel. A replace
 * overwrites the channel's mutable state rather than merging it: omitted
 * `disabled` and `labels` reset to their defaults (enabled, no labels), and an
 * omitted `config.signing_secret` keeps the stored secret. The `type` must match
 * the existing channel on replace.
 */
@friendlyName("BillingNotificationChannelRequest")
@discriminated(#{ envelope: "none", discriminatorPropertyName: "type" })
union NotificationChannelRequest {
  webhook: NotificationChannelWebhookRequest,
}
