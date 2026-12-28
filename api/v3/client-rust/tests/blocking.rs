//! The blocking client, which wraps the async one.
#![cfg(feature = "blocking")]

mod common;

use std::io::{Read, Write};
use std::net::TcpListener;
use std::sync::mpsc;
use std::time::Duration;

use common::meter;
use openmeter_sdk::Client;
use openmeter_sdk::models::{CreateMeterRequest, ListMetersParams, MeterQueryRequest};
use serde_json::json;
use wiremock::matchers::{method, path, query_param};
use wiremock::{Mock, MockServer, ResponseTemplate};

/// The mock server needs a runtime of its own: the blocking client must not be called from one.
fn serve(mocks: Vec<Mock>) -> (tokio::runtime::Runtime, MockServer) {
    let runtime = tokio::runtime::Runtime::new().expect("a runtime for the mock server");
    let server = runtime.block_on(async {
        let server = MockServer::start().await;
        for mock in mocks {
            mock.mount(&server).await;
        }
        server
    });
    (runtime, server)
}

#[test]
fn calls_block_until_the_response_arrives() {
    let (_runtime, server) = serve(vec![
        Mock::given(method("POST"))
            .respond_with(ResponseTemplate::new(201).set_body_json(meter("m1"))),
        Mock::given(method("GET")).respond_with(ResponseTemplate::new(404).set_body_json(json!({
            "title": "Not Found",
            "detail": "meter not found",
        }))),
    ]);
    let client = Client::builder(server.uri())
        .token("om_token")
        .build_blocking()
        .unwrap();
    let created = client
        .meters()
        .create(&CreateMeterRequest::new(
            "Tokens", "tokens", "sum", "prompt",
        ))
        .unwrap();
    assert_eq!(created.id, "m1");

    let error = client.clone().meters().get("missing").unwrap_err();
    assert_eq!(error.to_string(), "404 Not Found: meter not found");
    assert!(!format!("{client:?}").contains("om_token"));
}

#[test]
fn a_list_is_an_iterator_over_every_page() {
    let page = |number: u64, ids: &[&str]| {
        let data: Vec<_> = ids.iter().map(|id| meter(id)).collect();
        Mock::given(method("GET"))
            .and(query_param("page[number]", number.to_string()))
            .respond_with(ResponseTemplate::new(200).set_body_json(
                json!({"data": data, "meta": {"page": {"number": number, "size": 2, "total": 3}}}),
            ))
    };
    let (_runtime, server) = serve(vec![page(1, &["a", "b"]), page(2, &["c"])]);
    let client = openmeter_sdk::blocking::Client::new(server.uri()).unwrap();
    let ids: Vec<String> = client
        .meters()
        .list_all(&ListMetersParams::new())
        .map(|meter| meter.map(|meter| meter.id))
        .collect::<Result<_, _>>()
        .unwrap();
    assert_eq!(ids, ["a", "b", "c"]);
}

#[test]
fn a_stream_is_read_to_its_end() {
    let csv = "from,to,value\n".repeat(10_000);
    let (_runtime, server) = serve(vec![
        Mock::given(method("POST"))
            .and(path("/openmeter/meters/m1/query"))
            .respond_with(ResponseTemplate::new(200).set_body_raw(csv.clone(), "text/csv")),
    ]);
    let client = openmeter_sdk::blocking::Client::new(server.uri()).unwrap();
    let mut stream = client
        .meters()
        .query_csv_stream("m1", &MeterQueryRequest::new())
        .unwrap();
    let mut first = [0; 5];
    stream.read_exact(&mut first).unwrap();
    assert_eq!(&first, b"from,");
    let debug = format!("{stream:?}");
    assert!(!debug.contains("value"), "{debug}");
    let mut rest = String::new();
    stream.read_to_string(&mut rest).unwrap();
    assert_eq!(format!("from,{rest}"), csv);
}

#[test]
fn reading_into_an_empty_buffer_does_not_wait_for_the_body() {
    let listener = TcpListener::bind("127.0.0.1:0").expect("a free port");
    let url = format!("http://{}", listener.local_addr().unwrap());
    let (release, held) = mpsc::channel::<()>();
    std::thread::spawn(move || {
        let (mut socket, _) = listener.accept().expect("the client connects");
        let _ = socket.read(&mut [0; 4096]);
        let head =
            b"HTTP/1.1 200 OK\r\nContent-Type: text/csv\r\nTransfer-Encoding: chunked\r\n\r\n";
        socket.write_all(head).expect("the head is sent");
        // The body never comes: the socket stays open until the test is over.
        let _ = held.recv();
    });
    let client = openmeter_sdk::blocking::Client::new(url).unwrap();
    let mut stream = client
        .meters()
        .query_csv_stream("m1", &MeterQueryRequest::new())
        .unwrap();
    let (done, read) = mpsc::channel();
    std::thread::spawn(move || done.send(stream.read(&mut [])));
    let read = read
        .recv_timeout(Duration::from_secs(5))
        .expect("an empty read returns at once");
    assert_eq!(read.unwrap(), 0);
    drop(release);
}

#[test]
fn nested_services_and_refused_ids_work_the_same() {
    let (_runtime, server) = serve(Vec::new());
    let client = openmeter_sdk::blocking::Client::new(server.uri()).unwrap();
    let error = client
        .customers()
        .credits()
        .grants()
        .get("c1", "..")
        .unwrap_err();
    assert!(
        matches!(error, openmeter_sdk::Error::InvalidRequest(_)),
        "{error:?}"
    );
}
