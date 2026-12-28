//! How requests are sent: retries, redirects, errors, paths, the base URL and credentials.

mod common;

use std::net::SocketAddr;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use common::meter;
use openmeter_sdk::models::{
    CreateMeterRequest, Event, ListMetersParams, ListMetersParamsFilter, MeterQueryRequest,
    NotificationBalanceThreshold, NotificationChannelReference,
    NotificationRuleBalanceThresholdRequest, StringFieldFilter, VoidCreditGrantRequest,
};
use openmeter_sdk::{Client, Error, OneOrMany, PageParams, Sort};
use serde_json::{Value, json};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;
use wiremock::matchers::{method, path};
use wiremock::{Mock, MockServer, ResponseTemplate};

fn client(base_url: &str) -> Client {
    Client::new(base_url).expect("the client builds")
}

/// What a [`RawServer`] does with each connection once it has read the request.
#[derive(Clone)]
enum Behavior {
    /// Never answers.
    Stall,
    /// Closes the connection without answering.
    Close,
    /// Writes these bytes, then keeps the connection open without sending more.
    ReplyThenStall(Vec<u8>),
    /// Writes these bytes, then closes the connection.
    ReplyThenClose(Vec<u8>),
}

/// A server below HTTP, for the failures a mock HTTP server cannot produce:
/// a response that never comes and a body that stops halfway.
struct RawServer {
    addr: SocketAddr,
    connections: Arc<AtomicUsize>,
}

impl RawServer {
    async fn start(behavior: Behavior) -> Self {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("a free port");
        let addr = listener.local_addr().expect("the listener has an address");
        let connections = Arc::new(AtomicUsize::new(0));
        let counter = connections.clone();
        tokio::spawn(async move {
            while let Ok((mut socket, _)) = listener.accept().await {
                counter.fetch_add(1, Ordering::SeqCst);
                let behavior = behavior.clone();
                tokio::spawn(async move {
                    let mut request = Vec::new();
                    let mut buffer = [0; 4096];
                    while !request.windows(4).any(|window| window == b"\r\n\r\n") {
                        match socket.read(&mut buffer).await {
                            Ok(0) | Err(_) => return,
                            Ok(read) => request.extend_from_slice(&buffer[..read]),
                        }
                    }
                    match behavior {
                        Behavior::Close => {}
                        Behavior::Stall => std::future::pending::<()>().await,
                        Behavior::ReplyThenStall(bytes) => {
                            let _ = socket.write_all(&bytes).await;
                            std::future::pending::<()>().await;
                        }
                        Behavior::ReplyThenClose(bytes) => {
                            let _ = socket.write_all(&bytes).await;
                            let _ = socket.shutdown().await;
                        }
                    }
                });
            }
        });
        Self { addr, connections }
    }

    fn url(&self) -> String {
        format!("http://{}", self.addr)
    }

    /// How many connections were opened, which is how many attempts the client made.
    fn connections(&self) -> usize {
        self.connections.load(Ordering::SeqCst)
    }
}

/// How an [`Http2Server`] turns a request away.
#[derive(Clone, Copy)]
enum Refusal {
    /// Resets the stream of the request with this HTTP/2 error code.
    Reset(u32),
    /// Answers 200, then resets the stream as refused where the body should start.
    ResetAfterStatus,
    /// Shuts the connection down gracefully and counts no request as handled.
    GoAway,
}

const REFUSED_STREAM: u32 = 0x7;
const INTERNAL_ERROR: u32 = 0x2;

const DATA: u8 = 0x0;
const HEADERS: u8 = 0x1;
const RST_STREAM: u8 = 0x3;
const SETTINGS: u8 = 0x4;
const GOAWAY: u8 = 0x7;

/// An HTTP/2 server that turns away the first `refused` requests and answers the rest
/// with 204. It writes the frames itself, because a refusal has to come at a fixed
/// point: after the whole request arrived and before anything handled it.
struct Http2Server {
    addr: SocketAddr,
    bodies: Arc<Mutex<Vec<Vec<u8>>>>,
}

impl Http2Server {
    async fn start(refusal: Refusal, refused: usize) -> Self {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("a free port");
        let addr = listener.local_addr().expect("the listener has an address");
        let bodies = Arc::new(Mutex::new(Vec::new()));
        let arrived = bodies.clone();
        tokio::spawn(async move {
            while let Ok((mut socket, _)) = listener.accept().await {
                let arrived = arrived.clone();
                tokio::spawn(async move {
                    let mut preface = [0; 24];
                    if socket.read_exact(&mut preface).await.is_err() {
                        return;
                    }
                    let _ = socket.write_all(&frame(SETTINGS, 0, 0, &[])).await;
                    let mut body = Vec::new();
                    let mut head = [0; 9];
                    while socket.read_exact(&mut head).await.is_ok() {
                        let length = u32::from_be_bytes([0, head[0], head[1], head[2]]);
                        let mut payload = vec![0; length as usize];
                        if socket.read_exact(&mut payload).await.is_err() {
                            return;
                        }
                        match head[3] {
                            HEADERS => body.clear(),
                            DATA => body.extend_from_slice(&payload),
                            _ => continue,
                        }
                        // The END_STREAM flag: the request is whole.
                        if head[4] & 0x1 == 0 {
                            continue;
                        }
                        let stream = u32::from_be_bytes([head[5], head[6], head[7], head[8]]);
                        let count = {
                            let mut bodies = arrived.lock().expect("the lock is not poisoned");
                            bodies.push(std::mem::take(&mut body));
                            bodies.len()
                        };
                        let reply = if count > refused {
                            // `:status: 204`, on a frame that ends the headers and the stream.
                            frame(HEADERS, 0x5, stream, &[0x89])
                        } else {
                            match refusal {
                                Refusal::Reset(code) => {
                                    frame(RST_STREAM, 0, stream, &code.to_be_bytes())
                                }
                                // `:status: 200`, on a frame that ends the headers only.
                                Refusal::ResetAfterStatus => [
                                    frame(HEADERS, 0x4, stream, &[0x88]),
                                    frame(RST_STREAM, 0, stream, &REFUSED_STREAM.to_be_bytes()),
                                ]
                                .concat(),
                                // The last stream handled is 0 and the error code is NO_ERROR.
                                Refusal::GoAway => frame(GOAWAY, 0, 0, &[0; 8]),
                            }
                        };
                        let _ = socket.write_all(&reply).await;
                    }
                });
            }
        });
        Self { addr, bodies }
    }

