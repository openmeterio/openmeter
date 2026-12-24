//! A client that blocks the calling thread until each call finishes.
//!
//! It has the same services, methods and models as the async [`Client`](crate::Client).
//! Lists come back as an [`Iterator`] and streamed bodies as a [`Read`].
//!
//! ```no_run
//! # fn main() -> Result<(), openmeter_sdk::Error> {
//! let client = openmeter_sdk::Client::builder("https://openmeter.cloud/api/v3")
//!     .token("om_...")
//!     .build_blocking()?;
//! for meter in client.meters().list_all(&Default::default()) {
//!     println!("{}", meter?.key);
//! }
//! # Ok(())
//! # }
//! ```
//!
//! Each client runs its requests on one background thread of its own. Calling it from async
//! code panics, as does dropping the last copy of it there: use the async client instead.

mod resources;

use std::fmt;
use std::io::{self, Read};
use std::sync::Arc;

use bytes::Bytes;
use tokio::runtime::{Builder, Runtime};

pub use self::resources::*;
use crate::{ClientBuilder, Error};

/// The blocking client for the OpenMeter API.
///
/// Cloning is cheap, and the copies share one connection pool.
#[derive(Debug, Clone)]
pub struct Client {
    inner: crate::Client,
    runtime: Arc<Runtime>,
}

impl Client {
    /// Creates a client for the API at `base_url` that sends no credentials.
    ///
    /// Use [`Client::builder`](crate::Client::builder) and
    /// [`build_blocking`](ClientBuilder::build_blocking) to set a token or other options.
    ///
    /// # Errors
    ///
    /// Returns [`Error::Config`] in the cases [`build_blocking`](ClientBuilder::build_blocking) does.
    pub fn new(base_url: impl Into<String>) -> Result<Self, Error> {
        crate::Client::builder(base_url).build_blocking()
    }
}

impl ClientBuilder {
    /// Builds a [blocking client](Client) instead of an async one.
    ///
    /// # Errors
    ///
    /// Returns [`Error::Config`] in the cases [`build`](ClientBuilder::build) does, or when
    /// the background thread cannot be started.
    pub fn build_blocking(self) -> Result<Client, Error> {
        // One worker thread keeps pooled connections serviced between calls.
        let runtime = Builder::new_multi_thread()
            .worker_threads(1)
            .thread_name("openmeter-sdk")
            .enable_all()
            .build()
            .map_err(|error| {
                Error::Config(format!("cannot start the background thread: {error}"))
            })?;
        Ok(Client {
            inner: self.build()?,
            runtime: Arc::new(runtime),
        })
    }
}

/// Every item of a paginated list, fetched one page at a time as the iterator advances.
///
/// After the first error the iterator is finished.
#[must_use = "a pager does nothing until it is iterated"]
pub struct Pager<T> {
    inner: crate::Pager<T>,
    runtime: Arc<Runtime>,
}

impl<T> Pager<T> {
    fn new(runtime: Arc<Runtime>, inner: crate::Pager<T>) -> Self {
        Self { inner, runtime }
    }
}

impl<T> Iterator for Pager<T> {
    type Item = Result<T, Error>;

    fn next(&mut self) -> Option<Self::Item> {
        self.runtime.block_on(self.inner.next())
    }
}

impl<T> fmt::Debug for Pager<T> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        self.inner.fmt(f)
    }
}

/// A response body that is read as it arrives.
pub struct ByteStream {
    inner: crate::ByteStream,
    runtime: Arc<Runtime>,
    /// What is left of the last chunk received.
    chunk: Bytes,
}

impl ByteStream {
    fn new(runtime: Arc<Runtime>, inner: crate::ByteStream) -> Self {
        Self {
            inner,
            runtime,
            chunk: Bytes::new(),
        }
    }
}

// The buffered chunk is response data, which does not belong in a log.
impl fmt::Debug for ByteStream {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("ByteStream").finish_non_exhaustive()
    }
}

impl Read for ByteStream {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        // Nothing can be handed over, so nothing is waited for.
        if buf.is_empty() {
            return Ok(0);
        }
        while self.chunk.is_empty() {
            match self
                .runtime
                .block_on(self.inner.chunk())
                .map_err(io::Error::other)?
            {
                Some(chunk) => self.chunk = chunk,
                None => return Ok(0),
            }
        }
        let len = buf.len().min(self.chunk.len());
        buf[..len].copy_from_slice(&self.chunk.split_to(len));
        Ok(len)
    }
}
