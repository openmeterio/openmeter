# Svix provider

Hosted Svix environments must have `enableChannels: true`,
`requireEndpointChannel: false`, and `requireEndpointFilterTypes: false`.
Channels support the no-forwarding sentinel; nonempty subscriptions use
Event-type filters without Svix channels. Configure these prerequisites when
provisioning the environment; the provider does not check or modify them at startup.

OSS Svix v1.105.0 supports channels and Event-type filters as optional endpoint
attributes, but does not expose these environment settings or the environment-export
API. Initialization therefore does not depend on that API.

A Notification namespace is a Svix application. Its Notification ID is the
application UID; the generated application ID is returned separately as
`ProviderData["application_id"]`. User metadata never carries provider data.
Notification owns persistence of these results.

Creation uses UID-based get-or-create, so a retry returns the existing
application without overwriting its configuration. Updates require an existing
application and change only supplied fields. Provided metadata replaces the
complete map; a pointer to a nil or empty map clears old keys, while an omitted
pointer preserves them. Updates leave UID and unrelated settings such as throttling
untouched. Deleting an absent application succeeds.

## Channels

A Channel maps to an endpoint in its namespace's application. Its Channel ID is
the endpoint UID; `ProviderData["endpoint_id"]` carries the generated Svix
ID. Channel creation lazily ensures a missing application using its namespace ID
as UID and name. Existing application metadata is preserved. Channel deletion
never deletes the application. Notification owns local soft deletion.

The registry binds Svix to `Provider[WebhookConfig]`. Creation and updates both
receive typed configuration with `url`, `custom_headers`, and `signing_secret`.
Callers must merge service-level partial updates and supply complete desired state.
The service persists changes; reconciliation is responsible for invoking the
provider. Secrets never appear in ProviderData; configuration types do not
implement encryption or public-response redaction.

The Channel name becomes the endpoint description. Nil or empty subscription
sets stop forwarding. `Disabled` is independent of filtering. Notification supplies concrete Event types; providers do not resolve
patterns. Empty filters use unset `eventTypes` and
`channels: ["__null_channel"]`; no Notification message targets that Svix channel.
Updates use explicit `eventTypes: null` (Svix rejects `[]` on PATCH) and install
the sentinel in the same request. Nonempty filters set `eventTypes` and clear
`channels`, removing the sentinel or legacy Rule IDs without an intermediate
catch-all state. Subscription ordering does not affect equality.

Create retries recover UID conflicts by reconciling the complete desired state.
If creation delegated secret generation to Svix, conflict recovery reads and
preserves that key. Only symmetric HMAC signing secrets are supported; Svix-generated
Ed25519 verification keys are not supported as desired signing secrets. Creation
explicitly sets headers because some Svix servers ignore headers in the create
request. A header failure does not report success.

Channel updates receive full desired state, including a resolved signing secret.
Svix reads endpoint settings, headers and the current secret before mutating.
Only differing fields are patched; matching settings cause no writes. Nil and
empty header maps both clear headers. Redacted headers are replaced because their
values cannot be compared. Equivalent secret prefixes do not cause rotation.
After partial failure, retries skip completed writes when observations confirm
a match. Redacted headers may be written again, including when a previous header
write succeeded but secret rotation failed. `in_sync` confirms all desired managed
settings. Missing endpoints are not recreated by update; deleting an absent
endpoint succeeds. Get reports operation state without comparing desired
configuration.

All provider operations preserve cancellation and deadline errors through
contextual wrapping without classifying them as `ProviderError`. Other SDK
failures are normalized for reconciliation. Cancellation during a multi-step
Channel mutation returns no success result, but earlier remote changes may
already have taken effect; a retry must reconcile the desired state.
The pinned SDK does not expose response headers on errors, so
retryable errors leave `RetryAfter` unset for the reconciler's default backoff.

## Events

Initial delivery creates one Svix message with the Notification Event ID as its
external identity and the canonical versioned Event type. Endpoint configuration
owns fan-out; the supplied destinations describe Notification's tracking set,
not explicit routing. A duplicate Event ID is recovered by reading the existing
message. Acceptance is not delivery success.

Application composition supplies Svix through `provider.RegistryConfig.Webhook`.
`provider.NewRegistry` rejects missing dependencies before exposing providers
through accessors such as `Webhook()`. Use a constructed registry.
`Capabilities()` reports `event_type` routing for initial sends and `native`
resend. Svix targets individual endpoints using the original message, so a
resend does not repeat the initial fan-out.

