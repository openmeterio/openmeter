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

with Client("https://openmeter.cloud/api/v3", token=os.environ["OPENMETER_API_KEY"]) as client:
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

Events are processed in the background, so a query sent right after `ingest_event` can come back without the new event. It shows up a moment later.

Konnect regions and self-hosted deployments use their own base URL, for example `https://eu.api.konghq.com/v3` or `http://localhost:8888/api/v3`.

Resources are attributes of the client, and nested resources follow the URL: `client.customers.credits.grants.create(customer_id, ...)`. Arguments come in the order path parameters, request body, then keyword-only query parameters.

Operations the API marks internal live under `client.internal`, for example `client.internal.notifications.list_billing_rules()`. They are not part of the stable API and can change without notice. The TypeScript SDK separates them the same way.

### Async

`AsyncClient` has the same resources and methods. Calls are awaited, and `list_all` methods return async iterators.

```python
from openmeter_v3 import AsyncClient

async with AsyncClient("https://openmeter.cloud/api/v3", token=api_key) as client:
    meter = await client.meters.get(meter_id)
    async for customer in client.customers.list_all():
        print(customer.key)
```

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

A filter field takes a plain value for an exact match, or an object with an operator such as `contains`, `oeq` or `exists`. `sort` is a field name, optionally followed by `asc` or `desc`.

`list_all` asks for 100 items per page unless you pass `page` yourself.

Events, credit transactions and notification event types use cursors instead of page numbers. Their `list_all` follows `meta.page.next`. Credit transactions and notification event types can also be walked backward: start `list_all` with `before` and it follows `meta.page.previous`, while the items inside each page keep their forward order. The events list only goes forward.

## Models

Requests and responses are Pydantic models from `openmeter_v3.models`.

A misspelled field name raises `pydantic.ValidationError` when you build a model, so a typo cannot silently drop a value from a request. The tag of a union is the exception: `{"type": "manaul", ...}` passed as a dict is kept as an `UnknownVariant` (see below) and the server refuses it. Build union members from their model class, such as `models.FeatureManualUnitCost(amount="0.05")`, and the tag is set for you.

Text given to `model_validate_json` is read the way a response is, so unknown fields in it are ignored. To build a request from JSON you wrote yourself, parse it first: `models.UpdateFeatureRequest.model_validate(json.loads(text))` refuses a misspelled field. A field given under both of its names, such as `from` and `from_`, is refused too.

An optional request field you never set is left out of the request. A required field that has a default, such as `Event.specversion`, is sent with it. A field you set to `None` is sent as `null`. The API tells the two apart: for example, `UpdateFeatureRequest(unit_cost=None)` clears the unit cost, and `UpdateFeatureRequest()` leaves it alone.

A field the API fills in itself and refuses in a request, such as the resolved `pricing` of an LLM unit cost, is left out of request bodies. You can take a model from a response and send it back.

Decimal amounts are strings, as on the wire, so no precision is lost. Timestamps are timezone-aware `datetime` objects. A `NaN` or infinite number raises `ValueError` before the request is sent, because JSON cannot carry it.

`repr()` and `str()` of a model leave out credentials: API keys, signing secrets, client secrets, custom webhook headers and the links that open a Stripe checkout or customer portal session. A validation error names the field and the problem without printing the values it was given. An `UnknownVariant` prints its field names only.

Responses stay readable when the API grows. Unknown fields in a response are ignored, and an enum value added after this SDK was generated arrives as a plain string. A new variant of a tagged union, for example a new price type, arrives as an `UnknownVariant` that keeps every field it came with, so you can read its fields and send it back unchanged:

```python
from openmeter_v3 import UnknownVariant

for app in client.apps.list_all():
    if isinstance(app, UnknownVariant):
        print("app type this SDK does not know:", app.type)
```

## Errors

A non-2xx response raises `APIError`. It carries the fields of the API's problem document, the raw body (the first 1 MiB of it) and the response headers.