    /// A client that speaks HTTP/2 without TLS, which this server needs.
    fn client(&self, max_retries: u32) -> Client {
        Client::builder(format!("http://{}", self.addr))
            .http_client(reqwest::Client::builder().http2_prior_knowledge())
            .max_retries(max_retries)
            .build()
            .expect("the client builds")
    }

    /// The body of every request that arrived, one for each attempt the client made.
    fn bodies(&self) -> Vec<Vec<u8>> {
        self.bodies
            .lock()
            .expect("the lock is not poisoned")
            .clone()
    }

    fn requests(&self) -> usize {
        self.bodies().len()
    }
}

fn frame(kind: u8, flags: u8, stream: u32, payload: &[u8]) -> Vec<u8> {
    let length = u32::try_from(payload.len()).expect("a short payload");
    let mut frame = length.to_be_bytes()[1..].to_vec();
    frame.extend_from_slice(&[kind, flags]);
    frame.extend_from_slice(&stream.to_be_bytes());
    frame.extend_from_slice(payload);
    frame
}

/// The address of a port nothing listens on, so connecting to it is refused.
async fn refused_url() -> String {
    let listener = TcpListener::bind("127.0.0.1:0").await.expect("a free port");
    let addr = listener.local_addr().expect("the listener has an address");
    drop(listener);
    format!("http://{addr}")
}

fn create_meter() -> CreateMeterRequest {
    CreateMeterRequest::new("Tokens", "tokens", "sum", "prompt")
}

/// Answers `status` to the first `failures` requests for `verb`, then 200 with a meter.
async fn flaky(server: &MockServer, verb: &str, status: u16, failures: u64) {
    Mock::given(method(verb))
        .respond_with(ResponseTemplate::new(status))
        .up_to_n_times(failures)
        .with_priority(1)
        .mount(server)
        .await;
    Mock::given(method(verb))
        .respond_with(ResponseTemplate::new(200).set_body_json(meter("m1")))
        .mount(server)
        .await;
}

async fn request_count(server: &MockServer) -> usize {
    server
        .received_requests()
        .await
        .expect("requests are recorded")
        .len()
}

#[tokio::test]
async fn reads_are_retried_on_every_transient_status() {
    let mut checks = tokio::task::JoinSet::new();
    for status in [408, 429, 500, 502, 503, 504] {
        checks.spawn(async move {
            let server = MockServer::start().await;
            flaky(&server, "GET", status, 2).await;
            let started = Instant::now();
            let meter = client(&server.uri())
                .meters()
                .get("m1")
                .await
                .expect("the third attempt succeeds");
            assert_eq!(meter.id, "m1");
            assert_eq!(request_count(&server).await, 3, "status {status}");
            // Two waits: at least half of 0.5 s, then at least half of 1 s.
            assert!(
                started.elapsed() >= Duration::from_millis(750),
                "status {status}"
            );
        });
    }
    while let Some(check) = checks.join_next().await {
        check.expect("the check passes");
    }
}

#[tokio::test]
async fn reads_give_up_after_two_retries_by_default() {
    let server = MockServer::start().await;
    flaky(&server, "GET", 503, 10).await;
    let error = client(&server.uri()).meters().get("m1").await.unwrap_err();
    assert_eq!(error.status().map(|status| status.as_u16()), Some(503));
    assert_eq!(request_count(&server).await, 3);
}

#[tokio::test]
async fn other_statuses_are_not_retried() {
    for status in [400, 401, 403, 404, 409, 422, 501] {
        let server = MockServer::start().await;
        flaky(&server, "GET", status, 10).await;
        let error = client(&server.uri()).meters().get("m1").await.unwrap_err();
        assert_eq!(error.status().map(|status| status.as_u16()), Some(status));
        assert_eq!(request_count(&server).await, 1, "status {status}");
    }
}

#[tokio::test]
async fn writes_are_retried_only_when_the_server_did_not_act() {
    for status in [408, 429] {
        let server = MockServer::start().await;
        flaky(&server, "POST", status, 1).await;
        client(&server.uri())
            .meters()
            .create(&create_meter())
            .await
            .expect("the second attempt succeeds");
        assert_eq!(request_count(&server).await, 2, "status {status}");
    }
    for status in [500, 502, 503, 504] {
        let server = MockServer::start().await;
        flaky(&server, "POST", status, 1).await;
        let error = client(&server.uri())
            .meters()
            .create(&create_meter())
            .await
            .unwrap_err();
        assert_eq!(error.status().map(|status| status.as_u16()), Some(status));
        assert_eq!(request_count(&server).await, 1, "status {status}");
    }
    for verb in ["PUT", "DELETE"] {
        let server = MockServer::start().await;
        flaky(&server, verb, 503, 1).await;
        let meters = client(&server.uri()).meters();
        let error = match verb {
            "PUT" => meters
                .update("m1", &Default::default())
                .await
                .map(drop)
                .unwrap_err(),
            _ => meters.delete("m1").await.unwrap_err(),
        };
        assert_eq!(error.status().map(|status| status.as_u16()), Some(503));
        assert_eq!(request_count(&server).await, 1, "{verb}");
    }
}

