//! How `list_all` walks the pages of a list.

mod common;

use common::meter;
use futures_util::StreamExt;
use openmeter_sdk::models::{ListMeteringEventsParams, ListMetersParams};
use openmeter_sdk::{Client, CursorPageParams, Error, PageParams};
use serde_json::{Value, json};
use wiremock::matchers::{method, query_param, query_param_is_missing};
use wiremock::{Mock, MockServer, ResponseTemplate};

fn client(base_url: &str) -> Client {
    Client::new(base_url).expect("the client builds")
}

fn meters(ids: &[&str], number: u64, size: u64, total: u64) -> ResponseTemplate {
    let data: Vec<Value> = ids.iter().map(|id| meter(id)).collect();
    ResponseTemplate::new(200).set_body_json(json!({
        "data": data,
        "meta": {"page": {"number": number, "size": size, "total": total}},
    }))
}

fn events(ids: &[&str], next: Option<&str>, previous: Option<&str>) -> ResponseTemplate {
    let data: Vec<Value> = ids
        .iter()
        .map(|id| {
            json!({
                "event": {"id": id, "source": "test", "specversion": "1.0", "type": "prompt", "subject": "s"},
                "ingested_at": "2026-01-01T00:00:00Z",
                "stored_at": "2026-01-01T00:00:00Z",
            })
        })
        .collect();
    ResponseTemplate::new(200).set_body_json(json!({
        "data": data,
        "meta": {"page": {"size": 2, "next": next, "previous": previous}},
    }))
}

async fn queries(server: &MockServer) -> Vec<Vec<(String, String)>> {
    server
        .received_requests()
        .await
        .expect("requests are recorded")
        .iter()
        .map(|request| request.url.query_pairs().into_owned().collect())
        .collect()
}

fn pairs(expected: &[(&str, &str)]) -> Vec<(String, String)> {
    expected
        .iter()
        .map(|(name, value)| (name.to_string(), value.to_string()))
        .collect()
}

#[tokio::test]
async fn numbered_pages_without_a_total_are_walked_until_an_empty_page() {
    let server = MockServer::start().await;
    let pages = [
        ("1", &["a", "b"][..]),
        ("2", &["c", "d"]),
        ("3", &["e"]),
        ("4", &[]),
    ];
    for (number, ids) in pages {
        Mock::given(method("GET"))
            .and(query_param("page[number]", number))
            .respond_with(meters(ids, number.parse().unwrap(), 2, 0))
            .mount(&server)
            .await;
    }
    let params = ListMetersParams::new()
        .page(PageParams::new().size(2))
        .sort("key");
    let found = client(&server.uri())
        .meters()
        .list_all(&params)
        .into_vec()
        .await
        .unwrap();
    let ids: Vec<&str> = found.iter().map(|meter| meter.id.as_str()).collect();
    assert_eq!(ids, ["a", "b", "c", "d", "e"]);
    assert_eq!(
        queries(&server).await,
        [
            pairs(&[("page[number]", "1"), ("page[size]", "2"), ("sort", "key")]),
            pairs(&[("page[number]", "2"), ("page[size]", "2"), ("sort", "key")]),
            pairs(&[("page[number]", "3"), ("page[size]", "2"), ("sort", "key")]),
            pairs(&[("page[number]", "4"), ("page[size]", "2"), ("sort", "key")]),
        ]
    );
}

#[tokio::test]
async fn a_page_shorter_than_the_size_the_server_reports_does_not_end_the_walk() {
    let server = MockServer::start().await;
    for (number, ids) in [("1", ["a", "b"]), ("2", ["c", "d"])] {
        Mock::given(method("GET"))
            .and(query_param("page[number]", number))
            .respond_with(meters(&ids, number.parse().unwrap(), 100, 4))
            .mount(&server)
            .await;
    }
    let found = client(&server.uri())
        .meters()
        .list_all(&ListMetersParams::new())
        .into_vec()
        .await
        .unwrap();
    let ids: Vec<&str> = found.iter().map(|meter| meter.id.as_str()).collect();
    assert_eq!(ids, ["a", "b", "c", "d"]);
    assert_eq!(queries(&server).await.len(), 2);
}

