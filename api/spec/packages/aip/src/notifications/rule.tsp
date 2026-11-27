import "@typespec/openapi";
import "../shared/index.tsp";
import "./legacy-v1-event-types.tsp";

using TypeSpec.OpenAPI;

namespace Notifications;

/**
 * What a balance threshold is measured against.
 */
@friendlyName("BillingNotificationBalanceThresholdType")
enum NotificationBalanceThresholdType {
  /**
   * The remaining balance in the current usage period.
   */
  BalanceValue: "balance_value",

  /**
   * The usage as a percentage of the total grants in the current usage period.
   */
  UsagePercentage: "usage_percentage",

  /**
   * The usage value in the current usage period.
   */
  UsageValue: "usage_value",
}

/**
 * A balance threshold of a notification rule. Crossing it generates an
 * `entitlements.balance.threshold` event.
 */
@friendlyName("BillingNotificationBalanceThreshold")
model NotificationBalanceThreshold {
  /**
   * What the threshold value is measured against.
   */
  @visibility(Lifecycle.Read, Lifecycle.Create, Lifecycle.Update)
  type: NotificationBalanceThresholdType;

  /**
   * The threshold value.
   */
  @visibility(Lifecycle.Read, Lifecycle.Create, Lifecycle.Update)
  value: float64;
}

// Not built on Shared.Resource: that template adds `description` and an optional
// `deleted_at`, while this resource has neither a description nor an omittable
// deletion time. Replace is a full PUT, so it has its own request model instead of
// the Create/Update lifecycle split, and `deleted_at` is required and nullable.
/**
 * A notification rule tells a domain worker when to emit events of one event type.
 * It has no channels: channels subscribe to event types through their filters.
 */
@friendlyName("BillingNotificationRule")
model NotificationRule {
  /**
   * The unique identifier of the rule.
   */
  @visibility(Lifecycle.Read)
  id: Shared.ULID;

  /**
   * The canonical event type the rule emits, for example
   * `v1.billing.invoice.created`.
   */
  @visibility(Lifecycle.Read)
  event_type: string;

  /**
   * Display name of the rule.
   */
  @visibility(Lifecycle.Read)
  name: string;

  /**
   * Whether the rule is disabled. Disabled rules do not generate events.
   */
  @visibility(Lifecycle.Read)
  disabled: boolean;

  /**
   * The rule configuration. Its shape is defined by the JSON Schema of the event
   * type.
   */
  @visibility(Lifecycle.Read)
  @extension("x-go-type", "json.RawMessage")
  configuration: Record<unknown>;

  /**
   * The revision of the rule. It increases on every replace, so the rule snapshot of
   * an event tells which configuration produced it.
   */
  @visibility(Lifecycle.Read)
  revision: int64;

  /**
   * Labels attached to the rule. User labels are stored as written; system
   * annotations are returned with the `openmeter_` prefix.
   */
  @visibility(Lifecycle.Read)
  labels?: Common.Labels;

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
   * An ISO-8601 timestamp representation of entity deletion date. Null while the
   * rule is not deleted.
   */
  @visibility(Lifecycle.Read)
  deleted_at: Shared.DateTime | null;
}

/**
 * Request body for creating or replacing a notification rule. A replace overwrites
 * every field rather than merging: omitted `disabled`, `configuration` and
 * `labels` reset to their defaults, and changing `event_type` together with
 * `configuration` moves the rule to another event type.
 */
@friendlyName("BillingNotificationRuleRequest")
model NotificationRuleRequest {
  /**
   * The canonical event type the rule emits, for example
   * `v1.billing.invoice.created`.
   */
  event_type: string;

  /**
   * Display name of the rule.
   */
  @minLength(1)
  @maxLength(256)
  name: string;

  /**
   * Whether the rule is disabled. Disabled rules do not generate events.
   */
  disabled?: boolean = false;

  /**
   * The rule configuration. Its shape is defined by the JSON Schema of the event
   * type; event types without rule configuration take none.
   */
  @extension("x-go-type", "json.RawMessage")
  configuration?: Record<unknown>;

  /**
   * Labels attached to the rule. Keys starting with `openmeter_` are reserved for
   * the system and ignored.
   */
  labels?: Common.Labels;
}