#[tokio::test]
async fn a_retried_request_is_sent_unchanged() {
    let server = MockServer::start().await;
    flaky(&server, "POST", 429, 2).await;
    client(&server.uri())
        .meters()
        .create(&create_meter())
        .await
        .expect("the third attempt succeeds");
    let requests = server.received_requests().await.unwrap();
    assert_eq!(requests.len(), 3);
    assert!(!requests[0].body.is_empty());
    for request in &requests[1..] {
        assert_eq!(request.body, requests[0].body);
        assert_eq!(request.headers, requests[0].headers);
        assert_eq!(request.url, requests[0].url);
    }
}

#[tokio::test]
async fn a_refused_connection_is_retried_for_reads_and_writes() {
    let url = refused_url().await;
    for write in [false, true] {
        let started = Instant::now();
        let meters = client(&url).meters();
        let error = match write {
            true => meters.create(&create_meter()).await.unwrap_err(),
            false => meters.get("m1").await.unwrap_err(),
        };
        let Error::Transport(transport) = &error else {
            panic!("expected a transport error, got {error:?}");
        };
        assert!(transport.is_connect());
        assert!(std::error::Error::source(transport).is_some());
        assert!(std::error::Error::source(&error).is_some());
        assert_eq!(error.to_string(), "could not connect to the server");
        // Nothing counts attempts on a closed port, so the two waits are the evidence.
        assert!(
            started.elapsed() >= Duration::from_millis(750),
            "write: {write}"
        );
    }
}

#[tokio::test]
async fn a_lost_response_is_retried_for_reads_only() {
    let server = RawServer::start(Behavior::Close).await;
    let error = client(&server.url()).meters().get("m1").await.unwrap_err();
    assert!(matches!(error, Error::Transport(_)), "{error:?}");
    assert_eq!(server.connections(), 3);

    let server = RawServer::start(Behavior::Close).await;
    let error = client(&server.url())
        .meters()
        .create(&create_meter())
        .await
        .unwrap_err();
    assert!(matches!(error, Error::Transport(_)), "{error:?}");
    assert_eq!(server.connections(), 1);
}

#[tokio::test]
async fn a_response_body_that_breaks_off_is_retried_for_reads_only() {
    let head =
        b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"id\":"
            .to_vec();
    let server = RawServer::start(Behavior::ReplyThenClose(head.clone())).await;
    let error = client(&server.url()).meters().get("m1").await.unwrap_err();
    assert!(matches!(error, Error::Transport(_)), "{error:?}");
    assert_eq!(server.connections(), 3);

    let server = RawServer::start(Behavior::ReplyThenClose(head)).await;
    let error = client(&server.url())
        .meters()
        .create(&create_meter())
        .await
        .unwrap_err();
    assert!(matches!(error, Error::Transport(_)), "{error:?}");
    assert_eq!(server.connections(), 1);
}

#[tokio::test]
async fn a_write_whose_stream_the_server_refused_is_sent_again_with_its_body() {
    let server = Http2Server::start(Refusal::Reset(REFUSED_STREAM), 1).await;
    let event = Event::new("e1", "test", "prompt", "customer-1");
    server
        .client(2)
        .events()
        .ingest_event(&event)
        .await
        .unwrap();
    let bodies = server.bodies();
    assert_eq!(bodies.len(), 2);
    assert_eq!(bodies[0], serde_json::to_vec(&event).unwrap());
    assert_eq!(bodies[1], bodies[0]);

    let server = Http2Server::start(Refusal::Reset(REFUSED_STREAM), 1).await;
    let error = server.client(0).meters().delete("m1").await.unwrap_err();
    assert!(matches!(error, Error::Transport(_)), "{error:?}");
    assert_eq!(server.requests(), 1);
}

#[tokio::test]
async fn a_write_caught_in_a_graceful_shutdown_is_not_sent_again() {
    let server = Http2Server::start(Refusal::GoAway, 1).await;
    let error = server.client(2).meters().delete("m1").await.unwrap_err();
    assert!(matches!(error, Error::Transport(_)), "{error:?}");
    assert_eq!(server.requests(), 1);
}

#[tokio::test]
async fn a_write_refused_after_the_server_answered_is_not_sent_again() {
    let server = Http2Server::start(Refusal::ResetAfterStatus, 1).await;
    let error = server
        .client(2)
        .meters()
        .create(&create_meter())
        .await
        .unwrap_err();
    assert!(matches!(error, Error::Transport(_)), "{error:?}");
    assert_eq!(server.requests(), 1);
}

#[tokio::test]
async fn a_write_whose_stream_failed_in_the_server_is_not_sent_again() {
    let server = Http2Server::start(Refusal::Reset(INTERNAL_ERROR), 1).await;
    let error = server.client(2).meters().delete("m1").await.unwrap_err();
    assert!(matches!(error, Error::Transport(_)), "{error:?}");
    assert_eq!(server.requests(), 1);
}

#[tokio::test]
async fn a_retry_policy_on_the_http_client_does_not_repeat_a_request() {
    let server = MockServer::start().await;
    Mock::given(method("POST"))
        .respond_with(ResponseTemplate::new(500))
        .mount(&server)
        .await;
    let retry_everything = openmeter_sdk::reqwest::retry::for_host("127.0.0.1")
        .classify_fn(|attempt| attempt.retryable());
    let client = Client::builder(server.uri())
        .http_client(openmeter_sdk::reqwest::Client::builder().retry(retry_everything))
        .build()
        .unwrap();
    let error = client.meters().create(&create_meter()).await.unwrap_err();
    assert_eq!(error.status().map(|status| status.as_u16()), Some(500));
    assert_eq!(request_count(&server).await, 1);
}

