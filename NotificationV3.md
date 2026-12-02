# Notification V3

Status: proposal for review. Current-state statements describe
`openmeter/notification`; V3 statements describe the target design. The review
found no unresolved requirement or architecture decision that blocks review;
remaining choices are implementation and operational policy.

## 1. Outcome and scope

### Why V3

The current system couples four concerns: evaluating domain facts, creating a
durable Event, selecting destinations, and mirroring provider delivery state.
Consequently, Events require Rules, Rules select Channels, Svix limits become
product limits, polling delays delivery, and Notification must understand
Billing and Entitlement payloads.

V3 separates these concerns around the following user experience:

| User need | V3 behavior |
| --- | --- |
| Observe facts such as invoice creation | System Events are persisted without a Rule or Channel |
| Define conditions such as a balance threshold | Domain workers evaluate Rules and produce dynamic Events |
| Route the same Event type to several destinations | Channels subscribe to Event types independently of Rules |
| Keep an Event when nothing is delivered | Events are valid without delivery statuses |
| Understand historical behavior | Immutable payloads and optional Rule snapshots never hydrate mutable Rules |
| Discover supported contracts | V3 lists Event types and their JSON Schemas |
| Diagnose delivery | Channel and delivery state are visible without the Svix portal |

Notification Events are not publicly creatable. Trusted domain services and
domain-specific Rule workers call the internal Notification Service.

### Supported use cases

- **System Events** represent domain facts and are always persisted.
- **Dynamic Events** are produced when an enabled user Rule matches a domain
  input.
- **Webhook delivery** routes either kind through Channels selected by Event
  type.
- **Events without delivery** remain durable when no Channel matches.

### Principles

1. An Event is an immutable fact, not a delivery attempt.
2. Domain owners own payload, Rule-configuration, and Rule-evaluation semantics.
3. Rules produce Events; Channels route them.
4. Notification and PostgreSQL own desired and recoverable state; Providers own
   actual delivery state.
5. Kafka provides low-latency internal wakeups; polling guarantees recovery.
6. Every asynchronous operation is idempotent.
7. Historical Events are never reinterpreted through current domain, Rule, or
   Channel state.

### Deliberately deferred

The following are useful additions but are not part of the initial V3 proposal:

- customer-facing Event streaming;
- historical Event replay to newly selected Channels;
- Provider configuration versioning;
- Event-type retirement or removal;
- user-created Events;
- PATCH endpoints and a dedicated delivery-inspection endpoint;
- a domain `occurred_at` field, which cannot be reliably backfilled.

Kafka remains private reconciliation infrastructure, not a customer Event
stream. Implementation tuning—batch sizes, backoff constants, response-size
limits, callback authentication, and exact operational defaults—is left to the
implementer within the invariants in this document.

## 2. Current implementation

The detailed current contract is documented in
[`openmeter/notification/README.md`](openmeter/notification/README.md).

```mermaid
flowchart LR
    D["Billing and Entitlement"] --> K["System-events Kafka topic"]
    K --> W["Notification worker"]
    W -->|"evaluate Rules and create Events"| S["Notification Service"]
    A["API server"] --> S
    S --> DB[("PostgreSQL")]
    A --> R["Leader-elected polling reconciler"]
    R --> DB
    R --> X["Svix"]
    X --> H["Customer webhook"]
```

| Component | Current responsibility |
| --- | --- |
| Notification worker | Consumes invoice and entitlement inputs, evaluates active Rules, maps domain payloads, and creates Events |
| Notification Service | Validates Rules, Channels, and hard-coded Event payloads |
| PostgreSQL adapter | Persists Rules, Channels, Events, and per-Channel delivery statuses |
| Polling reconciler | Finds due work under a leader lock and mirrors Svix state, currently every 15 seconds by default |
| Svix | Stores Endpoints, routes by Rule ID, performs attempts, and exposes provider state |

The current model has these hard relationships:

- a Rule owns an Event type, type-specific configuration, and one to five
  Channels;
- an Event contains a domain-specific payload union and requires a Rule ID;
- a Notification Channel maps to a Svix Endpoint;
- a Rule assignment maps to a Svix Endpoint channel value;
- an `EventDeliveryStatus` stores the mutable state and attempts for one
  Event–Channel pair.

`CreateEvent` requires an enabled Rule and atomically stores the Event plus a
`pending` status for each active Channel assigned to that Rule. Invoice facts
without matching Rules are lost. Entitlement handlers add domain-specific
filtering and inconsistent deduplication. The reconciler later discovers
delivery work by polling.

```text
PENDING -> SENDING -> SUCCESS
                   -> FAILED
PENDING ----------> FAILED
SENDING -> PENDING                 missing provider message recovery
SENDING | SUCCESS | FAILED -> RESENDING -> SENDING
```

The main limitations are:

- system facts cannot become Events without Rules;
- Rules require Channels and Events require Rules;
- Rule-based routing prevents independent destination configuration;
- Svix's ten-channel-per-Endpoint limit becomes ten Rules per Channel;
- payload types and Rule semantics leak into Notification;
- Event versioning and deduplication are incomplete;
- PostgreSQL and Svix routing state can drift and cannot change atomically;
- polling adds variable latency and complicated recovery logic;
- Events without deliveries and provider-neutral delivery visibility are weak.

## 3. Proposed architecture

### Components and relationships

```mermaid
flowchart LR
    DP["Domain producer"] -->|"system Event"| ES["Event Service"]
    DI["Domain input"] --> DW["Domain Rule worker"]
    RS["Rule Service"] -->|"enabled Rule revisions"| DW
    DW -->|"dynamic Event"| ES
    ER["Event Registry"] --> ES
    ER --> RS
    ES -->|"Event + delivery set"| DB[("PostgreSQL")]
    ES -->|"dispatch wakeup"| K["Kafka"]
    K --> RC["Reconciler"]
    PO["Recovery poller"] --> RC
    RC --> PR["Provider Registry"]
    PR --> PA["Provider adapter"]
    PA --> PV["Provider"]
    PV --> WH["Customer webhook"]
    PV -->|"optional callback"| CA["Provider callback adapter"]
    CA -->|"targeted wakeup"| K
```

| Component | Owns |
| --- | --- |
| Domain producer | Reliable system facts and stable source identities |
| Domain Rule worker | Domain inputs, Rule evaluation, receipts, evaluator state, and dynamic Event production |
| Event Registry | Code-defined Event contracts and composed validators |
| Rule Service | Opaque Rule configuration, revision, and enabled-state queries |
| Event Service | Event validation, deduplication, persistence, and atomic destination selection |
| Channel Service | Desired destination, Event-type filter, and provider projection generations |
| Delivery Service/Reconciler | Provider-neutral lifecycle, resend, retries, and observations |
| Provider adapter | Provider-specific configuration, mutations, dispatch, and observation |
| Recovery poller | Persisted work missed by Kafka or callbacks |

### Events, Rules, and Channels

A V3 Event is self-contained and payload agnostic:

```go
type CreateEventInput struct {
    Namespace         string
    EventType         EventType
    Payload           json.RawMessage
    Annotations       models.Annotations
    RuleSnapshot      *RuleSnapshot
    DeduplicationKeys []EventDeduplicationKey
}

event, err := notificationService.CreateEvent(ctx, CreateEventInput{
    Namespace: namespace,
    EventType: billing.InvoiceCreatedEventType,
    Payload:   payload,
})
```

Payloads are always JSON, stored as `jsonb`, and represented as
`json.RawMessage`; no `contentType` is needed. Notification validates the
registered schema but never interprets the payload. Event creation is the only
Registry/schema-validation boundary; dispatch trusts the immutable persisted
canonical type and raw payload, which lets an older worker dispatch a type
introduced by a newer replica.

The Event ID is its initial provider idempotency and external identity when the
Provider supports one. The `notification.*` annotation prefix is reserved for
Notification-owned markers; producers cannot set it.

System and dynamic Events use the same envelope. A dynamic Event may contain a
root-level `rule_snapshot` with Rule name, canonical Event type, positive
revision, and the exact configuration evaluated. It contains no Rule ID or
Channel assignments. Notification validates snapshot shape and Rule schema but
does not rerun contextual validation or look up a live Rule. System and test
Events omit it.

A Rule owns its immutable Event type, configuration, enabled state, and revision.
Updates may change configuration and other mutable attributes, but never the
Event type or its version. A different Event type requires a new Rule.
Multiple Rules in one namespace may share an Event type because their
conditions and deduplication identities remain independent. Rules never own
Channels in V3.

A Channel owns an immutable Provider type, provider-specific configuration,
disabled/deleted state, and optional `event_type_filter`:

- absent, `null`, or empty: accept every Event type in the namespace;
- populated: accept only the listed canonical, versioned Event types.

