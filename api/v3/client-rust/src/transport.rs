use std::collections::hash_map::RandomState;
use std::error::Error as _;
use std::fmt;
use std::hash::{BuildHasher, Hasher};
use std::sync::Arc;
use std::time::Duration;

use bytes::{Bytes, BytesMut};
use http::{HeaderMap, Method, header};
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, percent_decode_str, utf8_percent_encode};
use reqwest::Url;
use serde::Serialize;
use serde::de::DeserializeOwned;
use tokio::time::Instant;

use crate::error::{ApiError, DecodeError, MAX_ERROR_BODY, TransportError};
use crate::{Client, Error};

pub(crate) const JSON: &str = "application/json";

const INITIAL_BACKOFF: Duration = Duration::from_millis(500);
const MAX_RETRY_DELAY: Duration = Duration::from_secs(20);
/// Bounds reading an error body when the client has no timeout of its own.
const ERROR_BODY_TIMEOUT: Duration = Duration::from_secs(30);
/// The largest response the SDK holds in memory, as in the Go SDK.
const MAX_BUFFERED_RESPONSE: usize = 10 << 20;
/// A request that only reads can be sent again after any failure that may pass.
const READ_RETRY_STATUS_CODES: [u16; 6] = [408, 429, 500, 502, 503, 504];
/// A request that writes is only sent again when the server did not act on the first one.
/// After a lost response or a 500 it may have: a second DELETE then fails with 404, and a
/// second POST creates a second resource.
const UNPROCESSED_STATUS_CODES: [u16; 2] = [408, 429];
/// Everything except the unreserved characters of RFC 3986.
const PATH_SEGMENT: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'.')
    .remove(b'_')
    .remove(b'~');

/// One API call, ready to be sent.
#[must_use]
pub(crate) struct Request {
    client: Client,
    method: Method,
    url: Url,
    query: Vec<(String, String)>,
    body: Option<Bytes>,
    content_type: Option<&'static str>,
    accept: Option<&'static str>,
}

impl Client {
    /// Starts a request to `template`, a path such as `/openmeter/meters/{meter_id}`.
    pub(crate) fn request(
        &self,
        method: Method,
        template: &str,
        path_params: &[(&str, &str)],
    ) -> Result<Request, Error> {
        let mut path = template.to_owned();
        for (name, value) in path_params {
            // The URL parser resolves dot segments, so "." or ".." would address another resource.
            if value.is_empty() || matches!(*value, "." | "..") {
                return Err(Error::InvalidRequest(format!(
                    "{name} must not be empty, \".\" or \"..\""
                )));
            }
            let escaped = utf8_percent_encode(value, PATH_SEGMENT).to_string();
            path = path.replace(&format!("{{{name}}}"), &escaped);
        }
        let mut url = self.inner.base_url.clone();
        url.set_path(&format!("{}{path}", url.path().trim_end_matches('/')));
        Ok(Request {
            client: self.clone(),
            method,
            url,
            query: Vec::new(),
            body: None,
            content_type: None,
            accept: None,
        })
    }
}

impl Request {
    pub(crate) fn query<T: Serialize>(mut self, params: &T) -> Result<Self, Error> {
        self.query = crate::query::encode(params)?;
        Ok(self)
    }

    pub(crate) fn body<T: Serialize + ?Sized>(
        mut self,
        content_type: &'static str,
        body: &T,
    ) -> Result<Self, Error> {
        let encoded = serde_json::to_vec(body).map_err(|error| {
            Error::InvalidRequest(format!("cannot encode the request body: {error}"))
        })?;
        self.body = Some(encoded.into());
        self.content_type = Some(content_type);
        Ok(self)
    }

    pub(crate) fn optional_body<T: Serialize>(
        self,
        content_type: &'static str,
        body: Option<&T>,
    ) -> Result<Self, Error> {
        match body {
            Some(body) => self.body(content_type, body),
            None => Ok(self),
        }
    }

    pub(crate) fn accept(mut self, accept: &'static str) -> Self {
        self.accept = Some(accept);
        self
    }

    /// Sends the request and decodes the JSON response.
    pub(crate) async fn json<T: DeserializeOwned>(self) -> Result<T, Error> {
        let body = self.accept(JSON).buffered().await?;
        serde_json::from_slice(&body).map_err(|error| Error::Decode(DecodeError::new(&error)))
    }