#[tokio::test]
async fn a_timeout_is_retried_for_reads_only() {
    let build = |url: &str| {
        Client::builder(url)
            .timeout(Duration::from_millis(100))
            .max_retries(1)
            .build()
            .unwrap()
    };
    let server = RawServer::start(Behavior::Stall).await;
    let meters = build(&server.url()).meters();
    let error = tokio::time::timeout(Duration::from_secs(10), meters.get("m1"))
        .await
        .expect("the client timeout ends the call")
        .unwrap_err();
    assert!(
        matches!(&error, Error::Transport(transport) if transport.is_timeout()),
        "{error:?}"
    );
    assert_eq!(server.connections(), 2);

    let server = RawServer::start(Behavior::Stall).await;
    let meters = build(&server.url()).meters();
    let error = tokio::time::timeout(Duration::from_secs(10), meters.delete("m1"))
        .await
        .expect("the client timeout ends the call")
        .unwrap_err();
    assert!(
        matches!(&error, Error::Transport(transport) if transport.is_timeout()),
        "{error:?}"
    );
    assert_eq!(server.connections(), 1);
}

#[tokio::test]
async fn a_short_retry_after_is_waited_out() {
    let server = MockServer::start().await;
    Mock::given(method("POST"))
        .respond_with(ResponseTemplate::new(429).insert_header("Retry-After", "1"))
        .up_to_n_times(1)
        .with_priority(1)
        .mount(&server)
        .await;
    Mock::given(method("POST"))
        .respond_with(ResponseTemplate::new(201).set_body_json(meter("m1")))
        .mount(&server)
        .await;
    let started = Instant::now();
    client(&server.uri())
        .meters()
        .create(&create_meter())
        .await
        .expect("the second attempt succeeds");
    assert!(started.elapsed() >= Duration::from_secs(1));
    assert_eq!(request_count(&server).await, 2);
}

#[tokio::test]
async fn a_retry_after_above_twenty_seconds_returns_the_error_at_once() {
    for (retry_after, attempts) in [("20", 2), ("21", 1), ("99999999999999999999999", 1)] {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(ResponseTemplate::new(429).insert_header("Retry-After", retry_after))
            .mount(&server)
            .await;
        // One retry at most, and the wait is cut short from outside when it is taken.
        let client = Client::builder(server.uri())
            .max_retries(1)
            .build()
            .unwrap();
        let started = Instant::now();
        let outcome =
            tokio::time::timeout(Duration::from_millis(1500), client.meters().get("m1")).await;
        if attempts == 1 {
            let error = outcome
                .expect("the error comes back without a wait")
                .unwrap_err();
            assert!(started.elapsed() < Duration::from_millis(500));
            let api = error.as_api().expect("an API error");
            assert_eq!(api.status().as_u16(), 429);
            assert_eq!(api.headers()["retry-after"], retry_after);
        } else {
            assert!(outcome.is_err(), "a 20 second wait is taken");
        }
        assert_eq!(
            request_count(&server).await,
            1,
            "Retry-After: {retry_after}"
        );
    }
}

#[tokio::test]
async fn redirects_are_not_followed() {
    let server = MockServer::start().await;
    for verb in ["GET", "POST", "PUT", "DELETE"] {
        Mock::given(method(verb))
            .and(path("/openmeter/meters"))
            .respond_with(ResponseTemplate::new(307).insert_header("Location", "/elsewhere"))
            .mount(&server)
            .await;
        Mock::given(method(verb))
            .and(path("/openmeter/meters/m1"))
            .respond_with(ResponseTemplate::new(302).insert_header("Location", "/elsewhere"))
            .mount(&server)
            .await;
    }
    Mock::given(path("/elsewhere"))
        .respond_with(ResponseTemplate::new(200).set_body_json(meter("m1")))
        .expect(0)
        .mount(&server)
        .await;

    let following = reqwest::Client::builder().redirect(reqwest::redirect::Policy::limited(5));
    let clients = [
        client(&server.uri()),
        Client::builder(server.uri())
            .http_client(following)
            .build()
            .unwrap(),
    ];
    for client in clients {
        let meters = client.meters();
        let errors = [
            meters.create(&create_meter()).await.unwrap_err(),
            meters.update("m1", &Default::default()).await.unwrap_err(),
            meters.delete("m1").await.unwrap_err(),
            meters.get("m1").await.unwrap_err(),
        ];
        for error in errors {
            let api = error.as_api().expect("an API error");
            assert!(api.status().is_redirection());
            assert_eq!(api.headers()["location"], "/elsewhere");
        }
    }
    server.verify().await;
}

