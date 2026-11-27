import "@typespec/http";
import "@typespec/rest";
import "@typespec/openapi";
import "@typespec/openapi3";
import "../common/error.tsp";
import "../common/pagination.tsp";
import "../common/parameters.tsp";
import "../shared/index.tsp";
import "./channel.tsp";
import "./event.tsp";
import "./event-type.tsp";
import "./rule.tsp";

using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Notifications;

/**
 * Filter options for listing notification channels.
 */
@friendlyName("ListNotificationChannelsParamsFilter")
model ListNotificationChannelsParamsFilter {
  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  id?: Common.ULIDFieldFilter;
  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  name?: Common.StringFieldFilter;

  /**
   * Filter by the channel type. Only `eq` and `oeq` are supported.
   */
  type?: Common.StringFieldFilterExact;

  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  disabled?: Common.BooleanFieldFilter;
  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  created_at?: Common.DateTimeFieldFilter;
  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  updated_at?: Common.DateTimeFieldFilter;
}

/**
 * The deletion of the notification channel is complete. `deleted_at` is set.
 */
@friendlyName("DeleteBillingNotificationChannelResponse")
model NotificationChannelDeletedResponse {
  @statusCode _: 200;
  @body body: NotificationChannel;
}

/**
 * The deletion of the notification channel is in progress: the delivery provider
 * has not confirmed it yet and `deleted_at` is null.
 */
@friendlyName("DeleteBillingNotificationChannelAcceptedResponse")
model NotificationChannelDeletionAcceptedResponse {
  @statusCode _: 202;
  @body body: NotificationChannel;
}

