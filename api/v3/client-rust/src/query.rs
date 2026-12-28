use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::Error;

/// How a list is sorted.
///
/// A string is sent as it is, so `"name"` and `"name desc"` work too. Without a direction
/// the default of the list applies.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Sort(String);

impl Sort {
    /// Sorts by `field` in ascending order.
    #[must_use]
    pub fn asc(field: &str) -> Self {
        Self(format!("{field} asc"))
    }

    /// Sorts by `field` in descending order.
    #[must_use]
    pub fn desc(field: &str) -> Self {
        Self(format!("{field} desc"))
    }
}

impl From<&str> for Sort {
    fn from(text: &str) -> Self {
        Self(text.to_owned())
    }
}

impl From<String> for Sort {
    fn from(text: String) -> Self {
        Self(text)
    }
}

/// Encodes query parameters the way the API reads them.
///
/// Objects use the deepObject style (`filter[key][eq]=x`), lists are
/// comma-joined into one value, and parameters that are unset or an empty
/// list are left out.
pub(crate) fn encode<T: Serialize>(params: &T) -> Result<Vec<(String, String)>, Error> {
    let value = serde_json::to_value(params)
        .map_err(|error| Error::invalid_request(format!("cannot encode the query: {error}")))?;
    let mut pairs = Vec::new();
    if let Value::Object(fields) = value {
        for (name, value) in fields {
            add(&mut pairs, name, value);
        }
    }
    // The order of a JSON object depends on a cargo feature of serde_json, so it is fixed here.
    pairs.sort();
    Ok(pairs)
}

fn add(pairs: &mut Vec<(String, String)>, key: String, value: Value) {
    match value {
        Value::Null => {}
        Value::Object(fields) => {
            for (name, value) in fields {
                add(pairs, format!("{key}[{name}]"), value);
            }
        }
        Value::Array(items) if items.is_empty() => {}
        Value::Array(items) => {
            let joined: Vec<String> = items.iter().map(scalar).collect();
            pairs.push((key, joined.join(",")));
        }
        scalar_value => pairs.push((key, scalar(&scalar_value))),
    }
}

fn scalar(value: &Value) -> String {
    match value {
        Value::String(text) => text.clone(),
        other => other.to_string(),
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn encodes_objects_lists_and_scalars() {
        let params = json!({
            "page": {"size": 10, "number": 2},
            "filter": {"key": {"eq": "a b", "oeq": "x,y"}, "deleted": {"exists": false}},
            "expand": ["a", "b"],
            "empty": [],
            "unset": null,
            "sort": "name desc",
        });
        let pairs = encode(&params).unwrap();
        let expected = [
            ("expand", "a,b"),
            ("filter[deleted][exists]", "false"),
            ("filter[key][eq]", "a b"),
            ("filter[key][oeq]", "x,y"),
            ("page[number]", "2"),
            ("page[size]", "10"),
            ("sort", "name desc"),
        ];
        let expected: Vec<_> = expected
            .iter()
            .map(|(k, v)| (k.to_string(), v.to_string()))
            .collect();
        assert_eq!(pairs, expected);
    }
}
