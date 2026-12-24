//! Runs the generator on a copy of the document and the Go SDK.

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::process::{Command, Output};

use serde_json::{Value, json};

const GENERATED: [&str; 3] = ["src/models", "src/resources", "src/blocking/resources.rs"];

fn sdk_crate() -> &'static Path {
    Path::new(env!("CARGO_MANIFEST_DIR")).parent().unwrap()
}

/// Runs the generator in a checkout of its own, which holds `document` and the Go SDK.
fn generate(name: &str, document: &str) -> (PathBuf, Output) {
    let api = Path::new(env!("CARGO_TARGET_TMPDIR"))
        .join(name)
        .join("api/v3");
    let _ = std::fs::remove_dir_all(&api);
    std::fs::create_dir_all(api.join("client")).unwrap();
    std::fs::write(api.join("openapi.yaml"), document).unwrap();
    let go_sdk = sdk_crate().parent().unwrap().join("client");
    for file in std::fs::read_dir(go_sdk).unwrap() {
        let file = file.unwrap();
        if file.file_type().unwrap().is_file() {
            std::fs::copy(file.path(), api.join("client").join(file.file_name())).unwrap();
        }
    }
    let crate_dir = api.join("client-rust");
    let output = Command::new(env!("CARGO_BIN_EXE_openmeter-sdk-generator"))
        .env("CARGO_MANIFEST_DIR", crate_dir.join("generator"))
        .output()
        .unwrap();
    (crate_dir, output)
}

fn document() -> String {
    std::fs::read_to_string(sdk_crate().parent().unwrap().join("openapi.yaml")).unwrap()
}

fn generated(crate_dir: &Path) -> BTreeMap<PathBuf, String> {
    let mut files = BTreeMap::new();
    for path in GENERATED {
        let path = crate_dir.join(path);
        let found = if path.is_dir() {
            std::fs::read_dir(&path)
                .unwrap()
                .map(|file| file.unwrap().path())
                .collect()
        } else {
            vec![path]
        };
        for file in found {
            let text = std::fs::read_to_string(&file)
                .unwrap_or_else(|error| panic!("cannot read {}: {error}", file.display()));
            files.insert(file.strip_prefix(crate_dir).unwrap().to_owned(), text);
        }
    }
    files
}

#[test]
fn the_generator_writes_the_checked_in_code_into_the_checkout_it_is_run_in() {
    let (crate_dir, output) = generate("output", &document());
    assert!(output.status.success(), "{output:?}");
    let (written, checked_in) = (generated(&crate_dir), generated(sdk_crate()));
    assert_eq!(
        written.keys().collect::<Vec<_>>(),
        checked_in.keys().collect::<Vec<_>>()
    );
    for (path, text) in &written {
        assert!(
            text == &checked_in[path],
            "{} is out of date, run `make generate-rust-sdk`",
            path.display()
        );
    }
}

#[test]
fn a_response_with_a_text_or_an_object_stops_the_generator() {
    let mut document: Value = serde_yaml_ng::from_str(&document()).unwrap();
    document["components"]["schemas"]["Meter"]["properties"]["source_alias"] = json!({"oneOf": [
        {"type": "string"},
        {"type": "object", "properties": {"id": {"type": "string"}}},
    ]});
    // JSON is YAML too.
    let (crate_dir, output) = generate("union", &document.to_string());
    assert!(!output.status.success(), "{output:?}");
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(
        stderr.contains("unsupported union: MeterSourceAlias"),
        "{stderr}"
    );
    assert!(!crate_dir.join("src").exists());
}
