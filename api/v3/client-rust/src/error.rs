use std::fmt;
use std::sync::Arc;

use bytes::Bytes;
use http::{HeaderMap, StatusCode};
use serde_json::{Map, Value};

/// How much of an error response body is kept. The Go SDK keeps the same amount.
pub(crate) const MAX_ERROR_BODY: usize = 1 << 20;
const MAX_INLINE_BODY: usize = 512;

/// The error returned by every fallible call in this crate.
#[derive(Debug)]
#[non_exhaustive]
pub enum Error {
    /// The API answered with a status outside the 2xx range.
    Api(Box<ApiError>),
    /// The request could not be sent, or the response could not be read.
    Transport(TransportError),
    /// The response body is not what the SDK expects for this operation.
    Decode(DecodeError),
    /// The SDK refused to send the request, for example because an ID is empty
    /// or a number in the body is NaN. Nothing reached the server.
    InvalidRequest(InvalidRequestError),
    /// The client could not be built from the given configuration.
    Config(ConfigError),
    /// A paginated list did not end or did not advance.
    Pagination(PaginationError),
}

impl Error {
    pub(crate) fn invalid_request(message: impl Into<String>) -> Self {
        Self::InvalidRequest(InvalidRequestError::new(message))
    }

    pub(crate) fn config(message: impl Into<String>) -> Self {
        Self::Config(ConfigError::new(message))
    }

    pub(crate) fn pagination(message: impl Into<String>) -> Self {
        Self::Pagination(PaginationError::new(message))
    }

    /// The API error, when the server answered with a status outside 2xx.
    #[must_use]
    pub fn as_api(&self) -> Option<&ApiError> {
        match self {
            Self::Api(error) => Some(error),
            _ => None,
        }
    }

    /// The HTTP status, when the server answered with a status outside 2xx.
    #[must_use]
    pub fn status(&self) -> Option<StatusCode> {
        self.as_api().map(ApiError::status)
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Api(error) => error.fmt(f),
            Self::Transport(error) => error.fmt(f),
            Self::Decode(error) => error.fmt(f),
            Self::InvalidRequest(error) => error.fmt(f),
            Self::Config(error) => error.fmt(f),
            Self::Pagination(error) => error.fmt(f),
        }
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Transport(error) => std::error::Error::source(error),
            _ => None,
        }
    }
}

/// A response with a status outside the 2xx range.
///
/// The API answers errors with an RFC 7807 problem document. Its well-known
/// fields have accessors, and [`problem`](Self::problem) holds the whole
/// document, so extension fields such as `invalid_parameters` stay reachable.
/// When the body is not a problem document, for example an HTML page from a
/// proxy, the accessors return `None` and [`body`](Self::body) still holds
/// the raw response.
///
/// A server can repeat parts of the request in its answer. The `Display` and
/// `Debug` output therefore print `[redacted]` where the response holds the
/// client's token, the credentials of the base URL or a value of its query.
/// The accessors return the response as it came.
///
/// The check compares text. It knows each credential in the form the client
/// sends and in its usual encodings. It does not recognize a value shorter
/// than 4 bytes, a copy that the server cut short or encoded some other way,
/// or a credential set as a default header on a caller's `reqwest` builder.
#[derive(Clone)]
pub struct ApiError {
    status: StatusCode,
    headers: HeaderMap,
    body: Bytes,
    problem: Map<String, Value>,
    secrets: Arc<[String]>,
}

impl ApiError {
    pub(crate) fn new(
        status: StatusCode,
        headers: HeaderMap,
        mut body: Vec<u8>,
        secrets: Arc<[String]>,
    ) -> Self {
        body.truncate(MAX_ERROR_BODY);
        let problem = match serde_json::from_slice(&body) {
            Ok(Value::Object(problem)) => problem,
            _ => Map::new(),
        };
        Self {
            status,
            headers,
            body: body.into(),
            problem,
            secrets,
        }
    }

