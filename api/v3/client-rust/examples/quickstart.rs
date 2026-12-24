//! Creates a meter, reports usage for it and reads the total back.
//!
//! This example writes to the server. It deletes the meter when it is done, but the
//! three events stay, because the API has no call that deletes events.
//!
//! ```text
//! OPENMETER_URL=http://localhost:8888/api/v3 cargo run --example quickstart
//! ```
//!
//! Set `OPENMETER_API_KEY` as well when the server asks for one.

use std::time::{Duration, Instant};

use chrono::Utc;
use openmeter_sdk::models::{
    CreateMeterRequest, Event, Meter, MeterAggregation, MeterQueryRequest,
};
use openmeter_sdk::{Client, Error};

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    let client = client()?;
    let key = format!("example_tokens_{}", Utc::now().timestamp_millis());

    let request = CreateMeterRequest::new("Example tokens", &key, MeterAggregation::Sum, &key)
        .value_property("$.tokens");
    let meter = client.meters().create(&request).await?;
    println!("created meter {} ({})", meter.key, meter.id);

    let outcome = report_and_query(&client, &meter).await;
    // The meter is deleted either way, and a failure above is the one to return.
    let deleted = client.meters().delete(&meter.id).await;
    if let Err(error) = &deleted {
        eprintln!("meter {} was not deleted: {error}", meter.id);
    }
    outcome?;
    deleted?;
    println!("deleted meter {}", meter.key);
    Ok(())
}

async fn report_and_query(
    client: &Client,
    meter: &Meter,
) -> Result<(), Box<dyn std::error::Error>> {
    let events: Vec<Event> = [120, 80, 50]
        .into_iter()
        .enumerate()
        .map(|(number, tokens)| {
            let id = format!("{}-{number}", meter.key);
            let data = serde_json::Map::from_iter([("tokens".to_owned(), tokens.into())]);
            Event::new(id, "openmeter-sdk-example", &meter.event_type, "customer-1")
                .time(Utc::now())
                .data(data)
        })
        .collect();
    client.events().ingest_events(&events).await?;
    println!("ingested {} events", events.len());

    // The server stores events in the background, so the total grows until all three are in.
    let last_hour = MeterQueryRequest::new().from(Utc::now() - Duration::from_secs(3600));
    let deadline = Instant::now() + Duration::from_secs(30);
    let mut total = 0.0;
    loop {
        let rows = client.meters().query(&meter.id, &last_hour).await?.data;
        total = rows
            .first()
            .and_then(|row| row.value.parse().ok())
            .unwrap_or(total);
        if total == 250.0 {
            println!("usage in the last hour: {total} tokens");
            return Ok(());
        }
        if Instant::now() >= deadline {
            return Err(format!("only {total} of 250 tokens showed up within 30 seconds").into());
        }
        tokio::time::sleep(Duration::from_secs(1)).await;
    }
}

fn client() -> Result<Client, Error> {
    let url =
        std::env::var("OPENMETER_URL").unwrap_or_else(|_| "http://localhost:8888/api/v3".into());
    let builder = Client::builder(url);
    match std::env::var("OPENMETER_API_KEY") {
        Ok(key) => builder.token(key).build(),
        Err(_) => builder.build(),
    }
}
