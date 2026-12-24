use std::fmt;
use std::sync::Arc;
use std::time::Duration;

use http::{HeaderValue, header};
use percent_encoding::percent_decode_str;
use reqwest::Url;

use crate::Error;

const DEFAULT_TIMEOUT: Duration = Duration::from_secs(30);
const DEFAULT_MAX_RETRIES: u32 = 2;
const DEFAULT_USER_AGENT: &str = concat!("openmeter-rust-sdk/", env!("CARGO_PKG_VERSION"));
/// Anything shorter protects nothing, and leaving it out of an error text would only garble it.
const MIN_SECRET_LEN: usize = 4;

/// An asynchronous client for the OpenMeter API.
///
/// Every operation is a method on a resource, reached through an accessor such
/// as [`meters`](Self::meters). Cloning a client is cheap, and the clones share
/// one connection pool.
///
/// The client runs on Tokio and needs a runtime with I/O and timers enabled, which
/// `#[tokio::main]` and `Builder::enable_all` give. A call made anywhere else panics.
///
/// ```no_run
/// # async fn run() -> Result<(), openmeter_sdk::Error> {
/// let client = openmeter_sdk::Client::builder("https://openmeter.cloud/api/v3")
///     .token("om_...")
///     .build()?;
/// let meter = client.meters().get("01G65Z755AFWAKHE12NY0CQ9FH").await?;
/// println!("{}", meter.name);
/// # Ok(())
/// # }
/// ```
#[derive(Clone)]
pub struct Client {
    pub(crate) inner: Arc<Inner>,
}

pub(crate) struct Inner {
    pub(crate) http: reqwest::Client,
    /// Without a fragment and without a trailing slash in the path. Its query goes out with
    /// every request, as it was written.
    pub(crate) base_url: Url,
    pub(crate) authorization: Option<HeaderValue>,
    pub(crate) user_agent: HeaderValue,
    pub(crate) max_retries: u32,
    pub(crate) timeout: Option<Duration>,
    /// What the client sends as a credential, longest first. A server can repeat a request
    /// in its answer, so an API error leaves these out of its text.
    pub(crate) secrets: Arc<[String]>,
}

impl Client {
    /// Creates a client that sends no token, for a self-hosted server without authentication.
    ///
    /// `base_url` is the API root, for example `http://localhost:8888/api/v3`.
    pub fn new(base_url: impl Into<String>) -> Result<Self, Error> {
        Self::builder(base_url).build()
    }

    /// Starts building a client for the API at `base_url`, for example
    /// `https://openmeter.cloud/api/v3`.
    pub fn builder(base_url: impl Into<String>) -> ClientBuilder {
        ClientBuilder {
            base_url: base_url.into(),
            token: None,
            user_agent: None,
            max_retries: DEFAULT_MAX_RETRIES,
            timeout: Some(DEFAULT_TIMEOUT),
            http: None,
        }
    }
}

impl fmt::Debug for Client {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        // The base URL can carry credentials in its userinfo or query, so only the host is shown.
        f.debug_struct("Client")
            .field("host", &self.inner.base_url.host_str())
            .field("max_retries", &self.inner.max_retries)
            .field("timeout", &self.inner.timeout)
            .finish_non_exhaustive()
    }
}

/// Configures and builds a [`Client`].
#[must_use]
pub struct ClientBuilder {
    base_url: String,
    token: Option<String>,
    user_agent: Option<String>,
    max_retries: u32,
    timeout: Option<Duration>,
    http: Option<reqwest::ClientBuilder>,
}

impl ClientBuilder {
    /// Sets the API key, sent as a bearer token with every request.
    ///
    /// A token cannot be combined with credentials in the base URL.
    pub fn token(mut self, token: impl Into<String>) -> Self {
        self.token = Some(token.into());
        self
    }

    /// Replaces the default `User-Agent` header, `openmeter-rust-sdk/<version>`.
    pub fn user_agent(mut self, user_agent: impl Into<String>) -> Self {
        self.user_agent = Some(user_agent.into());
        self
    }

    /// Sets how often a failed request is sent again. The default is 2.
    ///
    /// A `GET` request is repeated after a network failure, a timeout or a 408,
    /// 429, 500, 502, 503 or 504 response. Any other request is only repeated
    /// when the server did not act on it: the connection could not be opened,
    /// an HTTP/2 server refused the request with `REFUSED_STREAM`, or the
    /// response is 408 or 429.
    pub fn max_retries(mut self, max_retries: u32) -> Self {
        self.max_retries = max_retries;
        self
    }

    /// Sets how long one attempt may take, from sending the request to reading
    /// the whole response. The default is 30 seconds, and `None` removes the limit.
    ///
    /// For a streamed response the limit ends when the response headers arrive.
    pub fn timeout(mut self, timeout: impl Into<Option<Duration>>) -> Self {
        self.timeout = timeout.into();
        self
    }