    /// `text` without the credentials the client sends.
    fn without_secrets(&self, text: &str) -> String {
        self.secrets.iter().fold(text.to_owned(), |text, secret| {
            text.replace(&**secret, "[redacted]")
        })
    }

    /// `value` without the credentials the client sends in its strings and keys.
    fn redacted(&self, value: Value) -> Value {
        match value {
            Value::String(text) => Value::String(self.without_secrets(&text)),
            Value::Array(items) => items.into_iter().map(|item| self.redacted(item)).collect(),
            Value::Object(fields) => fields
                .into_iter()
                .map(|(key, field)| (self.without_secrets(&key), self.redacted(field)))
                .collect(),
            other => other,
        }
    }

    /// The HTTP status of the response.
    #[must_use]
    pub fn status(&self) -> StatusCode {
        self.status
    }

    /// The response headers, for example `Retry-After` on a 429.
    #[must_use]
    pub fn headers(&self) -> &HeaderMap {
        &self.headers
    }

    /// The raw response body, cut off after 1 MiB.
    #[must_use]
    pub fn body(&self) -> &[u8] {
        &self.body
    }

    /// The problem document, or an empty map when the body is not one.
    #[must_use]
    pub fn problem(&self) -> &Map<String, Value> {
        &self.problem
    }

    /// A short summary of the problem.
    #[must_use]
    pub fn title(&self) -> Option<&str> {
        self.text("title")
    }

    /// A URI that identifies the kind of problem.
    #[must_use]
    pub fn r#type(&self) -> Option<&str> {
        self.text("type")
    }

    /// An explanation of this occurrence of the problem.
    #[must_use]
    pub fn detail(&self) -> Option<&str> {
        self.text("detail")
    }

    /// The correlation ID of the request, for example `kong:trace:1234567890`.
    #[must_use]
    pub fn instance(&self) -> Option<&str> {
        self.text("instance")
    }

    fn text(&self, key: &str) -> Option<&str> {
        self.problem
            .get(key)?
            .as_str()
            .filter(|text| !text.is_empty())
    }
}

impl std::error::Error for ApiError {}

impl fmt::Display for ApiError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let status = self.status.as_u16();
        match (self.title(), self.detail()) {
            (Some(title), Some(detail)) => {
                let text = self.without_secrets(&format!("{title}: {detail}"));
                write!(f, "{status} {text}")
            }
            (Some(title), None) => write!(f, "{status} {}", self.without_secrets(title)),
            _ => {
                // JSON can write a credential with escapes, such as `\/` for a slash. The text
                // of the body does not show it then, so the body is printed as it reads.
                let reread = serde_json::from_slice(&self.body)
                    .ok()
                    .and_then(|value: Value| {
                        let clean = self.redacted(value.clone());
                        (clean != value).then(|| clean.to_string())
                    });
                let body = String::from_utf8_lossy(&self.body);
                // The whole body is searched, so a credential cut in two by the limit stays out.
                let text = self.without_secrets(reread.as_deref().unwrap_or(&body));
                let inline: String = text.chars().take(MAX_INLINE_BODY).collect();
                let suffix = if inline.len() < text.len() {
                    "… (truncated)"
                } else {
                    ""
                };
                write!(f, "unexpected status {status}: {inline}{suffix}")
            }
        }
    }
}

// The body can be 1 MiB and can echo what the request sent, so Debug prints its length only.
impl fmt::Debug for ApiError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let shown = |text: Option<&str>| text.map(|text| self.without_secrets(text));
        f.debug_struct("ApiError")
            .field("status", &self.status)
            .field("title", &shown(self.title()))
            .field("detail", &shown(self.detail()))
            .field("instance", &shown(self.instance()))
            .field("body_len", &self.body.len())
            .finish_non_exhaustive()
    }
}