    /// Sends the request and ignores the response body.
    pub(crate) async fn empty(self) -> Result<(), Error> {
        self.buffered().await.map(drop)
    }

    /// Sends the request and returns the response body as text.
    pub(crate) async fn text(self) -> Result<String, Error> {
        String::from_utf8(self.buffered().await?.into()).map_err(|_| {
            Error::Decode(DecodeError::message("the response body is not valid UTF-8"))
        })
    }

    /// Sends the request and hands the response body over unread.
    pub(crate) async fn stream(self) -> Result<ByteStream, Error> {
        self.send(|response| std::future::ready(Ok(ByteStream { response })))
            .await
    }

    async fn buffered(self) -> Result<Bytes, Error> {
        self.send(within_limit).await?.ok_or_else(|| {
            Error::Decode(DecodeError::message(
                "the response body is larger than 10 MiB",
            ))
        })
    }

    fn build(&self) -> Result<reqwest::Request, Error> {
        let inner = &self.client.inner;
        let mut url = self.url.clone();
        if !self.query.is_empty() {
            // A key the request sets replaces the one in the base URL, as in the Go SDK: the
            // API refuses a key that is sent twice. The rest of the base URL's query stays as
            // it was written, ahead of the request's own.
            if let Some(base) = self.url.query() {
                let kept: Vec<&str> = base
                    .split('&')
                    .filter(|pair| !self.query.iter().any(|(key, _)| has_key(pair, key)))
                    .collect();
                url.set_query(Some(&kept.join("&")));
            }
            url.query_pairs_mut().extend_pairs(&self.query);
        }

        let mut request = inner
            .http
            .request(self.method.clone(), url)
            .header(header::USER_AGENT, inner.user_agent.clone());
        if let Some(authorization) = &inner.authorization {
            request = request.header(header::AUTHORIZATION, authorization.clone());
        }
        if let Some(accept) = self.accept {
            request = request.header(header::ACCEPT, accept);
        }
        if let (Some(body), Some(content_type)) = (&self.body, self.content_type) {
            request = request
                .header(header::CONTENT_TYPE, content_type)
                .body(body.clone());
        }
        request.build().map_err(|error| {
            Error::InvalidRequest(format!("cannot build the request: {}", error.without_url()))
        })
    }

    /// Sends the request until an attempt succeeds or must not be repeated. `read_body` turns
    /// a 2xx response into the result, within the time limit of the attempt.
    async fn send<T, Fut>(self, read_body: impl Fn(reqwest::Response) -> Fut) -> Result<T, Error>
    where
        Fut: Future<Output = Result<T, reqwest::Error>>,
    {
        let inner = &self.client.inner;
        let read = matches!(self.method, Method::GET | Method::HEAD);
        // Built once, so every attempt sends the same bytes.
        let request = self.build()?;
        let mut attempt = 0;
        loop {
            // A timeout too long to add to the clock is no limit.
            let deadline = inner
                .timeout
                .and_then(|timeout| Instant::now().checked_add(timeout));
            let Some(request) = request.try_clone() else {
                return Err(Error::InvalidRequest(
                    "the request body cannot be sent".into(),
                ));
            };
            let exchange = exchange(&inner.http, request, &read_body);
            let failure = match deadline {
                Some(deadline) => match tokio::time::timeout_at(deadline, exchange).await {
                    Ok(outcome) => outcome,
                    Err(_) => Err(Failure::Timeout),
                },
                None => exchange.await,
            };
            let failure = match failure {
                Ok(response) => return Ok(response),
                Err(failure) => failure,
            };
            let Some(delay) = failure.retry_delay(read, attempt, inner.max_retries) else {
                return Err(failure.into_error(deadline, &inner.secrets).await);
            };
            // The body of a rejected attempt is not read before the request is sent again.
            drop(failure);
            tokio::time::sleep(delay).await;
            attempt += 1;
        }
    }
}

/// Why an attempt did not produce a 2xx response.
enum Failure {
    Status(reqwest::Response),
    Transport(reqwest::Error),
    Timeout,
}

