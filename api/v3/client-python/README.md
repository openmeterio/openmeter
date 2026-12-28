# OpenMeter Python SDK

Python client for the [OpenMeter API v3](https://openmeter.io/docs/api/v3). It has a synchronous and an asynchronous client built on [httpx](https://www.python-httpx.org), and [Pydantic](https://docs.pydantic.dev) models for every request and response.

> [!IMPORTANT]
> This SDK is a work in progress. It exposes the same operations, under the same names, as the Go SDK in `api/v3/client`.

It needs Python 3.10 or newer. The package is called `openmeter-v3` and is imported as `openmeter_v3`. It is not published yet, so install it from a checkout of this repository:

```bash
pip install ./api/v3/client-python
```

## Usage

Create a client with the API base URL and an API key. The key is sent as a bearer token with every request.

```python
import os

from openmeter_v3 import Client, models

client = Client("https://openmeter.cloud/api/v3", token=os.environ["OPENMETER_API_KEY"])

meter = client.meters.create(
    models.CreateMeterRequest(
        key="tokens_total",
        name="AI token usage",
        aggregation="sum",
        event_type="prompt",
        value_property="$.tokens",
        dimensions={"model": "$.model"},
    )
)

client.events.ingest_event(
    models.Event(
        id="5c10fade-1c9e-4d6c-8275-c52c36731d3c",
        source="my-service",
        type="prompt",
        subject="customer-1",
        data={"tokens": "1200", "model": "gpt-4"},
    )
)

usage = client.meters.query(meter.id, models.MeterQueryRequest(group_by_dimensions=["model"]))
for row in usage.data:
    print(row.dimensions, row.value)
```

Events are processed in the background, so a query sent right after `ingest_event` can come back without the new event. It shows up a moment later. Send many events in one request with `client.events.ingest_events([event, ...])`.

A query can also take a time range, a granularity (`PT1M`, `PT1H`, `P1D` or `P1M`) and filters. A query filter has no short form: every dimension takes a `QueryFilterStringMapItem`. A name that is a keyword in Python ends in an underscore, such as `from_`.

```python
from datetime import datetime, timezone

january = models.MeterQueryRequest(
    from_=datetime(2026, 1, 1, tzinfo=timezone.utc),
    to=datetime(2026, 2, 1, tzinfo=timezone.utc),
    granularity="P1D",
    filters=models.MeterQueryFilters(dimensions={"model": models.QueryFilterStringMapItem(eq="gpt-4")}),
)
usage = client.meters.query(meter.id, january)
```

Create one client and reuse it, because it keeps connections open between calls. Close it with `client.close()` when you are done, or create it in a `with` block, which closes it for you. The examples below reuse `client` and `meter`.

Konnect regions and self-hosted deployments use their own base URL, for example `https://eu.api.konghq.com/v3` or `http://localhost:8888/api/v3`.

Resources are attributes of the client, and nested resources follow the URL: `client.customers.credits.grants.create(customer_id, ...)`. Arguments come in the order path parameters, request body, then keyword-only query parameters.

The [Go SDK README](../client/README.md#available-resources-and-operations) lists every operation. The Python name is the Go name in snake case: `om.Customers.Entitlements.ResetUsage` is `client.customers.entitlements.reset_usage`. To check whether a customer has access to a feature, call `client.entitlements.get_customer_access(customer_id, feature_key)`.

Operations the API marks internal live under `client.internal`, for example `client.internal.notifications.list_billing_rules()`. They are not part of the stable API and can change without notice. The Go table does not mark them, so a name from it that is missing on the client is found there. The TypeScript SDK separates them the same way, and [its README](../../spec/packages/aip-client-javascript/README.md#internal-operations) lists them.

Many of the other operations are still under development and can change too. The OpenAPI document, `api/v3/openapi.yaml`, marks each of them with `x-unstable`.

### Async

`AsyncClient` has the same resources and methods. Calls are awaited, and `list_all` methods return async iterators.

```python
import asyncio
import os

from openmeter_v3 import AsyncClient


async def main() -> None:
    async with AsyncClient("https://openmeter.cloud/api/v3", token=os.environ["OPENMETER_API_KEY"]) as client:
        page = await client.meters.list()
        print([meter.key for meter in page.data])
        async for customer in client.customers.list_all():
            print(customer.key)


asyncio.run(main())
```

An `AsyncClient` can be shared between tasks, but it belongs to the event loop that first used it. Create it inside the coroutine you pass to `asyncio.run()`. A client made at module level and used under a second `asyncio.run()` can fail with `RuntimeError: Event loop is closed`.

## Pagination, sorting and filtering

A `list` method returns one page. Its `list_all` twin walks every page and yields the items one by one, requesting the next page only when the loop gets there.

```python
from openmeter_v3 import PageParams, models

page = client.meters.list(page=PageParams(size=50, number=2), sort="created_at desc")
print(page.meta.page.total)

recent = models.ListMetersParamsFilter(name=models.StringFieldFilterObject(contains="token"))
for meter in client.meters.list_all(filter=recent):
    print(meter.key)
```

In a list filter, a field takes a plain value for an exact match, or an object with an operator such as `contains`, `oeq` or `exists`. `sort` is a field name, optionally followed by `asc` or `desc`.

`list_all` asks for 100 items per page unless your `page` sets a size or a number. A numbered list shifts when items are added or removed during the walk. To delete what you list, collect it first: `for meter in list(client.meters.list_all()): ...`.

Events, credit transactions and notification event types use cursors instead of page numbers, and they take their own page class: `page=models.ListEventsPage(size=50)` for events, and `page=models.CursorPaginationQueryPage(size=50)` for the other two. Their `list_all` raises `TypeError` for a `PageParams`, but `list` sends it unchecked. `list_all` follows `meta.page.next`. To continue a walk later, keep the `meta.page.next` of the last page you handled and pass it as `after`. Credit transactions and notification event types can also be walked backward: pass `page=models.CursorPaginationQueryPage(before=cursor)` and `list_all` follows `meta.page.previous`, while the items inside each page keep their forward order. The events list only goes forward.

One `list_all` call reads at most 10,000 pages and then raises `OpenMeterError`, so a server that never ends its list cannot keep the loop running. At 100 items per page that is one million items. To read more events, split the walk by time: `filter=models.ListEventsParamsFilter(time=models.DateTimeFieldFilterObject(gte=start, lt=end))`.

## Models

Requests and responses are Pydantic models from `openmeter_v3.models`.

A misspelled field name raises `pydantic.ValidationError` when you build a model, so a typo cannot silently drop a value from a request. `model_copy(update=...)` refuses a name that is not a field with a `ValueError`, and it takes Python names only, such as `from_`. The tag of a union is the exception: `{"type": "manaul", ...}` passed as a dict is kept as an `UnknownVariant` (see below) and the server refuses it. Build union members from their model class, such as `models.FeatureManualUnitCost(amount="0.05")`, and the tag is set for you.

Text given to `model_validate_json` is read the way a response is: unknown fields in it are ignored, and a `null` in place of a required list or map is read as an empty one (an optional one stays `None`). To build a request from JSON you wrote yourself, parse it first: `models.UpdateFeatureRequest.model_validate(json.loads(text))` refuses a misspelled field. A field given under both of its names, such as `from` and `from_`, is refused too.

An optional request field you never set is left out of the request. A required field that has a default, such as `Event.specversion`, is sent with it. `None` means the same as not setting the field, except on the few fields the API can clear: `UpdateFeatureRequest(unit_cost=None)` sends `null` and clears the unit cost, and `UpdateFeatureRequest()` leaves it alone. Such a field is marked `"nullable": True` in `models.py`. In the app data of a customer, `stripe=None` removes the Stripe data and `external_invoicing=None` removes the external invoicing data, so leave these fields out when you have no value for them.

`model_dump()` and `model_dump_json()` follow the same rule for every model, responses included: a field that is `None` is left out, unless the API can clear it and it was set to `None` or arrived as `null`. So `meter.model_dump()["description"]` raises `KeyError` for a meter without a description. Read the attribute instead, or use `dict(meter)`, which keeps every field and leaves nested models as they are.

`features.update` sends a PATCH, which changes only the fields you send. Most other `update` and `upsert` methods send a PUT, which replaces the resource, so a field you leave out may be cleared. `meters.update(id, UpdateMeterRequest(name="New name"))` renames the meter and removes its dimensions and labels. To change one field, start from the resource as it is:

```python
meter = client.meters.get(meter.id)
request = models.UpdateMeterRequest.model_validate_json(meter.model_dump_json())
request.name = "New name"
client.meters.update(meter.id, request)
```

The copy keeps the fields both models have and drops the rest, such as `id` and `created_at`.

A field the API fills in itself and refuses in a request, such as the resolved `pricing` of an LLM unit cost, is left out of request bodies. So a nested model taken from a response, such as `feature.unit_cost`, can be sent back as it is.

Decimal amounts are strings, as on the wire, so no precision is lost. Timestamps are `datetime` objects with a timezone. One without a timezone, such as `datetime.now()`, is refused when you build a model with it or pass it as a query parameter: use `datetime.now(timezone.utc)`. A value you assign to a field later, or give to `model_copy(update=...)`, is not checked. A `NaN` or infinite number raises `ValueError` before the request is sent, because JSON cannot carry it.

`repr()` and `str()` of a model leave out credentials: API keys, signing secrets, client secrets, custom webhook headers and the links that open a Stripe checkout or customer portal session. The message of a validation error names the field and the problem without the values it was given. Its `errors()` and `json()` do hold the values, credentials included, so log `error.errors(include_input=False)`. An `UnknownVariant` prints its field names only.

Responses stay readable when the API grows. Unknown fields in a response are ignored, and an enum value added after this SDK was generated arrives as a plain string. A new variant of a tagged union, for example a new price type, arrives as an `UnknownVariant` that keeps every field it came with, so you can read its fields and send it back unchanged:

```python
from openmeter_v3 import UnknownVariant, models

for app in client.apps.list_all():
    if isinstance(app, UnknownVariant):
        print("app type this SDK does not know:", app.type)
    elif isinstance(app, models.AppStripe):
        print("Stripe account:", app.account_id)
```

Tell the variants apart with `isinstance`. mypy does not narrow a union on `app.type == "stripe"` while an `UnknownVariant` is possible. A union such as `models.App` is a type alias and has no `model_validate_json`. Parse stored JSON with `pydantic.TypeAdapter(models.App, config=pydantic.ConfigDict(hide_input_in_errors=True)).validate_json(text)`. Without that config, an error of the adapter prints the values it was given. The same holds for your own Pydantic model, `RootModel` or `validate_call` function that takes an SDK model: give it `hide_input_in_errors=True` too.

## Errors

A non-2xx response raises `APIError`. It carries the fields of the API's problem document, the raw body (the first 1 MiB of it) and the response headers.

```python
from openmeter_v3 import APIError

try:
    client.meters.get(meter.id)
except APIError as error:
    print(error.status_code, error.title, error.detail)
    print(error.instance)  # correlation id to quote in a support request
    print(error.problem.get("invalid_parameters"))
    print(error.headers.get("retry-after"))
```

A response the SDK cannot use raises `OpenMeterError`, the base class of `APIError`: a successful response that does not fit its model, a response over the size limit, or a web page answered with status 200. A web page usually means that `base_url` points at a website or at the sign-in page of a proxy. It must include the API path, for example `/api/v3`. A redirect is raised as an `APIError` that names its target. The stream methods hand you the response unread, so the checks of the body do not apply there.

A mistake in the call raises before any request is sent: `ValueError` for a path parameter that is empty, `.` or `..`, because it would address a different resource, and `TypeError` for one that is not a `str`. Connection failures and timeouts raise the usual `httpx` exceptions.

## Timeouts, retries and other transport settings

A failed request is sent again up to two more times. Change the number with `max_retries`; `0` turns retries off. The wait starts near half a second and doubles up to 20 seconds. Each wait is shortened by a random amount, up to half, so that clients that failed together do not all come back at the same moment. Every retry is logged at INFO level on the `openmeter_v3` logger, with the method, the path without its IDs, and the reason.

When the server sends `Retry-After` in seconds, the SDK waits that long. A `Retry-After` of zero gets the usual wait. One of more than 20 seconds is not waited out: the error is raised at once, and `error.headers["retry-after"]` tells you when to try again.

A GET or HEAD request is sent again after a network failure, a timeout, or a 408, 429, 500, 502, 503 or 504 response. So is a query (`meters.query`, `meters.query_csv`, `features.query_cost` and `entitlement_access.query`): it is a POST only because it carries a body, and it changes nothing on the server.

Any other request that writes (POST, PUT, PATCH, DELETE) is only sent again when the server did not act on it: the connection could not be opened, a proxy refused it, or the response is 408 or 429. After a timeout or a 5xx response the server may have done the work, and a second attempt would fail with 404, or create a second resource. Those failures are raised to you. A redirect answer to a write is raised as an `APIError` as well and never followed, even when your `httpx` client follows redirects. Before you retry an event ingestion that timed out, check that your OpenMeter drops duplicate events (same `id` and `source`). A self-hosted server only does that when `sink.dedupe` is enabled, and it is off by default.

The default client allows 30 seconds for each step of a request: connecting, sending, each read of the response, and waiting for a free connection. Every attempt gets these limits again, so one call can take longer than 30 seconds in total. Change the limits with `timeout`, in seconds or as an `httpx.Timeout`:

```python
client = Client("https://openmeter.cloud/api/v3", token=os.environ["OPENMETER_API_KEY"], timeout=10, max_retries=4)
```

`timeout=None` is the same as leaving it out. For no time limit, pass `httpx.Timeout(None)`.

Pass your own `httpx.Client` or `httpx.AsyncClient` to set proxies, TLS options, connection limits or event hooks. The SDK does not close a client you pass in. Such a client brings its own time limits, and the `httpx` default is 5 seconds, so set `timeout` here or on that client.

```python
import os

import httpx

from openmeter_v3 import Client

http_client = httpx.Client(proxy="http://proxy.internal:3128")
proxied_client = Client(
    "https://openmeter.cloud/api/v3",
    token=os.environ["OPENMETER_API_KEY"],
    http_client=http_client,
    timeout=30,
)
```

For a deadline on a whole call in async code, wrap the call in `anyio.fail_after()`, or in `asyncio.timeout()` on Python 3.11 and later. In rare cases a cancelled call leaves a pooled connection unusable ([httpcore issue 1093](https://github.com/encode/httpcore/issues/1093)). If calls keep failing with `httpx.PoolTimeout` after cancellations, close the client, and the `httpx.AsyncClient` if you passed one, and create new ones.

`token` cannot be combined with an `http_client` that has its own `auth`, because `httpx` would send that in place of the token. A user name and password in `base_url` are refused as well: `httpx` writes the URL of every request to its log. A query on `base_url` is sent with every request, and `httpx` writes it to that log at INFO level, so do not put a key there. If a gateway in front of the API needs a key, send it in a header of your own `http_client`. A token with a space or a line break at either end, as a key read from a file often has, is refused when the client is created, so strip it first.

## Large CSV exports

`client.meters.query_csv(...)` returns the whole CSV as a string. For a large export, stream it:

```python
with client.meters.query_csv_stream(meter.id, models.MeterQueryRequest()) as response:
    for line in response.iter_lines():
        ...
```

With `AsyncClient`, open the stream with `async with` and do not await the call:

```python
async def export(client: AsyncClient, meter_id: str) -> None:
    async with client.meters.query_csv_stream(meter_id, models.MeterQueryRequest()) as response:
        async for line in response.aiter_lines():
            ...
```

Apart from the stream method, a response is read into memory, up to 10 MiB. A larger one raises `OpenMeterError`. The Go SDK has the same limit.

## Development

`models.py`, `_client.py` and the `resources` package under `src/openmeter_v3` are generated. `_base.py`, `errors.py`, `__init__.py` and `py.typed` are written by hand. After the API definition changes, regenerate them from the repository root:

```bash
make gen-api
```

The TypeSpec emitter in `api/spec/packages/typespec-python` writes them from the API definition that `api/v3/openapi.yaml` also comes from. It writes one resource module per Go SDK service, with the Go method names, and formats its output with ruff through `uv`. CI fails when the generated files are out of date.

```bash
uv run pytest                 # unit tests, no network
uv run ruff check . && uv run ruff format --check . && uv run mypy

# tests against a running OpenMeter that holds no real data, for example the local development server
OPENMETER_TEST_URL=http://localhost:8888/api/v3 uv run pytest -m integration
```

The integration tests create and delete meters, customers, plans, subscriptions and notification rules. Point them at a throwaway server only. They read `OPENMETER_TEST_URL` and `OPENMETER_TEST_API_KEY`, on purpose not the `OPENMETER_URL` and `OPENMETER_API_KEY` an application may have set. The server keeps what it cannot delete: cancelled subscriptions, voided credit grants, ingested events and notification events.

The notification test in the integration suite needs a server that is configured with Svix.