#[tokio::test]
async fn numbered_pages_stop_at_the_total() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .and(query_param("page[number]", "1"))
        .respond_with(meters(&["a", "b"], 1, 2, 4))
        .mount(&server)
        .await;
    Mock::given(method("GET"))
        .and(query_param("page[number]", "2"))
        .respond_with(meters(&["c", "d"], 2, 2, 4))
        .mount(&server)
        .await;
    let found = client(&server.uri())
        .meters()
        .list_all(&ListMetersParams::new())
        .into_vec()
        .await
        .unwrap();
    assert_eq!(found.len(), 4);
    let sent = queries(&server).await;
    assert_eq!(
        sent.len(),
        2,
        "the total is reached, so a third page is not asked for"
    );
    assert_eq!(
        sent[0],
        pairs(&[("page[number]", "1"), ("page[size]", "100")])
    );
}

#[tokio::test]
async fn numbered_pages_start_where_the_caller_says_and_nothing_is_fetched_before_polling() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .respond_with(meters(&[], 7, 3, 0))
        .mount(&server)
        .await;
    let params = ListMetersParams::new().page(PageParams::new().size(3).number(7));
    let mut pager = client(&server.uri()).meters().list_all(&params);
    assert!(queries(&server).await.is_empty());
    assert!(pager.next().await.is_none());
    assert!(pager.next().await.is_none());
    assert_eq!(
        queries(&server).await,
        [pairs(&[("page[number]", "7"), ("page[size]", "3")])]
    );
}

#[tokio::test]
async fn cursor_pages_follow_next_until_it_is_null() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .and(query_param_is_missing("page[after]"))
        .respond_with(events(&["e1", "e2"], Some("cursor-1"), None))
        .mount(&server)
        .await;
    Mock::given(method("GET"))
        .and(query_param("page[after]", "cursor-1"))
        .respond_with(events(&["e3", "e4"], Some("cursor-2"), Some("cursor-0")))
        .mount(&server)
        .await;
    Mock::given(method("GET"))
        .and(query_param("page[after]", "cursor-2"))
        .respond_with(events(&["e5"], None, Some("cursor-1")))
        .mount(&server)
        .await;
    let params = ListMeteringEventsParams::new().page(CursorPageParams::new().size(2));
    let mut pager = client(&server.uri()).events().list_all(&params);
    let mut ids = Vec::new();
    // The pager is also a Stream.
    while let Some(event) = StreamExt::next(&mut pager).await {
        ids.push(event.unwrap().event.id);
    }
    assert_eq!(ids, ["e1", "e2", "e3", "e4", "e5"]);
    assert_eq!(
        queries(&server).await,
        [
            pairs(&[("page[size]", "2")]),
            pairs(&[("page[after]", "cursor-1"), ("page[size]", "2")]),
            pairs(&[("page[after]", "cursor-2"), ("page[size]", "2")]),
        ]
    );
}

#[tokio::test]
async fn a_backward_walk_follows_previous() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .and(query_param("page[before]", "cursor-9"))
        .respond_with(events(&["e8"], Some("cursor-9"), Some("cursor-7")))
        .mount(&server)
        .await;
    Mock::given(method("GET"))
        .and(query_param("page[before]", "cursor-7"))
        .respond_with(events(&["e6"], Some("cursor-8"), None))
        .mount(&server)
        .await;
    let params = ListMeteringEventsParams::new().page(CursorPageParams::new().before("cursor-9"));
    let found = client(&server.uri())
        .events()
        .list_all(&params)
        .into_vec()
        .await
        .unwrap();
    let ids: Vec<&str> = found.iter().map(|event| event.event.id.as_str()).collect();
    assert_eq!(ids, ["e8", "e6"]);
    let sent = queries(&server).await;
    assert_eq!(sent.len(), 2);
    assert!(
        sent.iter()
            .all(|query| query.iter().all(|(name, _)| name != "page[after]"))
    );
}

