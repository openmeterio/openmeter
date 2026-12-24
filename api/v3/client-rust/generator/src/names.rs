//! Naming and doc-comment helpers.

use std::sync::LazyLock;

use regex::{Captures, Regex};

const KEYWORDS: &[&str] = &[
    "abstract", "as", "async", "await", "become", "box", "break", "const", "continue", "do", "dyn",
    "else", "enum", "extern", "false", "final", "fn", "for", "gen", "if", "impl", "in", "let",
    "loop", "macro", "match", "mod", "move", "mut", "override", "priv", "pub", "ref", "return",
    "static", "struct", "trait", "true", "try", "type", "typeof", "unsafe", "unsized", "use",
    "virtual", "where", "while", "yield",
];
/// Keywords that cannot be written as raw identifiers.
const NEVER_RAW: &[&str] = &["crate", "self", "Self", "super"];

/// `MeterID` becomes `meter_id`, `IngestEventsJSON` becomes `ingest_events_json`, `$eq` becomes `eq`.
pub fn snake(name: &str) -> String {
    let chars: Vec<char> = name.chars().collect();
    let mut out = String::new();
    for (index, &current) in chars.iter().enumerate() {
        if !current.is_ascii_alphanumeric() {
            if !out.is_empty() && !out.ends_with('_') {
                out.push('_');
            }
            continue;
        }
        if current.is_ascii_uppercase() && index > 0 {
            let previous = chars[index - 1];
            let before_lower = chars.get(index + 1).is_some_and(char::is_ascii_lowercase);
            let boundary = previous.is_ascii_lowercase()
                || previous.is_ascii_digit()
                || (previous.is_ascii_uppercase() && before_lower);
            if boundary && !out.ends_with('_') {
                out.push('_');
            }
        }
        out.push(current.to_ascii_lowercase());
    }
    out.trim_matches('_').to_owned()
}

/// `unique_count` becomes `UniqueCount`, `invoice.created` becomes `InvoiceCreated`.
pub fn pascal(name: &str) -> String {
    let mut out = String::new();
    for word in snake(name).split('_') {
        let mut chars = word.chars();
        if let Some(first) = chars.next() {
            out.push(first.to_ascii_uppercase());
            out.push_str(chars.as_str());
        }
    }
    if out.starts_with(|first: char| first.is_ascii_digit()) {
        out.insert(0, 'V');
    }
    assert!(!out.is_empty(), "cannot name `{name}`");
    out
}

/// Makes `name` usable as a field, argument or method name.
pub fn ident(name: &str) -> String {
    if NEVER_RAW.contains(&name) {
        format!("{name}_")
    } else if KEYWORDS.contains(&name) {
        format!("r#{name}")
    } else {
        name.to_owned()
    }
}

/// Renders `text` as a doc comment. Text outside code spans is escaped, because the
/// descriptions are written for an OpenAPI viewer: rustdoc would read `filter[key]` as a
/// link and `<id>` as an HTML tag. A list item that continues on an unindented line gets
/// the indentation rustdoc expects.
pub fn doc(text: &str) -> String {
    static TAG: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"<([A-Za-z/])").unwrap());
    static BRACKETS: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"\[([^\]]*)\](\()?").unwrap());
    static URL: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"(^|[\s(])(https?://[^\s<>)]*[^\s<>).,;:])").unwrap());

    static LIST_ITEM: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^\s*(?:[-*+]|\d+[.)])\s+").unwrap());

    let mut out = String::new();
    let mut item_indent = None;
    for line in text.trim().lines() {
        let mut line = line.trim_end().to_owned();
        if line.is_empty() {
            item_indent = None;
        } else if let Some(marker) = LIST_ITEM.find(&line) {
            item_indent = Some(marker.end());
        } else if let Some(indent) = item_indent
            && line.len() - line.trim_start().len() < indent
        {
            line = format!("{}{}", " ".repeat(indent), line.trim_start());
        }
        let mut escaped = String::new();
        for (index, part) in line.split('`').enumerate() {
            if index > 0 {
                escaped.push('`');
            }
            if index % 2 == 1 {
                escaped.push_str(part);
                continue;
            }
            let part = TAG.replace_all(part, r"\<$1");
            let part = BRACKETS.replace_all(&part, |found: &Captures| match found.get(2) {
                Some(_) => found[0].to_owned(),
                None => format!(r"\[{}\]", &found[1]),
            });
            escaped.push_str(&URL.replace_all(&part, "$1<$2>"));
        }
        out.push_str(if escaped.is_empty() { "///" } else { "/// " });
        out.push_str(&escaped);
        out.push('\n');
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn names() {
        assert_eq!(snake("IngestEventsJSON"), "ingest_events_json");
        assert_eq!(snake("QueryCSVStream"), "query_csv_stream");
        assert_eq!(snake("LLMCost"), "llm_cost");
        assert_eq!(snake("customerId"), "customer_id");
        assert_eq!(snake("$eq"), "eq");
        assert_eq!(pascal("unique_count"), "UniqueCount");
        assert_eq!(
            pascal("entitlements.balance.threshold"),
            "EntitlementsBalanceThreshold"
        );
        assert_eq!(pascal("PT1H"), "Pt1H");
        assert_eq!(pascal("reportUsage"), "ReportUsage");
        assert_eq!(ident("type"), "r#type");
        assert_eq!(ident("self"), "self_");
        assert_eq!(ident("name"), "name");
    }

    #[test]
    fn docs_are_escaped_outside_code() {
        assert_eq!(
            doc("Use filter[key]=x or `a[b]`."),
            "/// Use filter\\[key\\]=x or `a[b]`.\n"
        );
        assert_eq!(doc("kong:trace:<id>"), "/// kong:trace:\\<id>\n");
        assert_eq!(
            doc("See https://example.com/a."),
            "/// See <https://example.com/a>.\n"
        );
        assert_eq!(
            doc("See [docs](https://example.com)."),
            "/// See [docs](<https://example.com>).\n"
        );
        assert_eq!(doc("a\n\nb"), "/// a\n///\n/// b\n");
        assert_eq!(doc("- a\nb\n\nc"), "/// - a\n///   b\n///\n/// c\n");
        assert_eq!(doc("1. a\nb\n2. c"), "/// 1. a\n///    b\n/// 2. c\n");
    }
}
