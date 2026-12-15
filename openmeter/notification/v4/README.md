# Notification v4

Package `v4` holds the Notification vNext model. It is built next to the
existing [Notifications](../README.md) domain, which keeps serving V1. This
README covers Event types, the Event Registry, resource models, services, and
shared-schema persistence. Providers
are documented in [Svix](provider/svix/README.md) and [no-op](provider/noop/README.md).

Producing domains import `v4` for `EventType`, so `v4` must not import
Notification or any domain package; doing so would create an import cycle.

## Event types

An Event type is an unversioned name plus a positive version. Its canonical
string, `v<version>.<name>` such as `v1.billing.invoice.created`, is the
identity that crosses API, Kafka, persistence, and Provider boundaries.

- Names have at least two lowercase snake_case segments:
  `<resource>.<operation>` or `<subsystem>.<resource>.<operation>`. The same
  rule is enforced by the `@eventType` decorator at TypeSpec compile time; keep
  the two in sync.
- `ParseEventType` accepts only the canonical form: no sign or leading zeros in
  the version. Each type therefore has exactly one string, and parsing and
  `String` round-trip.
- Versions carry no compatibility guarantee. A released contract never changes;
  a changed contract is a new version next to the old one. Different versions
  are different types, and nothing converts Events or Rules between them.
- `EventType.Compare` orders by numeric version, then name. Sorting canonical
  strings would put `v10` before `v2`.

## Contracts belong to the producing domain