#[tokio::test]
async fn an_api_error_carries_status_headers_and_problem() {
    let server = MockServer::start().await;
    let problem = json!({
        "type": "https://httpstatuses.com/400",
        "title": "Bad Request",
        "status": 400,
        "detail": "key is taken",
        "instance": "kong:trace:1",
        "invalid_parameters": [{"field": "key", "reason": "taken"}],
    });
    Mock::given(method("POST"))
        .respond_with(
            ResponseTemplate::new(400)
                .insert_header("X-Request-Id", "req-1")
                .set_body_raw(problem.to_string(), "application/problem+json"),
        )
        .mount(&server)
        .await;
    let error = client(&server.uri())
        .meters()
        .create(&create_meter())
        .await
        .unwrap_err();
    assert_eq!(error.to_string(), "400 Bad Request: key is taken");
    let api = error.as_api().expect("an API error");
    assert_eq!(api.status().as_u16(), 400);
    assert_eq!(api.headers()["x-request-id"], "req-1");
    assert_eq!(api.title(), Some("Bad Request"));
    assert_eq!(api.detail(), Some("key is taken"));
    assert_eq!(api.instance(), Some("kong:trace:1"));
    assert_eq!(api.r#type(), Some("https://httpstatuses.com/400"));
    assert_eq!(api.problem()["invalid_parameters"][0]["field"], "key");
    assert_eq!(
        serde_json::from_slice::<Value>(api.body()).unwrap(),
        problem
    );
}

#[tokio::test]
async fn an_error_that_is_not_a_problem_document_keeps_its_body() {
    let server = MockServer::start().await;
    Mock::given(method("DELETE"))
        .respond_with(ResponseTemplate::new(502).set_body_string("<html>bad gateway</html>"))
        .mount(&server)
        .await;
    let error = client(&server.uri())
        .meters()
        .delete("m1")
        .await
        .unwrap_err();
    assert_eq!(
        error.to_string(),
        "unexpected status 502: <html>bad gateway</html>"
    );
    let api = error.as_api().unwrap();
    assert_eq!(api.title(), None);
    assert!(api.problem().is_empty());
    assert_eq!(api.body(), b"<html>bad gateway</html>");
}

#[tokio::test]
async fn an_api_error_prints_no_credential_the_server_repeats() {
    let server = MockServer::start().await;
    let problem = json!({
        "title": "Unauthorized",
        "detail": "the token om_s3cret_token is not valid",
        "instance": "/openmeter/meters/m1?sig=q%2Fs3cret",
    });
    Mock::given(method("GET"))
        .respond_with(
            ResponseTemplate::new(401)
                .set_body_raw(problem.to_string(), "application/problem+json"),
        )
        .mount(&server)
        .await;
    Mock::given(method("DELETE"))
        .respond_with(
            ResponseTemplate::new(502)
                .set_body_string("no upstream for sig=q/s3cret, Bearer om_s3cret_token"),
        )
        .mount(&server)
        .await;
    let with_token = Client::builder(format!("{}?sig=q%2Fs3cret", server.uri()))
        .token("om_s3cret_token")
        .build()
        .unwrap();
    let errors = [
        with_token.meters().get("m1").await.unwrap_err(),
        with_token.meters().delete("m1").await.unwrap_err(),
    ];
    for error in &errors {
        let text = format!("{error} {error:?}");
        assert!(
            !text.contains("om_s3cret_token") && !text.contains("s3cret"),
            "{text}"
        );
        assert!(text.contains("[redacted]"), "{text}");
    }
    let api = errors[0].as_api().unwrap();
    assert_eq!(api.detail(), Some("the token om_s3cret_token is not valid"));
    assert_eq!(
        errors[1].as_api().unwrap().body(),
        b"no upstream for sig=q/s3cret, Bearer om_s3cret_token"
    );

    Mock::given(method("POST"))
        .respond_with(ResponseTemplate::new(403).set_body_string("no access for us3r:pa55word"))
        .mount(&server)
        .await;
    let with_userinfo = client(&server.uri().replace("http://", "http://us3r:pa55word@"));
    let error = with_userinfo
        .meters()
        .create(&create_meter())
        .await
        .unwrap_err();
    let text = format!("{error} {error:?}");
    assert!(
        !text.contains("us3r") && !text.contains("pa55word"),
        "{text}"
    );
}

/// Answers a read of the meter `id` with `response` and returns what its error prints.
async fn printed(
    server: &MockServer,
    client: &Client,
    id: &str,
    response: ResponseTemplate,
) -> String {
    Mock::given(method("GET"))
        .and(path(format!("/openmeter/meters/{id}")))
        .respond_with(response)
        .mount(server)
        .await;
    let error = client.meters().get(id).await.unwrap_err();
    format!("{error} {error:?}")
}

#[tokio::test]
async fn an_api_error_hides_a_credential_in_every_form_and_place() {
    let server = MockServer::start().await;
    let text = |body: &str| ResponseTemplate::new(400).set_body_string(body);
    let query = "sig=ab+cd/ef==&phrase=my+pass&form=one+two%2Bthree&amp=fish%26chips\
                 &short=abcd&long=abcd1234&s3cretflag";
    // A blank after the token comes with a value read from a file or a variable.
    let with_token = Client::builder(format!("{}?{query}", server.uri()))
        .token("om_s3cret_token ")
        .build()
        .unwrap();

    let title_only = ResponseTemplate::new(400).set_body_raw(
        json!({"title": "bad token om_s3cret_token"}).to_string(),
        "application/problem+json",
    );
    let shown = printed(&server, &with_token, "title", title_only).await;
    assert!(!shown.contains("s3cret"), "{shown}");

    // The message shows the first 512 characters of a body. The token starts inside them.
    let late = format!("{}om_s3cret_token", "x".repeat(505));
    let shown = printed(&server, &with_token, "late", text(&late)).await;
    assert!(!shown.contains("om_s"), "{shown}");

    // "abcd" is a value too, and must not be taken out of the longer one first.
    let shown = printed(
        &server,
        &with_token,
        "longer",
        text("no such value abcd1234"),
    )
    .await;
    assert!(!shown.contains("1234"), "{shown}");

    for (id, repeated) in [
        ("plus", "my pass"),
        // A form reads the plus as a blank and "%2B" as a plus.
        ("form", "one two+three"),
        ("again", "sig=ab+cd%2Fef%3D%3D"),
        ("flag", "no parameter s3cretflag"),
    ] {
        let shown = printed(&server, &with_token, id, text(repeated)).await;
        let hidden = repeated.rsplit([' ', '=']).next().unwrap();
        assert!(
            !shown.contains(hidden) && shown.contains("[redacted]"),
            "{shown}"
        );
    }

    // JSON may write a slash as "\/" and an ampersand as "\u0026".
    for (id, escaped) in [
        ("value", r#"{"errors":["no such value fish\u0026chips"]}"#),
        ("key", r#"{"ab+cd\/ef==":"is not a parameter"}"#),
    ] {
        let shown = printed(&server, &with_token, id, text(escaped)).await;
        assert!(
            !shown.contains("chips") && !shown.contains("ef==") && shown.contains("[redacted]"),
            "{shown}"
        );
    }
    let plain = r#"{ "message" : "no such meter" }"#;
    let shown = printed(&server, &with_token, "plain", text(plain)).await;
    assert!(
        shown.contains(plain),
        "nothing to hide, so printed as sent: {shown}"
    );

    let with_userinfo = client(&server.uri().replace("http://", "http://us3r:pa55word@"));
    // "us3r:pa55word" in Base64, as the client sends it.
    let header = "invalid header Authorization: Basic dXMzcjpwYTU1d29yZA==";
    let shown = printed(&server, &with_userinfo, "basic", text(header)).await;
    assert!(!shown.contains("dXMzcjpwYTU1d29yZA"), "{shown}");
}

#[tokio::test]
async fn a_response_larger_than_ten_mebibytes_is_refused_and_not_asked_for_again() {
    let server = MockServer::start().await;
    let meters = client(&server.uri()).meters();
    let query = MeterQueryRequest::new();
    for (size, fits) in [(10 << 20, true), ((10 << 20) + 1, false)] {
        server.reset().await;
        Mock::given(method("POST"))
            .respond_with(ResponseTemplate::new(200).set_body_raw(vec![b'x'; size], "text/csv"))
            .mount(&server)
            .await;
        match meters.query_csv("m1", &query).await {
            Ok(csv) => assert!(fits && csv.len() == size),
            Err(error) => {
                assert!(!fits && matches!(error, Error::Decode(_)), "{error:?}");
                assert_eq!(
                    error.to_string(),
                    "cannot decode the response body: the response body is larger than 10 MiB"
                );
            }
        }
        assert_eq!(server.received_requests().await.unwrap().len(), 1);
    }
}

#[tokio::test]
async fn an_error_body_is_cut_off_after_one_mebibyte() {
    let server = MockServer::start().await;
    Mock::given(method("DELETE"))
        .respond_with(ResponseTemplate::new(500).set_body_bytes(vec![b'x'; 3 << 20]))
        .mount(&server)
        .await;
    let error = client(&server.uri())
        .meters()
        .delete("m1")
        .await
        .unwrap_err();
    let api = error.as_api().unwrap();
    assert_eq!(api.status().as_u16(), 500);
    assert_eq!(api.body().len(), 1 << 20);
    assert!(error.to_string().len() < 1024, "the message stays short");
    assert!(
        !format!("{error:?}").contains("xxxx"),
        "Debug leaves the body out"
    );
}

#[tokio::test]
async fn a_stalled_or_broken_error_body_does_not_hide_the_status() {
    let head = b"HTTP/1.1 500 Internal Server Error\r\nContent-Length: 100\r\nX-Request-Id: req-2\r\n\r\npartial".to_vec();
    for behavior in [
        Behavior::ReplyThenStall(head.clone()),
        Behavior::ReplyThenClose(head),
    ] {
        let server = RawServer::start(behavior).await;
        let client = Client::builder(server.url())
            .timeout(Duration::from_millis(300))
            .build()
            .unwrap();
        let error = tokio::time::timeout(Duration::from_secs(10), client.meters().delete("m1"))
            .await
            .expect("the client timeout ends the error body")
            .unwrap_err();
        let api = error
            .as_api()
            .unwrap_or_else(|| panic!("expected the status, got {error:?}"));
        assert_eq!(api.status().as_u16(), 500);
        assert_eq!(api.headers()["x-request-id"], "req-2");
        assert_eq!(api.body(), b"partial");
        assert_eq!(server.connections(), 1);
    }
}

#[test]
fn a_stalled_error_body_is_given_up_without_a_client_timeout() {
    let (done, outcome) = std::sync::mpsc::channel();
    std::thread::spawn(move || {
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .start_paused(true)
            .build()
            .expect("a runtime with a paused clock");
        let _ = done.send(runtime.block_on(async {
            let head =
                b"HTTP/1.1 500 Internal Server Error\r\nContent-Length: 100\r\n\r\n".to_vec();
            let server = RawServer::start(Behavior::ReplyThenStall(head)).await;
            let client = Client::builder(server.url()).timeout(None).build().unwrap();
            let started = tokio::time::Instant::now();
            let error = client.meters().delete("m1").await.unwrap_err();
            (
                error.status().map(|status| status.as_u16()),
                started.elapsed(),
            )
        }));
    });
    // A call without any limit never returns, and then only this wait in real time ends the test.
    let (status, waited) = outcome
        .recv_timeout(Duration::from_secs(10))
        .expect("the SDK gives up on the body by itself");
    assert_eq!(status, Some(500));
    // The paused clock jumps to whatever limit the SDK sets, so the time taken shows the limit.
    assert!(waited <= Duration::from_secs(60), "waited {waited:?}");
}

#[tokio::test]
async fn a_timeout_too_long_for_the_clock_is_no_limit() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .respond_with(ResponseTemplate::new(200).set_body_json(meter("m1")))
        .mount(&server)
        .await;
    let client = Client::builder(server.uri())
        .timeout(Duration::MAX)
        .build()
        .unwrap();
    assert_eq!(client.meters().get("m1").await.unwrap().id, "m1");
}

#[tokio::test]
async fn path_parameters_are_percent_encoded() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .respond_with(ResponseTemplate::new(200).set_body_json(meter("m1")))
        .mount(&server)
        .await;
    let meters = client(&server.uri()).meters();
    meters.get("a/b c?d#e%f").await.unwrap();
    meters.get("../x").await.unwrap();
    meters.get("ü~-_.").await.unwrap();
    let paths: Vec<String> = server
        .received_requests()
        .await
        .unwrap()
        .iter()
        .map(|request| request.url.path().to_owned())
        .collect();
    assert_eq!(
        paths,
        [
            "/openmeter/meters/a%2Fb%20c%3Fd%23e%25f",
            "/openmeter/meters/..%2Fx",
            "/openmeter/meters/%C3%BC~-_.",
        ]
    );
}

#[tokio::test]
async fn dot_segment_and_empty_ids_are_refused_before_sending() {
    let server = MockServer::start().await;
    let client = client(&server.uri());
    for id in [".", "..", ""] {
        let errors = [
            client.meters().get(id).await.unwrap_err(),
            client.meters().delete(id).await.unwrap_err(),
            client
                .customers()
                .entitlements()
                .get("c1", id)
                .await
                .unwrap_err(),
            client
                .customers()
                .entitlements()
                .get(id, "e1")
                .await
                .unwrap_err(),
        ];
        for error in errors {
            assert!(
                matches!(error, Error::InvalidRequest(_)),
                "{id:?}: {error:?}"
            );
        }
    }
    let error = client
        .customers()
        .entitlements()
        .get("c1", "..")
        .await
        .unwrap_err();
    assert_eq!(
        error.to_string(),
        "invalid request: entitlement_id must not be empty, \".\" or \"..\""
    );
    assert_eq!(request_count(&server).await, 0);
}

#[tokio::test]
async fn a_token_cannot_be_combined_with_credentials_in_the_base_url() {
    for url in [
        "https://user:secret@example.com/api/v3",
        "https://user@example.com/api/v3",
    ] {
        let error = Client::builder(url).token("om_token").build().unwrap_err();
        assert!(matches!(error, Error::Config(_)), "{error:?}");
        let text = format!("{error} {error:?}");
        assert!(
            !text.contains("secret") && !text.contains("om_token") && !text.contains("example.com"),
            "{text}"
        );
    }
}

#[tokio::test]
async fn credentials_reach_the_server_and_stay_out_of_debug_output() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .respond_with(ResponseTemplate::new(200).set_body_json(meter("m1")))
        .mount(&server)
        .await;

    let with_token = Client::builder(server.uri())
        .token("om_token")
        .build()
        .unwrap();
    with_token.meters().get("m1").await.unwrap();
    let with_userinfo = client(&format!(
        "{}?key=query_key",
        server.uri().replace("http://", "http://user:secret@")
    ));
    with_userinfo.meters().get("m1").await.unwrap();
    client(&server.uri()).meters().get("m1").await.unwrap();

    let requests = server.received_requests().await.unwrap();
    assert_eq!(requests[0].headers["authorization"], "Bearer om_token");
    assert_eq!(requests[0].headers["accept"], "application/json");
    assert_eq!(
        requests[0].headers["user-agent"].to_str().unwrap(),
        format!("openmeter-rust-sdk/{}", env!("CARGO_PKG_VERSION"))
    );
    // "user:secret" in Base64.
    assert_eq!(
        requests[1].headers["authorization"],
        "Basic dXNlcjpzZWNyZXQ="
    );
    assert!(!requests[2].headers.contains_key("authorization"));

    for client in [&with_token, &with_userinfo] {
        let debug = format!("{client:?} {:?}", client.meters());
        assert!(
            !debug.contains("om_token")
                && !debug.contains("secret")
                && !debug.contains("query_key"),
            "{debug}"
        );
    }
    let builder = format!(
        "{:?}",
        Client::builder("https://user:secret@example.com").token("om_token")
    );
    assert!(
        !builder.contains("om_token") && !builder.contains("secret"),
        "{builder}"
    );
}