/// A request that could not be sent, or a response that could not be read.
///
/// The underlying error is available through [`std::error::Error::source`].
#[derive(Debug)]
pub struct TransportError {
    timeout: bool,
    connect: bool,
    source: Option<reqwest::Error>,
}

impl TransportError {
    pub(crate) fn new(error: reqwest::Error) -> Self {
        Self {
            timeout: error.is_timeout(),
            connect: error.is_connect(),
            // The URL can carry credentials, from the base URL or its query.
            source: Some(error.without_url()),
        }
    }

    pub(crate) fn timeout() -> Self {
        Self {
            timeout: true,
            connect: false,
            source: None,
        }
    }

    /// Whether the request ran out of time.
    #[must_use]
    pub fn is_timeout(&self) -> bool {
        self.timeout
    }

    /// Whether the connection could not be opened. The request never left.
    #[must_use]
    pub fn is_connect(&self) -> bool {
        self.connect
    }
}

impl std::error::Error for TransportError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        self.source.as_ref().map(|source| source as _)
    }
}

impl fmt::Display for TransportError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(if self.connect {
            "could not connect to the server"
        } else if self.timeout {
            "the request timed out"
        } else {
            "the request failed"
        })
    }
}

/// Declares an error that holds a message. The message is private, so that the error can
/// hold more later without a breaking change.
macro_rules! message_error {
    ($(#[$meta:meta])* $name:ident, $prefix:literal) => {
        $(#[$meta])*
        #[derive(Debug)]
        pub struct $name {
            message: String,
        }

        impl $name {
            pub(crate) fn new(message: impl Into<String>) -> Self {
                Self {
                    message: message.into(),
                }
            }
        }

        impl std::error::Error for $name {}

        impl fmt::Display for $name {
            fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                write!(f, "{}: {}", $prefix, self.message)
            }
        }
    };
}

message_error! {
    /// A response body that is not what the SDK expects for the operation.
    DecodeError, "cannot decode the response body"
}

message_error! {
    /// A request that the SDK refused to send.
    InvalidRequestError, "invalid request"
}

message_error! {
    /// A configuration that no client can be built from.
    ConfigError, "invalid client configuration"
}

message_error! {
    /// A paginated list that did not end or did not advance.
    PaginationError, "pagination failed"
}

impl DecodeError {
    pub(crate) fn json(error: &serde_json::Error) -> Self {
        Self::new(without_values(&error.to_string()))
    }
}

/// Removes the offending value from a serde message such as
/// `invalid type: string "sk_live_1", expected u64`. A response can hold credentials,
/// and an error message ends up in logs.
fn without_values(message: &str) -> String {
    for prefix in ["invalid type", "invalid value"] {
        if let Some(start) = message.find(&format!("{prefix}: "))
            && let Some(end) = message[start..].rfind(", expected ")
        {
            return format!("{}{prefix}{}", &message[..start], &message[start + end..]);
        }
    }
    message.to_owned()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn decode_messages_do_not_repeat_the_value() {
        let error = serde_json::from_str::<u64>(r#""sk_live_1""#).unwrap_err();
        let message = DecodeError::json(&error).to_string();
        assert!(!message.contains("sk_live_1"), "{message}");
        assert!(message.contains("invalid type, expected u64"), "{message}");

        let missing = serde_json::from_str::<crate::models::PageMeta>("{}").unwrap_err();
        assert!(
            DecodeError::json(&missing)
                .to_string()
                .contains("missing field `number`")
        );
    }

    #[test]
    fn every_error_is_a_std_error_that_can_cross_threads() {
        fn assert_error<T: std::error::Error + Send + Sync + 'static>() {}
        assert_error::<Error>();
        assert_error::<ApiError>();
        assert_error::<TransportError>();
        assert_error::<DecodeError>();
        assert_error::<InvalidRequestError>();
        assert_error::<ConfigError>();
        assert_error::<PaginationError>();
    }
}
