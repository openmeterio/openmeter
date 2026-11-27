import "../shared/index.tsp";

namespace Notifications;

/**
 * The type of a notification event. It determines which payload variant the event
 * carries.
 */
@friendlyName("BillingNotificationEventType")
enum NotificationEventType {
  /**
   * A metered entitlement's balance crossed a threshold configured on the rule.
   */
  EntitlementsBalanceThreshold: "entitlements.balance.threshold",

  /**
   * A metered entitlement's usage period was reset.
   */
  EntitlementsReset: "entitlements.reset",

  /**
   * An invoice was created.
   */
  InvoiceCreated: "invoice.created",

  /**
   * An invoice was updated.
   */
  InvoiceUpdated: "invoice.updated",
}

/**
 * The delivery state of a notification event for a single channel.
 */
@friendlyName("BillingNotificationEventDeliveryState")
enum NotificationEventDeliveryState {
  /**
   * The event was delivered and acknowledged by the recipient.
   */
  Success: "success",

  /**
   * Delivery failed and no further attempts will be made.
   */
  Failed: "failed",

  /**
   * Delivery is in progress.
   */
  Sending: "sending",

  /**
   * Delivery has not been attempted yet.
   */
  Pending: "pending",

  /**
   * Delivery is being retried after a resend request.
   */
  Resending: "resending",
}

/**
 * The Notification rule as it was when the event was created. Later changes to or
 * deletion of the rule do not alter it.
 */
@friendlyName("BillingNotificationEventRuleSnapshot")
model NotificationEventRuleSnapshot {
  /**
   * The user-provided name of the rule.
   */
  @visibility(Lifecycle.Read)
  name: string;

  /**
   * The canonical type of the events the rule generates, for example
   * `v1.billing.invoice.created`.
   */
  @visibility(Lifecycle.Read)
  event_type: string;

  /**
   * The revision of the rule the event was created from.
   */
  @visibility(Lifecycle.Read)
  revision: int64;

  /**
   * The rule configuration. Its shape is defined by the JSON Schema of the event
   * type.
   */
  @visibility(Lifecycle.Read)
  configuration: Record<unknown>;
}

/**
 * The number of channels an event is in each delivery state for.
 */
@friendlyName("BillingNotificationEventDeliverySummary")
model NotificationEventDeliverySummary {
  /**
   * Channels the event has not been sent to yet.
   */
  @visibility(Lifecycle.Read)
  pending: int32;

  /**
   * Channels the event is being sent to.
   */
  @visibility(Lifecycle.Read)
  sending: int32;

  /**
   * Channels the event is being sent to again after a resend request.
   */
  @visibility(Lifecycle.Read)
  resending: int32;

  /**
   * Channels the event was delivered to.
   */
  @visibility(Lifecycle.Read)
  success: int32;

  /**
   * Channels delivery failed for.
   */
  @visibility(Lifecycle.Read)
  failed: int32;
}

// Not built on Shared.Resource: events are created by the system and are
// read-only, with no name, description, update time or deletion time, so no
// request model or Create/Update lifecycle applies.
/**
 * A notification event in a list: the event with a count of its deliveries per
 * state. Events are created by the system and cannot be modified.
 */
@friendlyName("BillingNotificationEventSummary")
model NotificationEventSummary {
  /**
   * The unique identifier of the event.
   */
  @visibility(Lifecycle.Read)
  id: Shared.ULID;

  /**
   * The canonical type of the event, for example `v1.billing.invoice.created`.
   */
  @visibility(Lifecycle.Read)
  event_type: string;

  /**
   * When the event was created.
   */
  @visibility(Lifecycle.Read)
  created_at: Shared.DateTime;

  /**
   * The event payload, delivered to the channels as stored. Its shape is defined by
   * the JSON Schema of the event type.
   */
  @visibility(Lifecycle.Read)
  payload: Record<unknown>;

  /**
   * Labels set on the event by the system. Keys start with `openmeter_`.
   */
  @visibility(Lifecycle.Read)
  labels?: Common.Labels;

  /**
   * The rule that generated the event. Null for system and test events.
   */
  @visibility(Lifecycle.Read)
  rule_snapshot: NotificationEventRuleSnapshot | null;

  /**
   * How many channels the event is in each delivery state for.
   */
  @visibility(Lifecycle.Read)
  delivery_summary: NotificationEventDeliverySummary;
}

/**
 * An error reported for a delivery.
 */
@friendlyName("BillingNotificationEventDeliveryError")
model NotificationEventDeliveryError {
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
 * A delivery attempt of an event to a channel.
 */
@friendlyName("BillingNotificationEventChannelDeliveryAttempt")
model NotificationEventChannelDeliveryAttempt {
  /**
   * The delivery state reached by this attempt.
   */
  @visibility(Lifecycle.Read)
  state: NotificationEventDeliveryState;

  /**
   * When the attempt was made.
   */
  @visibility(Lifecycle.Read)
  timestamp: Shared.DateTime;

  /**
   * What the provider reported for the attempt. Its shape depends on the channel
   * type. Absent when the provider reported nothing.
   */
  @visibility(Lifecycle.Read)
  response?: Record<unknown>;
}

/**
 * The delivery of an event to one channel.
 */
@friendlyName("BillingNotificationEventChannelDeliveryStatus")
model NotificationEventChannelDeliveryStatus {
  /**
   * The identifier of the channel the event is delivered to.
   */
  @visibility(Lifecycle.Read)
  channel_id: Shared.ULID;

  /**
   * The current delivery state.
   */
  @visibility(Lifecycle.Read)
  state: NotificationEventDeliveryState;

  /**
   * The dispatch attempt number of the delivery. The initial dispatch is 1 and each
   * resend request increments it.
   */
  @visibility(Lifecycle.Read)
  dispatch_generation: int64;

  /**
   * The error of the last failed attempt. Null when there is none.
   */
  @visibility(Lifecycle.Read)
  error: NotificationEventDeliveryError | null;

  /**
   * When the delivery is checked next. Null when no check is scheduled.
   */
  @visibility(Lifecycle.Read)
  next_reconcile_at: Shared.DateTime | null;

  /**
   * When the delivery state was last updated.
   */
  @visibility(Lifecycle.Read)
  updated_at: Shared.DateTime;

  /**
   * The delivery attempts made so far.
   */
  @visibility(Lifecycle.Read)
  attempts: Array<NotificationEventChannelDeliveryAttempt>;
}

/**
 * A notification event with the delivery status of every channel it is delivered
 * to.
 */
@friendlyName("BillingNotificationEvent")
model NotificationEvent {
  ...NotificationEventSummary;

  /**
   * The delivery of the event to each channel.
   */
  @visibility(Lifecycle.Read)
  delivery_statuses: Array<NotificationEventChannelDeliveryStatus>;
}

/**
 * Request body for resending a notification event.
 */
@withVisibility(Lifecycle.Create)
@friendlyName("ResendBillingNotificationEventRequest")
model NotificationEventResendRequest {
  /**
   * The identifiers of the channels to resend the event to. When omitted, the event
   * is resent to every channel whose delivery is finished. Must not be empty when
   * provided.
   */
  @visibility(Lifecycle.Create)
  channel_ids?: Array<Shared.ULID>;
}
