use std::fmt;
use std::future::{Future, poll_fn};
use std::pin::Pin;
use std::task::{Context, Poll, ready};

use futures_core::Stream;
use serde::{Deserialize, Serialize};

use crate::Error;
use crate::models::{CursorMetaPage, PageMeta};

const MAX_PAGES: u32 = 10_000;
const LIST_ALL_PAGE_SIZE: u32 = 100;

/// Selects a page of a list that is paginated by page number.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[non_exhaustive]
pub struct PageParams {
    /// The number of items per page.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub size: Option<u32>,
    /// The page number, starting at 1.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub number: Option<u32>,
}

impl PageParams {
    /// Selects the first page. With no size set, a `list` call gets the server's
    /// default size and a pager asks for 100 items a page.
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    /// Sets the number of items per page.
    #[must_use]
    pub fn size(mut self, size: u32) -> Self {
        self.size = Some(size);
        self
    }

    /// Sets the page number, starting at 1.
    #[must_use]
    pub fn number(mut self, number: u32) -> Self {
        self.number = Some(number);
        self
    }
}

/// Selects a page of a list that is paginated by cursor.
///
/// Set `after` to walk forward or `before` to walk backward. Setting both is an error.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[non_exhaustive]
pub struct CursorPageParams {
    /// The number of items per page.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub size: Option<u32>,
    /// Request the page that follows this cursor.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub after: Option<String>,
    /// Request the page that precedes this cursor.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub before: Option<String>,
}

impl CursorPageParams {
    /// Selects the first page. With no size set, a `list` call gets the server's
    /// default size and a pager asks for 100 items a page.
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    /// Sets the number of items per page.
    #[must_use]
    pub fn size(mut self, size: u32) -> Self {
        self.size = Some(size);
        self
    }

    /// Requests the page that follows `cursor`.
    #[must_use]
    pub fn after(mut self, cursor: impl Into<String>) -> Self {
        self.after = Some(cursor.into());
        self
    }

    /// Requests the page that precedes `cursor`.
    #[must_use]
    pub fn before(mut self, cursor: impl Into<String>) -> Self {
        self.before = Some(cursor.into());
        self
    }
}

type Fetch<T> = Pin<Box<dyn Future<Output = Result<(Vec<T>, PageInfo), Error>> + Send>>;
type FetchPage<T> = Box<dyn FnMut(&Position) -> Fetch<T> + Send>;

/// The page to request, for either pagination style.
struct Position {
    size: u32,
    number: u32,
    after: Option<String>,
    before: Option<String>,
}

/// What a response says about the rest of the list.
struct PageInfo {
    total: u64,
    next: Option<String>,
    previous: Option<String>,
}

/// Every item of a paginated list, fetched one page at a time.
///
/// Pages are requested only as items are consumed. Call [`next`](Self::next)
/// in a loop, collect everything with [`into_vec`](Self::into_vec), or use the
/// pager as a `futures_core::Stream`. After the first error the pager is finished.
///
/// A list paginated by number ends on an empty page, or when the pager has read as
/// many items as the server reports in total. A list paginated by cursor ends when
/// the server gives no further cursor in the direction of the walk, or on an empty
/// page. A cursor that comes back unchanged, or a list that has not ended after
/// 10,000 pages, is an [`Error::Pagination`].
///
/// ```no_run
/// # async fn run(client: openmeter_sdk::Client) -> Result<(), openmeter_sdk::Error> {
/// let mut meters = client.meters().list_all(&Default::default());
/// while let Some(meter) = meters.next().await {
///     println!("{}", meter?.key);
/// }
/// # Ok(())
/// # }
/// ```
#[must_use = "a pager does nothing until it is polled"]
pub struct Pager<T> {
    fetch: FetchPage<T>,
    cursor: bool,
    position: Position,
    pending: Option<Fetch<T>>,
    items: std::vec::IntoIter<T>,
    /// The length and page info of the page whose items are being handed out.
    current: Option<(usize, PageInfo)>,
    fetched: u32,
    /// How many items the pages fetched so far held.
    seen: u64,
    done: bool,
}

// Nothing is pinned structurally: the pending future is boxed and items are moved out by value.
impl<T> Unpin for Pager<T> {}

impl<T> Pager<T> {
    pub(crate) fn numbered<F, Fut>(start: Option<PageParams>, mut fetch: F) -> Self
    where
        F: FnMut(PageParams) -> Fut + Send + 'static,
        Fut: Future<Output = Result<(Vec<T>, PageMeta), Error>> + Send + 'static,
    {
        let start = start.unwrap_or_default();
        let position = Position {
            size: start.size.unwrap_or(LIST_ALL_PAGE_SIZE),
            number: start.number.unwrap_or(1),
            after: None,
            before: None,
        };
        Self::new(false, position, move |position| {
            let page = fetch(PageParams {
                size: Some(position.size),
                number: Some(position.number),
            });
            Box::pin(async move {
                let (items, meta) = page.await?;
                let info = PageInfo {
                    total: meta.total,
                    next: None,
                    previous: None,
                };
                Ok((items, info))
            })
        })
    }

    pub(crate) fn cursor<F, Fut>(start: Option<CursorPageParams>, mut fetch: F) -> Self
    where
        F: FnMut(CursorPageParams) -> Fut + Send + 'static,
        Fut: Future<Output = Result<(Vec<T>, CursorMetaPage), Error>> + Send + 'static,
    {
        let start = start.unwrap_or_default();
        let position = Position {
            size: start.size.unwrap_or(LIST_ALL_PAGE_SIZE),
            number: 1,
            after: start.after,
            before: start.before,
        };
        Self::new(true, position, move |position| {
            let page = fetch(CursorPageParams {
                size: Some(position.size),
                after: position.after.clone(),
                before: position.before.clone(),
            });
            Box::pin(async move {
                let (items, meta) = page.await?;
                let info = PageInfo {
                    total: 0,
                    next: meta.next,
                    previous: meta.previous,
                };
                Ok((items, info))
            })
        })
    }