For example, `["v1.billing.invoice.created", "v1.billing.invoice.updated"]`
selects those two types. Matching is exact and case-sensitive. Use the Channel's
disabled state to stop delivery, not an empty filter.

Every service operation accepting Event types expects resolved identities.
Channels store the supplied set, and Providers receive that same concrete set.
Services, adapters, and reconcilers do not expand patterns or add newly registered
types to a populated filter. Empty filters retain native catch-all routing,
including future types. Exact identities need not be registered on the current
replica merely to validate their syntax or query persisted resources.

Wildcard support may be added at the HTTP boundary later. Such requests must be
resolved before calling the service; the patterns themselves are never persisted.
A nonempty pattern that resolves to no types must not be passed as an empty
Channel filter, because that would enable catch-all routing. That HTTP behavior
remains part of the future wildcard feature.

### Event creation and routing

`CreateEvent` atomically persists:

1. the immutable Event and optional Rule snapshot;
2. deduplication aliases; and
3. one unique `EventDeliveryStatus` for every enabled, non-deleting matching
   Channel.

An Event remains valid when no Channel matches. There is no product fan-out
limit: a set-based insert creates the entire delivery set or rolls back the
Event so the producer can retry. The committed Channel state visible to that
selection statement defines the immutable routing decision; no namespace-wide
lock is taken.

Selection does not require the Provider to be registered or reachable, nor the
Channel to be `in_sync`. Dispatch waits for provider compatibility and Channel
convergence. A later filter change is prospective and does not cancel existing
delivery statuses. Pending delivery uses the Channel's current synchronized
configuration rather than retaining historical credentials.

Disabling or deleting a Channel fails unclaimed `pending` and `resending`
statuses with `channel_disabled` or `channel_deleted`. Work already locked for
dispatch or already `sending` may finish because the Provider may have accepted
it. Disabled failures can be resent after re-enabling and reconciliation;
deleted Channels are never resendable.

### Domain-owned Rule evaluation

Notification stores and validates Rules but does not consume domain inputs,
evaluate conditions, construct dynamic payloads, or own evaluator state. For
each input, a domain worker queries enabled Rules by namespace and exact Event
type, evaluates the returned immutable revisions, and calls `CreateEvent` with
a snapshot and stable deduplication key for every match. PostgreSQL is queried
per input initially; caching is a later optimization.

An in-flight evaluation may finish with the revision it loaded even if the Rule
is replaced, disabled, or deleted. Notification does not recheck the live Rule
during Event creation. The domain owns reliable consumption, receipts, and
retry. Stable deduplication makes repeated creation safe.

When a Rule configuration references mutable domain resources, its Event-type
owner must register lifecycle hooks that prevent invalidation or deliberately
define tolerant behavior. Notification never decodes the configuration.

### Event-driven reconciliation

After committing work, Notification publishes a small identifier-only wakeup
directly to Kafka. Publication is intentionally not transactional with the
database. Kafka, Provider callbacks, and polling all invoke the same idempotent
Reconciler, which reloads PostgreSQL state before acting.

The periodic poller finds Channel projections whose desired and observed state
differ, non-terminal deliveries, and retryable work whose persisted
`next_reconcile_at` is due. Kafka or callback loss therefore changes latency,
not correctness. Kafka is not used for Rule evaluation by Notification and is
not a customer-facing Event stream.

System-event producers acknowledge their source fact only after `CreateEvent`
commits or returns its existing deduplicated Event. Retryable failures leave the
source unacknowledged; invalid types or payloads go to a dead-letter topic and
raise an alert. Reliable publication of the source fact remains the producing
domain's responsibility.

## 4. API V3

V3 uses canonical Event-type strings, snake_case fields, cursor pagination, and
deep-object filters. Enum values are lowercase snake_case in HTTP, Kafka,
persistence, provider contracts, and Go string values; Go identifiers remain
PascalCase.

```go
const EventDeliveryStatusStatePending EventDeliveryStatusState = "pending"
```

There is no public Event-create endpoint, PATCH endpoint, or dedicated delivery
inspection endpoint in the initial release.

### Conventions and operation summary

The examples below define the proposed semantic contract, not the final
TypeSpec model names. JSON request and response fields are `snake_case`.
Response objects always include defined fields: absent scalars are `null`,
lists are `[]`, and objects are `{}`. The existing cursor envelope retains its
optional `first` and `last` links, which are omitted when the implementation
does not provide them.

All list operations use:

```http
?page[size]=20&page[after]={opaque_cursor}
```

`page[after]` and `page[before]` are mutually exclusive. List responses use the
standard V3 envelope:

```json
{
  "data": [],
  "meta": {
    "page": {
      "size": 20,
      "next": null,
      "previous": null
    }
  }
}
```

Filters use deep-object syntax, for example
`filter[created_at][gte]=2026-08-01T00:00:00Z`. Unsupported filters and invalid
bodies return an RFC 7807 `application/problem+json` response:

```json
{
  "type": "https://openmeter.cloud/problems/validation",
  "status": 400,
  "title": "Invalid request",
  "detail": "The request contains invalid parameters.",
  "instance": "kong:trace:01J2KQ4MDT64FKT3D9MYW6R8W1",
  "invalid_parameters": [
    {
      "field": "configuration.thresholds.0.value",
      "rule": "minimum",
      "reason": "must be greater than zero",
      "source": "body"
    }
  ]
}
```

| Resource | Operation | Method and path | Success |
| --- | --- | --- | --- |
| Event type | List | `GET /api/v3/openmeter/notification/event-types` | `200` page |
| Event type | Send test Event | `POST /api/v3/openmeter/notification/event-types/{eventType}/test` | `201` Event |
| Event | List | `GET /api/v3/openmeter/notification/events` | `200` page |
| Event | Get | `GET /api/v3/openmeter/notification/events/{eventId}` | `200` Event |
| Event | Resend | `POST /api/v3/openmeter/notification/events/{eventId}/resend` | `202`, no body |
| Rule | List | `GET /api/v3/openmeter/notification/rules` | `200` page |
| Rule | Create | `POST /api/v3/openmeter/notification/rules` | `201` Rule |
| Rule | Get | `GET /api/v3/openmeter/notification/rules/{ruleId}` | `200` Rule |
| Rule | Replace | `PUT /api/v3/openmeter/notification/rules/{ruleId}` | `200` Rule |
| Rule | Delete | `DELETE /api/v3/openmeter/notification/rules/{ruleId}` | `204`, no body |
| Channel | List | `GET /api/v3/openmeter/notification/channels` | `200` page |
| Channel | Create | `POST /api/v3/openmeter/notification/channels` | `201` Channel |
| Channel | Get | `GET /api/v3/openmeter/notification/channels/{channelId}` | `200` Channel |
| Channel | Replace | `PUT /api/v3/openmeter/notification/channels/{channelId}` | `200` Channel |
| Channel | Delete | `DELETE /api/v3/openmeter/notification/channels/{channelId}` | `202` or `200` Channel |

### Event types

#### List Event types

Request has no body. Event-type filters contain resolved canonical identities.
HTTP wildcard support and resolution may be introduced later.

```http
GET /api/v3/openmeter/notification/event-types?filter[event_type]=v1.entitlement.balance_threshold.triggered&page[size]=20
```

Response `200 OK`:

```json
{
  "data": [
    {
      "event_type": "v1.entitlement.balance_threshold.triggered",
      "payload_json_schema": {
        "$schema": "https://json-schema.org/draft/2020-12/schema",
        "type": "object",
        "required": ["current_balance", "threshold"],
        "properties": {
          "current_balance": {"type": "number"},
          "threshold": {"type": "number"}
        },
        "additionalProperties": false
      },
      "rule_config_json_schema": {
        "$schema": "https://json-schema.org/draft/2020-12/schema",
        "type": "object",
        "required": ["thresholds"],
        "properties": {
          "thresholds": {"type": "array", "minItems": 1}
        },
        "additionalProperties": false
      },
      "deprecated_by": null
    }
  ],
  "meta": {
    "page": {
      "size": 20,
      "next": null,
      "previous": null
    }
  }
}
```

Runtime validators are not exposed. Deprecated types remain listed, with
`deprecated_by` containing the canonical replacement Event type when one
exists. Results are ordered by canonical `event_type`.

#### Send a test Event

Request has no body and cannot select Channels or supply a payload:

```http
POST /api/v3/openmeter/notification/event-types/v1.billing.invoice.created/test
```

Response `201 Created` is the persisted Event:

```json
{
  "id": "01J2KNP1YTXQRXHTDJ4KPR7PZ0",
  "event_type": "v1.billing.invoice.created",
  "created_at": "2026-08-06T10:00:00Z",
  "payload": {
    "invoice_id": "01J2KNAG7SY9X6V8E5P4D3C2ZF",
    "status": "draft"
  },
  "annotations": {
    "notification.event.test": true
  },
  "rule_snapshot": null,
  "delivery_summary": {
    "pending": 1,
    "sending": 0,
    "resending": 0,
    "succeeded": 0,
    "failed": 0
  },
  "delivery_statuses": [
    {
      "channel_id": "01J2KN9H6RX8Y5W7D4N3C2B1ZE",
      "state": "pending",
      "dispatch_generation": 1,
      "error": null,
      "next_reconcile_at": null,
      "updated_at": "2026-08-06T10:00:00Z",
      "attempts": []
    }
  ]
}
```

Notification generates and validates the payload from the registered schema.
The Event follows normal routing, delivery, retention, and observability and is
sent to every matching Channel. The endpoint uses the same namespace-scoped
mutation authorization as resend and audits actor, namespace, Event type,
Event ID, and destination count. V1 Rule testing remains unchanged and uses
`notification.rule.test`.

### Events

List responses carry delivery summaries; point and test responses additionally
carry the complete provider-neutral `delivery_statuses`. This keeps collection
payloads bounded while preserving delivery visibility without a separate
initial delivery endpoint. ProviderData and raw provider errors are never
exposed. An attempt's optional `response` remains provider-owned JSON.

#### List Events

Request has no body. Initial filters support an exact Event type, an OR-set of
exact Event types, and a `created_at` range. Wildcards are not supported here.

```http
GET /api/v3/openmeter/notification/events?filter[event_type][oeq]=v1.billing.invoice.created,v1.billing.invoice.updated&filter[created_at][gte]=2026-08-01T00:00:00Z&page[size]=20
```

Response `200 OK`:

```json
{
  "data": [
    {
      "id": "01J2KNP1YTXQRXHTDJ4KPR7PZ0",
      "event_type": "v1.billing.invoice.created",
      "created_at": "2026-08-06T10:00:00Z",
      "payload": {
        "invoice_id": "01J2KNAG7SY9X6V8E5P4D3C2ZF",
        "status": "draft"
      },
      "annotations": {},
      "rule_snapshot": null,
      "delivery_summary": {
        "pending": 0,
        "sending": 0,
        "resending": 0,
        "succeeded": 1,
        "failed": 0
      }
    }
  ],
  "meta": {
    "page": {
      "size": 20,
      "next": "/api/v3/openmeter/notification/events?page%5Bafter%5D=opaque",
      "previous": null
    }
  }
}
```

Results use stable `(created_at, id)` ordering. Payload, annotations, delivery
state, and Rule snapshot are not filterable. Test Events appear in the normal
list. Expired Events leave no tombstone.

#### Get an Event

Request has only the path parameter:

```http
GET /api/v3/openmeter/notification/events/01J2KNBH8TZ0Y7W9F6Q5E4D3AG
```

Response `200 OK`:

```json
{
  "id": "01J2KNBH8TZ0Y7W9F6Q5E4D3AG",
  "event_type": "v1.entitlement.balance_threshold.triggered",
  "created_at": "2026-08-06T10:05:00Z",
  "payload": {
    "current_balance": 18,
    "threshold": 20
  },
  "annotations": {},
  "rule_snapshot": {
    "name": "Low balance",
    "event_type": "v1.entitlement.balance_threshold.triggered",
    "revision": 3,
    "configuration": {
      "thresholds": [
        {"type": "balance_at_or_below", "value": 20}
      ]
    }
  },
  "delivery_summary": {
    "pending": 0,
    "sending": 0,
    "resending": 0,
    "succeeded": 1,
    "failed": 0
  },
  "delivery_statuses": [
    {
      "channel_id": "01J2KN9H6RX8Y5W7D4N3C2B1ZE",
      "state": "success",
      "dispatch_generation": 1,
      "error": null,
      "next_reconcile_at": null,
      "updated_at": "2026-08-06T10:05:02Z",
      "attempts": [
        {
          "state": "success",
          "timestamp": "2026-08-06T10:05:02Z",
          "response": {
            "status_code": 202,
            "response_truncated": false
          }
        }
      ]
    }
  ]
}
```

An Event with no matching Channels has an empty `delivery_statuses` array and
zero counts. An expired or unknown Event returns `404 Not Found`.

#### Resend an Event

The optional request body selects existing Event–Channel delivery statuses:

```http
POST /api/v3/openmeter/notification/events/01J2KNBH8TZ0Y7W9F6Q5E4D3AG/resend
Content-Type: application/json
```

```json
{
  "channel_ids": ["01J2KN9H6RX8Y5W7D4N3C2B1ZE"]
}
```

Response is `202 Accepted` with no body. Omitting `channel_ids`, or omitting the
body entirely, selects every existing status. An explicit empty array is
invalid because it cannot request any work.

Resend resets selected terminal statuses, increments their
`dispatch_generation`, and wakes reconciliation. It never creates a new Event
or historical routing decision. Selection is all-or-nothing. A missing Event
or destination returns `404`; a non-terminal destination returns `409
Conflict`. Deleted, deleting, and disabled Channels are not resendable. The
current synchronized Channel configuration is used. An Event with no existing
destinations rejects resend with `409 Conflict`. Resetting a status clears its
reason but preserves attempts, annotations, and provider data needed for resend
idempotency. The `event.resend_requested` wakeup is published after commit and
identifies the selected Channel IDs.

### Rules

A Rule response exposes opaque configuration and its revision, but no Channels.
Configuration is validated through the Event Registry. Threshold variants
include their operator in `type`.

#### List Rules

Request has no body. Deleted Rules are excluded unless
`include_deleted=true`; disabled Rules remain visible and may be selected with
the boolean filter.

```http
GET /api/v3/openmeter/notification/rules?filter[event_type]=v1.entitlement.balance_threshold.triggered&filter[disabled]=false&page[size]=20
```

Response `200 OK`:

```json
{
  "data": [
    {
      "id": "01J2KQ31YVNP6QX7D4A8J9R5HE",
      "event_type": "v1.entitlement.balance_threshold.triggered",
      "name": "Low balance",
      "disabled": false,
      "configuration": {
        "thresholds": [
          {"type": "usage_percentage_at_or_above", "value": 80}
        ],
        "features": ["api_requests"]
      },
      "revision": 1,
      "metadata": {},
      "annotations": {},
      "created_at": "2026-08-06T09:00:00Z",
      "updated_at": "2026-08-06T09:00:00Z",
      "deleted_at": null
    }
  ],
  "meta": {
    "page": {
      "size": 20,
      "next": null,
      "previous": null
    }
  }
}
```

#### Create a Rule

Request:

```http
POST /api/v3/openmeter/notification/rules
Content-Type: application/json
```

```json
{
  "event_type": "v1.entitlement.balance_threshold.triggered",
  "name": "Low balance",
  "disabled": false,
  "configuration": {
    "thresholds": [
      {"type": "usage_percentage_at_or_above", "value": 80}
    ],
    "features": ["api_requests"]
  },
  "metadata": {"owner": "billing-platform"}
}
```

Response `201 Created`:

```json
{
  "id": "01J2KQ31YVNP6QX7D4A8J9R5HE",
  "event_type": "v1.entitlement.balance_threshold.triggered",
  "name": "Low balance",
  "disabled": false,
  "configuration": {
    "thresholds": [
      {"type": "usage_percentage_at_or_above", "value": 80}
    ],
    "features": ["api_requests"]
  },
  "revision": 1,
  "metadata": {"owner": "billing-platform"},
  "annotations": {},
  "created_at": "2026-08-06T09:00:00Z",
  "updated_at": "2026-08-06T09:00:00Z",
  "deleted_at": null
}
```

The Event type must be registered and Rule-capable. Notification applies both
the registered JSON Schema and optional namespace-aware contextual validator.

#### Get a Rule

Request has only the path parameter:

```http
GET /api/v3/openmeter/notification/rules/01J2KQ31YVNP6QX7D4A8J9R5HE
```

Response `200 OK`:

```json
{
  "id": "01J2KQ31YVNP6QX7D4A8J9R5HE",
  "event_type": "v1.entitlement.balance_threshold.triggered",
  "name": "Low balance",
  "disabled": false,
  "configuration": {
    "thresholds": [
      {"type": "usage_percentage_at_or_above", "value": 80}
    ],
    "features": ["api_requests"]
  },
  "revision": 1,
  "metadata": {"owner": "billing-platform"},
  "annotations": {},
  "created_at": "2026-08-06T09:00:00Z",
  "updated_at": "2026-08-06T09:00:00Z",
  "deleted_at": null
}
```

An unknown Rule returns `404 Not Found`. A soft-deleted Rule remains readable
by ID through both the service and HTTP API and returns `200 OK` with
`deleted_at` populated.

#### Replace a Rule

`PUT` replaces every mutable field. `event_type` is fixed at creation and is
not an update input. To use another Event type or version, create a new Rule.
Notification never follows `deprecated_by` or transforms configuration automatically.