#[tokio::test]
async fn a_cursor_that_does_not_advance_is_an_error() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .and(query_param_is_missing("page[after]"))
        .respond_with(events(&["e1"], Some("cursor-1"), None))
        .mount(&server)
        .await;
    Mock::given(method("GET"))
        .and(query_param("page[after]", "cursor-1"))
        .respond_with(events(&["e2"], Some("cursor-1"), None))
        .mount(&server)
        .await;
    let mut pager = client(&server.uri())
        .events()
        .list_all(&ListMeteringEventsParams::new());
    assert_eq!(pager.next().await.unwrap().unwrap().event.id, "e1");
    assert_eq!(pager.next().await.unwrap().unwrap().event.id, "e2");
    let error = pager.next().await.unwrap().unwrap_err();
    assert!(matches!(error, Error::Pagination(_)), "{error:?}");
    assert_eq!(
        error.to_string(),
        "pagination failed: the server answered a cursor with the same cursor"
    );
    assert!(
        pager.next().await.is_none(),
        "the pager is finished after an error"
    );
    assert_eq!(queries(&server).await.len(), 2);
}

#[tokio::test]
async fn an_empty_cursor_page_ends_the_walk_even_with_a_next_cursor() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .respond_with(events(&[], Some("c2"), None))
        .mount(&server)
        .await;
    let found = client(&server.uri())
        .events()
        .list_all(&ListMeteringEventsParams::new())
        .into_vec()
        .await
        .unwrap();
    assert!(found.is_empty());
    assert_eq!(queries(&server).await.len(), 1);
}

#[tokio::test]
async fn an_empty_page_that_repeats_the_cursor_is_an_error() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .respond_with(events(&[], Some("c1"), Some("c1")))
        .mount(&server)
        .await;
    for page in [
        CursorPageParams::new().after("c1"),
        CursorPageParams::new().before("c1"),
    ] {
        let error = client(&server.uri())
            .events()
            .list_all(&ListMeteringEventsParams::new().page(page))
            .into_vec()
            .await
            .unwrap_err();
        assert!(matches!(error, Error::Pagination(_)), "{error:?}");
    }
    assert_eq!(queries(&server).await.len(), 2);
}

#[tokio::test]
async fn after_and_before_together_are_refused_before_sending() {
    let server = MockServer::start().await;
    let params =
        ListMeteringEventsParams::new().page(CursorPageParams::new().after("a").before("b"));
    let error = client(&server.uri())
        .events()
        .list_all(&params)
        .into_vec()
        .await
        .unwrap_err();
    assert!(matches!(error, Error::InvalidRequest(_)), "{error:?}");
    assert!(queries(&server).await.is_empty());
}

#[tokio::test]
async fn an_error_ends_the_walk_after_the_items_already_fetched() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .and(query_param("page[number]", "1"))
        .respond_with(meters(&["a", "b"], 1, 2, 0))
        .mount(&server)
        .await;
    Mock::given(method("GET"))
        .and(query_param("page[number]", "2"))
        .respond_with(ResponseTemplate::new(403))
        .mount(&server)
        .await;
    let params = ListMetersParams::new().page(PageParams::new().size(2));
    let mut pager = client(&server.uri()).meters().list_all(&params);
    assert_eq!(pager.next().await.unwrap().unwrap().id, "a");
    assert_eq!(pager.next().await.unwrap().unwrap().id, "b");
    let error = pager.next().await.unwrap().unwrap_err();
    assert_eq!(error.status().map(|status| status.as_u16()), Some(403));
    assert!(pager.next().await.is_none());

    let all = client(&server.uri())
        .meters()
        .list_all(&params)
        .into_vec()
        .await;
    assert!(
        all.is_err(),
        "collecting reports the error instead of a partial list"
    );
}

#[tokio::test]
async fn path_arguments_are_kept_for_every_page() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .and(query_param("page[number]", "1"))
        .respond_with(ResponseTemplate::new(200).set_body_json(json!({
            "data": [],
            "meta": {"page": {"number": 1, "size": 100, "total": 0}},
        })))
        .mount(&server)
        .await;
    let grants = client(&server.uri()).customers().credits().grants();
    let found = grants
        .list_all("customer 1", &Default::default())
        .into_vec()
        .await
        .unwrap();
    assert!(found.is_empty());
    let requests = server.received_requests().await.unwrap();
    assert_eq!(
        requests[0].url.path(),
        "/openmeter/customers/customer%201/credits/grants"
    );
}
