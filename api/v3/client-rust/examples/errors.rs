//! Shows what a failed call returns: an API error, a request the SDK refused to
//! send, and a server that cannot be reached.
//!
//! This example only reads.
//!
//! ```text
//! OPENMETER_URL=http://localhost:8888/api/v3 cargo run --example errors
//! ```
//!
//! Set `OPENMETER_API_KEY` as well when the server asks for one.

use openmeter_sdk::models::MeterListParams;
use openmeter_sdk::{Client, Error};

#[tokio::main]
async fn main() -> Result<(), Error> {
    let client = client()?;
    let meters = client.meters();

    // The server answers a failed call with a problem document.
    match meters.get("01G65Z755AFWAKHE12NY0CQ9FH").await {
        Ok(meter) => println!("found {}", meter.key),
        Err(Error::Api(error)) if error.status().as_u16() == 404 => {
            println!(
                "no such meter: {}",
                error.detail().unwrap_or("no detail given")
            );
            println!("request ID: {}", error.instance().unwrap_or("none"));
        }
        Err(error) => return Err(error),
    }

    // Fields outside the standard problem document are in `problem()`.
    if let Err(error) = meters
        .list(&MeterListParams::new().sort("no_such_field"))
        .await
    {
        let Some(api) = error.as_api() else {
            return Err(error);
        };
        println!("{api}");
        if let Some(rejected) = api.problem().get("invalid_parameters") {
            println!("rejected parameters: {rejected}");
        }
    }

    // An ID that would change the request path never leaves the SDK.
    if let Err(Error::InvalidRequest(reason)) = meters.get("..").await {
        println!("not sent: {reason}");
    }

    // Nothing listens on port 9. One retry keeps the wait short.
    let unreachable = Client::builder("http://127.0.0.1:9/api/v3")
        .max_retries(1)
        .build()?;
    if let Err(Error::Transport(error)) = unreachable.meters().list(&Default::default()).await {
        println!("{error} (connection refused: {})", error.is_connect());
    }
    Ok(())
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