```http
PUT /api/v3/openmeter/notification/rules/01J2KQ31YVNP6QX7D4A8J9R5HE
Content-Type: application/json
```

```json
{
  "name": "Critical balance",
  "disabled": false,
  "configuration": {
    "thresholds": [
      {"type": "balance_at_or_below", "value": 20}
    ],
    "features": []
  },
  "metadata": {}
}
```

Response `200 OK`:

```json
{
  "id": "01J2KQ31YVNP6QX7D4A8J9R5HE",
  "event_type": "v1.entitlement.balance_threshold.triggered",
  "name": "Critical balance",
  "disabled": false,
  "configuration": {
    "thresholds": [
      {"type": "balance_at_or_below", "value": 20}
    ],
    "features": []
  },
  "revision": 2,
  "metadata": {},
  "annotations": {},
  "created_at": "2026-08-06T09:00:00Z",
  "updated_at": "2026-08-06T11:00:00Z",
  "deleted_at": null
}
```

The `id`, `revision`, timestamps, and annotations are read-only. `event_type`
is required on creation and immutable afterward. An omitted mutable field is
cleared or reset; this endpoint is not a merge operation.

#### Delete a Rule

Request has no body:

```http
DELETE /api/v3/openmeter/notification/rules/01J2KQ31YVNP6QX7D4A8J9R5HE
```

Response is `204 No Content`. Deletion prevents future evaluation but does not
delete historical Events, snapshots, delivery statuses, or remove the Rule's
Event type from any Channel filter.

### Channels

A Channel response contains desired user state and read-only reconciliation
status. ProviderData and write-only configuration values are not returned.
An omitted, `null`, or empty `event_type_filter` accepts every Event type in the
namespace; a populated array matches only the listed exact, versioned identities.
`disabled: true` stops delivery regardless of the filter.

#### List Channels

Request has no body. Deleted Channels are excluded by default.

```http
GET /api/v3/openmeter/notification/channels?filter[type]=webhook&filter[disabled]=false&include_deleted=true&page[size]=20
```

Response `200 OK`:

```json
{
  "data": [
    {
      "id": "01J2KN9H6RX8Y5W7D4N3C2B1ZE",
      "type": "webhook",
      "name": "Customer webhook",
      "config": {
        "url": "https://example.com/openmeter-events"
      },
      "disabled": false,
      "event_type_filter": ["v1.billing.invoice.created"],
      "metadata": {},
      "annotations": {},
      "status": {
        "state": "in_sync",
        "desired_generation": 1,
        "observed_generation": 1,
        "last_reconciled_at": "2026-08-06T09:00:02Z",
        "next_reconcile_at": null,
        "error": null
      },
      "created_at": "2026-08-06T09:00:00Z",
      "updated_at": "2026-08-06T09:00:00Z",
      "deleted_at": null
    }
  ],
  "meta": {
    "page": {
      "size": 20,
      "next": null,
      "previous": null
    }
  }
}
```

#### Create a Channel

Request:

```http
POST /api/v3/openmeter/notification/channels
Content-Type: application/json
```

```json
{
  "type": "webhook",
  "name": "Customer webhook",
  "config": {
    "url": "https://example.com/openmeter-events",
    "signing_secret": "replace-me"
  },
  "disabled": false,
  "event_type_filter": [
    "v1.billing.invoice.created",
    "v1.entitlement.balance_threshold.triggered"
  ],
  "metadata": {"environment": "production"}
}
```

Response `201 Created` contains the desired Channel immediately; Provider
provisioning continues asynchronously:

```json
{
  "id": "01J2KN9H6RX8Y5W7D4N3C2B1ZE",
  "type": "webhook",
  "name": "Customer webhook",
  "config": {
    "url": "https://example.com/openmeter-events"
  },
  "disabled": false,
  "event_type_filter": [
    "v1.billing.invoice.created",
    "v1.entitlement.balance_threshold.triggered"
  ],
  "metadata": {"environment": "production"},
  "annotations": {},
  "status": {
    "state": "pending",
    "desired_generation": 1,
    "observed_generation": 0,
    "last_reconciled_at": null,
    "next_reconcile_at": null,
    "error": null
  },
  "created_at": "2026-08-06T09:00:00Z",
  "updated_at": "2026-08-06T09:00:00Z",
  "deleted_at": null
}
```

The Provider type must be registered. Notification validates `config` through
the Provider Registry and validates filter syntax before persistence. Fields
marked `writeOnly` in the Provider schema are stored but omitted from responses
and logs.

#### Get a Channel

Request has only the path parameter:

```http
GET /api/v3/openmeter/notification/channels/01J2KN9H6RX8Y5W7D4N3C2B1ZE
```

Response `200 OK`:

```json
{
  "id": "01J2KN9H6RX8Y5W7D4N3C2B1ZE",
  "type": "webhook",
  "name": "Customer webhook",
  "config": {
    "url": "https://example.com/openmeter-events"
  },
  "disabled": false,
  "event_type_filter": ["v1.billing.invoice.created"],
  "metadata": {"environment": "production"},
  "annotations": {},
  "status": {
    "state": "in_sync",
    "desired_generation": 1,
    "observed_generation": 1,
    "last_reconciled_at": "2026-08-06T09:00:02Z",
    "next_reconcile_at": null,
    "error": null
  },
  "created_at": "2026-08-06T09:00:00Z",
  "updated_at": "2026-08-06T09:00:00Z",
  "deleted_at": null
}
```

Point lookup also returns a soft-deleted Channel with its `deleted_at`; only an
ID that never existed returns `404 Not Found`.

#### Replace a Channel

`PUT` replaces all mutable desired state. `type` is immutable and must match the
stored Channel. Omitting `event_type_filter` sets it to `null` and therefore
accepts all Event types in the namespace; an explicit `[]` has the same meaning.

```http
PUT /api/v3/openmeter/notification/channels/01J2KN9H6RX8Y5W7D4N3C2B1ZE
Content-Type: application/json
```

```json
{
  "type": "webhook",
  "name": "Billing webhook",
  "config": {
    "url": "https://example.com/billing-events"
  },
  "disabled": false,
  "event_type_filter": ["v1.billing.invoice.created"],
  "metadata": {}
}
```

Response `200 OK` reflects the new desired generation before asynchronous
Provider convergence:

```json
{
  "id": "01J2KN9H6RX8Y5W7D4N3C2B1ZE",
  "type": "webhook",
  "name": "Billing webhook",
  "config": {
    "url": "https://example.com/billing-events"
  },
  "disabled": false,
  "event_type_filter": ["v1.billing.invoice.created"],
  "metadata": {},
  "annotations": {},
  "status": {
    "state": "pending",
    "desired_generation": 2,
    "observed_generation": 1,
    "last_reconciled_at": "2026-08-06T09:00:02Z",
    "next_reconcile_at": null,
    "error": null
  },
  "created_at": "2026-08-06T09:00:00Z",
  "updated_at": "2026-08-06T11:00:00Z",
  "deleted_at": null
}
```

Omitted write-only configuration fields retain their stored values before
schema and custom validation; explicit `null` clears one only when the schema
allows it. Every other omitted mutable field is cleared or reset. Updating a
soft-deleted Channel returns `410 Gone`.

#### Delete a Channel

Request has no body:

```http
DELETE /api/v3/openmeter/notification/channels/01J2KN9H6RX8Y5W7D4N3C2B1ZE
```

Deleting an active or already-deleting Channel returns `202 Accepted`:

```json
{
  "id": "01J2KN9H6RX8Y5W7D4N3C2B1ZE",
  "type": "webhook",
  "name": "Billing webhook",
  "config": {
    "url": "https://example.com/billing-events"
  },
  "disabled": false,
  "event_type_filter": ["v1.billing.invoice.created"],
  "metadata": {},
  "annotations": {},
  "status": {
    "state": "deleting",
    "desired_generation": 3,
    "observed_generation": 2,
    "last_reconciled_at": "2026-08-06T11:00:02Z",
    "next_reconcile_at": null,
    "error": null
  },
  "created_at": "2026-08-06T09:00:00Z",
  "updated_at": "2026-08-06T12:00:00Z",
  "deleted_at": null
}
```

After Provider deletion is confirmed, the same request returns `200 OK` with
the retained Channel:

```json
{
  "id": "01J2KN9H6RX8Y5W7D4N3C2B1ZE",
  "type": "webhook",
  "name": "Billing webhook",
  "config": {
    "url": "https://example.com/billing-events"
  },
  "disabled": false,
  "event_type_filter": ["v1.billing.invoice.created"],
  "metadata": {},
  "annotations": {},
  "status": {
    "state": "in_sync",
    "desired_generation": 3,
    "observed_generation": 3,
    "last_reconciled_at": "2026-08-06T12:00:03Z",
    "next_reconcile_at": null,
    "error": null
  },
  "created_at": "2026-08-06T09:00:00Z",
  "updated_at": "2026-08-06T12:00:03Z",
  "deleted_at": "2026-08-06T12:00:03Z"
}
```