interface NotificationChannelOperations {
  /**
   * List notification channels, by creation time then id. Oldest first unless `sort`
   * says otherwise.
   */
  @get
  @operationId("list-billing-notification-channels")
  @summary("List notification channels")
  @extension(Shared.UnstableExtension, true)
  list(
    ...Common.CursorPaginationQuery,

    /**
     * Sort notification channels returned in the response. The only supported sort
     * attribute is `created_at`; any other attribute is rejected with `400`.
     *
     * Results are ordered by `created_at`, then by `id` in the same direction, so the
     * order is stable across pages. Without `sort`, notification channels are returned
     * oldest first (`created_at asc`). With `sort=created_at`, the order is ascending
     * unless the `desc` suffix is given, for example `sort=created_at desc`.
     *
     * Cursors are relative to the requested order: send them back with the same
     * `sort`.
     */
    @query(#{ name: "sort" })
    sort?: Common.SortQuery,

    /**
     * Include deleted channels in the response. Deleted channels are excluded by
     * default.
     */
    @query(#{ name: "include_deleted" })
    includeDeleted?: boolean,

    /**
     * Filter notification channels returned in the response.
     *
     * Examples:
     *
     * - `filter[type]=webhook`
     * - `filter[disabled]=false`
     * - `filter[name][contains]=billing`
     * - `filter[created_at][gte]=2026-01-01T00:00:00Z`
     */
    @query(#{ style: "deepObject", explode: true })
    filter?: ListNotificationChannelsParamsFilter,
  ):
    | Shared.CursorPaginatedResponse<NotificationChannel>
    | Common.ErrorResponses;

  /**
   * Create a notification channel. The response holds the desired state; the
   * delivery provider is provisioned asynchronously and `status` shows its progress.
   */
  @post
  @operationId("create-billing-notification-channel")
  @summary("Create notification channel")
  @extension(Shared.UnstableExtension, true)
  create(
    @body
    channel: NotificationChannelRequest,
  ): Shared.CreateResponse<NotificationChannel> | Common.ErrorResponses;

  /**
   * Get a notification channel by id. Deleted channels are returned too.
   */
  @get
  @route("/{notificationChannelId}")
  @operationId("get-billing-notification-channel")
  @summary("Get notification channel")
  @extension(Shared.UnstableExtension, true)
  get(@path notificationChannelId: Shared.ULID):
    | Shared.GetResponse<NotificationChannel>
    | Common.NotFound
    | Common.ErrorResponses;

  /**
   * Replace a notification channel by id. The type cannot change. Replacing a
   * deleted channel is rejected as gone.
   */
  @put
  @route("/{notificationChannelId}")
  @operationId("update-billing-notification-channel")
  @summary("Replace notification channel")
  @extension(Shared.UnstableExtension, true)
  update(
    @path notificationChannelId: Shared.ULID,

    @body
    channel: NotificationChannelRequest,
  ):
    | Shared.UpdateResponse<NotificationChannel>
    | Common.NotFound
    | Common.Gone
    | Common.ErrorResponses;

  /**
   * Delete a notification channel by id and return it. Deletion is soft and
   * asynchronous: the response is `202` while the delivery provider has not
   * confirmed it and `200` once the channel is deleted. Repeating the request is
   * safe.
   */
  @delete
  @route("/{notificationChannelId}")
  @operationId("delete-billing-notification-channel")
  @summary("Delete notification channel")
  @extension(Shared.UnstableExtension, true)
  delete(@path notificationChannelId: Shared.ULID):
    | NotificationChannelDeletedResponse
    | NotificationChannelDeletionAcceptedResponse
    | Common.NotFound
    | Common.ErrorResponses;
}

/**
 * Filter options for listing notification rules.
 */
@friendlyName("ListNotificationRulesParamsFilter")
model ListNotificationRulesParamsFilter {
  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  id?: Common.ULIDFieldFilter;
  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  name?: Common.StringFieldFilter;

  /**
   * Filter by the canonical event type, for example `v1.billing.invoice.created`.
   * Only `eq` and `oeq` are supported.
   */
  event_type?: Common.StringFieldFilterExact;

  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  disabled?: Common.BooleanFieldFilter;
  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  created_at?: Common.DateTimeFieldFilter;
  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  updated_at?: Common.DateTimeFieldFilter;
}

interface NotificationRuleOperations {
  /**
   * List notification rules, by creation time then id. Oldest first unless `sort`
   * says otherwise.
   */
  @get
  @operationId("list-billing-notification-rules")
  @summary("List notification rules")
  @extension(Shared.UnstableExtension, true)
  @extension(Shared.InternalExtension, true)
  @extension(Shared.PrivateExtension, true)
  list(
    ...Common.CursorPaginationQuery,

    /**
     * Sort notification rules returned in the response. The only supported sort
     * attribute is `created_at`; any other attribute is rejected with `400`.
     *
     * Results are ordered by `created_at`, then by `id` in the same direction, so the
     * order is stable across pages. Without `sort`, notification rules are returned
     * oldest first (`created_at asc`). With `sort=created_at`, the order is ascending
     * unless the `desc` suffix is given, for example `sort=created_at desc`.
     *
     * Cursors are relative to the requested order: send them back with the same
     * `sort`.
     */
    @query(#{ name: "sort" })
    sort?: Common.SortQuery,

    /**
     * Include deleted rules in the response. Deleted rules are excluded by default.
     */
    @query(#{ name: "include_deleted" })
    includeDeleted?: boolean,

    /**
     * Filter notification rules returned in the response.
     *
     * Examples:
     *
     * - `filter[event_type]=v1.billing.invoice.created`
     * - `filter[event_type][oeq]=v1.billing.invoice.created,v1.billing.invoice.updated`
     * - `filter[disabled]=false`
     * - `filter[name][contains]=invoice`
     * - `filter[created_at][gte]=2026-01-01T00:00:00Z`
     */
    @query(#{ style: "deepObject", explode: true })
    filter?: ListNotificationRulesParamsFilter,
  ): Shared.CursorPaginatedResponse<NotificationRule> | Common.ErrorResponses;

  /**
   * Create a notification rule.
   */
  @post
  @operationId("create-billing-notification-rule")
  @summary("Create notification rule")
  @extension(Shared.UnstableExtension, true)
  @extension(Shared.InternalExtension, true)
  @extension(Shared.PrivateExtension, true)
  create(
    @body
    rule: NotificationRuleRequest,
  ): Shared.CreateResponse<NotificationRule> | Common.ErrorResponses;

  /**
   * Get a notification rule by id.
   */
  @get
  @route("/{notificationRuleId}")
  @operationId("get-billing-notification-rule")
  @summary("Get notification rule")
  @extension(Shared.UnstableExtension, true)
  @extension(Shared.InternalExtension, true)
  @extension(Shared.PrivateExtension, true)
  get(@path notificationRuleId: Shared.ULID):
    | Shared.GetResponse<NotificationRule>
    | Common.NotFound
    | Common.ErrorResponses;

  /**
   * Replace a notification rule by id. Every mutable field is replaced and the
   * revision increases.
   */
  @put
  @route("/{notificationRuleId}")
  @operationId("update-billing-notification-rule")
  @summary("Replace notification rule")
  @extension(Shared.UnstableExtension, true)
  @extension(Shared.InternalExtension, true)
  @extension(Shared.PrivateExtension, true)
  update(
    @path notificationRuleId: Shared.ULID,

    @body
    rule: NotificationRuleRequest,
  ):
    | Shared.UpdateResponse<NotificationRule>
    | Common.NotFound
    | Common.ErrorResponses;

  /**
   * Delete a notification rule by id. Deletion is soft and does not touch historical
   * events or channel filters.
   */
  @delete
  @route("/{notificationRuleId}")
  @operationId("delete-billing-notification-rule")
  @summary("Delete notification rule")
  @extension(Shared.UnstableExtension, true)
  @extension(Shared.InternalExtension, true)
  @extension(Shared.PrivateExtension, true)
  delete(@path notificationRuleId: Shared.ULID):
    | Shared.DeleteResponse
    | Common.NotFound
    | Common.ErrorResponses;
}

/**
 * Filter options for listing notification events.
 */
@friendlyName("ListNotificationEventsParamsFilter")
model ListNotificationEventsParamsFilter {
  /**
   * Filter by the canonical event type, for example `v1.billing.invoice.created`.
   * Only `eq` and `oeq` are supported.
   */
  event_type?: Common.StringFieldFilterExact;

  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  created_at?: Common.DateTimeFieldFilter;

  /**
   * Filter by channel: events with a delivery to any of the given channels. Only
   * `eq` and `oeq` are supported.
   */
  channel_id?: Common.ULIDFieldFilter;

  /**
   * Filter by delivery state: events with a delivery in any of the given states, for
   * example `failed`. Together with `channel_id`, the same delivery must match both:
   * a delivery to one of the channels in one of the states. Only `eq` and `oeq` are
   * supported.
   */
  delivery_state?: Common.StringFieldFilterExact;

  /**
   * Filter by the customer the event is about. Events that carry no customer, such
   * as invoice events, never match. Only `eq` and `oeq` are supported.
   */
  customer_id?: Common.ULIDFieldFilter;

  /**
   * Filter by the feature the event is about. Events that carry no feature never
   * match. Only `eq` and `oeq` are supported.
   */
  feature_id?: Common.ULIDFieldFilter;
}

interface NotificationEventOperations {
  /**
   * List notification events, by creation time then id. Newest first unless `sort`
   * says otherwise.
   */
  @get
  @operationId("list-billing-notification-events")
  @summary("List notification events")
  @extension(Shared.UnstableExtension, true)
  @extension(Shared.InternalExtension, true)
  @extension(Shared.PrivateExtension, true)
  list(
    ...Common.CursorPaginationQuery,

    /**
     * Sort notification events returned in the response. The only supported sort
     * attribute is `created_at`; any other attribute is rejected with `400`.
     *
     * Results are ordered by `created_at`, then by `id` in the same direction, so the
     * order is stable across pages. Without `sort`, notification events are returned
     * newest first (`created_at desc`). With `sort=created_at`, the order is ascending
     * unless the `desc` suffix is given, for example `sort=created_at desc`.
     *
     * Cursors are relative to the requested order: send them back with the same
     * `sort`.
     */
    @query(#{ name: "sort" })
    sort?: Common.SortQuery,

    /**
     * Filter notification events returned in the response.
     *
     * Examples:
     *
     * - `filter[event_type]=v1.billing.invoice.created`
     * - `filter[event_type][oeq]=v1.billing.invoice.created,v1.billing.invoice.updated`
     * - `filter[created_at][gte]=2026-01-01T00:00:00Z`
     * - `filter[channel_id]=01J0000000000000000000CHN1&filter[delivery_state]=failed`
     * - `filter[customer_id][oeq]=01J0000000000000000000CST1,01J0000000000000000000CST2`
     */
    @query(#{ style: "deepObject", explode: true })
    filter?: ListNotificationEventsParamsFilter,
  ):
    | Shared.CursorPaginatedResponse<NotificationEventSummary>
    | Common.ErrorResponses;

  /**
   * Get a notification event by id, with the delivery status of every channel.
   */
  @get
  @route("/{notificationEventId}")
  @operationId("get-billing-notification-event")
  @summary("Get notification event")
  @extension(Shared.UnstableExtension, true)
  @extension(Shared.InternalExtension, true)
  @extension(Shared.PrivateExtension, true)
  get(@path notificationEventId: Shared.ULID):
    | Shared.GetResponse<NotificationEvent>
    | Common.NotFound
    | Common.ErrorResponses;

  /**
   * Resend a notification event to its channels.
   *
   * Delivery is asynchronous: the request resets the selected deliveries and returns
   * immediately. The selection is all-or-nothing: a channel without a delivery for
   * the event is not found, and a delivery that has not finished is a conflict.
   */
  @post
  @route("/{notificationEventId}/resend")
  @operationId("resend-billing-notification-event")
  @summary("Resend notification event")
  @extension(Shared.UnstableExtension, true)
  @extension(Shared.InternalExtension, true)
  @extension(Shared.PrivateExtension, true)
  @extension(Shared.RPCEndpointExtension, true)
  resend(
    @path notificationEventId: Shared.ULID,

    @body
    request?: NotificationEventResendRequest,
  ): Shared.AcceptedResponse | Common.NotFound | Common.ErrorResponses;
}

/**
 * Filter options for listing notification event types.
 */
@friendlyName("ListNotificationEventTypesParamsFilter")
model ListNotificationEventTypesParamsFilter {
  #suppress "@openmeter/api-spec-aip/doc-decorator" "filter field"
  type?: Common.StringFieldFilter;
}

interface NotificationEventTypeOperations {
  /**
   * List the notification event types, without their JSON Schemas. Event types are
   * the same in every namespace. Deprecated event types stay listed.
   */
  @get
  @operationId("list-billing-notification-event-types")
  @summary("List notification event types")
  @extension(Shared.UnstableExtension, true)
  @extension(Shared.InternalExtension, true)
  @extension(Shared.PrivateExtension, true)
  list(
    ...Common.CursorPaginationQuery,

    /**
     * Filter notification event types returned in the response. Event types are
     * ordered by version, then name.
     *
     * Examples:
     *
     * - `filter[type]=v1.billing.invoice.created`
     * - `filter[type][contains]=entitlement`
     */
    @query(#{ style: "deepObject", explode: true })
    filter?: ListNotificationEventTypesParamsFilter,
  ):
    | Shared.CursorPaginatedResponse<NotificationEventTypeSummary>
    | Common.ErrorResponses;

  /**
   * Get a notification event type with the JSON Schemas of its payload and rule
   * configuration.
   */
  @get
  @route("/{notificationEventType}")
  @operationId("get-billing-notification-event-type")
  @summary("Get notification event type")
  @extension(Shared.UnstableExtension, true)
  @extension(Shared.InternalExtension, true)
  @extension(Shared.PrivateExtension, true)
  get(
    /**
     * The canonical event type, for example `v1.billing.invoice.created`.
     */
    @path notificationEventType: string,
  ):
    | Shared.GetResponse<NotificationEventTypeDefinition>
    | Common.NotFound
    | Common.ErrorResponses;

  /**
   * Send a test notification event of the given type. The event carries a generated
   * payload, is persisted and routed to the channels like any other event, and is
   * listed with the other events.
   */
  @post
  @route("/{notificationEventType}/test")
  @operationId("test-billing-notification-event-type")
  @summary("Test notification event type")
  @extension(Shared.UnstableExtension, true)
  @extension(Shared.InternalExtension, true)
  @extension(Shared.PrivateExtension, true)
  @extension(Shared.RPCEndpointExtension, true)
  test(
    /**
     * The canonical event type, for example `v1.billing.invoice.created`.
     */
    @path notificationEventType: string,
  ):
    | Shared.CreateResponse<NotificationEvent>
    | Common.NotFound
    | Common.ErrorResponses;
}