The webhook envelope contains `id`, `event_type`, `created_at`, raw JSON
`payload`, `annotations`, and an optional root-level `rule_snapshot`. Provider
data and Rule IDs are not exposed. No Registry or domain lookup is performed.

Resend targets each requested endpoint independently and returns partial
outcomes. Notification accepts a resend only when every selected destination is
terminal (`success` or `failed`). Unselected destinations do not block it.

Successful `GetEvent` observations return `last_observed_attempt_at`, the latest
Svix attempt-start timestamp, alongside `dispatch_generation`. Notification
persists this provider-local map under the `"svix"` entry of
`ProviderDataCollection`. A new resend generation freezes the previous
observation as `resend_baseline_at`. Both `ResendEvent` and `GetEvent` reuse that
boundary for the same generation, including after a lost response or restart.

```text
Persisted: generation=1, last_observed_attempt_at=2026-12-10T12:00:00Z
Resend generation=2: Svix accepts attempt B, but the response is lost
GetEvent(generation=2, persisted generation=1 data) returns:
  generation=2
  last_observed_attempt_at=2026-12-10T12:01:00Z
  resend_baseline_at=2026-12-10T12:00:00Z
```

Observation retains all attempts, but only timestamps strictly newer than the
boundary can determine the resend's state. Equal or earlier timestamps are
excluded regardless of attempt ID or list order. With no newer attempt, the
state remains `sending`; continue observation rather than automatically resending.
An empty or older observation does not move the latest timestamp backwards.
Metadata stays constant in size as the attempt history grows.

This relies on new attempts starting later than the completed dispatch's latest
attempt. It uses Svix's timestamps, not Notification's clock. Overlapping or
external resends are unsupported, and equal timestamps cannot establish a new
dispatch. Retry unresolved submissions with the same generation, persisted
input, and caller-supplied idempotency key.

Missing, malformed, zero, or mismatched observation data blocks resend with a
configuration error; observation reports a retryable error. Neither operation
reconstructs a missing boundary from live attempts. Reconciliation owns
persistence, synchronization, scheduling, and timeouts; no persistence callback
or extra checkpoint operation is introduced.

Observation paginates destinations and attempts. Individual endpoint failures
do not discard other observations. Failed attempts with a scheduled next attempt
remain `sending`; canceled attempts map to `failed`. Message and attempt IDs are
returned in their respective ProviderData objects. Attempt response JSON is
limited to 64 KiB; oversized bodies are omitted with `response_truncated` inside
the response object. Svix durations are converted from milliseconds to
`time.Duration` and serialized as nanoseconds under `duration`, matching the V1
storage format. Notification persists this provider-owned JSON without converting it.

Event operation and destination errors wrap their causes with resource context.
Callers use `errors.As` to inspect `ProviderError` classification and `errors.Is`
to detect cancellation or deadline expiry.
Cancellation during per-destination work preserves accumulated results and is
reported on the affected destination, with a nil method-level error. An
interrupted send has an uncertain outcome, not a confirmed rejection.

Event operation spans report method-level failures. Get and resend also create
destination spans, so partial errors remain visible without discarding results.
An OK parent span means the operation returned its results, not that all
destinations succeeded; `notification.destination.error_count` captures that
distinction. Observing a failed delivery successfully is not a tracing error.

Namespace creation, Channel creation, send, and resend inputs accept an optional
`IdempotencyKey`. A supplied key must be nonblank and is passed unchanged to
Svix, including each destination's resend call. Nil leaves key generation to
the SDK; the provider does not generate or derive keys. Event ID remains the
message's external identity independently of its idempotency key.

The SDK reuses the key during its built-in retries; no provider-level retry
loop is added. SDK-generated keys do not provide deduplication across separate
provider calls; callers must supply a stable key when that is required, subject
to Svix's idempotency window. Updates do not accept an explicit key,
including secret rotation. Keys are operation inputs, not resource fields or
ProviderData.

Svix exposes `Name() == "svix"` and uses unprefixed operational keys such as
`application_id`, `endpoint_id`, and `message_id`. Notification supplies only
Svix's data and persists returned maps under the `svix` collection entry. Svix
neither parses ownership prefixes nor merges data belonging to other providers.