Deletion is always soft. Repeating DELETE is idempotent and retriggers terminal
deletion reconciliation. The Channel remains excluded from routing and resend
while deleting or deleted. An unknown ID returns `404 Not Found`.

Channel states are `pending`, `in_sync`, `out_of_sync`, `failed`, and
`deleting`. A desired mutation increments `desired_generation`; only Provider
confirmation of that exact generation advances `observed_generation` and sets
`in_sync`. Errors are bounded, sanitized, and Provider-neutral.

### V1 compatibility

V1 wire shapes remain available through an adapter:

- V1 Rule writes initially retain required `channels`; selected Channels are
  additively subscribed to the Rule's Event type.
- Omitting a Channel or disabling/deleting a Rule never narrows a filter. Only
  the V3 Channel API removes Event types.
- V1 Rule reads derive Channels whose filters match the Rule type or accept all.
- Adding one Rule type to a Channel routes all Events of that type, including
  system Events and Events from other Rules; this is an intentional semantic
  change.
- V1 Channel writes preserve the hidden Event-type filter.
- Legacy V1 Events retain their Rule relation. Rule-free V3 Events are visible
  only through V3 because V1 requires a Rule field.
- V1 asynchronous Channel mutation and Rule-test behavior remain unchanged.

## 5. Event types and Event Registry

### Identity and definitions

An Event type is a positive integer version plus an unversioned name:

```text
<resource>.<operation>
<subsystem>.<resource>.<operation>

EventType{Name:"billing.invoice.created", Version:1}
-> v1.billing.invoice.created
```

Segments are lowercase snake_case. The canonical versioned string crosses API,
Kafka, persistence, and Provider boundaries. Versions have no compatibility
guarantee; migration belongs to the domain owner.

```go
type EventType struct {
    Name    string
    Version int
}

func (t EventType) String() string {
    return fmt.Sprintf("v%d.%s", t.Version, t.Name)
}

type EventTypeDefinition struct {
    EventType         EventType
    PayloadJSONSchema json.RawMessage
    Rule              *RuleConfigDefinition
    DeprecatedBy      *EventType
}

type RuleConfigDefinition struct {
    JSONSchema json.RawMessage
    Validator  RuleConfigValidatorFunc `json:"-"`
}
```

Fields are public and constructors are unnecessary. Payload schema is required;
`Rule == nil` means Rules cannot produce that type. `DeprecatedBy` is advisory
and names the immediate replacement. Deprecated definitions remain usable and
registered; conversion is never automatic. `Deprecated()` is derived from
`DeprecatedBy != nil`.

`EventTypeDefinition` implements `models.Validator`,
`models.CustomValidator`, and `models.Equaler`. Definitions remain simple data:
the Registry owns package-private, concurrency-safe compiled payload and Rule
schema caches keyed by canonical Event type. Registration deep-copies mutable
schema and pointer fields.

### Generated immutable contracts

Domain owners define payload and Rule configuration once in TypeSpec. Normal
code generation emits into a models-only package, separate from HTTP API code:

- root-module Go types;
- canonical JSON Schemas;
- Event type/version metadata;
- an append-only manifest and schema fingerprints.

CI rejects schema changes or removal for an existing canonical type. A changed
contract requires a new version; different versions need not be compatible.
Every released schema must also pass deterministic test-payload generation and
runtime validation in CI.

PostgreSQL stores one immutable contract-ledger record per canonical Event
type—not per Event or Rule. Startup compares the sealed Registry with the
ledger: new types are inserted, drift blocks readiness, and ledger-only types
are tolerated for rolling deployment. The ledger is only a drift guard; it is
not the runtime Registry.

### Registry service

```go
type PayloadValidatorFunc func(
    ctx context.Context,
    namespace string,
    payload json.RawMessage,
) error

type RuleConfigValidatorFunc func(
    ctx context.Context,
    namespace string,
    configuration json.RawMessage,
) error

type EventRegistryService interface {
    RegisterEventType(context.Context, EventTypeDefinition) error
    Seal() error
    ListEventTypes(context.Context, ListEventTypesInput) (ListEventTypesResult, error)
    PayloadValidator(EventType) (PayloadValidatorFunc, error)
    RuleConfigSchemaValidator(EventType) (RuleConfigValidatorFunc, error)
    RuleConfigValidator(EventType) (RuleConfigValidatorFunc, error)
}
```

Domains register definitions during dependency injection; duplicate identities,
invalid schemas, and invalid `DeprecatedBy` graphs fail sealing before serving.
Registration after sealing fails. Validator functions close over immutable
compiled schemas. Payload validation currently ignores namespace; Rule
validation runs schema validation followed by the optional namespace-aware
domain validator. `RuleConfigSchemaValidator` provides schema-only validation
for historical Rule snapshots, without checking current domain state.

Registry listing is deterministic and cursor-paginated. Service filters accept
resolved Event-type identities, with any future HTTP pattern resolution performed
before the service call. Released definitions are append-only; Event-type
retirement remains deferred.

## 6. Service, persistence, and recovery

### Boundaries and transactions

| Service | Responsibility |
| --- | --- |
| Event Service | Validate, deduplicate, persist Event aggregate, select destinations, publish wakeup |
| Rule Service | Validate opaque configuration, manage revisions, query applicable Rules |
| Channel Service | Desired destination state and resolved Event-type filters |
| Delivery Service | Provider-neutral transitions, resend, retry, and attempt history |
| Registry Service | Event definitions and validators |

HTTP adapters translate and authorize; they do not call Providers. Persistence
adapters store state but do not decide lifecycle transitions.

| Operation | Atomic database change |
| --- | --- |
| Create Event | Event, annotations, Rule snapshot, dedup aliases, and full delivery set |
| Change Channel | Desired state, resolved Provider projection, and generation |
| Resend | Selected status reset and dispatch generation increment |

Kafka publication follows commit. Failure does not roll back the mutation; the
poller recovers it. A successful or deduplicated `CreateEvent` republishes the
same dispatch wakeup, closing the common commit-then-publication retry gap.
`CreateEvent` returns the Event itself in both cases, without a result wrapper
or public `created` flag.

All trigger sources enter the same Reconciler. Each bounded operation uses a
new transaction and transaction-scoped `lockr` advisory locks, ordered by
canonical `namespace + id`, for the related Channel, Event, and delivery
statuses. Locks remain across bounded Provider I/O and release with the
transaction. Provider idempotency and conditional generation/state updates are
still required after ambiguous calls or transaction rollback. A lease/claim
model is only a future optimization if connection pressure proves material.

### Event deduplication

Producers provide structured identities, never hashes:

```go
type EventDeduplicationSourceType string

type EventDeduplicationKey struct {
    SourceType EventDeduplicationSourceType
    SourceID   string
    InputID    string
    OutputKey  string
}

const (
    EventDeduplicationSourceTypeRule   EventDeduplicationSourceType = "rule"
    EventDeduplicationSourceTypeSystem EventDeduplicationSourceType = "system"
)
```

Examples:

```go
ruleKey := EventDeduplicationKey{
    SourceType: "rule", SourceID: rule.ID,
    InputID: domainInputID, OutputKey: outputKey,
}

systemKey := EventDeduplicationKey{
    SourceType: "system", SourceID: "billing",
    InputID: sourceFactID, OutputKey: outputKey,
}
```

Notification validates and length-prefix encodes the tuple and owns current and
legacy hash algorithms:

```text
event:v1:<sha256-of-canonical-tuple>

key K + content A -> create Event E
key K + content A -> return Event E and attach missing aliases
key K + content B -> event_identity_conflict
```

JSON object serialization does not affect identity:

```text
{"invoice_id":"01J...","status":"draft"}
{"status":"draft", "invoice_id":"01J..."}  -> equal
```

Content equality uses JSON/`jsonb` semantics, not byte equality. Scope is
`(namespace, event_type, deduplication_hash)`, enforced by a unique index on a
child alias table with a normal `event_id` foreign key and cascade delete. The
repository copies and validates namespace and Event type because Ent does not
support the required composite foreign key. Hashes remain internal and are not
exposed by V3 HTTP.

Every successful create or deduplicated result republishes the same wakeup:

```text
create E -> Kafka publication fails
retry    -> deduplication returns E -> republish send(E)
```

### Retention

Event retention is a deployment setting, initially 90 days from
`Event.created_at`, with no namespace API. An expired Event is deleted only when
all delivery statuses are terminal and no work remains; non-terminal Events
survive the deadline.

Cleanup hard-deletes the complete aggregate in bounded idempotent batches:
Event, statuses, attempts, ProviderData, Rule snapshot, and dedup aliases. No
tombstone remains, so deduplication is guaranteed only inside the retention
window. Provider retention is independent. PostgreSQL autovacuum handles normal
tuple reclamation; routine cleanup does not run `VACUUM FULL`.

