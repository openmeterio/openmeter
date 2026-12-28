//! The fixture every test binary shares.

use serde_json::{Value, json};

pub fn meter(id: &str) -> Value {
    json!({
        "id": id,
        "name": "Tokens",
        "key": format!("key_{id}"),
        "aggregation": "sum",
        "event_type": "prompt",
        "created_at": "2026-01-01T00:00:00Z",
        "updated_at": "2026-01-01T00:00:00Z",
    })
}