    /// Builds the HTTP client from `builder`, a [`reqwest::ClientBuilder`], to set
    /// a proxy, extra root certificates or connection limits. The crate re-exports
    /// [`reqwest`](crate::reqwest) in the version this method takes.
    ///
    /// Without this call the client has reqwest's defaults, which include the
    /// proxy settings of the environment, such as `HTTPS_PROXY`.
    ///
    /// The SDK turns redirects off on it: a redirected write may already have
    /// been carried out, so a redirect is reported as an error instead. It also
    /// turns off reqwest's own retries, so that [`max_retries`](Self::max_retries)
    /// is the only setting that decides how often a request is sent.
    ///
    /// The SDK does not know a credential that `builder` sends as a default
    /// header, so it cannot keep that one out of the text of an [`ApiError`](crate::ApiError).
    pub fn http_client(mut self, builder: reqwest::ClientBuilder) -> Self {
        self.http = Some(builder);
        self
    }

    /// Builds the client.
    ///
    /// Fails with [`Error::Config`] when the base URL is not an absolute
    /// `http` or `https` URL, when a token is combined with credentials in the
    /// base URL, or when the token or user agent cannot be sent as a header.
    pub fn build(self) -> Result<Client, Error> {
        // The value is left out of every message: a base URL can carry credentials.
        let mut base_url = Url::parse(&self.base_url)
            .ok()
            .filter(|url| matches!(url.scheme(), "http" | "https") && url.has_host())
            .ok_or_else(|| {
                Error::Config("the base URL must be an absolute http or https URL".into())
            })?;

        let has_credentials = !base_url.username().is_empty() || base_url.password().is_some();
        let token = self.token.filter(|token| !token.is_empty());

        let authorization = match &token {
            // reqwest sends credentials from the URL in the Authorization header, in place of the token.
            Some(_) if has_credentials => {
                return Err(Error::Config(
                    "a token cannot be combined with credentials in the base URL".into(),
                ));
            }
            Some(token) => {
                let mut value =
                    HeaderValue::from_str(&format!("Bearer {token}")).map_err(|_| {
                        Error::Config("the token contains characters a header cannot carry".into())
                    })?;
                value.set_sensitive(true);
                Some(value)
            }
            None => None,
        };
        let user_agent =
            HeaderValue::from_str(self.user_agent.as_deref().unwrap_or(DEFAULT_USER_AGENT))
                .map_err(|_| {
                    Error::Config("the user agent contains characters a header cannot carry".into())
                })?;

        base_url.set_fragment(None);
        let path = base_url.path().trim_end_matches('/').to_owned();
        base_url.set_path(&path);

        // reqwest is built without a crypto provider and panics when the process has none.
        // The call changes nothing when the application installed its own.
        #[cfg(feature = "rustls")]
        let _ = rustls::crypto::aws_lc_rs::default_provider().install_default();

        // The SDK alone decides what is sent again. reqwest's own retries would come on top
        // of it, and a caller's retry policy could repeat a write.
        let http = self
            .http
            .unwrap_or_default()
            .redirect(reqwest::redirect::Policy::none())
            .retry(reqwest::retry::never())
            .build()
            .map_err(|error| {
                Error::Config(format!("the HTTP client could not be built: {error}"))
            })?;

        // reqwest sends the user name and password of a URL as this header.
        let basic = http.get(base_url.clone()).build().ok().and_then(|request| {
            let sent = request
                .headers()
                .get(header::AUTHORIZATION)?
                .to_str()
                .ok()?;
            Some(sent.strip_prefix("Basic ")?.to_owned())
        });
        let secrets = secrets(&base_url, token.as_deref(), basic);

        Ok(Client {
            inner: Arc::new(Inner {
                http,
                base_url,
                authorization,
                user_agent,
                max_retries: self.max_retries,
                timeout: self.timeout,
                secrets,
            }),
        })
    }
}

/// The credentials of a client in every form it sends them, and in the forms a server that
/// decodes and encodes them again would repeat them, longest first.
fn secrets(base_url: &Url, token: Option<&str>, basic: Option<String>) -> Arc<[String]> {
    let mut encoded_again = base_url.clone();
    encoded_again
        .query_pairs_mut()
        .clear()
        .extend_pairs(base_url.query_pairs());
    // A parameter without a value is its own value.
    let value = |pair: &str| {
        pair.split_once('=')
            .map_or(pair, |(_, value)| value)
            .to_owned()
    };
    let written = [base_url.query(), encoded_again.query()]
        .into_iter()
        .flatten()
        .flat_map(|query| query.split('&').map(value))
        .chain([base_url.username(), base_url.password().unwrap_or_default()].map(str::to_owned));
    let mut secrets: Vec<String> = written
        .flat_map(|text| {
            let decoded = |text: &str| percent_decode_str(text).decode_utf8_lossy().into_owned();
            // A form reads a plus as a blank before it decodes the rest.
            [decoded(&text.replace('+', " ")), decoded(&text), text]
        })
        // A server reads the token without the blanks around it.
        .chain(
            token
                .into_iter()
                .flat_map(|token| [token.trim(), token].map(str::to_owned)),
        )
        .chain(basic)
        .filter(|secret| secret.len() >= MIN_SECRET_LEN)
        .collect();
    // A secret inside a longer one is left out with it.
    secrets.sort_by(|a, b| b.len().cmp(&a.len()).then_with(|| a.cmp(b)));
    secrets.dedup();
    secrets.into()
}

impl fmt::Debug for ClientBuilder {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("ClientBuilder")
            .field("max_retries", &self.max_retries)
            .field("timeout", &self.timeout)
            .finish_non_exhaustive()
    }
}