## 7. Provider interface

### Provider Registry and Channel configuration

The Provider Registry is keyed by immutable Channel type. Each definition owns
the implementation, routing mode, configuration JSON Schema, and optional
custom validator:

```go
type ProviderRoutingMode string

const (
    ProviderRoutingModeExplicit  ProviderRoutingMode = "explicit"
    ProviderRoutingModeEventType ProviderRoutingMode = "event_type"
)

type ProviderDefinition struct {
    Type                    ProviderType
    RoutingMode             ProviderRoutingMode
    Provider                Provider
    ChannelConfigJSONSchema json.RawMessage
    ChannelConfigValidator  ChannelConfigValidatorFunc
}

type ChannelConfigValidatorFunc func(
    ctx context.Context,
    namespace string,
    config json.RawMessage,
) error

type ProviderRegistry interface {
    RegisterProvider(context.Context, ProviderDefinition) error
    Seal() error
    Provider(ProviderType) (Provider, error)
    ChannelConfigValidator(ProviderType) (ChannelConfigValidatorFunc, error)
}
```

Channel configuration contains only Provider-specific information. Notification
stores it as one JSONB object and treats it as `json.RawMessage`. The custom
validator may express deterministic Provider-specific or cross-field rules but
must not access domain resources or call the external Provider. The original
`context.Context` and `namespace` parameters remain for now without widening
that responsibility. External validation and provisioning are asynchronous.
The initial design stores the complete configuration in one JSONB object and
has no separate secret store because Provider configurations normally contain
no secrets; `writeOnly` fields are still redacted as described by the API.

```text
create or update -> validate provider configuration -> persist desired state
                 -> reconcile asynchronously -> expose failure in Channel status
```

Provider configuration versioning is deferred. Until then, Provider type is the
compatibility boundary: new fields are optional/defaultable, implementations
tolerate unknown fields, existing meanings remain compatible, and a breaking
contract requires a new Provider/Channel type. Create/Update is the generic
schema-validation boundary. Dispatch and reconciliation pass unchanged stored
configuration without revalidating it against the worker's local schema; the
Provider may return `provider_configuration_invalid` at runtime.

```text
new replica stores an optional Provider field
older worker reads the Channel and ignores that field
-> existing reconciliation and delivery remain valid
```

Definitions are registered during dependency injection and the Registry is
sealed before serving. Implementations are long-lived, concurrent, and honor
caller deadlines. Unknown persisted Provider types are treated as rolling
replica capability mismatch: the worker leaves state unchanged, acknowledges
the wakeup, and emits telemetry so a compatible replica or poller can act.

Provider definitions are internal and have no V3 discovery endpoint. Generic
Provider lifecycle excludes router registration, callbacks, health, `Start`,
and `Close`; application composition owns those concerns.

### Channel convergence

```go
// Channel-related subset; namespace and Event operations are omitted here.
type Provider[C ChannelConfig, U ChannelConfigUpdate] interface {
    GetChannel(context.Context, GetChannelInput) (*GetChannelResult, error)
    CreateChannel(context.Context, CreateChannelInput[C]) (*CreateChannelResult, error)
    UpdateChannel(context.Context, UpdateChannelInput[U]) (*UpdateChannelResult, error)
    DeleteChannel(context.Context, DeleteChannelInput) error
}

type CreateChannelInput[C ChannelConfig] struct {
    Namespace    string
    ChannelID    string
    Name         string
    Config       C
    Disabled     bool
    EventTypes   []EventType
    ProviderData ProviderData
    IdempotencyKey *string
}

type UpdateChannelInput[U ChannelConfigUpdate] struct {
    Namespace    string
    ChannelID    string
    Name         *string
    Config       U
    Disabled     *bool
    EventTypes   *[]EventType
    ProviderData ProviderData
}

type WebhookConfigUpdate struct {
    URL           *string
    CustomHeaders *map[string]string
    SigningSecret *string
}

type UpdateNamespaceInput struct {
    ID           string
    Name         *string
    Metadata     *models.Metadata
    ProviderData ProviderData
}

type ChannelOperationResult struct {
    State             ChannelOperationState
    ProviderData      ProviderData
    NextObservationAt *time.Time
}
```

Creation requires complete configuration. Namespace and Channel updates apply
only supplied fields, including individual configuration attributes. Nil pointers
preserve existing values; provided maps and slices replace the complete collection.
A pointer to nil/empty metadata or headers clears them; a pointer to nil/empty
Event types selects catch-all. Creation still treats nil/empty types as catch-all.
Names and URLs cannot be explicitly empty; supplied signing secrets must be valid
and nonempty. Empty updates verify existence without mutation. ProviderData is
operational context, not user-editable remote state.

```go
// Change only the URL; preserve the secret, headers, routing, and disabled state.
result, err := provider.UpdateChannel(ctx, UpdateChannelInput[WebhookConfigUpdate]{
    Namespace: namespaceID,
    ChannelID: channelID,
    Config: WebhookConfigUpdate{URL: new("https://example.com/webhooks")},
})
```

Notification supplies the stored resolved Event types and desired disabled
state. Full reconciliation explicitly supplies all managed fields; a partial update's `in_sync` confirms only the supplied changes. Results
contain replacement ProviderData and optional `NextObservationAt`. Delete requires
only identity and ProviderData and returns an error or success, treating absence
as success. Updates never implicitly create missing resources; the reconciler
may recover `provider_resource_not_found` by issuing a separate create operation.
These provider semantics do not introduce new HTTP PATCH endpoints.

Notification owns desired state and generations; the Provider owns actual
state. Results apply only when the loaded generation remains current. Providers
with native Event-type routing persist desired and nullable last-confirmed
observed projections. A Channel is dispatchable only when its current desired
generation is `in_sync`.

### ProviderData

```go
type ProviderData map[string]string
```

ProviderData is internal operational metadata on Channel, Event,
`EventDeliveryStatus`, and `EventDeliveryAttempt`. Keys use the Provider-type
prefix, for example `svix.message_id`; Notification replaces that Provider's
complete prefix subset while preserving other Providers' keys. It validates
ownership and size but does not interpret values. ProviderData is not
user-editable and should not contain secrets.

Invalid shared Event-level ProviderData invalidates the whole Provider result;
invalid destination-level data invalidates only that destination. ProviderData
has no JSON Schema; its versioning, when needed, belongs to prefixed Provider
keys.

### Event dispatch, resend, and observation

`SendEvent` receives one immutable Event and the exact persisted
destinations for one Provider. Each destination contains only `ChannelID` and
`ChannelProviderData`. The list defines expected tracking and result
cardinality, not necessarily explicit targeting: an `event_type` Provider such
as Svix may fan out once, while an `explicit` Provider targets destinations
itself.

```text
newer replica persists v2.billing.invoice.created
older worker knows the Provider but not that Event type
-> SendEvent forwards the persisted Event unchanged
```

```go
type SendEventInput struct {
    Event        Event
    Destinations []EventDestination
}

type EventDestination struct {
    ChannelID           string
    ChannelProviderData ProviderData
}

type SendEventResult struct {
    EventProviderData ProviderData
    Destinations      []SendEventDestinationResult
}

type SendEventDestinationResult struct {
    ChannelID                       string
    Error                           *ProviderError
    EventDeliveryStatusProviderData ProviderData
    NextObservationAt               *time.Time
}

type ObserveEventDestination struct {
    ChannelID                       string
    ChannelProviderData             ProviderData
    EventDeliveryStatusProviderData ProviderData
    DispatchGeneration              uint64
}

type ResendEventInput struct {
    Event        Event
    Destinations []ObserveEventDestination
}

type ResendEventResult struct {
    EventProviderData ProviderData
    Destinations      []ResendEventDestinationResult
}

type ResendEventDestinationResult = SendEventDestinationResult

type ObserveEventInput struct {
    Event        Event
    Destinations []ObserveEventDestination
}

type ObserveEventResult struct {
    EventProviderData ProviderData
    Destinations      []ObserveEventDestinationResult
}

type ObserveEventDestinationResult struct {
    ChannelID                       string
    Error                           *ProviderError
    State                           EventDeliveryStatusState
    EventDeliveryStatusProviderData ProviderData
    Attempts                        []EventDeliveryAttempt
    NextObservationAt               *time.Time
}

type ProviderError struct {
    Kind       ProviderErrorKind
    Code       ProviderErrorCode
    RetryAfter *time.Duration
    Err        error
}

const (
    ProviderErrorKindRetryable     ProviderErrorKind = "retryable"
    ProviderErrorKindTerminal      ProviderErrorKind = "terminal"
    ProviderErrorKindConfiguration ProviderErrorKind = "configuration"
)
```

