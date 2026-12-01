# Stripe app

Stripe credentials are app-owned secrets. A Stripe app can only persist API-key and webhook-secret
references whose app ID, namespace, and semantic key match the app being created. Secret reads and
updates preserve that ownership rather than allowing callers to combine the namespace, app ID, or
key from different references.

App persistence permits only two credential states: active rows retain both the API-key and
webhook-secret references, while soft-deleted rows retain neither. A deletion transition must set
`deleted_at` and clear both references atomically; partial credential removal is invalid.

This lifecycle makes the nullable-secret migration conditionally irreversible. After a
soft-deleted row exists, its migration cannot be rolled back to `NOT NULL` columns until that row is
purged or both valid secret references are reconstructed. Purging soft-deleted Stripe subtype rows
is the expected rollback preparation because uninstallation intentionally removes the underlying
secrets.

## API key rotation

Rotating a key through an app update persists the new credential reference and restores the app's
`ready` status in the same database transaction. The status update must use the caller's transaction:
the app update already holds the app row lock, so a separate connection would wait on that lock
while preventing the caller from committing.

The same transaction increases `api_key_generation` by one on every rotation and saves the masked
key. Some secret stores overwrite a secret in place and return the same secret ID, so the ID in
`api_key` cannot show that the key changed; the generation always does. It is exposed as
`SecretID.Generation` on the API-key reference, starting at 1 for a new app, so a reader may cache
the key by secret ID and generation. That is only safe because the secret store is written before
the transaction commits: whoever sees the new generation already gets the new key from the store.
The row owns the generation; secret stores pass it through and never set it.

This holds for committed rotations only. If the store write succeeds and the transaction then
fails, the store holds the new key under the unchanged generation: readers with a cached key keep
the old one, while uncached readers get the new one. Retrying the rotation recovers, because it
commits a new generation.

Rotations of one app run one after the other: the adapter locks the `app_stripes` row before it
writes the secret store and holds the lock until commit. Without it two overlapping rotations could
write the store in one order and the row in the other, leaving a masked key that describes a key
the store no longer holds.

The webhook secret is written once at install and never updated. Its reference still carries the
same generation as the API key, so a rotation also refreshes any cached webhook secret.

## Webhook namespace bootstrap

Stripe webhook routes receive a globally unique app ID but no trusted namespace. Resolving the
webhook secret is therefore the deliberate exception to the normal namespace-scoped app lookup:
the adapter resolves the Stripe app by ID, derives its namespace from that row, and uses the pair to
load the app-owned signing secret.

The derived namespace becomes trusted request context only after the Stripe signature has been
verified with that secret. Namespace-free app lookup must not be reused for ordinary authenticated
app operations, where the caller's namespace is already known and must constrain every query.

## Webhook schema version

Each Stripe app records the webhook event set its Stripe endpoint was registered with. Version 1
covers setup-intent and invoice events; version 2 adds payment-intent, credit-note, refund, and
`invoice.finalized` events. New installs persist `appstripe.LatestWebhookSchemaVersion` and register
the full event list. Existing apps stay on version 1 until an operator runs the
`reconcile_webhook_events` action, so any new event handling must tolerate apps that never deliver
those events. Apps behind the latest version surface that action on the API response; executing it
re-registers the endpoint with the full event list and records the latest version.

Version 2 events are currently acknowledged without processing. Stripe disables an endpoint after
sustained non-2xx responses, so a registered event must never be rejected as unsupported.
