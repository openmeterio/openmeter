# OpenMeter Rust SDK

Rust client for the [OpenMeter API v3](https://openmeter.io/docs/api/v3), the API for usage metering and billing. The models and methods are generated from the [TypeSpec definitions](../../spec/packages/aip) of the API, and every operation has the name it has in the [Go SDK](../client), in snake case.

> [!IMPORTANT]
> This SDK is a work in progress. It is at version 0.1.0 and is not on crates.io.

## Installation

Depend on the crate through Git until it is published:

```toml
[dependencies]
openmeter-sdk = { git = "https://github.com/openmeterio/openmeter" }
tokio = { version = "1", features = ["macros", "rt-multi-thread"] }
serde_json = "1"
chrono = "0.4"
```

The crate needs Rust 1.94 or newer and runs on Tokio. Timestamps in the models are `chrono` values and free-form JSON is `serde_json`, so most programs need those two crates as well.

There is no page on docs.rs yet. `cargo doc --open -p openmeter-sdk` builds the reference on your machine.

| Feature | Default | Effect |
| --- | --- | --- |
| `rustls` | on | TLS through rustls. The build compiles its crypto library, AWS-LC, and needs a C compiler for that. |
| `native-tls` | off | TLS through the platform's TLS library. Turn the default features off to leave rustls out. |
| `blocking` | off | Adds `openmeter_sdk::blocking`, a client for code without an async runtime. |

With both TLS features off the client reaches `http` URLs only. A call to an `https` URL then fails with `Error::Transport`.

## Quick start

```rust,no_run
use openmeter_sdk::models::{CreateMeterRequest, Event, MeterAggregation, MeterQueryRequest};
use openmeter_sdk::{Client, Error};

#[tokio::main]
async fn main() -> Result<(), Error> {
    let client = Client::builder("https://openmeter.cloud/api/v3")
        .token(std::env::var("OPENMETER_API_KEY").expect("OPENMETER_API_KEY is set"))
        .build()?;

    let request = CreateMeterRequest::new("Tokens", "tokens", MeterAggregation::Sum, "prompt")
        .value_property("$.tokens");
    let meter = client.meters().create(&request).await?;

    let data = serde_json::Map::from_iter([("tokens".to_owned(), 120.into())]);
    let event = Event::new("evt-1", "my-app", "prompt", "customer-1").data(data);
    client.events().ingest_event(&event).await?;

    let usage = client.meters().query(&meter.id, &MeterQueryRequest::new()).await?;
    for row in usage.data {
        println!("{} to {}: {}", row.from, row.to, row.value);
    }
    Ok(())
}
```

The server stores events in the background, so a query sent right after the event can come back empty. The sample also leaves its meter behind, and a second run fails with a 409. [`examples/quickstart.rs`](examples/quickstart.rs) waits for the usage and deletes the meter.

## Creating a client

`Client::new(base_url)` builds a client that sends no credentials, which is what a self-hosted server without authentication expects. `Client::builder(base_url)` takes the options:

```rust,no_run
use std::time::Duration;

use openmeter_sdk::{Client, Error};

fn client() -> Result<Client, Error> {
    Client::builder("https://openmeter.cloud/api/v3")
        .token("om_...")
        .timeout(Duration::from_secs(10))
        .max_retries(4)
        .user_agent("billing-worker/1.4")
        .build()
}
```

The base URL is the root of the API, `/api/v3` included. A path prefix in front of it is kept. So is a query string: it goes out with every request as it is written, ahead of the request's own parameters. A parameter the request sets replaces one of the same name in the base URL, because the API refuses a parameter that is sent twice. Only characters a URL cannot carry, such as a space or a quote, are percent-encoded.

A user name and password in the base URL are sent as basic authentication. They cannot be combined with a token: `build` returns `Error::Config` when both are set.

`http_client` takes a `reqwest::ClientBuilder` for a proxy, extra root certificates or connection limits. The crate re-exports `reqwest` as `openmeter_sdk::reqwest`, in the version the SDK uses. By default the client reads the proxy settings of the environment, such as `HTTPS_PROXY`. The SDK turns off redirects and reqwest's own retries on the builder you pass, so `max_retries` alone decides how often a request is sent.

A client is cheap to clone, and the clones share one connection pool. It needs a Tokio runtime with I/O and timers enabled, which `#[tokio::main]` and `Builder::enable_all` give. A call made anywhere else panics. Code without a runtime uses the [blocking client](#blocking-client).

## Calling the API

Each resource has an accessor on the client, and nested resources hang off their parent:

```rust,no_run
use openmeter_sdk::models::{CreateCreditGrantRequest, CreditFundingMethod};
use openmeter_sdk::{Client, Error};

async fn top_up(client: &Client, customer_id: &str) -> Result<(), Error> {
    let customer = client.customers().get(customer_id).await?;
    let grant = CreateCreditGrantRequest::new("Top-up", CreditFundingMethod::None, "USD", "50");
    let created = client.customers().credits().grants().create(&customer.id, &grant).await?;
    println!("granted {} {} to {}", created.amount, created.currency, customer.name);
    Ok(())
}
```

The accessors are `addons`, `apps`, `billing`, `charges`, `currencies`, `customers`, `defaults`, `entitlement_access`, `entitlements`, `events`, `features`, `grants`, `invoices`, `llm_cost`, `meters`, `notifications`, `plan_addons`, `plans`, `subscriptions` and `tax`. Under `customers` there are `billing`, `charges`, `credits` and `entitlements`. `credits` has `adjustments`, `balance`, `grants` and `transactions`, and `entitlements` has `grants`.

Path parameters are percent-encoded. An ID that is empty, `.` or `..` would change the path of the request, so the SDK returns `Error::InvalidRequest` without sending anything.

Operations that the API marks as internal are under `client.internal()`, as in the TypeScript SDK. The rules and events of notifications are there, for example, in `client.internal().notifications()`. Internal operations are not meant for customers, can need more permissions, and can change or be removed without notice in any release.

Services and methods have their Go SDK names. Models have the names of the API description, without the `Billing`, `OpenMeter` and `Metering` prefixes. Query parameters and their filters are named after the operation ID in the API description, as in `ListMetersParams` and `ListSubscriptionsParamsFilter`. The Go SDK calls some of them differently, such as `MeterListParams`.

Some names are Rust keywords and need the raw form: the field `r#type` on models and the accessor of the same name on `ApiError`, the field `r#in` on string filters, and the method `r#override` of customer entitlements.

A filter in a request body has the object form of the API, such as `eq`. The models write that form and do not read the bare value that the API accepts as a short form of `eq`.

## Models

Request models have a `new` function that takes the required fields, and a setter for each optional one. A required field that the API gives a default, such as the `specversion` of an event, is filled in by `new` and has a setter too. The structs are `#[non_exhaustive]`: you create one through `new`, and a later version can add fields without breaking your code. All fields are public.

Models that only come back from the API have no `new`. A test that needs one can read it from JSON with `serde_json::from_value`.

A union such as `Price` holds each object in a `Box`. Build one with `From`, as in `Price::from(PriceFlat::new("10"))`.

Responses can carry more than this version of the SDK knows. Unknown fields are ignored. A required list or map that the server writes as `null` is read as empty. An enum value the SDK does not list becomes `Unrecognized`. Match one by its text, as in `other if other.as_str() == "median"`, which still works when a later version lists the value. A union member the SDK does not know becomes `Unrecognized(UnrecognizedVariant)`, which keeps the whole object, so it can still be inspected and sent back.

```rust,no_run
use openmeter_sdk::models::{Price, UpdateFeatureRequest};
use openmeter_sdk::{Client, Error};

async fn run(client: &Client, plan_id: &str, feature_id: &str) -> Result<(), Error> {
    let plan = client.plans().get(plan_id).await?;
    for rate_card in plan.phases.iter().flat_map(|phase| &phase.rate_cards) {
        match &rate_card.price {
            Price::Flat(price) => println!("{}: flat {}", rate_card.key, price.amount),
            Price::Free(_) => println!("{}: free", rate_card.key),
            Price::Unrecognized(price) => println!("{}: {}", rate_card.key, price.as_value()),
            _ => println!("{}: usage based", rate_card.key),
        }
    }

    // `None` sends `"unit_cost": null`, which removes the unit cost.
    let request = UpdateFeatureRequest::new().unit_cost(None);
    client.features().update(feature_id, &request).await?;
    Ok(())
}
```

A request field that the API lets you leave out or set to `null` is an `Option<Option<T>>`. The setter takes `None` or a value of the field's own type, so a string has to be a `String`. A field whose setter was never called is left out of the request.

Two fields that only the server sets sit in models you can send: the `id` of a billing party and the `pricing` of an LLM unit cost. The server refuses a request that has them, so the SDK leaves them out whenever such a model is serialized, and a billing profile read from the API can go into an update as it is. JSON you write from one of these models yourself lacks the two fields as well. Server-set fields of models that are never sent, such as the `id` of a meter, are serialized like any other field.

Amounts and other decimal numbers are strings, as in the API. A floating-point field that holds NaN or infinity cannot be written as JSON, so the request fails with `Error::InvalidRequest` before it is sent. The check covers typed fields. Free-form JSON, such as the `data` of an event or the `config` of a static entitlement, is made of `serde_json::Value`, and a `Value` made from NaN or infinity is `null`. The SDK cannot tell that `null` from one you meant, so check a float before you turn it into a `Value`.

`Debug` output prints `[redacted]` for credentials: `signing_secret`, `custom_headers`, `client_secret`, every property the API declares as a password, the URLs of Stripe sessions, and the URLs of notification channels, which can carry a token.

## Pagination

A paginated list has two methods. One returns a single page. The other has the same name with `_all` at the end, as in `list` and `list_all` or `list_profiles` and `list_profiles_all`, and returns a `Pager`, which requests pages as it is read. It starts from the page in the parameters and asks for 100 items a page when no size is set. A numbered list ends on an empty page, or when the pager has read as many items as the server reports in total. A cursor list ends when the server gives no further cursor in the direction of the walk, or on an empty page.

```rust,no_run
use openmeter_sdk::models::ListMetersParams;
use openmeter_sdk::{Client, Error, PageParams, Sort};

async fn run(client: &Client) -> Result<(), Error> {
    let params = ListMetersParams::new().page(PageParams::new().size(50)).sort(Sort::asc("key"));

    let page = client.meters().list(&params).await?;
    println!("{} meters in total", page.meta.page.total);

    let mut meters = client.meters().list_all(&params);
    while let Some(meter) = meters.next().await {
        println!("{}", meter?.key);
    }
    Ok(())
}
```

`into_vec` collects every item, and a `Pager` is also a `futures_core::Stream`. A pager stops with `Error::Pagination` when the server answers a cursor with the same cursor, or when the list has not ended after 10,000 pages.

## Errors

Every call returns `Result<_, openmeter_sdk::Error>`.

| Variant | Meaning |
| --- | --- |
| `Api` | The server answered with a status outside 2xx. |
| `Transport` | The request could not be sent, or the response could not be read. `is_timeout` and `is_connect` tell the two common causes apart. |
| `Decode` | The response body is not what the operation returns. |
| `InvalidRequest` | The SDK refused to send the request. Nothing reached the server. |
| `Config` | The client could not be built. |
| `Pagination` | A list did not advance or did not end. |

An `ApiError` has the status, the response headers and the first 1 MiB of the body. The API describes errors as problem documents, so `title`, `detail`, `type` and `instance` have accessors, and `problem` returns the whole document for fields such as `invalid_parameters`.

```rust,no_run
use openmeter_sdk::{Client, Error};

async fn meter_name(client: &Client, id: &str) -> Result<Option<String>, Error> {
    match client.meters().get(id).await {
        Ok(meter) => Ok(Some(meter.name)),
        Err(Error::Api(error)) if error.status().as_u16() == 404 => Ok(None),
        Err(error) => Err(error),
    }
}
```

Error messages and `Debug` output leave out the base URL and the values of a response that failed to decode, because both can hold credentials. A server can also repeat the request in an error response. Where the message or `Debug` output of an `ApiError` would show the client's token, the user name or password of the base URL, or a value from its query string, it prints `[redacted]`. `body`, `problem` and the other accessors return the response as it came.

The check compares text. It knows each credential in the form the client sends and in its usual encodings. It does not recognize a value shorter than 4 bytes, a copy that the server cut short or encoded some other way, or a credential you set as a default header on your own `reqwest` builder.

## Retries, timeouts and redirects

A failed request is sent again up to 2 times. `max_retries` changes that number, and 0 turns retries off.

A `GET` request is retried after a network failure, a timeout, or a 408, 429, 500, 502, 503 or 504 response. Any other request is retried only when the server cannot have acted on it: the connection could not be opened, an HTTP/2 server refused the request with `REFUSED_STREAM`, or the response is 408 or 429. A write that fails in any other way is returned as an error, because the server may have carried it out. That includes a connection the server shuts down while the request is on its way.

The wait before a retry starts at half a second and doubles each time, up to 20 seconds, and a random factor between 0.5 and 1 is applied to it. When the response has a `Retry-After` header in seconds, the SDK waits that long instead. When the header asks for more than 20 seconds, the SDK does not wait and returns the error, with the header on the `ApiError`. Reading the body of that error still counts toward the time limit of the attempt.

Each attempt may take 30 seconds, from sending the request to reading the whole response. `timeout` changes the limit, and `timeout(None)` removes it. For a streamed response such as `query_csv_stream` the limit ends when the headers arrive.

A response that the SDK holds in memory may be 10 MiB at most, and a larger one is `Error::Decode`. A streamed response has no size limit.

With the defaults, a `GET` whose every attempt times out returns after about 90 seconds. Waits that the server asks for through `Retry-After` can bring a call to 130 seconds.

The SDK does not follow redirects. A redirected write may already have been carried out, so a 3xx response comes back as `Error::Api`.

## Blocking client

With the `blocking` feature, `build_blocking` returns a client whose methods block the calling thread. It has the same services and models. Lists are iterators, and streamed bodies implement `std::io::Read`.

```rust,no_run
use openmeter_sdk::{Client, Error};

fn main() -> Result<(), Error> {
    let client = Client::builder("https://openmeter.cloud/api/v3").token("om_...").build_blocking()?;
    for meter in client.meters().list_all(&Default::default()) {
        println!("{}", meter?.key);
    }
    Ok(())
}
```

Use the async client in async code. The blocking client panics when it is called or dropped inside a Tokio runtime.

## Examples

The [`examples`](examples) directory has four programs. They read the base URL from `OPENMETER_URL`, which defaults to `http://localhost:8888/api/v3`, and send `OPENMETER_API_KEY` as the token when it is set.

```sh
cargo run --example quickstart   # creates a meter, ingests events, queries usage, deletes the meter
cargo run --example pagination   # one page, then every page
cargo run --example errors       # what failed calls return
cargo run --example blocking --features blocking
```

`quickstart` writes to the server, and the events it ingests cannot be deleted. The other three only read.

## Development

The files in `src/models` and `src/resources` and the file `src/blocking/resources.rs` are generated by [`typespec-rust`](../../spec/packages/typespec-rust). The rest of the crate is written by hand. Run these from the repository root:

```sh
make gen-api         # regenerate, after the API changed
make test-rust-sdk   # formatting, clippy, tests and the documentation build
```

`make gen-api` formats the files with `rustfmt` from the toolchain that `rust-toolchain.toml` pins. The Nix shell has that toolchain. Outside of it, run `rustup toolchain install` in this directory first. CI fails when the generated files are out of date.

Most tests start mock servers on `127.0.0.1`. If your shell sets `HTTP_PROXY`, set `NO_PROXY=127.0.0.1` as well, or their requests go to the proxy and the tests fail.

The tests in `tests/integration.rs` talk to a running server. They are skipped unless `OPENMETER_TEST_URL` is set. Cargo cannot report a test as skipped, so without the variable each one returns at once and counts as passed.

```sh
OPENMETER_TEST_URL=http://localhost:8888/api/v3 cargo test --all-features --test integration
```

They delete the meters, customers, plans and notification rules they create. The server cannot delete ingested events, cancelled subscriptions, voided credit grants or notification events, so those stay. They also update the first billing profile the server lists, which on a new server is the default one, in place with its own content. Run the tests against a server you can throw away. They ignore `OPENMETER_URL` on purpose, so that a shell configured for an application does not send them to that application's data.

`notification_channel_and_rule_lifecycle` needs a server with Svix, the service that delivers webhooks (the `svix` section in `config.example.yaml`). Without it the server answers 500 when the test creates a channel, and the test fails.