#[tokio::test]
async fn a_transport_error_does_not_show_the_base_url() {
    let url = refused_url()
        .await
        .replace("http://", "http://user:secret@");
    let client = Client::builder(format!("{url}/api?key=secret"))
        .max_retries(0)
        .build()
        .unwrap();
    let error = client.meters().get("m1").await.unwrap_err();
    let mut text = format!("{error} {error:?}");
    let mut source = std::error::Error::source(&error);
    assert!(source.is_some(), "the cause is there to be checked");
    while let Some(inner) = source {
        text.push_str(&format!(" {inner} {inner:?}"));
        source = inner.source();
    }
    assert!(!text.contains("secret"), "{text}");
}

#[tokio::test]
async fn the_base_url_keeps_its_path_and_query() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .respond_with(ResponseTemplate::new(200).set_body_json(json!({
            "data": [],
            "meta": {"page": {"number": 1, "size": 5, "total": 0}},
        })))
        .mount(&server)
        .await;
    let client = client(&format!(
        "{}/api/v3/?tenant=a&tenant=b&flag&v=a%20b&sig=%FF%80&sort=base&page%5Bsize%5D=1#fragment",
        server.uri()
    ));
    let params = ListMetersParams::new()
        .page(PageParams::new().size(5).number(2))
        .sort(Sort::desc("name"))
        .filter(ListMetersParamsFilter::new().key(StringFieldFilter::new().eq("a&b=c")));
    client.meters().list(&params).await.unwrap();

    let requests = server.received_requests().await.unwrap();
    assert_eq!(requests[0].url.path(), "/api/v3/openmeter/meters");
    assert_eq!(requests[0].url.fragment(), None);
    // The query of the base URL arrives as it was written, ahead of what the call adds.
    // The call sets `sort` and `page[size]` itself, so the base URL's are left out.
    assert_eq!(
        requests[0].url.query(),
        Some(
            "tenant=a&tenant=b&flag&v=a%20b&sig=%FF%80\
             &filter%5Bkey%5D%5Beq%5D=a%26b%3Dc&page%5Bnumber%5D=2&page%5Bsize%5D=5&sort=name+desc"
        )
    );

    // The mock answers with a list, which is no meter. Only the request matters here.
    let _ = client.meters().get("m1").await;
    let requests = server.received_requests().await.unwrap();
    assert_eq!(
        requests[1].url.query(),
        Some("tenant=a&tenant=b&flag&v=a%20b&sig=%FF%80&sort=base&page%5Bsize%5D=1")
    );
}