The result contains every destination exactly once. Nil destination `Error`
means asynchronous acceptance, not delivery success. Providers return partial
outcomes through destination errors; a method-level error means no result is
applied. Notification normalizes retryable, terminal, and configuration errors
to a closed provider-neutral code catalog and sanitized public messages. Raw
causes remain internal. Enum values and codes are lowercase snake_case.

For native routing, dispatch is fenced while unsynchronized Channel state could
add, omit, disable, misconfigure, or fail to delete a matching destination.
Explicit Providers target only synchronized destinations. Fence time consumes
the current dispatch deadline.

Each `(event_id, channel_id)` has one `EventDeliveryStatus` containing all
Provider attempts in JSON and a `DispatchGeneration`. Generation 1 is initial
dispatch; explicit resend increments it and resets the status to `resending`.
Automatic retries and Provider attempts do not increment it. Destination
idempotency derives from Event ID, Channel ID, and generation. `ResendEvent`
uses the same partial-result contract as dispatch and operates on the same Event.

```go
type EventDeliveryStatus struct {
    EventID            string
    ChannelID          string
    State              EventDeliveryStatusState
    DispatchGeneration uint64
    DispatchStartedAt  time.Time
    NextReconcileAt    *time.Time
    ProviderData       ProviderData
    Attempts           []EventDeliveryAttempt
}

type EventDeliveryAttempt struct {
    ProviderData ProviderData
    Response     json.RawMessage
    // Provider-neutral attempt state and timestamp fields.
}
```

The provider-neutral lifecycle remains:

```text
pending --accepted--> sending --> success
   |                    |
   +------failure-------+-----> failed

success | failed --explicit resend--> resending --accepted--> sending
```

Retryable submission errors retain `pending`/`resending`; retryable observation
errors retain `sending`. Accepted-but-not-found remains `sending` and retries
observation until timeout; it never automatically dispatches again. Provider
callbacks only wake reconciliation and never apply state directly. Results for
an older generation or a terminal current generation are ignored.

`EventDeliveryAttempt.Response` is optional provider-owned `json.RawMessage`.
Notification validates JSON and enforces a size limit but does not parse it. An
oversized or invalid response is omitted and reported without discarding the
observation; any `response_truncated` marker belongs inside the Provider-owned
object.

One deployment-level `delivery_timeout`, with optional per-Provider override,
covers the entire generation: Channel synchronization, Provider acceptance, and
delivery observation. Expiry sets `failed`/`delivery_timeout`. Late Provider
success cannot reopen the generation and may still represent a real external
delivery, so the configured timeout must exceed the Provider's maximum delivery
window. Timeout is a local observation boundary; V3 has no `CancelEvent` method.

```yaml
notification:
  delivery_timeout: 24h
  providers:
    svix:
      delivery_timeout: 48h
```

```text
generation 1: sending -> delivery_timeout -> failed
late success callback -> reconciliation no-op
explicit resend -> generation 2
```

### Callbacks and Svix

Provider-specific HTTP adapters are registered during dependency injection and
receive only a narrow `ReconciliationTrigger`. They authenticate and parse the
callback, publish targets such as Channel or `(Event, Channel)` delivery status
to Kafka, and return `503` when publication fails so capable Providers retry.
Duplicate, missing, or out-of-order callbacks are harmless; polling recovers
missed callbacks.

```go
type ReconciliationTrigger interface {
    TriggerReconciliation(context.Context, TriggerReconciliationInput) error
}

type TriggerReconciliationInput struct {
    ProviderType ProviderType
    Reason       ReconciliationReason
    Targets      []ReconciliationTarget
}

type ReconciliationTarget struct {
    Kind      ReconciliationTargetKind
    Namespace string
    ChannelID string
    EventID   string
}
```

Svix projection changes as follows:

| OpenMeter | Current Svix | V3 Svix |
| --- | --- | --- |
| Channel | Endpoint | Endpoint |
| Rule assigned to Channel | Rule ID in Endpoint `Channels` | No Provider representation |
| Channel Event-type filter | Indirect Rule IDs | Concrete types in Endpoint `FilterTypes`, or no filter for catch-all |
| Event | Message filtered by Rule ID | Message with canonical Event type |

The Svix adapter synchronizes Endpoint `FilterTypes`, submits one message using
the Notification Event ID, and maps Endpoint attempts back to persisted
Event–Channel statuses. This removes the ten-Rule limit. Svix callbacks trigger
targeted reads; callback payloads are never authoritative delivery state.

## 8. Backward-compatible implementation order

Each increment must be independently deployable and keep V1 serving throughout.
Schema changes follow expand, backfill, dual-write/read, cutover, and cleanup.

### 1. Contract and persistence foundations

- Generate Event payload/Rule types and JSON Schemas from TypeSpec into the
  models-only package.
- Add the process-local Event Registry, immutable contract ledger, and CI drift
  checks without changing Event production.
- Expand Event persistence for canonical type, raw JSON payload, optional Rule
  snapshot, annotations, and dedup aliases; retain legacy fields and reads.
- Add uniqueness constraints and service-level deduplication while existing
  producers continue to work.

**Delivery:** safer contracts and deduplication with no routing change.

### 2. Generic Event core and system Events

- Add the internal generic `CreateEvent` service boundary and adapt current
  Rule-based producers to it.
- Permit Rule-free persisted Events and introduce system producers one domain
  at a time, with stable keys and dead-letter handling.
- Add V3 Event and Event-type read APIs; keep V1 Events on their legacy
  representation. Event-type test sending waits for the routing cutover.

**Delivery:** system Events and payload-agnostic persistence without changing
how existing Rule Events reach Channels.

### 3. Channel filter projection

- Add optional Channel filters, provider configuration JSONB, desired/observed
  generations, status, and ProviderData without switching routing.
- Backfill each Channel with the union of attached Rules' Event types, including
  disabled Rules. Channels with no Rules must remain inactive during migration:
  backfill them as disabled, not as enabled Channels with an empty catch-all filter.
- Persist the supplied concrete types. Dual-read and compare old Rule
  assignments with new filters while old routing remains authoritative.
- Make V1 Rule writes additively update filters and V1 Channel writes preserve
  them. Keep V3 Channel mutation internal until routing uses these filters.

**Delivery:** independent Channel subscriptions are stored and observable, but
legacy routing can still be restored.

### 4. Provider foundation and shadow convergence

- Introduce the Provider Registry and adapt Svix behind create/update/delete
  convergence and Event delivery methods without changing remote routing.
- Persist and compare desired Event-type projections while Svix Rule-ID routing
  remains authoritative. Exercise idempotency, partial outcomes, generations,
  normalized errors, and recovery polling behind the existing behavior.
- Add bounded comparison and repair tooling required by the later cutover.

**Delivery:** establishes and verifies the Provider boundary without changing
customer-visible routing.

### 5. Event-type routing and Svix cutover

- Compute Channel-filter and legacy Rule-based destination sets in parallel and
  investigate differences not explained by the intentional V3 semantics.
- Prove whether Svix supports mixed legacy/new Endpoint routing without omission
  or duplication. If it does not, use a Provider-wide cutover cohort; never
  assume that a per-Channel cutover is safe.
- For each safe cohort, fence new submission, drain or fence legacy messages,
  replace Rule-ID Endpoint channels with concrete `FilterTypes`, read back the
  projection, enable canonical Event-type dispatch, and release pending work.
- Switch Event creation to atomically persist delivery statuses from Channel
  filters. The old and new paths must never submit the same Event–Channel pair.
- After cutover, stop writing Rule–Channel relations but keep V1 reads/writes
  through the compatibility adapter for the rollback window.
- Release V3 Channel mutation and Event-type test sending only after their
  routing behavior is active.

**Delivery:** removes the Svix ten-Rule limit and decouples Rules from Channels
while V1 wire compatibility remains available.

### 6. Provider-neutral delivery and event-driven reconciliation

- Publish Kafka wakeups after Event, Channel, resend, and callback operations.
- Move one resource class at a time from the old poller to the common
  Reconciler. Keep the recovery poller active before and after every cutover.
- Enable authenticated Svix callbacks only as a latency improvement.

**Delivery:** low-latency, recoverable delivery without a big-bang worker
replacement.

### 7. Domain Rule workers

- Move evaluation from Notification into domain-owned workers one Event type at
  a time.
- Preserve current Rule queries and payload behavior, then add Rule snapshots,
  stable deduplication identities, receipts, and domain lifecycle hooks.
- Remove Notification-owned payload unions and evaluators only after every type
  has migrated and comparison telemetry is clean.

**Delivery:** domain ownership moves incrementally without disabling existing
Rules.

### 8. V3 completion and cleanup

- Release remaining V3 Rule APIs and V1 compatibility behavior.
- Enable 90-day terminal Event cleanup in bounded batches after delivery and
  resend semantics are stable.
