#![cfg_attr(docsrs, feature(doc_cfg))]
#![forbid(unsafe_code)]
#![warn(
    missing_docs,
    clippy::missing_errors_doc,
    clippy::must_use_candidate,
    clippy::return_self_not_must_use
)]

//! Rust client for the [OpenMeter API v3](https://openmeter.io/docs/api/v3), the API for
//! usage metering and billing.
//!
//! Start with a [`Client`]. Each resource of the API has an accessor on it, such as
//! [`Client::meters`]. The accessor returns a service from [`resources`], and the methods
//! of the service are the operations. Request and response types are in [`models`].
//!
//! ```no_run
//! use openmeter_sdk::models::{CreateMeterRequest, MeterAggregation};
//! use openmeter_sdk::{Client, Error};
//!
//! # async fn run() -> Result<(), Error> {
//! let client = Client::builder("https://openmeter.cloud/api/v3")
//!     .token("om_...")
//!     .build()?;
//!
//! let request = CreateMeterRequest::new("Tokens", "tokens", MeterAggregation::Sum, "prompt")
//!     .value_property("$.tokens");
//! let meter = client.meters().create(&request).await?;
//! println!("created {}", meter.id);
//!
//! let mut meters = client.meters().list_all(&Default::default());
//! while let Some(meter) = meters.next().await {
//!     println!("{}", meter?.key);
//! }
//! # Ok(())
//! # }
//! ```
//!
//! # What a call returns
//!
//! Every call returns a [`Result`] with this crate's [`Error`]. [`Error::Api`] holds an
//! [`ApiError`] with the status, the headers and the body of a response outside 2xx.
//! [`Error::InvalidRequest`] means that the SDK refused to send the request, for example
//! because an ID is empty or a number is NaN.
//!
//! A paginated list has two methods. `list` returns one page, and `list_all` returns a
//! [`Pager`], which requests pages as it is read. Lists with a longer name follow the
//! same pattern, as in `list_profiles` and `list_profiles_all`.
//!
//! # Retries, timeouts and redirects
//!
//! A failed request is sent again up to 2 times. A `GET` request is retried after a
//! network failure, a timeout, or a 408, 429, 500, 502, 503 or 504 response. Any other
//! request is retried only when the server cannot have acted on it: the connection could
//! not be opened, an HTTP/2 server refused the request with `REFUSED_STREAM`, or the
//! response is 408 or 429. Each attempt may take 30 seconds.
//! [`ClientBuilder::max_retries`] changes the number of retries and
//! [`ClientBuilder::timeout`] the time limit.
//!
//! Redirects are not followed. A 3xx response is returned as [`Error::Api`].
//!
//! # Models
//!
//! A response may hold more than this version of the SDK knows. Unknown fields are
//! ignored. An enum value the SDK does not list becomes the `Unrecognized` variant of
//! the enum, and [`UnrecognizedValue`] shows how to match one. A union member the SDK does
//! not know becomes an [`UnrecognizedVariant`] that keeps the object.
//!
//! Request models are created with `new`, which takes the required fields, and have a
//! setter for each optional field. `Debug` output prints `[redacted]` in place of
//! credentials.
//!
//! A typed number that is NaN or infinity is refused with [`Error::InvalidRequest`].
//! Free-form JSON, such as the `data` of an event, is made of [`serde_json::Value`], and
//! a `Value` made from NaN or infinity is `null`. The SDK cannot tell that `null` from one
//! you meant, so check a float before you turn it into a `Value`.
//!
//! A model takes free-form JSON as a `Value` only, so that conversion is always written in
//! your code:
//!
//! ```
//! use openmeter_sdk::models::RateCardStaticEntitlement;
//!
//! let entitlement = RateCardStaticEntitlement::new(serde_json::json!(1.5));
//! ```
//!
//! A bare float does not compile:
//!
//! ```compile_fail
//! use openmeter_sdk::models::RateCardStaticEntitlement;
//!
//! let entitlement = RateCardStaticEntitlement::new(1.5);
//! ```
//!
//! # Features
//!
//! - `rustls`, on by default, provides TLS through rustls. The build compiles its crypto
//!   library, AWS-LC, and needs a C compiler for that.
//! - `native-tls` provides TLS through the platform's TLS library.
//! - `blocking` adds the `blocking` module, a client for code without an async runtime.

mod client;
mod error;
mod pagination;
mod query;
mod support;
mod transport;

#[cfg(feature = "blocking")]
pub mod blocking;
pub mod models;
pub mod resources;

/// The HTTP client the SDK is built on, in the version that [`ClientBuilder::http_client`] takes.
pub use reqwest;

pub use client::{Client, ClientBuilder};
pub use error::{
    ApiError, ConfigError, DecodeError, Error, InvalidRequestError, PaginationError, TransportError,
};
pub use pagination::{CursorPageParams, PageParams, Pager};
pub use query::Sort;
pub use support::{OneOrMany, UnrecognizedValue, UnrecognizedVariant};
pub use transport::ByteStream;

// The README samples are compiled as doctests. One of them needs the blocking client.
#[cfg(all(doctest, feature = "blocking"))]
#[doc = include_str!("../README.md")]
struct ReadmeSamples;