#[tokio::test]
async fn an_unusable_base_url_is_refused() {
    for url in [
        "",
        "example.com/api",
        "/api/v3",
        "ftp://example.com",
        "http://",
    ] {
        let error = Client::new(url).unwrap_err();
        assert!(matches!(error, Error::Config(_)), "{url:?}: {error:?}");
    }
}

#[tokio::test]
async fn events_are_sent_with_the_content_type_of_each_method() {
    let server = MockServer::start().await;
    Mock::given(method("POST"))
        .respond_with(ResponseTemplate::new(202))
        .mount(&server)
        .await;
    let events = client(&server.uri()).events();
    let event = Event::new("e1", "test", "prompt", "customer-1");
    events.ingest_event(&event).await.unwrap();
    events
        .ingest_events(std::slice::from_ref(&event))
        .await
        .unwrap();
    events
        .ingest_events_json(&OneOrMany::One(event.clone()))
        .await
        .unwrap();
    events
        .ingest_events_json(&vec![event].into())
        .await
        .unwrap();

    let requests = server.received_requests().await.unwrap();
    let seen: Vec<(&str, bool)> = requests
        .iter()
        .map(|request| {
            let body: Value = serde_json::from_slice(&request.body).unwrap();
            (
                request.headers["content-type"].to_str().unwrap(),
                body.is_array(),
            )
        })
        .collect();
    assert_eq!(
        seen,
        [
            ("application/cloudevents+json", false),
            ("application/cloudevents-batch+json", true),
            ("application/json", false),
            ("application/json", true),
        ]
    );
}