async fn exchange<T, Fut>(
    http: &reqwest::Client,
    request: reqwest::Request,
    read_body: &impl Fn(reqwest::Response) -> Fut,
) -> Result<T, Failure>
where
    Fut: Future<Output = Result<T, reqwest::Error>>,
{
    let response = http.execute(request).await.map_err(Failure::Transport)?;
    if !response.status().is_success() {
        return Err(Failure::Status(response));
    }
    read_body(response).await.map_err(Failure::Transport)
}

impl Failure {
    /// How long to wait before sending the request again, or `None` when it must not be sent again.
    fn retry_delay(&self, read: bool, attempt: u32, max_retries: u32) -> Option<Duration> {
        if attempt >= max_retries {
            return None;
        }
        match self {
            Self::Status(response) => {
                let retryable: &[u16] = if read {
                    &READ_RETRY_STATUS_CODES
                } else {
                    &UNPROCESSED_STATUS_CODES
                };
                if !retryable.contains(&response.status().as_u16()) {
                    return None;
                }
                if let Some(seconds) = retry_after(response.headers()) {
                    // A wait the server asks for is not cut short, because an earlier attempt would
                    // fail the same way. When it is too long to sit out, the error goes to the caller.
                    return (seconds <= MAX_RETRY_DELAY.as_secs())
                        .then(|| Duration::from_secs(seconds));
                }
            }
            Self::Transport(error) => {
                let retryable = if read {
                    // A response body that broke off is a decode error to reqwest. The JSON
                    // is parsed after this loop, so nothing else arrives here as one.
                    error.is_timeout()
                        || error.is_connect()
                        || error.is_request()
                        || error.is_body()
                        || error.is_decode()
                } else {
                    // Only these two prove that the server did not act on the request. A refusal
                    // that follows the status line does not: the server answered first.
                    error.is_connect() || (error.is_request() && refused_unprocessed(error))
                };
                if !retryable {
                    return None;
                }
            }
            Self::Timeout => {
                if !read {
                    return None;
                }
            }
        }
        Some(backoff(attempt).mul_f64(jitter()))
    }

    async fn into_error(self, deadline: Option<Instant>, secrets: &Arc<[String]>) -> Error {
        match self {
            Self::Status(response) => {
                Error::Api(Box::new(api_error(response, deadline, secrets).await))
            }
            Self::Transport(error) => Error::Transport(TransportError::new(error)),
            Self::Timeout => Error::Transport(TransportError::timeout()),
        }
    }
}

/// Whether an HTTP/2 server reset the stream of the request with `REFUSED_STREAM`, which says
/// that it did nothing with the request (RFC 9113 section 8.7).
///
/// A graceful shutdown of the connection (`GOAWAY`) is no such proof. hyper reports one on a
/// request that is already on its way and that the server still handles.
fn refused_unprocessed(error: &reqwest::Error) -> bool {
    let mut cause = error.source();
    while let Some(error) = cause {
        if let Some(error) = error.downcast_ref::<h2::Error>() {
            return error.is_remote()
                && error.is_reset()
                && error.reason() == Some(h2::Reason::REFUSED_STREAM);
        }
        cause = error.source();
    }
    false
}

/// The value of a `Retry-After` header given in whole seconds. An HTTP date is ignored.
fn retry_after(headers: &HeaderMap) -> Option<u64> {
    let value = headers.get(header::RETRY_AFTER)?.to_str().ok()?;
    if value.is_empty() || !value.bytes().all(|byte| byte.is_ascii_digit()) {
        return None;
    }
    // More digits than fit is longer than any wait the SDK accepts.
    Some(value.parse().unwrap_or(u64::MAX))
}

fn backoff(attempt: u32) -> Duration {
    INITIAL_BACKOFF
        .saturating_mul(2u32.saturating_pow(attempt))
        .min(MAX_RETRY_DELAY)
}

/// A factor in `[0.5, 1)`, so that clients that failed together do not come back together.
fn jitter() -> f64 {
    spread(RandomState::new().build_hasher().finish())
}

fn spread(random: u64) -> f64 {
    // 52 bits: one more and the largest value would round up to 1.
    0.5 + (random >> 12) as f64 / (1u64 << 53) as f64
}