    fn new(
        cursor: bool,
        position: Position,
        fetch: impl FnMut(&Position) -> Fetch<T> + Send + 'static,
    ) -> Self {
        Self {
            fetch: Box::new(fetch),
            cursor,
            position,
            pending: None,
            items: Vec::new().into_iter(),
            current: None,
            fetched: 0,
            seen: 0,
            done: false,
        }
    }

    /// Returns the next item, fetching another page when the current one is used up.
    ///
    /// Returns `None` when the list has ended.
    pub async fn next(&mut self) -> Option<Result<T, Error>> {
        poll_fn(|cx| Pin::new(&mut *self).poll_next(cx)).await
    }

    /// Fetches every remaining page and returns the items.
    ///
    /// # Errors
    ///
    /// Returns the first [`Error`] a page fails with, or [`Error::Pagination`] when the
    /// list does not end or does not advance.
    pub async fn into_vec(mut self) -> Result<Vec<T>, Error> {
        let mut items = Vec::new();
        while let Some(item) = self.next().await {
            items.push(item?);
        }
        Ok(items)
    }

    /// Moves to the page after the one that just ran out. Returns whether there is one.
    fn advance(&mut self, len: usize, info: PageInfo) -> Result<bool, Error> {
        if !self.cursor {
            // Items are counted, as in the Go SDK. A page shorter than the size the server
            // reports does not end the list: the server may hand out less than it says.
            self.seen = self.seen.saturating_add(len as u64);
            if len == 0 || (info.total > 0 && self.seen >= info.total) {
                return Ok(false);
            }
            let Some(next) = self.position.number.checked_add(1) else {
                return Ok(false);
            };
            self.position.number = next;
            return Ok(true);
        }
        // A cursor walk keeps the direction the caller started with: `before` walks backward.
        let (used, answered) = if self.position.before.is_some() {
            (&mut self.position.before, info.previous)
        } else {
            (&mut self.position.after, info.next)
        };
        let Some(answered) = answered.filter(|cursor| !cursor.is_empty()) else {
            return Ok(false);
        };
        if used.as_deref() == Some(answered.as_str()) {
            return Err(Error::Pagination(
                "the server answered a cursor with the same cursor".into(),
            ));
        }
        if len == 0 {
            return Ok(false);
        }
        *used = Some(answered);
        Ok(true)
    }

    fn finish(&mut self, error: Error) -> Poll<Option<Result<T, Error>>> {
        self.done = true;
        Poll::Ready(Some(Err(error)))
    }
}

impl<T> Stream for Pager<T> {
    type Item = Result<T, Error>;

    fn poll_next(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        let this = self.get_mut();
        loop {
            if let Some(item) = this.items.next() {
                return Poll::Ready(Some(Ok(item)));
            }
            if this.done {
                return Poll::Ready(None);
            }
            let Some(pending) = &mut this.pending else {
                if let Some((len, info)) = this.current.take() {
                    match this.advance(len, info) {
                        Ok(true) => {}
                        Ok(false) => this.done = true,
                        Err(error) => return this.finish(error),
                    }
                } else if this.position.after.is_some() && this.position.before.is_some() {
                    return this.finish(Error::InvalidRequest(
                        "cursor pagination cannot use both after and before".into(),
                    ));
                }
                if this.done {
                    return Poll::Ready(None);
                }
                if this.fetched == MAX_PAGES {
                    return this.finish(Error::Pagination(format!(
                        "the list did not end within {MAX_PAGES} pages"
                    )));
                }
                this.pending = Some((this.fetch)(&this.position));
                continue;
            };
            let page = ready!(pending.as_mut().poll(cx));
            this.pending = None;
            this.fetched += 1;
            match page {
                Ok((items, info)) => {
                    this.current = Some((items.len(), info));
                    this.items = items.into_iter();
                }
                Err(error) => return this.finish(error),
            }
        }
    }
}

impl<T> fmt::Debug for Pager<T> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Pager")
            .field("fetched_pages", &self.fetched)
            .field("done", &self.done)
            .finish_non_exhaustive()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn cursor_page(next: u32) -> CursorMetaPage {
        CursorMetaPage {
            first: None,
            last: None,
            next: Some(next.to_string()),
            previous: None,
            size: 1,
        }
    }

    #[tokio::test]
    async fn a_list_that_never_ends_is_cut_off() {
        let mut page = 0;
        let mut pager = Pager::cursor(None, move |_| {
            page += 1;
            std::future::ready(Ok((vec![page], cursor_page(page))))
        });
        for expected in 1..=MAX_PAGES {
            assert_eq!(pager.next().await.unwrap().unwrap(), expected);
        }
        let error = pager.next().await.unwrap().unwrap_err();
        assert!(matches!(error, Error::Pagination(_)), "{error:?}");
        assert!(pager.next().await.is_none());
    }

    #[tokio::test]
    async fn the_last_page_number_ends_the_list() {
        let start = PageParams::new().size(1).number(u32::MAX);
        let pager = Pager::numbered(Some(start), |page| {
            let meta = PageMeta {
                number: u64::from(page.number.unwrap()),
                size: 1,
                total: 0,
            };
            std::future::ready(Ok((vec![()], meta)))
        });
        assert_eq!(pager.into_vec().await.unwrap(), [()]);
    }
}