#[tokio::test]
async fn an_optional_body_is_left_out_when_not_given() {
    let server = MockServer::start().await;
    Mock::given(method("POST"))
        .respond_with(ResponseTemplate::new(500))
        .mount(&server)
        .await;
    let grants = client(&server.uri()).customers().credits().grants();
    grants.void("c1", "g1", None).await.unwrap_err();
    grants
        .void("c1", "g1", Some(&VoidCreditGrantRequest::new()))
        .await
        .unwrap_err();

    let requests = server.received_requests().await.unwrap();
    assert_eq!(
        requests[0].url.path(),
        "/openmeter/customers/c1/credits/grants/g1/void"
    );
    assert!(requests[0].body.is_empty());
    assert!(!requests[0].headers.contains_key("content-type"));
    assert_eq!(requests[1].body, b"{}");
    assert_eq!(requests[1].headers["content-type"], "application/json");
}

#[tokio::test]
async fn a_meter_query_can_be_read_as_csv_text_or_as_a_stream() {
    let server = MockServer::start().await;
    Mock::given(method("POST"))
        .respond_with(ResponseTemplate::new(200).set_body_raw("from,to,value\n1,2,3\n", "text/csv"))
        .mount(&server)
        .await;
    let meters = client(&server.uri()).meters();
    let query = MeterQueryRequest::new();
    assert_eq!(
        meters.query_csv("m1", &query).await.unwrap(),
        "from,to,value\n1,2,3\n"
    );

    let mut stream = meters.query_csv_stream("m1", &query).await.unwrap();
    let mut body = Vec::new();
    while let Some(chunk) = stream.chunk().await.unwrap() {
        body.extend_from_slice(&chunk);
    }
    assert_eq!(body, b"from,to,value\n1,2,3\n");

    let requests = server.received_requests().await.unwrap();
    assert!(
        requests
            .iter()
            .all(|request| request.headers["accept"] == "text/csv")
    );
}

#[tokio::test]
async fn a_body_with_nan_is_refused_before_sending() {
    let server = MockServer::start().await;
    let thresholds = [NotificationBalanceThreshold::new("balance_value", f64::NAN)];
    let rule = NotificationRuleBalanceThresholdRequest::new(
        "rule",
        [NotificationChannelReference::new("c1")],
        thresholds,
    );
    let error = client(&server.uri())
        .internal()
        .notifications()
        .create_billing_rule(&rule.into())
        .await
        .unwrap_err();
    assert!(
        matches!(&error, Error::InvalidRequest(refused) if refused.to_string().contains("NaN")),
        "{error:?}"
    );
    assert_eq!(request_count(&server).await, 0);
}

#[tokio::test]
async fn a_response_that_does_not_fit_is_a_decode_error_without_its_values() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .respond_with(
            ResponseTemplate::new(200).set_body_json(json!({"id": {"secret": "sk_live_1"}})),
        )
        .mount(&server)
        .await;
    let error = client(&server.uri()).meters().get("m1").await.unwrap_err();
    assert!(matches!(error, Error::Decode(_)), "{error:?}");
    let text = format!("{error} {error:?}");
    assert!(text.contains("cannot decode the response body"), "{text}");
    assert!(!text.contains("sk_live_1"), "{text}");
    assert_eq!(
        request_count(&server).await,
        1,
        "a response that arrived is not asked for again"
    );
}