The domain that produces an Event type owns its payload and, for Rule-produced
types, its Rule configuration. Contracts are defined in TypeSpec next to the
domain's other v3 API models; see
[Notification Event contracts](../../../api/spec/README.md#notification-event-contracts).
Notification validates payloads against the contract but never interprets
them.

The Go types of a contract are generated into `api/v3/models`, because the v3
Event API references them. Producers build payloads from those types. The
[`definitions`](definitions) package is generated too: for each contract it
exposes the Event type as `<Stem>V<n>EventType`, the embedded draft 2020-12
schemas as `<Stem>V<n>PayloadJSONSchema` and, for Rule-produced types,
`<Stem>V<n>RuleConfigJSONSchema`, and the complete `<Stem>V<n>Definition`. A
schema's `$id` is `<event type>.payload` or `<event type>.rule_config`.

`definitions.All()` returns every definition. It is generated, so it cannot
miss a contract; wiring must still pass it to the registry, which accepts any
list.

An `EventTypeDefinition` binds an Event type to its contracts:

- **Payload schema** is required.
- **Description** explains the type to API users and names the legacy type it
  replaces, if any. It comes from the payload's doc comment. It is not part of
  the contract: `Equal` and the fingerprint ignore it.
- **Rule** is nil when no Rule can produce the type, as for system Events.
  Otherwise it carries the Rule configuration schema.
- **DeprecatedBy** names the immediate replacement and is advisory. Deprecated
  types stay registered and usable; existing Events and Rules are never
  migrated. A type cannot replace itself, and following replacements must end
  at a type that is not deprecated.

The v3 API serves the registry at `/openmeter/notification/event-types`: the
list returns type, description and replacement, and getting one type also
returns its schemas.

`Validate` checks a definition on its own; references to other definitions are
checked by the registry. Callers with stricter needs, such as requiring a
Rule-capable type, add their own checks through `ValidateWith`.

Definitions are equal when their identity, schemas, Rule presence, and
replacement match. Schemas are compared in canonical form, so formatting and
object key order do not matter, but array order and number text do.

A released definition must not change in place; a changed contract is a new
Event type version. `definitions.Fingerprint` hashes what must stay fixed: the
Event type and its schemas in canonical form, but not `DeprecatedBy`, which is
set on released definitions. It also skips the schema annotations
(`description`, `title`, `$comment`, `examples`, `deprecated`), so fixing the
docs of a released contract does not count as a change. [`definitions.sum`](definitions/definitions.sum)
records the fingerprint of every definition and, in a separate column, its
replacement. The file is embedded, and `definitions.Verify` fails a test when
either no longer matches, so removing or changing a deprecation is caught too.
Only the author can tell whether a definition was released, so fixing an
unreleased one means rewriting the file with
`make update-notification-definitions-sum`, and the change shows up in review.
`make generate` deliberately does not rewrite it, so routine regeneration
cannot silently accept a changed contract.

A definition is pure contract data. Domain validation of Rule configurations
needs domain services, such as checking that referenced features exist, so it
is not part of the definition: the owning domain provides the validator and
wiring passes it to the registry.

## Event Registry

`NewEventRegistry` builds the registry once, from every definition the process
serves. Nothing can be registered later, so the registry is immutable and safe
for concurrent use. Construction fails, and with it dependency injection, when:

- a definition is invalid, or two share an Event type;
- a schema does not compile;
- a schema references another document. Compilation loads no external
  documents, so a contract cannot change through a remote or local file it
  points to. Built-in metaschemas still resolve, and draft 2020-12 applies when
  a schema declares no `$schema`;
- `DeprecatedBy` names an unregistered type, or replacements form a cycle;
- a Rule configuration validator is nil, names a type that is unregistered or
  that Rules cannot produce, or names a type that already has one.

The registry stores deep copies of the definitions and returns copies, so a
caller cannot change a contract after it has been validated.

### Validation

- **Payloads** are checked against the schema only. Event creation is the only
  payload validation boundary: dispatch trusts the persisted canonical type and
  raw payload, so an older worker can dispatch a type that only a newer replica
  knows. The namespace argument is unused for now.
- **Rule configurations** are checked against the schema first, then by the
  domain validator, so domain validators only see well-formed configurations.
  This is the check for creating and updating a Rule. Validator bindings are
  optional: a type without one gets the schema check only, so wiring must bind
  a validator wherever Rule creation needs domain checks.
- **Rule snapshots** on Events are checked against the schema only, through
  `RuleConfigSchemaValidator`. The domain already evaluated that
  configuration, and checking it against current domain state could reject a
  snapshot of a Rule that was valid when it ran.

Asking for either Rule validator of a type without `Rule` is an error.

Schema failures and Rule-less types return `models.GenericValidationError`.
Unregistered types return `models.GenericNotFoundError`. Domain validator
errors are returned unchanged, so the domain chooses their classification.

### Service integration

Inject the concrete `*EventRegistry` returned by `NewEventRegistry` into
`service.Config.EventRegistry`. The service depends on its narrow
`EventRegistryService` interface. Rule creation,
configuration updates, and enabling run the validator when the registry supplies
one; a successful lookup returning nil skips that callback. The concrete registry
still performs schema validation when no domain validator is bound. Lookup errors
continue to fail the operation. Event creation validates
the payload and any captured Rule configuration. Reads and resends do not
revalidate historical data against the running registry.

The service tests use the concrete registry, generated billing and entitlement
contracts, and PostgreSQL. Test doubles remain for fault injection and checks
that operations which do not need validation never look up validators.

Before activating the V4 service, application wiring must inject a registry built
from `definitions.All()` and any domain runtime Rule validators. Generated
definitions and their fingerprint checks are provided by `definitions`.

### Listing and patterns

`EventTypes` returns definitions in `EventType.Compare` order, optionally
filtered by an `EventTypePattern`. A pattern is either an exact canonical type
or ends in a `*` segment:

| Pattern | Matches |
|---|---|
| `v1.billing.invoice.created` | that type only |
| `v1.billing.*` | `v1.billing.invoice.created`, `v1.billing.invoice.updated`; not `v1.billingx.invoice.created` |
| `v1.*` | every version 1 type |

The version is always explicit, matching is case-sensitive, and the wildcard
matches at least one further segment. `*` alone, `v*`, and wildcards before the
last segment are rejected. A parsed pattern's `String` returns the same
canonical text, so a stored filter reads back unchanged. Parsing never consults
the registry, because a pattern may select types that only a newer release
registers. Channel filters and service list filters accept only resolved exact Event types.
Any HTTP pattern resolution must happen before calling the service.

## Limitations

- The registry is process-local. Each replica knows only the types built into
  its binary, so during a rolling deployment replicas can disagree about which
  types exist.
- `definitions.sum` catches an in-place change in CI, but whether the change
  is safe is decided in review. Nothing checks what a given database has
  already seen.
- Listing is not paginated; the list is small and held in memory.

## Channels

A Channel carries its namespace and identity, lifecycle timestamps, user metadata,
system annotations, and provider-owned data. Provider data is excluded from its
JSON representation. Configuration is specific to the Channel type.

`EventTypeFilter` contains exact canonical versioned Event types. Nil and empty
filters match nothing; wildcard patterns and unversioned names are rejected.
Validation does not consult the registry, so a resolved type can be retained even
when it is unknown to the current process. Different versions match separately.

`Channel.GetConfig()` returns an independent configuration snapshot.
`ToChannelConfig` recovers the concrete type without validating its contents;
a mismatched type is an error. Webhook snapshots clone header maps so mapping
cannot mutate stored configuration. Service updates remain partial. Providers
receive complete desired configuration and reconcile their remote settings,
avoiding unnecessary mutations when actual state already matches.

Webhook configuration updates preserve omitted attributes. Supplied headers
replace the whole map; a pointer to a nil or empty map clears it. `WithUpdate`
returns configuration that does not share header maps with either input, allowing
callers to validate the merged state before storing it. `IsEmpty` checks whether
attributes were supplied, so explicit clearing is still an update. It does not
replace validation of the supplied values or the merged configuration.

## Service and persistence contracts

Notification owns Channels, Rules, Events, and persisted delivery state.
Provider contracts and their implementations live in `provider`; that package
depends on the Notification model, while the root package does not import
providers. `ProviderData` fields use
`ProviderDataCollection`, a map from the implementation name string to that
provider's `map[string]string`. Values must never contain secrets. Providers
expose a stable `Name()` such as `svix` or `noop`, independent of Channel type.
Notification extracts a cloned map before calling a provider and replaces only
that provider's entry after accepting a result. Empty returned data removes the
entry. Providers use unprefixed keys and cannot select another collection owner.
Event and attempt provider models carry only the selected provider's data;
persisted models and lifecycle snapshots carry the collection.

The shared JSONB columns and attempt metadata store nested collections. Ent uses
`map[string]map[string]string` and handles JSON serialization. Adapters convert
to `ProviderDataCollection` directly without copying the nested maps.
Only the nested collection format is supported. For example:

```json
{
  "svix": {"message_id": "msg_123"},
  "other": {"resource_id": "resource_456"}
}
```

`ProviderName` remains the typed provider identity; its `String()` method lowercases
the name to produce the stored outer key.

Service inputs describe user or producer intent. Provider inputs describe an
operation against an external system. These are separate types even when they
share a name: `v4.GetEventInput` identifies a stored Event, while
`provider.GetEventInput` supplies the Event and destinations to observe.

**Provider capabilities**

Each [Provider](provider/provider.go) declares two independent modes through
`Capabilities()`. The registry validates both at startup. They must remain
stable for the lifetime of the provider instance. Both enums reserve zero for
an unset, invalid mode. Providers without targeted resend support must
explicitly return `ProviderResendModeUnsupported`.

| Capability | Mode | Implementation requirement |
|---|---|---|
| Initial routing | `explicit` | Send only to the supplied destinations. |
| Initial routing | `event_type` | Remote subscriptions determine fan-out. The supplied list cannot restrict it. |
| Targeted resend | `native` | Reuse the original remote message for the selected destinations. |
| Targeted resend | `resubmit` | Submit a new message only to the selected destinations. Store its identity on those deliveries so other Channels retain the original message. |
| Targeted resend | `unsupported` | Reject the operation without sending. Use this mode if resubmission could reach unselected Channels. |

Both supported resend modes use `ResendEvent`. Retrying the same generation
must preserve its identity. A new generation must remain distinguishable from
earlier attempts. The noop provider declares `explicit` and `unsupported` and
rejects all delivery operations.

Channel service and adapter results expose `ManagedChannel`, including list
items. `Channel.AsMeta()` exposes type, name, disabled state, subscriptions,
metadata and annotations through `ChannelMeta`; `ManagedFields()` separately
exposes identity and timestamps. `AsMeta()` returns a read-only view with shared
maps and slices. Concrete Channel types own config handling and sanitized event
snapshots through a separate internal capability. System events carry a common snapshot with the Channel type and raw
JSON config; webhook snapshots include the URL but exclude headers, signing
secrets and provider data. Snapshots own their mutable data so later resource
changes cannot alter queued events.

Channel service inputs use interface-valued configuration. Creation requires a
`WebhookConfig` value. Updates accept a `WebhookConfigUpdate` value or nil,
preserve omitted fields, and validate supplied fields. Both reject pointers.
Individual configuration fields remain optional pointers for partial updates.
Typed-nil configurations are rejected. A supplied empty Event-type filter
means no forwarding; Events still persist when no Channel matches. A populated
filter accepts only resolved, canonical versioned Event types. Matching is exact; validation does not require
those identities to be registered on the current replica. Optional future HTTP
wildcard support must resolve types before calling the service. Patterns are
never persisted, and newly registered types do not extend a populated filter.
An empty resolved set remains a no-forwarding filter; it never broadens routing.

The V4 service schedules Channel reconciliation in the same database write as
the desired state. New Channels start at generation 1 with status `unknown` and
`reconcile_next_at` set to the current time, even when disabled.

On update, the service locks the Channel and validates the merged configuration.
Changes to the name, disabled flag, configuration or subscription set advance
the generation, reset the status to `unknown` and make reconciliation due
immediately. Metadata changes, reordered or duplicate subscriptions and other
unchanged values preserve the existing generation, status and schedule.
The first soft deletion schedules provider cleanup the same way. Repeated
deletion is a no-op. A generation overflow rejects the mutation.

These writes record when work is due. The V4 worker that will poll this schedule,
handle wakeups and synchronize provider state is not wired into the application.

Rules have opaque JSON configuration and no Channel assignments. Their Event
type is fixed; updates can change configuration, name, metadata, and disabled
state. Domain workers own Rule evaluation. Event creation accepts a snapshot
of the evaluated configuration without requiring a live Rule lookup.
Using another Event type or version requires creating a new Rule. The service
and HTTP API must preserve the adapter's point-read behavior: return a
soft-deleted Rule with its deletion timestamp; only an unknown ID is not found.

Rule revisions use Go `int` / PostgreSQL `integer` within `1..MaxInt32`,
matching the shared schema. Overflow rejects the update without changing the Rule.
The adapter initializes Rule revisions at 1 and increments them atomically on
updates with supplied fields. Before committing, the service must check that
the returned revision equals the previous revision plus one. Empty updates fail
validation. A mismatch fails the operation and rolls back the transaction.

Event creation is an internal producer operation. Every successful `CreateEvent`
call creates a new Event and its initial destinations in one transaction.
Producers must deduplicate before calling Notification. V4 does not accept
identity keys, compute hashes, claim aliases or retry deduplication conflicts.
Existing V1 consumer deduplication and provider-request idempotency are unchanged.

After the outer commit, the service publishes an independently owned
`event.created` snapshot. Consumers must tolerate repeated wakeups. Publication
failures are logged without rolling back committed state; recovery belongs to
reconciliation. Repeating `CreateEvent` creates another Event, so producers must
not use it to recover a lost wakeup. Resend selects existing destinations of the
same Event: omission selects all, while an explicitly empty selection is invalid.

Event persistence does not load Rules or create delivery statuses. Stored payloads
remain opaque JSON, and optional snapshots retain evaluated Rule configuration
independently of live Rules. V4 stores canonical versioned Event types.
Reads convert historical invoice and entitlement envelopes to bare, snake_case
snapshots through the internal Event payload mapper. Conversion preserves exact
numbers and user-owned map keys without loading live resources or rewriting the
stored row. Legacy invoice snapshots are assumed to contain the API Invoice
representation; V4 does not parse or validate the envelope version. The V1
reader retains its existing version check. Bare payloads and other Event types or
versions remain unchanged; historical content is not revalidated against the current Registry. Keep this
compatibility reader until retention and the supported rollback window eliminate
legacy payloads. No payload-format marker or payload backfill is required.
Activation still requires compatible readers and coordinated worker ownership,
separately from these persistence changes.

The service selects delivery destinations and passes one explicit input per
Event–Channel pair to the adapter's variadic creation method, including state,
reason, dispatch generation, and dispatch timestamp. The adapter validates all
inputs and references before bulk-inserting exactly those rows; it does not
evaluate routing or Channel eligibility. No inputs is a no-op. The service
queries enabled, non-deleted Channels subscribed to the Event type. The database
filters subscriptions before pagination or configuration decoding. The service
does not check provider readiness. Initial deliveries share one
`dispatch_queued_at` timestamp and start at generation 1 in state `pending`.
The service wraps Event creation and initial delivery statuses in the same
transaction.

Delivery-status creation checks namespace ownership of the Event and Channels,
then inserts the whole destination set. Existing Event–Channel pairs cause a
conflict; creation never overwrites delivery history. Channel eligibility is
checked by the service, and soft-deleted Channels retain readable history.

Delivery-status updates lock the row and change only supplied fields. Empty
updates fail validation. Supplied attempts, provider
data, and annotations replace their stored collections; explicit empty values
clear them. Callers merge provider data before writing to preserve other
providers' keys. Updates never advance the dispatch generation implicitly.

Input validators check structure and JSON syntax. Registry schema validation,
configuration compatibility with the stored Channel type,
transaction handling, and lifecycle enforcement belong to the service
implementation. Channel and Rule operations implement desired-state persistence;
Event and delivery-status reads return persisted state without registry or
provider calls, including delivery history for deleted Channels. Lists preserve
filters and use a default page size of 100. Event creation validates payloads and
optional Rule snapshots, and persists the Event and initial deliveries in one
service-owned transaction.

Resend uses the original Event and existing destinations; it never applies new
routing filters or consults the Registry. An omitted selection includes every
destination; an Event without destinations rejects resend. All selected statuses
must be terminal and their Channels enabled and not deleted. The service locks
the Event before discovering destinations, then locks Channels
in ID order and delivery statuses in ID order before validating their state.
Concurrent lifecycle writers must acquire row locks in the same order. A failure
rejects the whole selection. Nonterminal deliveries produce one conflict listing
every blocking Channel ID and state; unselected active destinations do not block
a targeted resend. No generation advances or wakeups occur on rejection.
Successful resend increments each selected generation, sets `resending`, and
clears its reason and retry schedule, and resets `dispatch_queued_at` to one timestamp
for the selected destinations while preserving attempts, provider data, and annotations.
Ordinary updates and reconciliation retries preserve the dispatch timestamp so
retries cannot extend the dispatch timeout.
Dispatch generations use Go `int` and PostgreSQL `integer` within `1..MaxInt32`.
Resend rejects the entire selection if any destination is already at the limit. The
`event.resend_requested` wakeup contains the selected Channel IDs and runs after
the outer commit. Dispatch and synchronization with providers remain the
reconciler's responsibility.

`EventRegistryService` exposes the validator lookups used by these services.
Application wiring registers Event-type-specific callbacks from entitlement.
These callbacks batch-validate Feature references through product catalog;
invoice configs use schema-only validation. Rule configuration is validated
without transformation. V4 is intended to serve HTTP V3 alongside the existing
V1 service and adapter; Feature-key resolution remains with V1 until a future compatibility
layer translates its requests for V4.
The concrete `EventRegistry` implements that contract; tests may supply a test
double without introducing a permissive production fallback. Snapshot configuration uses `RuleConfigSchemaValidator`
without the live domain-state checks used for Rule creation or enabling.
The service requires a registry dependency. Rule creation validates configuration
even when disabled. Updates validate replacement configuration and revalidate
stored configuration when explicitly enabling. Name/metadata edits, disabling,
reads, and deletion do not require a registry lookup. Rule updates and deletion
lock the Rule row before validation within the service transaction; revision mismatches roll
back the write. Updates to a deleted Rule return its stored state unchanged,
without configuration validation, revision changes, or publication. Repeated
deletion also returns without writing or publishing. Rule mutations publish separate created, updated, and deleted events with
independently owned resource snapshots and the session user ID
after the outer commit; rollback discards them, and publication failures are
logged without undoing committed state. Consumers read current state. These notifications do not evaluate domain inputs.
Read inputs identify resources within one namespace; list inputs
use cursor pagination. Deleted Channels remain readable by ID.

Channel create/list inputs use `ChannelType` to distinguish the delivery type
from `EventType`. Channel lists interpret `EventType` as subscription membership:
`Eq`/`In` match one/any supplied type, and `Ne`/`Nin` exclude those memberships,
including Channels with empty subscriptions. Nested AND/OR filters combine these
predicates; omitted filters impose no restriction.

List inputs use `pkg/filter` and its standard `Validate()` methods.
Omitted or empty filters impose no restriction, and different fields combine
with AND. Event types are filtered by their canonical versioned strings using exact
comparisons or resolved sets (`Eq`, `Ne`, `In`, `Nin`), including nested logical
filters. Unknown canonical identities remain valid query operands. Event-type
filters reject pattern, substring, and range operators; other fields retain
their existing `pkg/filter` behavior.

For Channel and Rule lists, `Deleted` omitted or empty includes both active
and deleted resources. `Eq: false` selects active resources; `Eq: true` selects
deleted resources. API callers that default to active resources must supply
`Eq: false` explicitly.

The Channel service generates an omitted signing secret before persistence so
provider provisioning retries reuse stable desired state. Update and delete
acquire database row locks in the service-owned transaction. Updates validate the
merged configuration under that lock and preserve omitted fields. Updates to
deleted Channels return their stored state before configuration validation,
without writing or publishing. `WebhookConfig.WithUpdate`
is shared with the adapter to keep validation and persistence consistent.
Locked adapter reads require an existing transaction; ordinary reads do not lock.
Locks remain held until the outer transaction commits or rolls back.
`Get…ForUpdateInput.LockBehavior` defaults to waiting. `LockBehaviorNoWait`
returns the database error immediately on row-lock contention;
`LockBehaviorSkipLocked` returns `nil, nil` when the row is locked or absent.
Callers using skip-locked must check the result before accessing it and must not
interpret an unacquired row as proof that the resource does not exist.
Batch `Get…ForUpdate` methods take `GetResourcesForUpdateInput` with a nonempty list
of unique `models.NamespacedID` pairs and lock behavior. Batches can span namespaces;
each row must match a complete pair. They lock and return matching
rows in ID order, omitting missing rows and, with skip-locked, contended rows.
Delivery-status batches use delivery-status IDs. Callers must check the returned
set before performing operations that require every requested resource.
A conflicting change under repeatable-read isolation fails the transaction rather
than allowing validation against stale state.

The service owns one private `pkg/servicehooks.Registry[LifecycleEvent]`. Use
`RegisterHook` before serving mutations; the first invocation freezes registrations.
Each tagged event has exactly one Channel, Rule, or Event payload. Create has
only `After`; update and soft delete carry both states. Event creation includes
its initial delivery statuses; resend includes only selected destinations before
and after their dispatch generation changes. Reads and already-deleted no-ops
invoke no hooks.

Hooks run synchronously inside the mutation transaction after persistence and
invariant checks. Errors abort the transaction and preserve their original cause.
Snapshots are detached from returned resources and must be treated as read-only;
Channel snapshots contain secrets and must not be logged or published. A hook
that needs an external effect owns registering it after the outer commit. The
service does not defer hook invocation. Existing system-event publication remains
separate and is scheduled only after hooks succeed.

Channel mutations register internal created, updated, and deleted notifications
containing independently owned resource snapshots and the session user ID using the outer
transaction's after-commit hook. Rollback discards them; publication failure is
logged without changing the committed result. Inject a direct event-bus publisher,
not an outbox publisher. The future polling reconciler must recover lost wakeups;
provider convergence and HTTP wiring remain separate work. Channel snapshots
omit signing secrets, custom headers, and provider data. Event metadata uses
creation, update, or deletion timestamps from the captured resource. Repeated deletion
preserves the original deletion time without publishing another wakeup. Channel lists
default to 100 records when no limit is supplied.

The Channel adapter uses V4 types and JSON configuration in the shared table.
It locks the row before applying partial input to the stored configuration, then
writes the full configuration only when config attributes were supplied. Updates
with no supplied fields, including config-only updates with no config attributes,
fail validation before database access. Explicit false or empty collections still
count as updates. Repeated soft deletion preserves the original delete time. Operations validate inside their trace span before binding to the caller's
transaction. The service owns transaction boundaries and must provide a
transaction for update and delete operations so row locks cover their writes.

V4 routing must remain disabled until the schema migration backfills event-type
filters and provider identifiers and updates provider routing. Unset filters
forward nothing. Svix represents them with the `__null_channel` sentinel while
preserving the Channel's disabled state.

The Rule adapter uses the shared `notification_rules` table for canonical
versioned types, opaque JSON configuration and a revision starting at 1. Updates
replace supplied configuration and increment
the revision atomically; deletion preserves revision and history. Like Channels,
update and delete require a caller-owned transaction for their row locks.

Channels now use the shared `notification_channels` table. Both adapters see the
same rows. V4 preserves existing Rule assignments and provider data while
maintaining generation and reconciliation scheduling for its own mutations.
V4 expects the canonical flat webhook configuration and lowercase stored type,
so the writer rollout and backfill remain prerequisites for activation.

Rule updates and soft deletion preserve existing Channel assignments and Event
relationships. V4 expects canonical versioned types and does not translate Rule
configurations. Feature-reference compatibility is covered by the migration
stack: #5638 adds dual readers, #5645 writes canonical objects, and #5639 backfills
stored configurations. Deploy these stages in order before activation; no new
feature-reference reader implementation is needed. New Event types still
require migrating legacy readers that decode known types only.

Events now use the shared `notification_events` table. The adapter stores opaque
JSON and converts recognized historical envelopes on read using their captured snapshots. No Event payload backfill or live Rule
lookup is required. Rule-free creates leave the nullable legacy Rule relationship
unset; legacy Rule-dependent workers must not process these rows before cutover.

Delivery statuses use the shared `notification_event_delivery_status` table.
Creation validates Event and Channel namespace ownership and maintains the legacy
Event–delivery join in the same transaction. The shared unique destination index
rejects duplicates created by either adapter. Partial updates preserve
`dispatch_queued_at` and `next_attempt_at` unless explicitly changed. Resend
resets the dispatch timestamp and clears the retry schedule only for selected
destinations. Reads expose `next_attempt_at` as the optional `NextAttempt`
timestamp in UTC.

The adapter uses the shared attempt envelope (`state`, `timestamp`, `response`,
`provider_data`). V4 states are lowercase internally; attempt writes retain the
uppercase storage values required by V1 readers. Reads accept both attempt-state
spellings, preserve response JSON without interpreting it, and do not rewrite
omitted histories, including SQL NULL, JSON null and empty arrays. Provider data
on attempts is stored independently from their response.

V1 can read known response fields in this envelope, but its typed response does
not represent arbitrary V4 provider JSON. Its attempt writer also does not retain
V4-only fields. This is not permission for both reconcilers to manage the same
delivery: provider response compatibility and worker ownership remain cutover work.

Retention must explicitly remove delivery rows and join rows when deleting
Events; there are no direct Event/Channel foreign keys or Event-delete cascades.
All V4 adapters use shared tables. The temporary Ent schemas and generated
entities have been removed; V4 has no dedicated dedupe table.

These local changes do not enable V4 production traffic.
The V4 service and adapter are instantiated only in tests. Production APIs,
producers and the reconciler continue to use the existing Notification service.
Keep activation separate until compatibility and worker ownership are resolved.