```python
from openmeter_v3 import APIError

try:
    client.meters.get(meter_id)
except APIError as error:
    print(error.status_code, error.title, error.detail)
    print(error.instance)  # correlation id to quote in a support request
    print(error.problem.get("invalid_parameters"))
    print(error.headers.get("retry-after"))
```

A path parameter that is empty, `.` or `..` raises `ValueError` before any request is sent, because it would address a different resource. Connection failures and timeouts raise the usual `httpx` exceptions.

## Timeouts, retries and other transport settings

A failed request is sent again up to two more times. Change the number with `max_retries`; `0` turns retries off. The wait starts near half a second and doubles up to 20 seconds. Each wait is shortened by a random amount, up to half, so that clients that failed together do not all come back at the same moment.

When the server sends `Retry-After` in seconds, the SDK waits that long. A `Retry-After` of more than 20 seconds is not waited out: the error is raised at once, and `error.headers["retry-after"]` tells you when to try again.

A GET or HEAD request is sent again after a network failure, a timeout, or a 408, 429, 500, 502, 503 or 504 response.

A request that writes (POST, PUT, PATCH, DELETE) is only sent again when the server did not act on it: the connection could not be opened, or the response is 408 or 429. After a timeout or a 5xx response the server may have done the work, and a second attempt would fail with 404, or create a second resource. Those failures are raised to you. A redirect answer to a write is raised as an `APIError` as well and never followed, even when your `httpx` client follows redirects. Before you retry an event ingestion that timed out, check that your OpenMeter drops duplicate events (same `id` and `source`). A self-hosted server only does that when `sink.dedupe` is enabled, and it is off by default.

The default client allows 30 seconds for each step of a request: connecting, sending, each read of the response, and waiting for a free connection. Every attempt gets these limits again, so one call can take longer than 30 seconds in total. Pass your own `httpx.Client` or `httpx.AsyncClient` to change the limits, or to set proxies, TLS options or event hooks. The SDK does not close a client you pass in. For a deadline on a whole call in async code, wrap the call in `anyio.fail_after()` or `asyncio.timeout()`.

`token` cannot be combined with an `http_client` that has its own `auth`, or with a user name and password in `base_url`: `httpx` would send those in place of the token, so the client refuses the combination.

```python
import httpx

from openmeter_v3 import Client

client = Client("https://openmeter.cloud/api/v3", token=api_key, http_client=httpx.Client(timeout=5), max_retries=4)
```

## Large CSV exports

`client.meters.query_csv(...)` returns the whole CSV as a string. For a large export, stream it:

```python
with client.meters.query_csv_stream(meter.id, models.MeterQueryRequest()) as response:
    for line in response.iter_lines():
        ...
```

Apart from the stream method, a response is read into memory, up to 10 MiB. A larger one raises `OpenMeterError`. The Go SDK has the same limit.

## Development

`models.py`, `_client.py` and the `resources` package under `src/openmeter_v3` are generated. `_base.py`, `errors.py`, `__init__.py` and `py.typed` are written by hand. After the OpenAPI document or the Go SDK changes, run the generator from this directory:

```bash
uv run --locked generate.py
```

It reads `api/v3/openapi.yaml`, builds the models with datamodel-code-generator, and writes one resource module per Go SDK service, using the Go method names. CI fails when the generated files are out of date.

```bash
uv run pytest                 # unit tests, no network
uv run ruff check . && uv run ruff format --check . && uv run mypy

# tests against a running OpenMeter that holds no real data, for example the local development server
OPENMETER_TEST_URL=http://localhost:8888/api/v3 uv run pytest -m integration
```

The integration tests create and delete meters, customers, plans, subscriptions and notification rules. Point them at a throwaway server only. They read `OPENMETER_TEST_URL` and `OPENMETER_TEST_API_KEY`, on purpose not the `OPENMETER_URL` and `OPENMETER_API_KEY` an application may have set. The server keeps what it cannot delete: cancelled subscriptions, voided credit grants, ingested events and notification events.

The notification test in the integration suite needs a server that is configured with Svix.
