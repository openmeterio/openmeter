//! Lists one page of meters, then all of them through a pager.
//!
//! This example only reads.
//!
//! ```text
//! OPENMETER_URL=http://localhost:8888/api/v3 cargo run --example pagination
//! ```
//!
//! Set `OPENMETER_API_KEY` as well when the server asks for one.

use futures_util::TryStreamExt;
use openmeter_sdk::models::ListMetersParams;
use openmeter_sdk::{Client, Error, PageParams};

#[tokio::main]
async fn main() -> Result<(), Error> {
    let client = client()?;
    let meters = client.meters();
    let five_per_page = ListMetersParams::new().page(PageParams::new().size(5));

    // `list` sends one request and returns one page with the totals the server reports.
    let page = meters.list(&five_per_page).await?;
    let position = &page.meta.page;
    println!(
        "page {}: {} of {} meters",
        position.number,
        page.data.len(),
        position.total
    );

    // `list_all` returns a pager. It asks for the next page when the current one is used up.
    let mut all = meters.list_all(&five_per_page);
    while let Some(meter) = all.next().await {
        let meter = meter?;
        println!("{}  {}", meter.key, meter.name);
    }

    // A pager is also a `Stream`, so the combinators of the futures crates work on it.
    let keys: Vec<String> = meters
        .list_all(&five_per_page)
        .map_ok(|meter| meter.key)
        .try_collect()
        .await?;
    println!("{} meters in total", keys.len());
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
