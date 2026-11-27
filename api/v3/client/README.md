# OpenMeter Go SDK

Go client for the OpenMeter API — usage metering and billing for
AI and DevTool companies. This package is generated from the OpenMeter
TypeSpec definitions and ships typed request and response models.

> [!IMPORTANT]
> This SDK is a work in progress.
>
> This SDK targets the [OpenMeter API v3](https://openmeter.io/docs/api/v3),
> a rewrite of the OpenMeter API following AIP (API Improvement Proposal)
> standardization.

## Table of Contents

- [Installation](#installation)
- [Initialization](#initialization)
- [Usage](#usage)
- [Available Resources and Operations](#available-resources-and-operations)
  - [Events](#events)
  - [Meters](#meters)
  - [Customers](#customers)
  - [Entitlements](#entitlements)
  - [Grants](#grants)
  - [Subscriptions](#subscriptions)
  - [Apps](#apps)
  - [Billing](#billing)
  - [Invoices](#invoices)
  - [Charges](#charges)
  - [Tax](#tax)
  - [Currencies](#currencies)
  - [Features](#features)
  - [LLMCost](#llmcost)
  - [Plans](#plans)
  - [Addons](#addons)
  - [PlanAddons](#planaddons)
  - [Defaults](#defaults)
  - [EntitlementAccess](#entitlementaccess)
  - [Notifications](#notifications)
- [Error Handling](#error-handling)
- [Pagination and Streaming](#pagination-and-streaming)

## Installation

```bash
go get github.com/openmeterio/openmeter/api/v3/client
```

## Initialization

Create a client with a base URL and an API key. The API key is sent as a
`Bearer` token on every request.

```go
package main

import (
	"log"
	"os"

	"github.com/openmeterio/openmeter/api/v3/client"
)

func main() {
	om, err := openmeter.New(
		"https://openmeter.cloud/api/v3",
		openmeter.WithToken(os.Getenv("OPENMETER_API_KEY")),
	)
	if err != nil {
		log.Fatal(err)
	}

	_ = om
}
```

For region-specific deployments, pass the concrete API base URL for that
region to `New`.

## Usage

Every operation is reachable through a namespaced service on the client and
returns a typed response plus an `error`.

```go
package main

import (
	"context"
	"log"
	"os"

	"github.com/openmeterio/openmeter/api/v3/client"
)

func main() {
	om, err := openmeter.New(
		"https://openmeter.cloud/api/v3",
		openmeter.WithToken(os.Getenv("OPENMETER_API_KEY")),
	)
	if err != nil {
		log.Fatal(err)
	}

	ctx := context.Background()
	meter, err := om.Meters.Create(ctx, openmeter.CreateMeterRequest{
		Name:          "Tokens",
		Key:           "tokens",
		Aggregation:   openmeter.MeterAggregationSum,
		EventType:     "request",
		ValueProperty: openmeter.String("$.tokens"),
	})
	if err != nil {
		log.Fatal(err)
	}

	meters, err := om.Meters.List(ctx, openmeter.MeterListParams{})
	if err != nil {
		log.Fatal(err)
	}

	_, _ = meter, meters
}
```

Operation arguments follow the generated method signature: path parameters
come first, then a typed request body when present, then typed query params
when present.

## Available Resources and Operations

Operations are grouped by resource and exposed as services on the client.
The full call path, HTTP route, and a short description are listed below.

### Events

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Events.List` | `GET /openmeter/events` | List ingested events. |
| `om.Events.IngestEvent` | `POST /openmeter/events` | Ingests an event or batch of events following the CloudEvents specification. |
| `om.Events.IngestEvents` | `POST /openmeter/events` |  |
| `om.Events.IngestEventsJSON` | `POST /openmeter/events` |  |

### Meters

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Meters.Create` | `POST /openmeter/meters` | Create a meter. |
| `om.Meters.Get` | `GET /openmeter/meters/{meterId}` | Get a meter by ID. |
| `om.Meters.List` | `GET /openmeter/meters` | List meters. |
| `om.Meters.Update` | `PUT /openmeter/meters/{meterId}` | Update a meter. |
| `om.Meters.Delete` | `DELETE /openmeter/meters/{meterId}` | Delete a meter. |
| `om.Meters.Query` | `POST /openmeter/meters/{meterId}/query` | Query a meter for usage. Set `Accept: application/json` (the default) to get a structured JSON response. Set `Accept: text/csv` to download the same data as a CSV file suitable for spreadsheets. The CSV columns, in order, are: `from, to, [subject,] [customer_id, customer_key, customer_name,] <dimensions...>, value` The `subject` column is emitted only when `subject` is in the query's `group_by_dimensions`. The three `customer_*` columns are emitted together only when `customer_id` is in the query's `group_by_dimensions`. |
| `om.Meters.QueryCSV` | `POST /openmeter/meters/{meterId}/query` |  |
| `om.Meters.QueryCSVStream` | `POST /openmeter/meters/{meterId}/query` | Streaming variant of `QueryCSV` returning an `io.ReadCloser`. |

### Customers

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Customers.Create` | `POST /openmeter/customers` |  |
| `om.Customers.Get` | `GET /openmeter/customers/{customerId}` |  |
| `om.Customers.List` | `GET /openmeter/customers` |  |
| `om.Customers.Upsert` | `PUT /openmeter/customers/{customerId}` |  |
| `om.Customers.Delete` | `DELETE /openmeter/customers/{customerId}` |  |
| `om.Customers.Billing.Get` | `GET /openmeter/customers/{customerId}/billing` |  |
| `om.Customers.Billing.Update` | `PUT /openmeter/customers/{customerId}/billing` | Update billing data while preserving the current profile selection when billing_profile is omitted or null. Use the dedicated billing profile endpoint to remove the selection. |
| `om.Customers.Billing.UpdateProfile` | `PUT /openmeter/customers/{customerId}/billing/profile` | Set the customer's explicit billing profile selection. Omitting billing_profile or setting it to null removes the selection and uses the current namespace default. |
| `om.Customers.Billing.UpdateAppData` | `PUT /openmeter/customers/{customerId}/billing/app-data` |  |
| `om.Customers.Billing.CreateStripeCheckoutSession` | `POST /openmeter/customers/{customerId}/billing/stripe/checkout-sessions` | Create a [Stripe Checkout Session](https://docs.stripe.com/payments/checkout) for the customer. Creates a Checkout Session for collecting payment method information from customers. The session operates in "setup" mode, which collects payment details without charging the customer immediately. The collected payment method can be used for future subscription billing. For hosted checkout sessions, redirect customers to the returned URL. For embedded sessions, use the client_secret to initialize Stripe.js in your application. |
| `om.Customers.Billing.CreateStripePortalSession` | `POST /openmeter/customers/{customerId}/billing/stripe/portal-sessions` | Create Stripe Customer Portal Session. Useful to redirect the customer to the Stripe Customer Portal to manage their payment methods, change their billing address and access their invoice history. Only returns URL if the customer billing profile is linked to a stripe app and customer. |
| `om.Customers.Entitlements.Create` | `POST /openmeter/customers/{customerId}/entitlements` | Create an entitlement for the customer. A customer can have only one active entitlement per feature. The feature must be compatible with the entitlement type. Entitlements cannot be modified after creation, only deleted. |
| `om.Customers.Entitlements.Override` | `PUT /openmeter/customers/{customerId}/entitlements/{entitlementId}/override` | Override an entitlement of the customer with a new one. The referenced entitlement ends and the new one starts at the same instant, so access continues without a gap. Both must belong to the same feature. Use this for upgrades and downgrades. Fails if the referenced entitlement does not exist, is deleted, or is no longer active. |
| `om.Customers.Entitlements.GetHistory` | `GET /openmeter/customers/{customerId}/entitlements/{entitlementId}/history` | Get the balance and usage history of a metered entitlement. The queried range may span multiple usage periods. `windowed_history` groups usage into windows of the requested size and reports the balance at the start of each window. `burndown_history` lists the periods in which grants were consumed in a fixed order, together with the usage taken from each grant. |
| `om.Customers.Entitlements.Get` | `GET /openmeter/customers/{customerId}/entitlements/{entitlementId}` | Get an entitlement of the customer by ID. For checking entitlement access, use the entitlement access endpoints instead. |
| `om.Customers.Entitlements.List` | `GET /openmeter/customers/{customerId}/entitlements` | List the entitlements of the customer that are active at the time of the request. For checking entitlement access, use the entitlement access endpoints instead. |
| `om.Customers.Entitlements.ResetUsage` | `POST /openmeter/customers/{customerId}/entitlements/{entitlementId}/reset` | Reset the usage of a metered entitlement. The reset starts a new usage period: usage is zeroed and grants roll over according to their rollover settings. Usage is reset automatically at the end of each usage period. Use this operation to reset it earlier, for example to align the entitlement with the customer's billing period. The usage period anchor can be moved at the same time. |
| `om.Customers.Entitlements.Delete` | `DELETE /openmeter/customers/{customerId}/entitlements/{entitlementId}` | Deletes the entitlement and revokes access to its feature. A customer can hold only one active entitlement per feature, so migrating a feature requires deleting the previous entitlement first. Deletion sets the `deleted_at` timestamp instead of removing history. Access and status queries for earlier points in time still treat the entitlement as active, so access changes are never retroactive. |
| `om.Customers.Entitlements.Grants.Create` | `POST /openmeter/customers/{customerId}/entitlements/{entitlementId}/grants` | Issue a grant for a metered entitlement of the customer. Boolean and static entitlements cannot have grants, so the request is rejected for them. Grants are immutable. The amount is added to the balance from `effective_at`, which cannot be earlier than the start of the current usage period. |
| `om.Customers.Entitlements.Grants.List` | `GET /openmeter/customers/{customerId}/entitlements/{entitlementId}/grants` | List the grants issued for an entitlement of the customer. Grants only exist for metered entitlements, so the list is empty for boolean and static entitlements. Deleted grants are excluded unless `include_deleted` is set. Voided and expired grants are always included, as they are part of the balance history. |
| `om.Customers.Credits.Grants.Create` | `POST /openmeter/customers/{customerId}/credits/grants` | Create a new credit grant. A credit grant represents an allocation of prepaid credits to a customer. |
| `om.Customers.Credits.Grants.Get` | `GET /openmeter/customers/{customerId}/credits/grants/{creditGrantId}` | Get a credit grant. |
| `om.Customers.Credits.Grants.List` | `GET /openmeter/customers/{customerId}/credits/grants` | List credit grants. |
| `om.Customers.Credits.Grants.Void` | `POST /openmeter/customers/{customerId}/credits/grants/{creditGrantId}/void` | Void a credit grant, forfeiting the remaining unused balance. Voiding is a forward-looking, irreversible operation. Credits already consumed by usage remain unaffected — only the remaining balance is forfeited. The grant reads as `voided` status afterwards. Payment state is not adjusted when `payment_adjustment` is `none`, so invoice-backed or externally collected payments may still collect the original amount. Only `active` grants can be voided; voiding a pending, expired, or fully consumed grant returns a conflict. Retrying a successful void is an idempotent success. |
| `om.Customers.Credits.Grants.UpdateExternalSettlement` | `POST /openmeter/customers/{customerId}/credits/grants/{creditGrantId}/settlement/external` | Update the payment settlement status of an externally funded credit grant. Use this endpoint to synchronize the payment state of an external payment with the system so that revenue recognition and credit availability work as expected. |
| `om.Customers.Credits.Balance.Get` | `GET /openmeter/customers/{customerId}/credits/balance` | Get a credit balance. |
| `om.Customers.Credits.Adjustments.Create` | `POST /openmeter/customers/{customerId}/credits/adjustments` | A credit adjustment can be used to make manual adjustments to a customer's credit balance. Supported use-cases: - Usage correction |
| `om.Customers.Credits.Transactions.List` | `GET /openmeter/customers/{customerId}/credits/transactions` | List credit transactions for a customer. Returns an immutable, chronological record of credit movements: funded credits and consumed credits. Transactions are returned in reverse chronological order by default. |
| `om.Customers.Charges.List` | `GET /openmeter/customers/{customerId}/charges` | List customer charges. Returns the customer's charges that are represented as either flat fee or usage-based charges. |
| `om.Customers.Charges.Create` | `POST /openmeter/customers/{customerId}/charges` | Create customer charge. |
| `om.Customers.Charges.Invoice` | `POST /openmeter/customers/{customerId}/charges/invoice` | Invoice a customer's charges outside the normal billing cycle. Collection alignment is bypassed. The customer's progressive billing setting applies unless explicitly overridden. All eligible pending lines are considered. Returns the created standard invoices, one per collected currency. Lines blocked by their owning engine remain pending. If all eligible lines are blocked or no lines are eligible, returns a validation error. |

### Entitlements

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Entitlements.ListCustomerAccess` | `GET /openmeter/customers/{customerId}/entitlement-access` |  |
| `om.Entitlements.GetCustomerAccess` | `GET /openmeter/customers/{customerId}/entitlement-access/features/{featureKey}` | Get the customer's access to a single feature. |
| `om.Entitlements.GetCustomerValueByFeatureKey` | `GET /openmeter/customers/{customerId}/entitlement-access/features/{featureKey}/value` | Get the customer's entitlement value for a feature at a point in time. Without an active entitlement, the result denies access and omits the type. |
| `om.Entitlements.List` | `GET /openmeter/entitlements` | List the active entitlements of all customers. Intended for administrative use. To list the entitlements of a single customer, use the customer entitlements endpoints; to check entitlement access, use the entitlement access endpoints. |
| `om.Entitlements.Get` | `GET /openmeter/entitlements/{entitlementId}` | Get an entitlement by ID. To check entitlement access, use the entitlement access endpoints instead. |
| `om.Entitlements.GetCustomerValue` | `GET /openmeter/customers/{customerId}/entitlements/{entitlementId}/value` | Get the customer's access through a single entitlement, optionally evaluated at a point in time. |

### Grants

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Grants.List` | `GET /openmeter/grants` | List the grants of all customers and entitlements. To list the grants of a single entitlement, use the customer entitlement grants endpoint. Deleted grants are excluded unless `include_deleted` is set. Voided and expired grants are always included, as they are part of the balance history. |
| `om.Grants.Void` | `DELETE /openmeter/grants/{grantId}` | Void a grant so it no longer adds to the balance. Usage already deducted from the grant is kept. |

### Subscriptions

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Subscriptions.Create` | `POST /openmeter/subscriptions` |  |
| `om.Subscriptions.List` | `GET /openmeter/subscriptions` |  |
| `om.Subscriptions.Get` | `GET /openmeter/subscriptions/{subscriptionId}` |  |
| `om.Subscriptions.Cancel` | `POST /openmeter/subscriptions/{subscriptionId}/cancel` | Cancels the subscription. Will result in a scheduling conflict if there are other subscriptions scheduled to start after the cancelation time. |
| `om.Subscriptions.UnscheduleCancelation` | `POST /openmeter/subscriptions/{subscriptionId}/unschedule-cancelation` | Unschedules the subscription cancelation. |
| `om.Subscriptions.Unschedule` | `POST /openmeter/subscriptions/{subscriptionId}/unschedule` | Deletes a scheduled subscription that has not yet become active, removing it and resolving any scheduling conflict it was holding. This is distinct from canceling: cancel ends a running subscription, whereas unscheduling removes a not-yet-active one. Only scheduled subscriptions can be unscheduled; unscheduling an active or already-started subscription is rejected. |
| `om.Subscriptions.Restore` | `POST /openmeter/subscriptions/{subscriptionId}/restore` | Restores the subscription by deleting any later-scheduled successor subscriptions and continuing this one indefinitely. This is the inverse of a future-dated change, which schedules a successor. Restore is not available when multi-subscription is enabled. |
| `om.Subscriptions.Change` | `POST /openmeter/subscriptions/{subscriptionId}/change` | Closes a running subscription and starts a new one according to the specification. Can be used for upgrades, downgrades, and plan changes. |
| `om.Subscriptions.Migrate` | `POST /openmeter/subscriptions/{subscriptionId}/migrate` | Migrates to a later version of the current plan. With starting_phase omitted and billing_anchor omitted or unchanged, migration amends the subscription in place: unchanged items retain their service periods and both response entries have the same ID. Existing addons must remain compatible with the target plan. Incompatible phase timelines or billing settings return an error. Providing starting_phase or a different billing_anchor explicitly requests replacement, which resets the phase timeline, may produce billing adjustments, and does not transfer addons. Custom subscriptions cannot be migrated. |
| `om.Subscriptions.Edit` | `POST /openmeter/subscriptions/{subscriptionId}/edit` | Edits a running subscription by applying an ordered batch of customizations (adding or removing items, adding, removing, or stretching phases, or unscheduling a pending edit). The changes may take effect immediately or at the next billing cycle. Subscriptions that have add-ons cannot be edited. |
| `om.Subscriptions.CreateAddon` | `POST /openmeter/subscriptions/{subscriptionId}/addons` | Add add-on to a subscription. |
| `om.Subscriptions.ListAddons` | `GET /openmeter/subscriptions/{subscriptionId}/addons` | List the add-ons of a subscription. |
| `om.Subscriptions.GetAddon` | `GET /openmeter/subscriptions/{subscriptionId}/addons/{subscriptionAddonId}` | Get an add-on association for a subscription. |
| `om.Subscriptions.UpdateAddon` | `PATCH /openmeter/subscriptions/{subscriptionId}/addons/{subscriptionAddonId}` | Update a subscription add-on. Only the quantity is mutable; the timing controls when the new quantity takes effect. A new entry is appended to the add-on's timeline. |

### Apps

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Apps.List` | `GET /openmeter/apps` | List installed apps. |
| `om.Apps.Get` | `GET /openmeter/apps/{appId}` | Get an installed app. |
| `om.Apps.Uninstall` | `DELETE /openmeter/apps/{appId}` | Uninstall an app by ID. |
| `om.Apps.Update` | `PUT /openmeter/apps/{appId}` | Update an installed app. |
| `om.Apps.ExecuteAction` | `POST /openmeter/apps/{appId}/action` | Execute an operator action on an installed app. The action must be listed in the app's `actions`; otherwise the request is rejected. |
| `om.Apps.ListCatalog` | `GET /openmeter/app-catalog` | List available apps. |
| `om.Apps.GetCatalogItem` | `GET /openmeter/app-catalog/{appType}` | Get an app catalog item by type. |
| `om.Apps.Install` | `POST /openmeter/app-catalog/install` | Install an app from the catalog. |

### Billing

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Billing.ListProfiles` | `GET /openmeter/profiles` | List billing profiles. |
| `om.Billing.CreateProfile` | `POST /openmeter/profiles` | Create a new billing profile. Billing profiles contain the settings for billing and controls invoice generation. An organization can have multiple billing profiles defined. A billing profile is linked to a specific app. This association is established during the billing profile's creation and remains immutable. |
| `om.Billing.GetProfile` | `GET /openmeter/profiles/{id}` | Get a billing profile. |
| `om.Billing.UpdateProfile` | `PUT /openmeter/profiles/{id}` | Update a billing profile. |
| `om.Billing.DeleteProfile` | `DELETE /openmeter/profiles/{id}` | Delete a billing profile. Only such billing profiles can be deleted that are: - not the default profile - not pinned to any customer using customer overrides - only have finalized invoices |

### Invoices

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Invoices.List` | `GET /openmeter/billing/invoices` | List billing invoices. Returns a page of invoices. Gathering invoices are never included. Use `filter` to narrow by status, customer, dates, or service period start. Use `sort` to control ordering. |
| `om.Invoices.Get` | `GET /openmeter/billing/invoices/{invoiceId}` | Get a billing invoice by ID. Returns the full invoice resource including line items, status details, totals, and workflow configuration snapshot. |
| `om.Invoices.Update` | `PUT /openmeter/billing/invoices/{invoiceId}` | Update a billing invoice. Only the mutable fields of the invoice can be edited: description, labels, supplier, customer, workflow settings, and top-level lines. Top-level lines are matched by `id`; lines without an `id` are created, and existing lines omitted from `lines` are deleted. Detailed (child) lines are always computed and cannot be edited directly. Only invoices in draft status can be updated. |
| `om.Invoices.Delete` | `DELETE /openmeter/billing/invoices/{invoiceId}` | Delete a billing invoice. Only standard invoices in draft status can be deleted. Deleting an invoice will also delete all associated line items and workflow configuration. |
| `om.Invoices.Advance` | `POST /openmeter/billing/invoices/{invoiceId}/advance` | Advance a billing invoice. Advances the invoice to the next workflow state. The next state is determined by the invoice's current status and workflow configuration. Only invoices in draft or issued status can be advanced. |
| `om.Invoices.Approve` | `POST /openmeter/billing/invoices/{invoiceId}/approve` | Approve a billing invoice. This call instantly sends the invoice to the customer using the configured billing profile app. This call is valid in two invoice statuses: - draft: the invoice will be sent to the customer, the invoice state becomes issued - manual_approval_needed: the invoice will be sent to the customer, the invoice state becomes issued |
| `om.Invoices.Retry` | `POST /openmeter/billing/invoices/{invoiceId}/retry` | Retry sending a billing invoice. Retry advancing the invoice after a failed attempt. The action can be called when the invoice's statusDetails' actions field contain the "retry" action. |
| `om.Invoices.SnapshotQuantities` | `POST /openmeter/billing/invoices/{invoiceId}/snapshot-quantities` | Snapshot quantities for usage-based line items. This call will snapshot the quantities for all usage based line items in the invoice. This call is only valid in draft.waiting_for_collection status, where the collection period can be skipped using this action. |

### Charges

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Charges.Get` | `GET /openmeter/charges/{chargeId}` | Get a flat fee or usage-based charge by ID. Deleted charges are returned with their status and realization history. |
| `om.Charges.List` | `GET /openmeter/charges` | List charges. Returns the charges of every customer that are represented as either flat fee or usage-based charges. |

### Tax

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Tax.CreateCode` | `POST /openmeter/tax-codes` |  |
| `om.Tax.GetCode` | `GET /openmeter/tax-codes/{taxCodeId}` |  |
| `om.Tax.ListCodes` | `GET /openmeter/tax-codes` |  |
| `om.Tax.UpsertCode` | `PUT /openmeter/tax-codes/{taxCodeId}` |  |
| `om.Tax.DeleteCode` | `DELETE /openmeter/tax-codes/{taxCodeId}` |  |

### Currencies

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Currencies.List` | `GET /openmeter/currencies` | List currencies supported by the billing system. |
| `om.Currencies.CreateCustomCurrency` | `POST /openmeter/currencies/custom` | Create a custom currency. This operation allows defining your own custom currency for billing purposes. |
| `om.Currencies.GetCustomCurrency` | `GET /openmeter/currencies/custom/{currencyId}` | Get a custom currency. |
| `om.Currencies.ListCostBases` | `GET /openmeter/currencies/custom/{currencyId}/cost-bases` | List cost bases for a currency. For custom currencies, there can be multiple cost bases with different `effective_from` dates. |
| `om.Currencies.CreateCostBasis` | `POST /openmeter/currencies/custom/{currencyId}/cost-bases` | Create a cost basis for a currency. |

### Features

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Features.List` | `GET /openmeter/features` | List all features. |
| `om.Features.Create` | `POST /openmeter/features` | Create a feature. |
| `om.Features.Get` | `GET /openmeter/features/{featureId}` | Get a feature by id. |
| `om.Features.Update` | `PATCH /openmeter/features/{featureId}` | Update a feature by id. Currently only the unit_cost field can be updated. |
| `om.Features.Delete` | `DELETE /openmeter/features/{featureId}` | Delete a feature by id. |
| `om.Features.QueryCost` | `POST /openmeter/features/{featureId}/cost/query` | Query the cost of a feature. |

### LLMCost

| Method | HTTP | Description |
| --- | --- | --- |
| `om.LLMCost.ListPrices` | `GET /openmeter/llm-cost/prices` | List global LLM cost prices. Returns prices with overrides applied if any. |
| `om.LLMCost.GetPrice` | `GET /openmeter/llm-cost/prices/{priceId}` | Get a specific LLM cost price by ID. Returns the price with overrides applied if any. |
| `om.LLMCost.ListOverrides` | `GET /openmeter/llm-cost/overrides` | List per-namespace price overrides. |
| `om.LLMCost.CreateOverride` | `POST /openmeter/llm-cost/overrides` | Create a per-namespace price override. |
| `om.LLMCost.DeleteOverride` | `DELETE /openmeter/llm-cost/overrides/{priceId}` | Delete a per-namespace price override. |

### Plans

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Plans.List` | `GET /openmeter/plans` | List all plans. |
| `om.Plans.Create` | `POST /openmeter/plans` | Create a new plan. |
| `om.Plans.Update` | `PUT /openmeter/plans/{planId}` | Update a plan by id. |
| `om.Plans.Get` | `GET /openmeter/plans/{planId}` | Get a plan by id. |
| `om.Plans.Delete` | `DELETE /openmeter/plans/{planId}` | Delete a plan by id. |
| `om.Plans.Archive` | `POST /openmeter/plans/{planId}/archive` | Archive a plan version. |
| `om.Plans.Publish` | `POST /openmeter/plans/{planId}/publish` | Publish a plan version. |

### Addons

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Addons.List` | `GET /openmeter/addons` | List all add-ons. |
| `om.Addons.Create` | `POST /openmeter/addons` | Create a new add-on. |
| `om.Addons.Update` | `PUT /openmeter/addons/{addonId}` | Update an add-on by id. |
| `om.Addons.Get` | `GET /openmeter/addons/{addonId}` | Get add-on by id. |
| `om.Addons.Delete` | `DELETE /openmeter/addons/{addonId}` | Soft delete add-on by id. |
| `om.Addons.Archive` | `POST /openmeter/addons/{addonId}/archive` | Archive an add-on version. |
| `om.Addons.Publish` | `POST /openmeter/addons/{addonId}/publish` | Publish an add-on version. |

### PlanAddons

| Method | HTTP | Description |
| --- | --- | --- |
| `om.PlanAddons.List` | `GET /openmeter/plans/{planId}/addons` | List add-ons associated with a plan. |
| `om.PlanAddons.Create` | `POST /openmeter/plans/{planId}/addons` | Add an add-on to a plan. |
| `om.PlanAddons.Get` | `GET /openmeter/plans/{planId}/addons/{planAddonId}` | Get an add-on association for a plan. |
| `om.PlanAddons.Update` | `PUT /openmeter/plans/{planId}/addons/{planAddonId}` | Update an add-on association for a plan. |
| `om.PlanAddons.Delete` | `DELETE /openmeter/plans/{planId}/addons/{planAddonId}` | Remove an add-on from a plan. |

### Defaults

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Defaults.GetOrganizationTaxCodes` | `GET /openmeter/defaults/tax-codes` |  |
| `om.Defaults.UpdateOrganizationTaxCodes` | `PUT /openmeter/defaults/tax-codes` |  |

### EntitlementAccess

| Method | HTTP | Description |
| --- | --- | --- |
| `om.EntitlementAccess.Query` | `POST /openmeter/entitlement-access/query` | Query feature access for a list of customers. The endpoint resolves each provided identifier to a customer and returns the access status for the requested features, plus optional credit balance availability. _Designed to be called on a fixed refresh interval and the query response is intended to be cached._ |

### Notifications

| Method | HTTP | Description |
| --- | --- | --- |
| `om.Notifications.ListBillingChannels` | `GET /openmeter/notification/channels` | List notification channels, by creation time then id. Oldest first unless `sort` says otherwise. |
| `om.Notifications.CreateBillingChannel` | `POST /openmeter/notification/channels` | Create a notification channel. The response holds the desired state; the delivery provider is provisioned asynchronously and `status` shows its progress. |
| `om.Notifications.GetBillingChannel` | `GET /openmeter/notification/channels/{notificationChannelId}` | Get a notification channel by id. Deleted channels are returned too. |
| `om.Notifications.UpdateBillingChannel` | `PUT /openmeter/notification/channels/{notificationChannelId}` | Replace a notification channel by id. The type cannot change. Replacing a deleted channel is rejected as gone. |
| `om.Notifications.DeleteBillingChannel` | `DELETE /openmeter/notification/channels/{notificationChannelId}` | Delete a notification channel by id and return it. Deletion is soft and asynchronous: the response is `202` while the delivery provider has not confirmed it and `200` once the channel is deleted. Repeating the request is safe. |
| `om.Notifications.ListBillingRules` | `GET /openmeter/notification/rules` | List notification rules, by creation time then id. Oldest first unless `sort` says otherwise. |
| `om.Notifications.CreateBillingRule` | `POST /openmeter/notification/rules` | Create a notification rule. |
| `om.Notifications.GetBillingRule` | `GET /openmeter/notification/rules/{notificationRuleId}` | Get a notification rule by id. |
| `om.Notifications.UpdateBillingRule` | `PUT /openmeter/notification/rules/{notificationRuleId}` | Replace a notification rule by id. Every mutable field is replaced and the revision increases. |
| `om.Notifications.DeleteBillingRule` | `DELETE /openmeter/notification/rules/{notificationRuleId}` | Delete a notification rule by id. Deletion is soft and does not touch historical events or channel filters. |
| `om.Notifications.ListBillingEvents` | `GET /openmeter/notification/events` | List notification events, by creation time then id. Newest first unless `sort` says otherwise. |
| `om.Notifications.GetBillingEvent` | `GET /openmeter/notification/events/{notificationEventId}` | Get a notification event by id, with the delivery status of every channel. |
| `om.Notifications.ResendBillingEvent` | `POST /openmeter/notification/events/{notificationEventId}/resend` | Resend a notification event to its channels. Delivery is asynchronous: the request resets the selected deliveries and returns immediately. The selection is all-or-nothing: a channel without a delivery for the event is not found, and a delivery that has not finished is a conflict. |
| `om.Notifications.ListBillingEventTypes` | `GET /openmeter/notification/event-types` | List the notification event types, without their JSON Schemas. Event types are the same in every namespace. Deprecated event types stay listed. |
| `om.Notifications.GetBillingEventType` | `GET /openmeter/notification/event-types/{notificationEventType}` | Get a notification event type with the JSON Schemas of its payload and rule configuration. |
| `om.Notifications.TestBillingEventType` | `POST /openmeter/notification/event-types/{notificationEventType}/test` | Send a test notification event of the given type. The event carries a generated payload, is persisted and routed to the channels like any other event, and is listed with the other events. |

## Error Handling

A non-2xx response returns an `*APIError` carrying the problem-details
fields (`StatusCode`, `Status`, `Type`, `Title`, `Detail`, `Instance`) from
the response where available. Client-side validation errors such as an empty
path ID are returned before any HTTP request is made.

```go
package main

import (
	"context"
	"errors"
	"log"

	"github.com/openmeterio/openmeter/api/v3/client"
)

func main() {
	om, err := openmeter.New("https://openmeter.cloud/api/v3", openmeter.WithToken("om_..."))
	if err != nil {
		log.Fatal(err)
	}

	_, err = om.Meters.Get(context.Background(), "unknown")
	if err != nil {
		var apiErr *openmeter.APIError
		if errors.As(err, &apiErr) {
			log.Printf("%d %s %s", apiErr.StatusCode, apiErr.Title, apiErr.Type)
			return
		}
		log.Fatal(err)
	}
}
```

## Pagination and Streaming

Paginated list operations also emit `ListAll` helpers that return
`iter.Seq2[T, error]`. Text responses such as meter CSV export emit a byte
returning method and a `Stream` variant for callers that want an
`io.ReadCloser`.

Cursor-paginated responses report their position as `Next` and `Previous`
on `CursorMetaPage`. Both are opaque cursor tokens: pass them back verbatim
as the `page[after]` / `page[before]` query parameters
(`CursorPageParams.After` / `CursorPageParams.Before`); do not parse or
construct them.

Iterating with `Before` set walks pages backward while the items within
each page stay in forward order, so the resulting stream is not globally
sorted.

```go
for meter, err := range om.Meters.ListAll(ctx, openmeter.MeterListParams{}) {
	if err != nil {
		log.Fatal(err)
	}
	log.Println(meter.Key)
}

stream, err := om.Meters.QueryCSVStream(ctx, "meter-id", openmeter.MeterQueryRequest{})
if err != nil {
	log.Fatal(err)
}
defer stream.Close()
```
