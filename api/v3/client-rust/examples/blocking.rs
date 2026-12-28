//! Lists meters without an async runtime.
//!
//! This example only reads. It needs the `blocking` feature:
//!
//! ```text
//! OPENMETER_URL=http://localhost:8888/api/v3 cargo run --example blocking --features blocking
//! ```
//!
//! Set `OPENMETER_API_KEY` as well when the server asks for one.

use openmeter_sdk::{Client, Error};

fn main() -> Result<(), Error> {
    let url =
        std::env::var("OPENMETER_URL").unwrap_or_else(|_| "http://localhost:8888/api/v3".into());
    let builder = Client::builder(url);
    let client = match std::env::var("OPENMETER_API_KEY") {
        Ok(key) => builder.token(key).build_blocking()?,
        Err(_) => builder.build_blocking()?,
    };

    // The iterator asks for the next page when the current one is used up.
    for meter in client.meters().list_all(&Default::default()) {
        let meter = meter?;
        println!("{}  {}", meter.key, meter.name);
    }
    Ok(())
}