- Remove legacy columns, relations, poller paths, and Svix Rule-ID projection
  only after the rollback window and production verification.

**Delivery:** completes V3 while destructive cleanup remains the final step.

### Rollout invariants

- A committed system Event is never lost because no Rule or Channel exists.
- One Event is never delivered twice to the same Channel by old and new paths.
- Event creation commits either the complete matching delivery set or nothing.
- Historical Events remain readable and resendable from persisted state.
- Rule and Channel changes never reinterpret historical Event content or
  routing.
- Schema drift for an existing Event type prevents readiness.
- Kafka or callback loss changes latency, not correctness.
- Every non-terminal projection and delivery remains discoverable by polling.
- `in_sync` always refers to the exact Provider-observed desired generation.
- Stable producer identities make dynamic and system Event retries safe.

## 9. Implementation guidance, not architecture

The implementer must choose and test operational values for batch sizes,
timeouts, retry/backoff, ProviderData and response limits, callback
authentication, cleanup scheduling, and alert thresholds. These choices must
not weaken the rollout invariants above. They should be documented with the
implementation rather than expanded into this proposal unless testing reveals
a product or architecture consequence.

### Open question: delivery-attempt storage

Revisit at the end of implementation whether attempts should remain a JSON
collection on `EventDeliveryStatus` or move to a separate child table. Keep the
current JSON representation for now; most providers are expected to produce
only one or a few attempts per delivery. Typical response sizes are not yet known.

The motivation is reducing reconciliation reads and writes, not adding attempt
queries or pagination. Evaluate history size, update frequency, database write
volume, and vacuum overhead under representative workloads. Also consider
avoiding unnecessary history reads and writes when attempts have not changed.
A separate table would reduce repeated history writes only if we persist new or
changed attempts individually; that requires stable attempt identities across
provider observations. Preserve one delivery status per Event–Channel pair and
opaque provider responses either way.

## 10. V4 compatibility backports and migration checklist

V4 is the implementation intended to serve the HTTP V1, V3, and V4 APIs.
Finish the V4 service/adapter layer first and collect compatibility requirements
here as they become clear. Implement the backports in a separate effort before
merging V4. Development order is not deployment order: compatible V1 readers,
writers, and workers must be deployed before migrated data or V4 writes reach
them. The rollout stages above still govern activation and cleanup.

This is a pending checklist, not a claim that compatibility is implemented.
Development temporarily uses separate V4 tables for Channels, Rules, Events,
Event deduplication hashes, and delivery statuses. The existing schema, including
required Rule references, enums, configuration codecs, and attempt types, remains
unchanged. V4 adapters use only V4 tables; there is no fallback, copying, or dual
write between implementations. Delivery-status persistence uses the same isolated
V4 schema and caller-owned transactions as the other adapters.

This isolation is temporary. **Do not merge this change set until schema
consolidation and V1 support are implemented and tested.** The changes below target
the eventual shared schema, not an immediate alteration of legacy storage.

### Shared schema and API compatibility

- [ ] Consolidate temporary V4 storage with the existing Channel, Rule, Event,
  and delivery-status tables after implementing compatible V1 readers/writers.
  Generate the shared-schema migration, including the dedicated deduplication
  table; preserve IDs, namespaces, timestamps, alias ownership, and delivery
  relationships/history. Resolve any identity collisions explicitly. Remove
  temporary tables only after the consolidated data and consumers are verified.
- [ ] Define explicit mappings between legacy and canonical versioned Event
  types. Backport storage readers, writers, filters, payload codecs, and worker
  dispatch before backfilling types. Do not guess versions in V4 mappers.
- [ ] Preserve V1 HTTP response shapes, errors, filters, and webhook payloads
  while adapting them to the shared model. Define API-version visibility for
  Event types that legacy response models cannot represent.
- [ ] Keep compatibility code marked with migration TODOs. Remove legacy Go
  type casts, config envelopes, columns, and edges only after their consumers
  migrate and the rollback window closes.

### Channels and provider routing

- [ ] Backfill Channel Event-type filters from associated Rules, including
  disabled Rules. Preserve disabled/deleted state; Channels without Rules must
  not become enabled catch-all subscriptions accidentally.
- [ ] Backport V1 Channel writes to preserve the new filters and provider data.
  Maintain full stored configuration when applying partial updates, including
  secrets, headers, and explicit empty/false values.
- [ ] Backport V1 Rule-to-Channel compatibility: Rule writes add their Event
  type to selected Channel filters; removing a Rule association does not remove
  that type. Rule reads derive Channels from matching or catch-all filters once
  the routing transition is active.
- [ ] Preserve Channel soft deletion and retrieval of deleted Channels by ID.
- [ ] Backfill existing provider identifiers without recreating applications,
  endpoints, or secrets. Migrate Svix Endpoint routing from Rule-ID channels to
  Event-type filters using the coordinated cutover described above. Existing
  endpoint state must be read back and verified before enabling the new route.

### Rules and evaluation

- [ ] Backfill canonical Rule types and domain-owned JSON configurations while
  retaining codecs needed by V1 API callers and existing evaluators.
- [ ] Initialize revisions and make every V1 Rule update increment the revision
  atomically. Backport empty-update validation and service checks of the returned
  revision; deletion must preserve revision and stored configuration.
- [ ] Adapt Rule workers to the shared configuration representation and generic
  Event creation boundary. Preserve existing evaluation and filtering behavior
  during the transition; domain workers remain responsible for evaluation.

### Events and deduplication

- [ ] Relax Event storage to canonical string types, opaque JSON payloads,
  optional Rule snapshots, and provider data. Make the legacy Rule foreign key
  optional and remove mandatory Rule-edge loading from compatible V1 consumers.
  Rule-free Events must remain readable and processable.
- [ ] Preserve historical payload meaning and timestamps. Populate historical
  Rule snapshots only when the original evaluated configuration is recoverable;
  otherwise leave them absent rather than copying the current Rule.
- [ ] Move legacy delivery-status creation from the adapter into the service's
  Event-creation transaction. Preserve current routing until its cutover; the
  service supplies explicit Channel IDs to the delivery-status adapter.
- [ ] Add a dedicated deduplication table with `namespace`, `event_type`, `hash`,
  and an ordinary `event_id` foreign key. Enforce uniqueness on
  `(namespace, event_type, hash)`, index `event_id`, and cascade alias deletion
  when an Event is hard-deleted. The adapter derives scope from the stored Event
  because the foreign key does not enforce namespace/type consistency.
- [ ] Backfill both currently supported algorithm hashes from Event annotations
  into separate rows belonging to the same Event. Preserve existing hash values;
  do not replace the older hash with the newer one or silently discard collisions.
- [ ] Audit existing cross-Event hash ownership conflicts and resolve them
  explicitly before completing the backfill. Do not merge Events automatically.
- [ ] Backport all V1 producers and deduplication lookups to the alias table.
  Coordinate any temporary annotation fallback/dual writes so old writers cannot
  create Events without aliases unnoticed. Supply both algorithm hashes during
  transition wherever they can be computed; disjoint hashes alone cannot prove
  that two inputs describe the same Event.
- [ ] Keep content comparison and deduplication decisions in the service. A
  single matching Event may acquire missing aliases; matches spanning different
  Events are an identity conflict. Concurrent ownership conflicts roll back the
  entire create transaction before the service retries lookup in a fresh one.
- [ ] Remove annotation-based deduplication reads/writes only after backfill and
  compatible-writer rollout are verified. Leave unrelated annotations intact.

### Delivery state and remaining service findings

- [ ] Inventory additional backports while implementing delivery-status and
  service operations: state mappings, provider data, stored attempt JSON,
  dispatch generation, resend validation, and transaction/locking boundaries.
  Confirm exact backfill rules against those implementations before migration.
- [ ] Preserve one delivery-status record per Event–Channel pair and existing
  attempt history. Resend keeps the Event and advances the selected statuses'
  dispatch generation; active destinations reject the entire resend request.
- [ ] Ensure legacy workers can handle migrated state before enabling new
  writers. Coordinate worker ownership so old and new paths cannot send the same
  work independently; reconciliation changes remain a separately reviewed slice.

### Verification and merge gate

- [ ] Test migrations with legacy rows, both hash algorithms, duplicate aliases,
  missing Rules, deleted Channels, and in-flight deliveries. Prove backfill is
  repeatable and does not rewrite historical Event content.
- [ ] Test V1 create/update/read/resend behavior against the shared schema, plus
  V4 reads of migrated records and V1 handling of records the new writers create.
- [ ] Test concurrent deduplication, rollback of Event/alias/status writes,
  namespace/version isolation, and alias cleanup on Event deletion.
- [ ] Complete and merge the compatibility backports before merging V4; verify
  the deployment/backfill sequence before activation. Finalize this checklist
  after service/adapter implementation and retain rollback-compatible storage
  until the cutover is verified.