async fn api_error(
    mut response: reqwest::Response,
    deadline: Option<Instant>,
    secrets: &Arc<[String]>,
) -> ApiError {
    let mut body = Vec::new();
    let deadline = deadline.unwrap_or_else(|| Instant::now() + ERROR_BODY_TIMEOUT);
    // The status is the error to report. A body that stalls or breaks off must not replace it.
    let _ = tokio::time::timeout_at(deadline, async {
        while body.len() < MAX_ERROR_BODY
            && let Ok(Some(chunk)) = response.chunk().await
        {
            body.extend_from_slice(&chunk);
        }
    })
    .await;
    ApiError::new(
        response.status(),
        response.headers().clone(),
        body,
        secrets.clone(),
    )
}

/// Whether `pair`, one `key=value` of a query string as it is written, has the key `key`.
fn has_key(pair: &str, key: &str) -> bool {
    let written = pair.split_once('=').map_or(pair, |(written, _)| written);
    percent_decode_str(&written.replace('+', " ")).decode_utf8_lossy() == key
}

/// The body of `response`, or `None` when it is larger than [`MAX_BUFFERED_RESPONSE`].
async fn within_limit(mut response: reqwest::Response) -> Result<Option<Bytes>, reqwest::Error> {
    let mut body = BytesMut::new();
    while let Some(chunk) = response.chunk().await? {
        if body.len() + chunk.len() > MAX_BUFFERED_RESPONSE {
            return Ok(None);
        }
        body.extend_from_slice(&chunk);
    }
    Ok(Some(body.freeze()))
}

/// A response body that is read in chunks, for exports too large to hold in memory.
///
/// The client's timeout does not apply while the body is read.
pub struct ByteStream {
    response: reqwest::Response,
}

impl ByteStream {
    /// Returns the next chunk of the body, or `None` when the body has ended.
    ///
    /// # Errors
    ///
    /// Returns [`Error::Transport`] when the connection fails before the body ends.
    pub async fn chunk(&mut self) -> Result<Option<Bytes>, Error> {
        self.response
            .chunk()
            .await
            .map_err(|error| Error::Transport(TransportError::new(error)))
    }
}

impl fmt::Debug for ByteStream {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("ByteStream").finish_non_exhaustive()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn backoff_doubles_from_half_a_second_up_to_twenty() {
        let seconds: Vec<f64> = (0..8)
            .map(|attempt| backoff(attempt).as_secs_f64())
            .collect();
        assert_eq!(seconds, [0.5, 1.0, 2.0, 4.0, 8.0, 16.0, 20.0, 20.0]);
        assert_eq!(backoff(u32::MAX), MAX_RETRY_DELAY);
    }

    #[test]
    fn the_wait_before_a_retry_is_the_backoff_with_a_random_spread() {
        let wait = |attempt| Failure::Timeout.retry_delay(true, attempt, 2).unwrap();
        let first: Vec<f64> = (0..100).map(|_| wait(0).as_secs_f64()).collect();
        // A wait is rounded to whole nanoseconds, so it can land on the upper bound.
        assert!(
            first.iter().all(|wait| (0.25..=0.5).contains(wait)),
            "{first:?}"
        );
        assert!(first.iter().any(|wait| *wait != first[0]), "{first:?}");
        for _ in 0..100 {
            let second = wait(1).as_secs_f64();
            assert!((0.5..=1.0).contains(&second), "{second}");
        }
    }

    #[test]
    fn jitter_stays_between_half_and_one() {
        let samples: Vec<f64> = (0..1000).map(|_| jitter()).collect();
        assert!(samples.iter().all(|factor| (0.5..1.0).contains(factor)));
        assert!(samples.iter().any(|factor| *factor != samples[0]));
        assert_eq!(spread(0), 0.5);
        assert!(spread(u64::MAX) < 1.0);
    }

    #[test]
    fn retry_after_takes_whole_seconds_only() {
        let header = |value: &'static str| {
            let mut headers = HeaderMap::new();
            headers.insert(header::RETRY_AFTER, http::HeaderValue::from_static(value));
            retry_after(&headers)
        };
        assert_eq!(header("7"), Some(7));
        assert_eq!(header("99999999999999999999999"), Some(u64::MAX));
        assert_eq!(header("Wed, 21 Oct 2015 07:28:00 GMT"), None);
        assert_eq!(header("1.5"), None);
        assert_eq!(header("-1"), None);
        assert_eq!(header(""), None);
        assert_eq!(retry_after(&HeaderMap::new()), None);
    }
}
