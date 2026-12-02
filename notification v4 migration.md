# Notification V4 migration

## Remaining V4 service and adapter work — 2026-11-30

This is the current implementation checklist, based on `feat/notification-next`
and the local three-PR stack. The older sections below are historical design
notes, **not an additional backlog**. In particular, their dedupe-table, direct-FK,
and deferred-Registry proposals are superseded. PR implementation does not mean
production deployment; no production data or Svix inventory was inspected for this review.

### Already implemented locally

- Channel and Rule create/get/list/update/delete service and adapter operations.
- Event create/get/list/resend, delivery-status get/list in the service, and
  explicit destination creation and partial updates in the adapter.
- Service-owned transactions, transaction-scoped locking, tracing, validation,
  after-commit resource events, and BDD tests.
- Immutable Rule Event type, readable soft-deleted resources, revision checks,
  and all-or-nothing resend on the same Event with generation increments.
- The concrete Event Registry and generated domain schemas already exist.
  Services already call its validators; implementing another Registry is unnecessary.

All adapters now use the shared tables. The temporary V4 schemas and generated
entities have been removed locally. Shared-storage compatibility tests cover the
existing V1 and V4 adapter/service paths; production activation remains separate.

### Prerequisites covered by the three PRs

Deploy in this order, completing the rollout of each compatible release before
introducing the next stored representation:

| PR | Purpose | V4 dependency |
| --- | --- | --- |
| [#5638](https://github.com/openmeterio/openmeter/pull/5638) | Compatible readers, feature resolution, Rule revision tracking, and Channel filter maintenance. | Old service can read the new representations and maintain shared fields. |
| [#5645](https://github.com/openmeterio/openmeter/pull/5645) | Canonical writers for Rule feature references/thresholds and Event payloads. | New writes stop introducing historical representations. |
| [#5639](https://github.com/openmeterio/openmeter/pull/5639) | Historical data backfills and the concurrent unique delivery-destination index, with preflights. | Existing rows meet the shared storage contract. |

The schema additions needed by the agreed service/adapter scope are Rule
`revision` and uniqueness of `(namespace, event_id, channel_id)`, already covered
by this stack. The other shared fields exist. No dedicated dedupe table, direct
Event/Channel delivery FKs, or `char(26)` conversion is required.

### Remaining implementation, in order

| Order | Work | Completion check |
| --- | --- | --- |
| 1 — done locally | Bring the approved PR stack into the V4 branch. Remove the obsolete local direct-FK/column-type migration experiment and retain the approved shared schema and migrations. | No competing schema changes or duplicate migrations; unrelated V4 work preserved. |
| 2 — done locally | Switch Channel and Rule adapters and mappers from `NotificationV4*` to shared Ent entities. | Shared-row CRUD, filters, soft deletion, full config replacement, and revision behavior pass. Ordinary writes preserve Channel generation/reconciliation fields. |
| 3 — done locally | Remove V4-owned Event deduplication, then switch Event persistence to the shared table. Remove deduplication inputs, hash generation/lookups/alias writes, conflict handling specific to dedupe, and corresponding tests. | `CreateEvent` atomically creates an Event and its explicit destinations without claiming hash ownership. Existing V1 consumer dedupe and provider request idempotency remain intact. |
| 4 — done locally | Switch delivery-status persistence to the shared table using its scalar Event/Channel IDs. Populate the existing Event–status join in the same transaction while V1 reads it. | Namespace checks, pair uniqueness, rollback, locking, partial updates, and historical join visibility work without new direct FKs. Preserve `dispatch_queued_at` and `next_attempt_at` on unrelated updates. |
| 5 — done locally | Remove the temporary V4 Ent schemas and regenerate Ent code after every adapter has switched. Replace isolation fixtures and expectations with shared-storage tests. | No temporary entities, dedupe table calls, or assumptions about temporary-table cascades remain. Do not add production migrations for development-only tables. |
| 6 — validators wired locally | Finish domain Rule-config validation and service wiring using the existing Registry. | Domain validators batch-check Feature references without transforming config. Wire registers the callbacks; V4 service/adapter construction for HTTP V3 remains to be connected. V1 retains Feature-key resolution. |
| 7 | Run shared-storage compatibility and regression verification. Update V4 documentation to match the final implementation. | PostgreSQL suites pass with `-race`, lint and generated-code checks pass, and the temporary-schema assumptions are gone. |

For steps 3–4, explicitly test the storage codecs: legacy envelopes and canonical bare Event payloads,
optional Rule snapshots, Rule feature references, lowercase states, and attempt
JSON. V4 currently marshals its attempt struct directly, whereas V1 has an
explicit JSON contract and a typed response. Preserve existing response contents,
timestamps and provider data; verify the supported cross-version round trips
rather than assuming a Go struct cast is sufficient.

Step 6 uses the existing error-returning Registry validators. Entitlement callbacks
call `productcatalog.ValidateFeatureReferences`, which uses the FeatureResolver's
batch lookup to validate active references. Billing uses schema-only validation
for the current empty configs. No preparation interface or config
transformation is needed. V4 will serve HTTP V3 alongside V1; a future V1
compatibility layer will resolve keys before forwarding to V4. Captured Rule
snapshots continue using schema-only validation.

### Verification coverage to retain or add

- V1-written shared rows read correctly through V4; V4 writes remain readable by
  compatible V1 paths for the Event types and resource shapes those paths support.
- Stable IDs, namespaces, timestamps, signing secrets, metadata, annotations,
  opaque payload values, and provider data survive read/update cycles.
- Event and explicit destination creation roll back together, including the
  legacy join; duplicate destinations produce a conflict without partial writes.
- Concurrent updates/resends obey locking, Rule revision and dispatch generation
  bounds; failed operations preserve state and do not publish committed-change events.
- Deleted-resource reads, exact Event-type filters, Channels with no subscriptions, pagination,
  and omitted-versus-explicitly-cleared updates retain their agreed semantics.

Run the V4 adapter/service suites and affected V1 adapter/service/consumer suites
against PostgreSQL with `POSTGRES_HOST=127.0.0.1`, `-tags=dynamic`, and `-race`.
Shared-storage and domain-validator tests passed with these settings, and lint
passed. These checks do not establish deployment readiness.

### Separate activation work — not missing core CRUD methods

Shared persistence is not permission to enable V4 production traffic. The V1
Event mapper still requires a Rule edge, and legacy delivery routing depends on
Rule assignments. Rule-free/system Events and arbitrary new Event types must
remain gated until their readers and workers are compatible or replaced.

Keep these follow-up workstreams separate:

- Reconciler implementation, provider callbacks, polling recovery, scheduling,
  sync-state updates, and ownership of pending work.
- Svix resource adoption and routing cutover, including enabled legacy Channels
  with no assignments. The current backfill preserves their enabled state;
  converge their endpoints to `__null_channel` before V4 routing is activated.
- API/version bridges, domain evaluation workers, and webhook-envelope compatibility.
- Mandatory retention cleanup and legacy payload retirement, tracked below.
  Attempt-history normalization into a separate table remains a deferred question.

### TODO: mandatory retention and legacy Event payload retirement

Decision: avoid bulk rewriting historical Event payloads. Keep dual-format reads
in both V1 and V4 adapters while canonical writers and retention eliminate the
legacy format. Dual-format reads are implemented locally; retention remains pending.

Format detection stays in the internal payload mapper. Do not add a format-marker
column or a classification backfill; retained legacy rows are converted on read.

- [x] Remove the Event payload backfill from #5639, including its migration-specific
  preflight and tests; regenerate migration checksums and update rollout docs.
  Pushed to #5639 in `0b7941a53`. Adapter compatibility tests are retained.
  Other backfills remain in scope.
- [x] Verify both adapters read legacy envelopes and canonical bare payloads locally.
  Convert legacy data from stored snapshots only, without updating rows on read
  or consulting live domain state. Cover malformed envelopes, exact numbers,
  and user-owned metadata keys. All new writes must use the canonical format.
- [ ] Implement mandatory Event retention, initially 90 days from immutable
  `Event.created_at`. Reads, retries, and resends must not extend that deadline.
- [ ] Hard-delete eligible expired Events and their delivery statuses, embedded
  attempts, provider data, and legacy join rows in bounded, idempotent batches.
  Preserve the agreed safeguard: delete only once all destinations are terminal
  and no work remains. Handle stuck deliveries so they do not keep legacy payloads
  indefinitely; their finalization policy must be settled before decoder removal.
- [ ] Remove legacy decoding only after every legacy writer is retired, the
  configured retention window has elapsed since the last possible legacy write,
  cleanup has completed, and a database check confirms no legacy payloads remain.
  Elapsed time alone is insufficient. Ensure the supported rollback path cannot
  reintroduce legacy writes before removing compatibility.

**Recommended next slice:** review V4 service/adapter construction and HTTP V3
wiring (step 6). Shared-storage consolidation and temporary-schema
cleanup are complete locally; cutover and production activation remain separate.

## Historical migration notes

The following sections preserve earlier reasoning. Use the checklist above for
current implementation scope; do not interpret superseded alternatives as new
requirements.

## 1. Objective and boundaries

Make the existing Notification database and its current service, adapter, consumers, and reconciler compatible with V4 before moving V4 onto shared storage. V4 will ultimately serve the V1, V3, and V4 HTTP APIs through version-specific translations.

The temporary `notification_v4*` tables originally isolated development; they have now been removed from the local implementation. Compatibility backports and schema consolidation remain prerequisites for merging the V4 change set. Preserve resource IDs, namespaces, timestamps, historical payloads, delivery histories, and existing Svix applications/endpoints.

This document expands the backport checklist in [NotificationV3.md](NotificationV3.md). It separates requirements supported by the implemented V4 service/adapter from additional persistence needed by the future reconciler. Registry implementation, domain-worker extraction, and the full event-driven reconciler remain separate workstreams; their integration dependencies are called out here.

## 2. Historical baseline and target

This section records the original, pre-backport comparison. The current consolidation increment above is the scope for #5638 and #5639. The comparison comes from the [legacy schema](openmeter/ent/schema/notification.go), temporary V4 schema (since removed), and [generated table definitions](openmeter/ent/db/migrate/schema.go). Existing ID, namespace, metadata, annotation, and lifecycle fields should retain their meaning. Physical SQL changes must be checked against the deployed schema; an Ent enum declaration alone is not proof of a PostgreSQL native enum.

### Channels: `notification_channels`

| Field or relation | Current representation | Required shared representation and backfill |
| --- | --- | --- |
| `type` | Ent enum, `WEBHOOK` | String identity `webhook`. Translate legacy API values explicitly; remove closed storage typing before adding other channel types. |
| `config` | JSONB through a typed scanner: `{type, data}`; webhook fields include `customHeaders` and `signingSecret` | JSONB containing the configuration object directly: `url`, `custom_headers`, `signing_secret`. Convert envelopes and field names without rotating secrets or dropping headers. |
| `event_type_filter` | Absent | Optional JSONB string array, matching the V4 schema. Backfill the distinct canonical types of attached Rules, including disabled Rules. No wildcard values. |
| `provider_data` | Absent; some provider identifiers are annotations | Optional JSONB `map[string]string`. Adopt existing Svix identifiers using explicit key mappings and remote verification. Keep user metadata and system annotations separate. |
| Rule assignments | `notification_channel_rules` join table | Retain during transition and rollback. Replace routing and compatibility reads with Event-type matching before retiring this relation. |

An empty filter means **no forwarding**, including future Event types. A legacy Channel with no attached Rules keeps its disabled state and empty subscriptions; Svix represents these with `channels: ["__null_channel"]` and unset Event-type filtering. Preserve existing soft-deleted state; do not recreate deleted endpoints.

Example configuration conversion:

```json
{"type":"WEBHOOK","data":{"url":"https://example.com/webhook","customHeaders":{"X-Team":"billing"},"signingSecret":"<existing-secret>"}}
```

```json
{"url":"https://example.com/webhook","custom_headers":{"X-Team":"billing"},"signing_secret":"<existing-secret>"}
```

The filter schema comment currently mentions patterns; align it with the implemented resolved-only contract when consolidating the schemas.

### Rules: `notification_rules`

| Field or relation | Current representation | Required shared representation and backfill |
| --- | --- | --- |
| `type` | Closed legacy Event-type enum | Canonical versioned string. Keep immutable after creation. Establish an explicit mapping for every existing type before converting rows. |
| `config` | JSONB `{type, data}` through the domain-specific Rule scanner | Opaque JSON configuration matching the registered version's schema. Conversion must preserve threshold operators, feature filters, and defaults; removing the wrapper alone is insufficient if the contract changes. |
| `revision` | Introduced in #5638; V1 updates increment it | Go `int` / PostgreSQL `integer`, within `1..MaxInt32`, initially `1`. V4 uses the same range. Atomic update increments; rollback and deletion preserve it. Historical revisions cannot be reconstructed. Deploy all writers before relying on revision tracking. |
| Channel/Event edges | Rules own Channel assignments and are required by Events | Stop requiring these edges in the new core. Preserve legacy associations while compatibility paths still need them. |

Deletion preserves config and revision. Get by ID returns a soft-deleted Rule with its deletion timestamp. Multiple Rules with the same canonical Event type remain valid.

### Events: `notification_events`

| Field or relation | Current representation | Required shared representation and backfill |
| --- | --- | --- |
| `type` | Closed, unversioned Event-type enum | Canonical versioned string, consistent with Rule types, filters, dedupe scope, and Svix registration. |
| `payload` | JSONB exposed as a string containing a typed payload union | Opaque JSON via `json.RawMessage`; immutable in normal application writes. Retain historical meaning and numeric precision. Use explicit per-type conversion, not live domain lookups. |
| `rule_id` | Required FK to `notification_rules` | Make nullable for system Events; remove mandatory Rule loading. Retain existing values for V1 compatibility until their read/filter requirements have a replacement. Do not add a new hard Rule dependency to V4. |
| `rule_snapshot` | Absent | Optional JSONB snapshot of the evaluated config. Leave absent for historical Events unless the original evaluated state can be recovered reliably. The current Rule is not historical evidence. |
| `provider_data` | Absent | Optional JSONB string map, including the existing Svix message identity when available. |
| Dedupe aliases | Balance hash in annotations | New child table described below. Preserve unrelated annotations, including test markers and domain filtering attributes. |

Legacy types currently include `entitlements.balance.threshold`, `entitlements.reset`, `invoice.created`, and `invoice.updated`. The exact canonical names and versions must be agreed with domain owners. Do not automatically prefix every stored type with `v1.` and assume the payload contract matches. Invoice payloads have their own persisted `version: 1`; that is not automatically the new Event-type version.

### Superseded proposal for a dedupe alias table

Proposed shared name; the temporary equivalent is `notification_v4event_dedupe_hashes`.

| Column/constraint | Requirement |
| --- | --- |
| `id`, `namespace` | Existing ID/namespace conventions. |
| `event_id` | Immutable FK to Event ID; cascade on Event deletion. |
| `event_type`, `hash` | Immutable nonempty strings. Store the canonical type and the original hash value. |
| Unique `(namespace, event_type, hash)` | One owner per alias within its scope; an Event may own multiple aliases. |
| Index `event_id` | Efficient Event lookup and deletion. |

Use an ordinary Event-ID FK, consistent with the Ent constraint discussed previously. The adapter must verify that namespace and Event type match the owning Event; that consistency is not enforced by this FK alone.

**Backfill correction:** the [current balance handler](openmeter/notification/consumer/entitlementbalancethreshold.go) queries both V1 and V2 hashes but writes `dedupHash.V2()` into the scalar `event.balance.dedupe.hash` annotation for new Events. Do not assume each historical row contains two hashes. Import the hash actually present; add other aliases only when their original inputs can be recovered and recomputation is verified.

Audit duplicate ownership before completing the backfill. A conflict between different Events requires explicit resolution; do not merge Events or discard hashes automatically. Re-running the backfill must be harmless for aliases already owned by the same Event.

### Delivery statuses: `notification_event_delivery_status`

| Field or relation | Current representation | Required shared representation and backfill |
| --- | --- | --- |
| `state` | Ent enum: `PENDING`, `SENDING`, `RESENDING`, `SUCCESS`, `FAILED` | Lowercase string values with matching validation, queries, defaults, and worker switches. Translate V1 wire values at its boundary. |
| `dispatch_generation` | Absent | Positive integer, initially `1` at migration baseline. Explicit resend alone increments it. This baseline does not claim to reconstruct previous resend counts. Validate against PostgreSQL's supported integer range. |
| `attempts` | JSON containing legacy typed attempts/responses | JSONB array of V4 attempts with lowercase state, timestamp, opaque JSON response, and optional provider data. Explicitly map serialized fields and response units; do not directly cast the old Go type. |
| `provider_data` | Absent; Svix details occur in annotations | Optional JSONB string map. Populate verified provider identities and observations needed by resend recovery. |
| `event_id`, `channel_id` | Required string columns | Use the existing columns and types. Validate the owning namespace when creating delivery statuses. |
| Event relation | Separate `notification_event_delivery_status_events` join table | Use `event_id` for V4 lookups. Maintain the join alongside the scalar ID while V1 readers use it. |
| Event–Channel index | Nonunique `(namespace, event_id, channel_id)` | Unique constraint on that tuple. Audit duplicate pairs and reconcile histories explicitly before enforcement. |
| `next_attempt_at` | Nullable timestamp plus `(namespace, state, next_attempt_at)` index | Retain while the current poller depends on it. The current V4 schema has no equivalent; do not lose scheduling state by copying that schema verbatim. |

Keep attempts together for now. A separate attempts table remains an open question for the end of implementation. Historical response JSON can be preserved as opaque data; any normalization to the new Svix response shape must explicitly convert legacy duration values to `duration_ms` and preserve V1 response compatibility. Do not fabricate provider attempt IDs from timestamps.

### Reconciler persistence still to finalize

The design describes Channel synchronization status and desired/observed generations, plus delivery `DispatchStartedAt` and `NextReconcileAt`. These are **not implemented fields in the temporary V4 tables**. Finalize them with the reconciler rather than treating schema parity with today's V4 adapter as a complete migration.

Required outcomes: persist unsynchronized Channel work across restart, fence native routing until relevant endpoints converge, resume scheduled observations, and measure resend deadlines from the current dispatch. Decide how `next_attempt_at` maps to that schedule before removing it. Historical resend start times are not reliably derivable from `updated_at`; use an explicit transition policy rather than inventing them.

Provider namespaces also need an ownership decision: V4 exposes namespace management and `svix.application_id`, but neither Notification schema currently defines a namespace resource table. Reuse the existing namespace lifecycle or choose its persistence owner; do not introduce a Notification namespace table implicitly in this migration.

## 3. Backports to the current service and adapter

### Shared readers, writers, and HTTP translation

Update the [legacy mappers](openmeter/notification/adapter/entitymapping.go), Ent scanners, validators, and query predicates before changing stored representations. During rollout, compatible readers must understand both old and new forms. Writers must preserve fields they do not own, particularly provider data, annotations, filters, revision, generation, and attempt history.

The generated Ent code, migration SQL, and schema checks must move together. Retain namespace scoping, caller-owned transactions, and row locking. Repoint the [V4 adapter](openmeter/notification/v4/adapter/adapter.go) to shared entities only after backports and backfills are verified; remove temporary generated entities at the end. If temporary V4 rows exist outside disposable tests, copy them with preserved IDs and explicit collision checks.

Preserve existing query indexes until their consumers migrate. Plan unique-index creation against actual table sizes and lock budgets. Run data backfills in bounded, restartable batches with progress and exception counts; coordinate concurrent writes so an older backfill snapshot cannot overwrite newer config or provider state. Do not trigger resource lifecycle events or provider mutations merely because a row's storage representation changed.

The [HTTP mappings](openmeter/notification/httpdriver/mapping.go) must continue to produce V1 response shapes and enum values. Keep existing pagination, filter behavior, error mappings, and payload conversions where promised. New internal exact-type filters need translation from legacy type names. Future wildcard HTTP support must resolve before service calls and must preserve no-forwarding behavior when resolution yields an empty set.

Define how V1 handles types and system Events its response models cannot represent, including direct GET as well as list. Do not allow one unsupported record to make a whole list fail. V4 no longer carries a live Rule ID on Events, whereas V1 reads and filters use it; retaining nullable `rule_id` during compatibility is necessary but not sufficient without an explicit read/write bridge.

### Channel and Rule operations

- [Channel service](openmeter/notification/service/channel.go): preserve filters/provider data on all updates; convert config without losing omitted fields; retain signing secrets on adoption; support deleted-resource reads. Remove the Rule-reference deletion restriction only when routing no longer depends on it.
- [Rule service](openmeter/notification/service/rule.go): update revision atomically, validate the merged state, and check the returned revision before commit. Preserve immutable Event type and deleted reads. Integrate Registry validation where required once its implementation is available; do not add a permissive production fallback.
- Before routing cutover, continue maintaining the old assignments and provider routing while projecting their canonical Event types into Channel filters. After cutover, V1 Rule writes **add** the type to selected Channels; unassigning or deleting a Rule does not remove the type. Rule reads derive matching Channels. Only Channel updates remove subscriptions.
- Keep transaction coordination and resource-change publishing in the service. Publish wakeups after the outer commit; a failed publish leaves durable work for recovery polling. The current synchronous provider calls must be removed or gated when asynchronous Channel reconciliation becomes authoritative.

There is an intentional semantic change: two Rules with the same Event type can now deliver to the same subscribed Channel even if only one was previously assigned. Preserve V1 wire compatibility, but do not describe the routing transition as behavior-identical. Report this expansion during migration review.

### Event creation and deduplication

The current [service](openmeter/notification/service/event.go) requires an enabled live Rule, and the [adapter](openmeter/notification/adapter/event.go) fetches that Rule and creates delivery statuses from its Channels. Backport these responsibilities separately:

1. Permit the generic Rule-free Event boundary while keeping legacy producer checks in their compatibility path.
2. Move destination selection and delivery-status creation into the service transaction. The adapter persists explicit destinations without routing decisions. Retain old routing until its coordinated cutover.
3. Atomically persist Event, dedupe aliases, and initial statuses. Empty destination sets remain valid. A duplicate Event returns its existing destinations/history rather than recomputing them.
4. Move alias lookup/ownership enforcement to the dedicated table. On a single matching Event, compare content and add missing aliases; multiple owners or different content are conflicts. Concurrent alias conflicts roll back before a fresh lookup.
5. Preserve JSON numbers during content comparison and annotation reads; round-tripping through `map[string]any` can otherwise change large numeric values.

Adapt all [consumers](openmeter/notification/consumer), not only balance thresholds. Entitlement reset has a different legacy deduplication lookup; invoice handling and test-event generation also need the shared boundary. Preserve existing evaluation and payload snapshots while domain-owned evaluation workers are introduced separately.

V4's structured identity hashes (`event:v1:...`) are not the existing balance hashes. Supply a verified alias bridge during producer transition; changing algorithms without shared aliases can create duplicate Events. Keep annotation fallback/dual writes only for a bounded rollout period, then remove them after compatible writers and backfill coverage are confirmed. Do not change existing hash bytes or assume a new prefix makes algorithms equivalent.

### Delivery updates and resend

Backport explicit destination creation, unique-pair conflicts, partial updates, opaque attempt responses, and provider-data persistence to the [delivery adapter](openmeter/notification/adapter/deliverystatus.go). Omitted fields preserve state; explicit empty collections clear them. Preserve other providers' keys when applying a provider result.

Resend keeps the same Event and statuses. Lock the affected resources in a consistent order, re-read eligibility, reject the whole request if any selected destination is active/ineligible, then increment only selected generations and set `resending` atomically. Do not clear previous attempts or provider data. The legacy service currently permits `SENDING`; moving to terminal-only resend is an intentional behavior change that must be covered in V1 compatibility tests and rollout communication.

Event history queries must use persisted Event–Channel relationships. The current Channel filter traverses the Event's live Rule assignments; that cannot work for system Events or reliably describe historical destinations after rules change.

## 4. Svix and current reconciler changes

The [current reconciler](openmeter/notification/eventhandler/reconcile.go) selects active uppercase delivery states using `next_attempt_at` and discovers channel types through `event.Rule.Channels`. The [webhook reconciler](openmeter/notification/eventhandler/webhook.go) sends the Rule ID as a Svix channel, checks endpoint Rule membership, and converts typed payloads into legacy webhook envelopes. All these assumptions need compatibility changes; SQL backfill alone cannot make it process V4 resources.

### Adopt existing remote resources

Keep namespace ID as Svix application UID, Channel ID as endpoint UID, and Event ID as message external ID. Read existing resources and persist their actual provider identifiers instead of recreating them.

| Existing provider annotation | V4 provider data | Migration action |
| --- | --- | --- |
| `svix.application.id` | `svix.application_id` | Verify against the application UID; persist with the chosen namespace owner. |
| `svix.endpoint.id` | `svix.endpoint_id` on Channel | Verify against endpoint UID; preserve URL, headers, signing secret, disabled state, and unrelated remote settings. |
| `svix.message.id` | `svix.message_id` on Event | Existing message annotations may be on statuses. Check consistency across destinations and verify when possible. |
| No equivalent reliable attempt identity | `svix.attempt_id` on attempt | Obtain from provider observations when available; leave historical unknown IDs unknown. |

These are explicit translations, not a blanket annotation copy. Keep compatibility annotations until old consumers stop using them. Missing/expired remote messages are exceptions to classify, not permission to send a historical Event again.

Before enabling V4 resend on an adopted delivery, observe and persist its generation-1 `svix.observed_attempts` and `svix.dispatch_generation`. V4's [resend recovery](openmeter/notification/v4/provider/svix/README.md) uses that persisted observation as the next generation's baseline. A generation number without the observation is insufficient. Drain or explicitly resolve legacy `RESENDING` work before adoption; legacy state cannot prove whether a remote resend was already accepted.

### Extend reconciliation before switching routing

- Read lowercase/canonical storage through compatible adapters, and observe destinations from persisted statuses and Channels rather than live Rules. Do not fail an adopted delivery merely because its Rule was deleted or unassigned.
- Add resumable Channel synchronization and repair, including Channels with no pending Events. The existing Event-only poller cannot discover every endpoint that needs migration.
- Persist provider results, partial destination outcomes, and resend observations. Recover already accepted messages by Event ID without resubmission; keep acceptance distinct from delivery success.
- Share resource locking and ownership across old polling, Kafka wakeups, callbacks, and migration repair. Only one path may mutate or dispatch a given resource. Kafka is a wakeup mechanism, with polling recovery; no outbox is required by this design.
- Preserve the current provider-disabled annotation/user re-enable behavior during transition. Prevent endpoint repair from repeatedly undoing a provider-side disable without an explicit policy.

The [V4 Svix Channel update](openmeter/notification/v4/provider/svix/channel.go) clears legacy Rule-ID filters when Event types are supplied. Calling it during shadow comparison would already switch routing. Shadow mode must be read/compare only for those fields until cutover is authorized.

### Coordinated routing cutover

Current mapping: Notification Channel → Svix endpoint; Notification Rule → entry in endpoint `channels`. Target: endpoint Event-type filters with canonical types; initial sends use native Svix fan-out, not explicit endpoint IDs.

1. Register the canonical Svix Event types and prepare Channel filter projections. The V4 provider does not register Event types itself; assign that responsibility in application composition/Registry integration.
2. Compare old Rule destinations against projected Event-type destinations. Explain expected broadening and reject unexpected routing, disabled-state, or missing-endpoint differences.
3. Determine a safe cutover cohort. Prove mixed old/new routing with the deployed Svix version before allowing per-Channel migration; otherwise coordinate the whole affected application or wider provider scope.
4. Fence Event creation/routing decisions and new submissions for that cohort, or queue work without fixing incompatible destinations. Drain or explicitly handle existing pending/in-flight/resending work. Events whose destinations were captured before the switch need a defined legacy completion path; do not silently add destinations to them.
5. Replace endpoint Rule-ID channels with canonical Event-type filters and read back the managed state. Empty subscriptions use `__null_channel` with unset Event-type filtering; nonempty subscriptions clear that sentinel atomically. Resume only once all relevant endpoints converge; native fan-out cannot honor a local destination list when remote filters differ.
6. Enable Event-type destination selection and canonical submission together. Keep recovery polling and a repair checkpoint until all resources are verified.

Webhook wire compatibility is a separate release decision: [legacy delivery](openmeter/notification/eventhandler/webhook.go) uses HTTP API payload mappers; [V4 delivery](openmeter/notification/v4/provider/svix/eventmapping.go) sends `{id, event_type, created_at, payload, annotations, rule_snapshot?}`. Reusing an endpoint does not make these envelopes compatible. Agree a compatibility renderer or explicit customer cutover before switching its messages. Historical targeted resends must continue to use the original provider message/payload.

## 5. Small implementation increments and merge gates

| Order | Deliverable | Gate before the next step |
| --- | --- | --- |
| 1 | Inventory and contract mappings: schema/row audit, canonical types/configs, webhook compatibility, routing comparison, worker ownership. | Review mappings and resolve duplicate/orphan data and consumer-visible behavior changes. |
| 2 | Additive schema: new nullable fields, revision/generation defaults, dedupe table. Keep old relations and scheduling fields. | Old binaries still operate with unchanged stored forms; migration SQL and locking impact reviewed. |
| 3 | Compatible V1 readers/writers, service transactions, revision/generation handling, alias writes, and payload/config codecs. | Every active writer preserves new state; rollback target understands both representations. No new routing yet. |
| 4 | Resumable backfills and constraints: type/config/state conversion, alias import, unique delivery pairs. | Counts, content checks, relation parity, and repeated-run checks pass. No unaccounted aliases or histories. |
| 5 | Reconciler/provider adoption and shadow comparison; persist verified provider state and resend baselines. | Existing delivery continues; endpoint projections and wire compatibility are ready; no competing worker ownership. |
| 6 | Consolidate V4 onto shared entities and complete cross-version tests; retire temporary development tables after verification. | V1 support and shared-schema consolidation are complete before merging V4. New production behavior stays gated. |
| 7 | Coordinated Svix routing and service cutover, then staged event-driven reconciliation. | Fence/drain checks, endpoint readback, delivery observation, and recovery tests pass for each cohort. |
| 8 | Cleanup after the rollback window: old scanners, joins, annotation dedupe, compatibility branches, and obsolete schema comments. | No readers/writers or historical API requirements still depend on the removed representation. |

Stages 2–4 cannot rewrite enum values/config shapes while unmodified binaries are still reading them. If mixed deployment cannot be avoided, use additive shadow projections with a single declared source of truth; review that temporary schema before implementation. Do not introduce indefinite bidirectional dual writes.

Rollback before cutover restores the compatible release and old authoritative routing. After canonical messages or system Events exist, reverting to an unmodified legacy binary is unsafe. Keep the compatible reader release as the rollback floor and preserve a per-cohort repair record of DB and remote state. Rolling back SQL does not undo Svix changes or delivered webhooks.

## 6. Verification and unresolved decisions

Migration tests should start from real legacy-format fixtures and cover all four Event types, old/new hash forms, deleted resources, disabled/unassigned Channels, duplicate alias owners, duplicate delivery pairs, broken join relations, and in-flight/resending work. Verify stable IDs/timestamps, JSON numeric precision, secret/header preservation, resumable backfill, transaction rollback, and legacy join visibility.

Run the current service/adapter/consumer regression suites against the shared schema alongside V4 PostgreSQL BDD tests with `-race`. Add live Svix cases for existing endpoint adoption, both routing modes, empty subscriptions, filters cleared and restored on update, unchanged webhook contracts, accepted-message recovery, missing remote history, and resend after an ambiguous response. Verify publication failure still leaves recoverable work and that two worker paths cannot dispatch it independently.

The following decisions are needed before implementation/cutover, not new defaults established by this document:

- **Canonical contracts:** exact per-type names/versions, Rule config conversion, and historical payload mapping. Connect generated contracts to the deferred Registry implementation before enabling producers that require it.
- **V1 visibility and Rule identity:** representation of system/unknown Events, legacy Rule-ID filters, and preservation of V1 webhook payloads. The current V4 model alone cannot supply all of this information.
- **Routing transition:** cohort size, pending-work handling, and acceptance of same-type Rule routing broadening. Validate Svix behavior rather than assuming endpoint filters form an atomic migration across resources.
- **Operational persistence:** Channel sync status/generations, delivery scheduling/deadlines, namespace provider-data ownership, and the checkpoint mechanism for resumable repair.
- **Historical resend:** handling missing provider history and ambiguous legacy resends; do not invent an empty baseline or silently dispatch a new message.

Retention is separate from routing activation, but is mandatory for eventual legacy payload retirement. Use the current retention TODO checklist above; retain the current attempts JSON design until the recorded performance question is revisited.
