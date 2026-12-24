//! Reads the operations of the Go SDK and emits the same services in Rust.

use std::collections::{BTreeMap, BTreeSet};
use std::path::Path;
use std::sync::LazyLock;

use regex::Regex;
use serde_json::{Map, Value, json};

use crate::names::{doc, ident, snake};
use crate::schema::{REF, Spec, page_type, union_members};

const JSON: &str = "application/json";
/// The ways an operation that sends a request can fail.
const ERRORS: &str = "///
/// # Errors
///
/// Returns an [`Error`](crate::Error) when the SDK refuses the request, the request cannot be sent, the API answers with a status outside the 2xx range, or the response cannot be read.
";
/// The keys of a path item that are operations.
const HTTP_METHODS: [&str; 8] = [
    "get", "put", "post", "delete", "options", "head", "patch", "trace",
];

pub struct Service {
    /// The Go type name without `Service`, such as `CustomersCreditsGrants`.
    pub name: String,
    /// Where the service hangs off the client, such as `["Customers", "Credits", "Grants"]`.
    pub path: Vec<String>,
    pub methods: Vec<Method>,
}

pub struct Method {
    /// The Go method name, such as `ListAll`.
    pub name: String,
    pub args: Vec<Arg>,
    pub call: Call,
}

#[derive(Debug, PartialEq)]
pub enum Arg {
    /// A path parameter, by its Go argument name such as `customerID`.
    Path(String),
    Body {
        optional: bool,
    },
    /// The query parameters, by the name of their Go type.
    Params(String),
}

#[derive(Debug, PartialEq)]
pub enum Call {
    Request {
        /// As Go spells it: `Get`, `Post`.
        http: String,
        path: String,
        /// Path placeholder to Go argument name.
        placeholders: Vec<(String, String)>,
        content_type: String,
        accept: String,
        stream: bool,
    },
    /// Walks every page of another method of the same service.
    Pages { target: String, cursor: bool },
}

/// What one operation sends and receives, for deciding which models to emit and where.
pub struct Roots {
    pub tag: String,
    pub sent: Vec<Value>,
    pub received: Vec<Value>,
}

pub fn read_go_sdk(dir: &Path) -> Vec<Service> {
    static SERVICE: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"(?m)^\tc\.([\w.]+) = &(\w+)Service\{").unwrap());

    let client = read(&dir.join("client.go"));
    let mut services: Vec<Service> = SERVICE
        .captures_iter(&client)
        .map(|found| Service {
            name: found[2].to_owned(),
            path: found[1].split('.').map(str::to_owned).collect(),
            methods: Vec::new(),
        })
        .collect();
    assert!(!services.is_empty(), "no services in {}", dir.display());
    let attached: BTreeSet<String> = services
        .iter()
        .map(|service| service.name.clone())
        .collect();

    let mut files: Vec<_> = std::fs::read_dir(dir)
        .unwrap_or_else(|error| panic!("cannot list {}: {error}", dir.display()))
        .map(|entry| entry.expect("cannot list the Go SDK").path())
        .filter(|path| {
            let name = path
                .file_name()
                .and_then(|name| name.to_str())
                .unwrap_or_default();
            name.ends_with(".go") && !name.ends_with("_test.go")
        })
        .collect();
    files.sort();
    for file in files {
        for (service, method) in parse_methods(&read(&file), &attached) {
            services
                .iter_mut()
                .find(|candidate| candidate.name == service)
                .expect("only the methods of attached services are read")
                .methods
                .push(method);
        }
    }
    services
}

fn read(path: &Path) -> String {
    std::fs::read_to_string(path)
        .unwrap_or_else(|error| panic!("cannot read {}: {error}", path.display()))
}

/// The methods of `services`, the names of the service types without `Service`.
fn parse_methods(source: &str, services: &BTreeSet<String>) -> Vec<(String, Method)> {
    // Strings are matched too, so that `//` inside one does not start a comment.
    static COMMENT: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r#"(?s)("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|`[^`]*`)|//[^\n]*|/\*.*?\*/"#)
            .unwrap()
    });
    static DECLARATION: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"(?m)^func \((?:\w+ )?\*?(\w+)Service\) \p{Lu}").unwrap());
    static METHOD: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"(?ms)^func \((?:\w+ )?\*?(\w+)Service\) (\p{Lu}\w*)\(ctx context\.Context((?:, \w+ [^,)]+)*)\) ([^\n]*) \{\n(.*?)^\}")
            .unwrap()
    });
    static PAGES: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"(?s)return (paginate|paginateCursor)\(.*?\b\w+\.(\w+)\(ctx").unwrap()
    });
    static PATH: LazyLock<Regex> = LazyLock::new(|| Regex::new(r#"path := "([^"]+)""#).unwrap());
    static PLACEHOLDER: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r#"replacePathParam\(path, "(\w+)", (\w+)\)"#).unwrap());
    static REQUEST: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r#"newRequestWithContentType\(ctx, http\.Method(\w+), path, [^,]+, [^,]+, "([^"]*)", "([^"]*)"\)"#)
            .unwrap()
    });

    let source = COMMENT.replace_all(source, "$1");
    // The name of a model can end in `Service` too, so a service is what the client holds.
    let attached = |found: &regex::Captures| services.contains(&found[1]);
    let methods: Vec<(String, Method)> = METHOD
        .captures_iter(&source)
        .filter(attached)
        .map(|found| {
            let (service, name, returns, body) = (&found[1], &found[2], &found[4], &found[5]);
            let args = found[3]
                .split(", ")
                .filter(|arg| !arg.is_empty())
                .map(|arg| {
                    match arg
                        .split_once(' ')
                        .expect("an argument has a name and a type")
                    {
                        ("request", go_type) => Arg::Body {
                            optional: go_type.starts_with('*'),
                        },
                        ("params", go_type) => Arg::Params(go_type.to_owned()),
                        (arg_name, "string") => Arg::Path(arg_name.to_owned()),
                        other => panic!("{service}.{name}: cannot read the argument {other:?}"),
                    }
                })
                .collect();
            let call = if let Some(pages) = PAGES.captures(body) {
                Call::Pages {
                    target: pages[2].to_owned(),
                    cursor: &pages[1] == "paginateCursor",
                }
            } else {
                let request = REQUEST
                    .captures(body)
                    .unwrap_or_else(|| panic!("{service}.{name}: no request found"));
                assert_eq!(
                    returns == "error",
                    request[3].is_empty(),
                    "{service}.{name}: returns {returns}, but asks for a response of type {:?}",
                    &request[3]
                );
                Call::Request {
                    http: request[1].to_owned(),
                    path: PATH
                        .captures(body)
                        .unwrap_or_else(|| panic!("{service}.{name}: no path found"))[1]
                        .to_owned(),
                    placeholders: PLACEHOLDER
                        .captures_iter(body)
                        .map(|pair| (pair[1].to_owned(), pair[2].to_owned()))
                        .collect(),
                    content_type: request[2].to_owned(),
                    accept: request[3].to_owned(),
                    stream: body.contains("doStream("),
                }
            };
            let method = Method {
                name: name.to_owned(),
                args,
                call,
            };
            (service.to_owned(), method)
        })
        .collect();
    // A method that is not read would be missing from the Rust SDK without any error.
    assert_eq!(
        methods.len(),
        DECLARATION.captures_iter(&source).filter(attached).count(),
        "a method of a Go service has a signature the generator cannot read"
    );
    methods
}

fn operation<'a>(spec: &'a Spec, http: &str, path: &str) -> &'a Value {
    let operation = &spec.root["paths"][path][http.to_lowercase()];
    assert!(
        operation.is_object(),
        "the Go SDK calls {http} {path}, which the document does not have"
    );
    operation
}

/// Checks the Go SDK against the document and adds a schema for the query parameters of each operation.
pub fn bind(spec: &mut Spec, services: &[Service]) -> Vec<Roots> {
    for (path, item) in paths(spec) {
        for key in item.keys() {
            assert!(
                HTTP_METHODS.contains(&key.as_str())
                    || matches!(key.as_str(), "summary" | "description")
                    || key.starts_with("x-"),
                "{path}: path-level {key} are not supported"
            );
        }
    }
    let mut roots = Vec::new();
    let mut called = BTreeSet::new();
    let mut params: BTreeMap<String, Value> = BTreeMap::new();
    for service in services {
        for method in &service.methods {
            let Call::Request {
                http,
                path,
                content_type,
                accept,
                ..
            } = &method.call
            else {
                continue;
            };
            let method_name = format!("{}.{}", service.name, method.name);
            // Cloned because a schema for the query parameters is added while it is read.
            let operation = &operation(spec, http, path).clone();
            called.insert((http.to_lowercase(), path.clone()));
            let query = params_schema(spec, operation);
            assert_eq!(
                method.args.iter().any(|arg| matches!(arg, Arg::Params(_))),
                query["properties"] != json!({}),
                "{method_name}: the Go SDK and the document disagree on whether there are query parameters"
            );
            assert_eq!(
                method
                    .args
                    .iter()
                    .any(|arg| matches!(arg, Arg::Body { .. })),
                operation.get("requestBody").is_some(),
                "{method_name}: the Go SDK and the document disagree on whether there is a body"
            );
            let mut sent = Vec::new();
            for arg in &method.args {
                match arg {
                    Arg::Path(_) => {}
                    Arg::Body { optional } => {
                        let body = &operation["requestBody"];
                        assert_eq!(
                            *optional,
                            body["required"] != true,
                            "{method_name}: the Go SDK and the document disagree on whether the body is required"
                        );
                        let schema = &body["content"][content_type]["schema"];
                        assert!(
                            schema.is_object(),
                            "{method_name}: the document has no {content_type} body"
                        );
                        sent.push(schema.clone());
                    }
                    Arg::Params(name) => {
                        let mut schema = query.clone();
                        match params.get(name) {
                            Some(existing) => assert_eq!(
                                existing, &schema,
                                "{name} is used for two different sets of parameters"
                            ),
                            None => {
                                params.insert(name.clone(), schema.clone());
                                let link = format!(
                                    "{}Service::{}",
                                    service.name,
                                    ident(&snake(&method.name))
                                );
                                schema["description"] = json!(format!(
                                    "The query parameters of [`{link}`](crate::resources::{link})."
                                ));
                                spec.add_schema(name, schema);
                            }
                        }
                        sent.push(json!({"$ref": format!("{REF}{name}")}));
                    }
                }
            }
            let responses: BTreeMap<&str, &Value> = success(spec, operation)["content"]
                .as_object()
                .into_iter()
                .flatten()
                .map(|(media_type, media)| (media_type.as_str(), &media["schema"]))
                .collect();
            assert!(
                if accept.is_empty() {
                    responses.is_empty()
                } else {
                    responses.contains_key(accept.as_str())
                },
                "{method_name}: the Go SDK reads a response of type {accept:?}, and the document has {:?}",
                responses.keys()
            );
            let received = responses.into_values().cloned().collect();
            roots.push(Roots {
                tag: operation["tags"][0]
                    .as_str()
                    .expect("an operation has a tag")
                    .to_owned(),
                sent,
                received,
            });
        }
    }

    for (path, item) in paths(spec) {
        for http in item
            .keys()
            .filter(|key| HTTP_METHODS.contains(&key.as_str()))
        {
            assert!(
                called.contains(&(http.clone(), path.clone())),
                "the Go SDK has no method for {http} {path}"
            );
        }
    }
    roots
}

fn paths(spec: &Spec) -> impl Iterator<Item = (&String, &Map<String, Value>)> {
    spec.root["paths"]
        .as_object()
        .expect("the document has no paths")
        .iter()
        .map(|(path, item)| (path, item.as_object().expect("a path item is an object")))
}

fn success<'a>(spec: &'a Spec, operation: &'a Value) -> &'a Value {
    let mut responses = operation["responses"]
        .as_object()
        .expect("an operation has responses")
        .iter()
        .filter(|(status, _)| status.starts_with('2'));
    let (_, response) = responses
        .next()
        .expect("an operation has a success response");
    assert!(
        responses.next().is_none(),
        "an operation has two success responses"
    );
    spec.deref(response)
}

fn params_schema(spec: &Spec, operation: &Value) -> Value {
    let mut properties = Map::new();
    let mut required = Vec::new();
    for parameter in operation["parameters"].as_array().into_iter().flatten() {
        let parameter = spec.deref(parameter);
        let name = parameter["name"].as_str().expect("a parameter has a name");
        match parameter["in"].as_str() {
            Some("path") => continue,
            Some("query") => {}
            other => panic!("no support for the {other:?} parameter {name}"),
        }
        let style = parameter["style"].as_str().unwrap_or("form");
        let explode = parameter["explode"].as_bool().unwrap_or(style == "form");
        let ty = spec
            .layers(&parameter["schema"])
            .last()
            .and_then(|schema| schema["type"].as_str())
            .unwrap_or("untyped");
        // This is what `src/query.rs` writes. `explode` makes no difference to a single value.
        let supported = match ty {
            "object" => style == "deepObject",
            "array" => style == "form" && !explode,
            "string" | "boolean" | "integer" | "number" => style == "form",
            _ => false,
        };
        assert!(
            supported,
            "the {ty} query parameter {name} has style {style} and explode {explode}, which src/query.rs does not write"
        );
        let mut schema = parameter["schema"].clone();
        if name == "page"
            && let Some(page) = spec.layers(&schema).last().and_then(page_type)
        {
            let description = spec
                .layers(&schema)
                .find_map(|layer| layer.get("description").cloned());
            schema = json!({"x-rust-type": page});
            if let Some(description) = description {
                schema["description"] = description;
            }
        } else if schema.get("$ref").is_some() {
            schema = json!({"allOf": [schema]});
        }
        if let Some(description) = parameter.get("description") {
            schema["description"] = description.clone();
        }
        properties.insert(name.to_owned(), schema);
        if parameter["required"] == true {
            required.push(json!(name));
        }
    }
    json!({"type": "object", "properties": properties, "required": required})
}

/// The type of a request or response body: a model, a list of one, or one-or-many of one.
fn body_type(spec: &Spec, schema: &Value) -> String {
    if let Some(reference) = schema.get("$ref").and_then(Value::as_str) {
        return format!(
            "models::{}",
            spec.rust_name(reference.trim_start_matches(REF))
        );
    }
    if schema["type"] == "array" {
        return format!("Vec<{}>", body_type(spec, &schema["items"]));
    }
    match union_members(schema).map(Vec::as_slice) {
        Some([one, many]) if many["type"] == "array" && many["items"] == *one => {
            format!("OneOrMany<{}>", body_type(spec, one))
        }
        _ => panic!("no Rust type for the body {schema}"),
    }
}

/// One method, ready to be written as an async function and as its blocking twin.
struct Rendered {
    docs: String,
    name: String,
    args: Vec<(String, String)>,
    returns: String,
    /// The body of the async function.
    body: String,
    wrap: Wrap,
}

/// How the blocking twin turns the async result into its own.
enum Wrap {
    Wait,
    Stream,
    Pager,
}

fn render(spec: &Spec, service: &Service, method: &Method) -> Rendered {
    let name = ident(&snake(&method.name));
    match &method.call {
        Call::Request {
            http,
            path,
            placeholders,
            content_type,
            accept,
            stream,
        } => {
            let operation = operation(spec, http, path);
            let mut template = path.clone();
            let mut pairs = Vec::new();
            for (placeholder, go_arg) in placeholders {
                let arg = ident(&snake(go_arg));
                template = template.replace(&format!("{{{placeholder}}}"), &format!("{{{arg}}}"));
                pairs.push(format!("(\"{arg}\", {arg})"));
            }
            let mut args = Vec::new();
            let mut chain = format!(
                "self.client.request(Method::{}, \"{template}\", &[{}])?",
                http.to_uppercase(),
                pairs.join(", ")
            );
            for arg in &method.args {
                match arg {
                    Arg::Path(go_arg) => {
                        let arg = ident(&snake(go_arg));
                        assert!(
                            template.contains(&format!("{{{arg}}}")),
                            "{path} has no place for {go_arg}"
                        );
                        args.push((arg, "&str".to_owned()));
                    }
                    Arg::Body { optional } => {
                        let body = body_type(
                            spec,
                            &operation["requestBody"]["content"][content_type]["schema"],
                        );
                        let body = match body
                            .strip_prefix("Vec<")
                            .and_then(|rest| rest.strip_suffix('>'))
                        {
                            Some(item) => format!("[{item}]"),
                            None => body,
                        };
                        if *optional {
                            args.push(("request".to_owned(), format!("Option<&{body}>")));
                            chain
                                .push_str(&format!(".optional_body(\"{content_type}\", request)?"));
                        } else {
                            args.push(("request".to_owned(), format!("&{body}")));
                            chain.push_str(&format!(".body(\"{content_type}\", request)?"));
                        }
                    }
                    Arg::Params(params) => {
                        args.push(("params".to_owned(), format!("&models::{params}")));
                        chain.push_str(".query(params)?");
                    }
                }
            }
            let placeholder_count = template.matches('{').count();
            assert_eq!(
                placeholder_count,
                pairs.len(),
                "{path}: a path parameter is not filled in"
            );

            let mut notes = Vec::new();
            let content_types = operation["requestBody"]["content"]
                .as_object()
                .map_or(0, Map::len);
            if content_types > 1 {
                notes.push(format!("Sends the body as `{content_type}`."));
            }
            let (returns, wrap) = match accept.as_str() {
                "" => {
                    chain.push_str(".empty().await");
                    ("()".to_owned(), Wrap::Wait)
                }
                JSON => {
                    chain.push_str(".json().await");
                    let schema = &success(spec, operation)["content"][JSON]["schema"];
                    (body_type(spec, schema), Wrap::Wait)
                }
                _ if *stream => {
                    notes.push(format!("Returns the `{accept}` response as a stream, without reading it into memory."));
                    chain.push_str(&format!(".accept(\"{accept}\").stream().await"));
                    ("ByteStream".to_owned(), Wrap::Stream)
                }
                _ => {
                    notes.push(format!("Returns the `{accept}` response as text."));
                    chain.push_str(&format!(".accept(\"{accept}\").text().await"));
                    ("String".to_owned(), Wrap::Wait)
                }
            };
            if operation["x-internal"] == true || operation["x-private"] == true {
                notes.push("The API marks this operation as internal.".to_owned());
            }
            if operation["deprecated"] == true {
                notes.push("Deprecated in the API.".to_owned());
            }
            let summary = operation["description"]
                .as_str()
                .or(operation["summary"].as_str())
                .unwrap_or_else(|| panic!("{http} {path} has no description"));
            let mut docs = doc(summary);
            for note in notes {
                docs.push_str("///\n");
                docs.push_str(&doc(&note));
            }
            docs.push_str(ERRORS);
            Rendered {
                docs,
                name,
                args,
                returns: format!("Result<{returns}, Error>"),
                body: chain,
                wrap,
            }
        }
        Call::Pages { target, cursor } => {
            let target_method = service
                .methods
                .iter()
                .find(|candidate| &candidate.name == target)
                .unwrap_or_else(|| {
                    panic!(
                        "{}.{} pages through {target}, which does not exist",
                        service.name, method.name
                    )
                });
            assert_eq!(
                method.args, target_method.args,
                "{}.{}: arguments differ from {target}",
                service.name, method.name
            );
            let target = render(spec, service, target_method);
            let Call::Request { http, path, .. } = &target_method.call else {
                panic!(
                    "{}.{} pages through another pager",
                    service.name, method.name
                );
            };
            let page = &success(spec, operation(spec, http, path))["content"][JSON]["schema"];
            let item = body_type(spec, &spec.deref(page)["properties"]["data"]["items"]);

            let path_args: Vec<&str> = target
                .args
                .iter()
                .map(|(arg, _)| arg.as_str())
                .filter(|arg| *arg != "params")
                .collect();
            let mut owned = String::new();
            let mut cloned = String::new();
            let mut call_args = String::new();
            for arg in &path_args {
                owned.push_str(&format!("let {arg} = {arg}.to_owned();\n"));
                cloned.push_str(&format!("let {arg} = {arg}.clone();\n"));
                call_args.push_str(&format!("&{arg}, "));
            }
            let body = format!(
                "let service = self.clone();
                {owned}let params = params.clone();
                Pager::{constructor}(params.page.clone(), move |page| {{
                    let service = service.clone();
                    {cloned}let mut params = params.clone();
                    params.page = Some(page);
                    async move {{
                        let response = service.{list}({call_args}&params).await?;
                        Ok((response.data, response.meta.page))
                    }}
                }})",
                constructor = if *cursor { "cursor" } else { "numbered" },
                list = target.name,
            );
            let mut docs = doc(&format!(
                "Returns every item of [`{list}`](Self::{list}), requesting pages as the pager is read.\n\n\
                 The page in `params` is where the pager starts. A page holds 100 items unless \
                 `params` sets a size.",
                list = target.name
            ));
            let listed = operation(spec, http, path);
            if listed["x-internal"] == true || listed["x-private"] == true {
                docs.push_str("///\n/// The API marks this operation as internal.\n");
            }
            Rendered {
                docs,
                name,
                args: target.args,
                returns: format!("Pager<{item}>"),
                body,
                wrap: Wrap::Pager,
            }
        }
    }
}

/// `client.customers().credits()` for the service at `["Customers", "Credits"]`.
fn chain(path: &[String]) -> String {
    let accessors: Vec<String> = path
        .iter()
        .map(|part| format!("{}()", snake(part)))
        .collect();
    format!("client.{}", accessors.join("."))
}

fn children<'a>(services: &'a [Service], parent: &[String]) -> impl Iterator<Item = &'a Service> {
    services.iter().filter(move |service| {
        service.path.len() == parent.len() + 1 && service.path.starts_with(parent)
    })
}

/// Returns the generated files by their path under `src`.
pub fn emit(spec: &Spec, services: &[Service]) -> BTreeMap<String, String> {
    let mut files = BTreeMap::new();
    let mut modules = String::new();
    let mut blocking = String::new();

    for service in services {
        let module = snake(&service.name);
        let name = format!("{}Service", service.name);
        let chain = chain(&service.path);
        let mut taken = BTreeSet::new();
        let mut methods = String::new();
        let mut blocking_methods = String::new();

        for child in children(services, &service.path) {
            let accessor = snake(child.path.last().expect("a service has a path"));
            assert!(
                taken.insert(accessor.clone()),
                "{name} has two members named {accessor}"
            );
            let child_name = format!("{}Service", child.name);
            methods.push_str(&format!(
                "/// Returns the [`{child_name}`](super::{child_name}).
                #[must_use]
                pub fn {accessor}(&self) -> super::{child_name} {{
                    super::{child_name} {{ client: self.client.clone() }}
                }}\n\n"
            ));
            blocking_methods.push_str(&format!(
                "/// Returns the [`{child_name}`].
                #[must_use]
                pub fn {accessor}(&self) -> {child_name} {{
                    {child_name} {{ inner: self.inner.{accessor}(), runtime: self.runtime.clone() }}
                }}\n\n"
            ));
        }
        for method in &service.methods {
            let rendered = render(spec, service, method);
            assert!(
                taken.insert(rendered.name.clone()),
                "{name} has two members named {}",
                rendered.name
            );
            let args: String = rendered
                .args
                .iter()
                .map(|(arg, ty)| format!(", {arg}: {ty}"))
                .collect();
            let names: Vec<&str> = rendered.args.iter().map(|(arg, _)| arg.as_str()).collect();
            let call = format!("self.inner.{}({})", rendered.name, names.join(", "));
            let (signature, wrapped) = match rendered.wrap {
                Wrap::Wait => ("async fn", format!("self.runtime.block_on({call})")),
                Wrap::Stream => (
                    "async fn",
                    format!(
                        "self.runtime.block_on({call}).map(|stream| ByteStream::new(self.runtime.clone(), stream))"
                    ),
                ),
                Wrap::Pager => ("fn", format!("Pager::new(self.runtime.clone(), {call})")),
            };
            methods.push_str(&format!(
                "{}pub {signature} {}(&self{args}) -> {} {{\n{}\n}}\n\n",
                rendered.docs, rendered.name, rendered.returns, rendered.body
            ));
            blocking_methods.push_str(&format!(
                "{}pub fn {}(&self{args}) -> {} {{\n{wrapped}\n}}\n\n",
                rendered.docs, rendered.name, rendered.returns
            ));
        }

        let code = format!(
            "/// The operations under `{chain}`.
            #[derive(Debug, Clone)]
            pub struct {name} {{
                pub(super) client: Client,
            }}

            impl {name} {{
                {methods}
            }}\n"
        );
        let mut imports = vec!["Client"];
        imports.extend(
            [
                ("ByteStream", "ByteStream"),
                ("Error", "Error>"),
                ("OneOrMany", "OneOrMany<"),
                ("Pager", "Pager<"),
                ("models", "models::"),
            ]
            .iter()
            .filter(|(_, marker)| code.contains(marker))
            .map(|(import, _)| *import),
        );
        let method_import = if code.contains("Method::") {
            "use http::Method;\n\n"
        } else {
            ""
        };
        files.insert(
            format!("resources/{module}.rs"),
            format!(
                "{method_import}use crate::{{{}}};\n\n{code}",
                imports.join(", ")
            ),
        );
        modules.push_str(&format!("mod {module};\npub use {module}::{name};\n"));

        blocking.push_str(&format!(
            "/// The blocking version of [`resources::{name}`].
            #[derive(Debug, Clone)]
            pub struct {name} {{
                inner: resources::{name},
                runtime: Arc<Runtime>,
            }}

            impl {name} {{
                {blocking_methods}
            }}\n\n"
        ));
    }

    let mut accessors = String::new();
    let mut blocking_accessors = String::new();
    for service in children(services, &[]) {
        let accessor = snake(&service.path[0]);
        let name = format!("{}Service", service.name);
        let docs = format!("/// Returns the [`{name}`].\n#[must_use]\n");
        accessors.push_str(&format!(
            "{docs}pub fn {accessor}(&self) -> {name} {{
                {name} {{ client: self.clone() }}
            }}\n\n"
        ));
        blocking_accessors.push_str(&format!(
            "{docs}pub fn {accessor}(&self) -> {name} {{
                {name} {{ inner: self.inner.{accessor}(), runtime: self.runtime.clone() }}
            }}\n\n"
        ));
    }
    files.insert(
        "resources/mod.rs".to_owned(),
        format!(
            "//! The operations of the API, in the same services as the Go SDK.
            //!
            //! Start from a [`Client`]: `client.meters()` returns a [`MetersService`], and each
            //! of its methods is one operation.

            {modules}
            use crate::Client;

            impl Client {{
                {accessors}
            }}\n"
        ),
    );
    files.insert(
        "blocking/resources.rs".to_owned(),
        format!(
            "use std::sync::Arc;

            use tokio::runtime::Runtime;

            use super::{{ByteStream, Client, Pager}};
            use crate::{{Error, OneOrMany, models, resources}};

            {blocking}
            impl Client {{
                {blocking_accessors}
            }}\n"
        ),
    );
    files
}

#[cfg(test)]
mod tests {
    use super::*;

    const GO: &str = r#"
// Void a grant.
func (s *GrantsService) Void(ctx context.Context, customerID string, grantID string, request *VoidRequest) (*Grant, error) {
	if customerID == "" {
		return nil, fmt.Errorf("empty")
	}

	path := "/openmeter/customers/{customerId}/grants/{grantId}/void"

	path = replacePathParam(path, "customerId", customerID)
	path = replacePathParam(path, "grantId", grantID)

	req, err := s.client.newRequestWithContentType(ctx, http.MethodPost, path, nil, request, "application/json", "application/json")
	if err != nil {
		return nil, err
	}

	return &out, nil
}

func (s *GrantsService) ListAll(ctx context.Context, params GrantListParams) iter.Seq2[Grant, error] {
	return paginateCursor(params.Page, func(after, before *string, size int) ([]Grant, *string, *string, error) {
		resp, err := s.List(ctx, pageParams)
		return resp.Data, nil, nil, nil
	})
}

func (s *GrantsService) Export(ctx context.Context, params GrantListParams) (io.ReadCloser, error) {
	path := "/openmeter/grants"

	req, err := s.client.newRequestWithContentType(ctx, http.MethodGet, path, params.values(), nil, "", "text/csv")
	resp, err := s.client.doStream(req)
	return resp.Body, nil
}
"#;

    fn go_methods(source: &str) -> Vec<(String, Method)> {
        parse_methods(source, &BTreeSet::from(["Grants".to_owned()]))
    }

    #[test]
    fn reads_go_methods() {
        let methods = go_methods(GO);
        let names: Vec<&str> = methods
            .iter()
            .map(|(_, method)| method.name.as_str())
            .collect();
        assert_eq!(names, ["Void", "ListAll", "Export"]);
        assert!(methods.iter().all(|(service, _)| service == "Grants"));

        let void = &methods[0].1;
        assert_eq!(
            void.args,
            [
                Arg::Path("customerID".to_owned()),
                Arg::Path("grantID".to_owned()),
                Arg::Body { optional: true }
            ]
        );
        assert_eq!(
            void.call,
            Call::Request {
                http: "Post".to_owned(),
                path: "/openmeter/customers/{customerId}/grants/{grantId}/void".to_owned(),
                placeholders: vec![
                    ("customerId".to_owned(), "customerID".to_owned()),
                    ("grantId".to_owned(), "grantID".to_owned())
                ],
                content_type: JSON.to_owned(),
                accept: JSON.to_owned(),
                stream: false,
            }
        );
        assert_eq!(
            methods[1].1.call,
            Call::Pages {
                target: "List".to_owned(),
                cursor: true
            }
        );
        assert!(
            matches!(&methods[2].1.call, Call::Request { stream: true, accept, .. } if accept == "text/csv")
        );
        assert_eq!(
            methods[2].1.args,
            [Arg::Params("GrantListParams".to_owned())]
        );
    }

    #[test]
    #[should_panic(expected = "a signature the generator cannot read")]
    fn a_go_method_that_cannot_be_read_stops_the_generator() {
        go_methods(
            "func (s *GrantsService) Count(params GrantListParams) (int, error) {\n\treturn 0, nil\n}\n",
        );
    }

    #[test]
    fn a_go_method_is_read_whatever_its_receiver_is_called() {
        let renamed = GO
            .replace("(s *", "(svc *")
            .replace("s.client", "svc.client")
            .replace("s.List", "svc.List");
        let read = |source: &str| -> Vec<(String, String, Vec<Arg>, Call)> {
            go_methods(source)
                .into_iter()
                .map(|(service, method)| (service, method.name, method.args, method.call))
                .collect()
        };
        assert_eq!(read(&renamed), read(GO));
        assert_eq!(read(&GO.replace("(s *", "(s ")), read(GO));
    }

    #[test]
    fn a_go_type_the_client_does_not_hold_is_not_a_service() {
        let source = format!(
            "{GO}
func (u *TermsOfService) UnmarshalJSON(data []byte) error {{
\treturn nil
}}

func (value TermsOfService) Valid() bool {{
\treturn true
}}
"
        );
        assert_eq!(go_methods(&source).len(), 3);
    }

    #[test]
    fn a_private_go_method_is_skipped() {
        let source = GO.replace(") Void(", ") voidUncached(");
        let names: Vec<String> = go_methods(&source)
            .into_iter()
            .map(|(_, method)| method.name)
            .collect();
        assert_eq!(names, ["ListAll", "Export"]);
    }

    #[test]
    fn go_comments_are_ignored_and_strings_are_not_comments() {
        let source = GO
            .replace(
                "\tif customerID == \"\" {",
                "\t// Unlike doStream(req), this reads the whole body.
\t/* path := \"/old\" */
\tmedia := \"text/*\" // not doStream(req)
\tif customerID == \"\" {",
            )
            .replace(
                "\treturn resp.Body, nil",
                "\tmedia := \"*/*\"\n\treturn resp.Body, nil",
            );
        assert!(source.contains("text/*") && source.contains("*/*"));
        let methods = go_methods(&source);
        assert_eq!(methods.len(), 3);
        assert_eq!(methods[0].1.call, go_methods(GO)[0].1.call);
    }

    #[test]
    #[should_panic(expected = "Grants.Void: returns error, but asks for a response")]
    fn a_go_method_that_drops_the_response_it_asks_for_stops_the_generator() {
        go_methods(&GO.replace("(*Grant, error)", "error"));
    }

    /// Binds one Go method to `GET /grants`. `call` holds the content type and the accepted type.
    fn bind_grants(args: &str, call: &str, operation: Value) -> Vec<Roots> {
        bind_path(args, call, json!({"get": operation}))
    }

    fn bind_path(args: &str, call: &str, item: Value) -> Vec<Roots> {
        let returns = if call.ends_with(r#""""#) {
            "error"
        } else {
            "(*Grant, error)"
        };
        let source = format!(
            "func (s *GrantsService) List(ctx context.Context{args}) {returns} {{
\tpath := \"/grants\"
\treq, err := s.client.newRequestWithContentType(ctx, http.MethodGet, path, nil, nil, {call})
}}
"
        );
        let service = Service {
            name: "Grants".to_owned(),
            path: vec!["Grants".to_owned()],
            methods: go_methods(&source)
                .into_iter()
                .map(|(_, method)| method)
                .collect(),
        };
        let mut spec = Spec::new(json!({
            "paths": {"/grants": item},
            "components": {
                "schemas": {"Grant": {"type": "object", "properties": {}}},
                "responses": {"Grant": {"content": {JSON: {"schema": grant()}}}},
            },
        }));
        bind(&mut spec, &[service])
    }

    fn grant() -> Value {
        json!({"$ref": "#/components/schemas/Grant"})
    }

    /// An operation without parameters or bodies, with the given fields on top.
    fn operation(fields: Value) -> Value {
        let mut operation = json!({"tags": ["Grants"], "responses": {"204": {}}});
        for (key, value) in fields.as_object().expect("the fields are an object") {
            operation[key] = value.clone();
        }
        operation
    }

    fn returns(media_type: &str) -> Value {
        json!({"200": {"content": {media_type: {"schema": grant()}}}})
    }

    fn accepts(media_type: &str) -> Value {
        json!({"required": true, "content": {media_type: {"schema": grant()}}})
    }

    fn query(schema: Value, style: Value) -> Value {
        let mut parameter = json!({"name": "expand", "in": "query", "schema": schema});
        for (key, value) in style.as_object().expect("the style is an object") {
            parameter[key] = value.clone();
        }
        json!([parameter])
    }

    #[test]
    fn a_go_method_that_fits_its_operation_is_bound() {
        let roots = bind_grants(
            ", params GrantListParams, request Grant",
            r#""application/json", "application/json""#,
            operation(json!({
                "parameters": query(json!({"type": "string"}), json!({})),
                "requestBody": accepts(JSON),
                "responses": returns(JSON),
            })),
        );
        assert_eq!(
            roots[0].sent,
            [
                json!({"$ref": "#/components/schemas/GrantListParams"}),
                grant()
            ]
        );
        assert_eq!(roots[0].received, [grant()]);
        bind_grants("", r#""", """#, operation(json!({})));
    }

    #[test]
    #[should_panic(expected = "disagree on whether there are query parameters")]
    fn a_query_parameter_the_go_method_cannot_send_stops_the_generator() {
        let mut parameters = query(json!({"type": "string"}), json!({}));
        parameters[0]["required"] = json!(true);
        bind_grants(
            "",
            r#""", """#,
            operation(json!({"parameters": parameters})),
        );
    }

    #[test]
    #[should_panic(expected = "disagree on whether there are query parameters")]
    fn go_parameters_the_document_does_not_have_stop_the_generator() {
        bind_grants(
            ", params GrantListParams",
            r#""", """#,
            operation(json!({})),
        );
    }

    #[test]
    #[should_panic(expected = "disagree on whether there is a body")]
    fn an_optional_go_body_the_document_does_not_have_stops_the_generator() {
        bind_grants(
            ", request *Grant",
            r#""application/json", """#,
            operation(json!({})),
        );
    }

    #[test]
    #[should_panic(expected = "disagree on whether there is a body")]
    fn a_body_the_go_method_cannot_send_stops_the_generator() {
        bind_grants(
            "",
            r#""", """#,
            operation(json!({"requestBody": accepts(JSON)})),
        );
    }

    #[test]
    #[should_panic(expected = "the document has no application/json body")]
    fn a_body_of_another_media_type_stops_the_generator() {
        bind_grants(
            ", request Grant",
            r#""application/json", """#,
            operation(json!({"requestBody": accepts("text/csv")})),
        );
    }

    #[test]
    #[should_panic(
        expected = r#"a response of type "", and the document has ["application/json"]"#
    )]
    fn a_response_the_go_method_drops_stops_the_generator() {
        bind_grants(
            "",
            r#""", """#,
            operation(json!({"responses": returns(JSON)})),
        );
    }

    #[test]
    #[should_panic(
        expected = r#"a response of type "", and the document has ["application/json"]"#
    )]
    fn a_shared_response_the_go_method_drops_stops_the_generator() {
        let responses = json!({"200": {"$ref": "#/components/responses/Grant"}});
        bind_grants("", r#""", """#, operation(json!({"responses": responses})));
    }

    #[test]
    #[should_panic(expected = r#"a response of type "application/json", and the document has []"#)]
    fn a_response_the_document_does_not_have_stops_the_generator() {
        bind_grants("", r#""", "application/json""#, operation(json!({})));
    }

    #[test]
    #[should_panic(
        expected = r#"a response of type "application/json", and the document has ["text/csv"]"#
    )]
    fn a_response_of_another_media_type_stops_the_generator() {
        bind_grants(
            "",
            r#""", "application/json""#,
            operation(json!({"responses": returns("text/csv")})),
        );
    }

    fn bind_query(schema: Value, style: Value) {
        bind_grants(
            ", params GrantListParams",
            r#""", """#,
            operation(json!({"parameters": query(schema, style)})),
        );
    }

    #[test]
    fn the_query_styles_the_sdk_writes_are_accepted() {
        let array = json!({"type": "array", "items": {"type": "string"}});
        bind_query(array, json!({"style": "form", "explode": false}));
        bind_query(
            json!({"type": "object", "properties": {}}),
            json!({"style": "deepObject"}),
        );
        for ty in ["string", "boolean", "integer", "number"] {
            bind_query(json!({"type": ty}), json!({"explode": false}));
            bind_query(json!({"type": ty}), json!({}));
        }
    }

    #[test]
    #[should_panic(expected = "array query parameter expand has style form and explode true")]
    fn an_exploded_list_in_a_query_stops_the_generator() {
        bind_query(
            json!({"type": "array", "items": {"type": "string"}}),
            json!({"style": "form", "explode": true}),
        );
    }

    #[test]
    #[should_panic(expected = "array query parameter expand has style form and explode true")]
    fn a_list_in_a_query_is_exploded_unless_the_document_says_otherwise() {
        bind_query(
            json!({"type": "array", "items": {"type": "string"}}),
            json!({}),
        );
    }

    #[test]
    #[should_panic(expected = "object query parameter expand has style form and explode true")]
    fn an_object_in_a_query_that_is_not_a_deep_object_stops_the_generator() {
        bind_query(json!({"type": "object", "properties": {}}), json!({}));
    }

    #[test]
    #[should_panic(
        expected = "string query parameter expand has style spaceDelimited and explode false"
    )]
    fn a_text_in_a_query_that_is_not_a_form_value_stops_the_generator() {
        bind_query(
            json!({"type": "string"}),
            json!({"style": "spaceDelimited"}),
        );
    }

    #[test]
    #[should_panic(expected = "untyped query parameter expand has style form and explode true")]
    fn a_query_parameter_without_a_type_stops_the_generator() {
        bind_query(json!({}), json!({}));
    }

    #[test]
    fn only_the_page_parameter_takes_a_hand_written_page_type() {
        let page = json!({
            "type": "object",
            "description": "Which page.",
            "properties": {"number": {"type": "integer"}, "size": {"type": "integer"}},
        });
        let spec = Spec::new(json!({"components": {"schemas": {"Page": page}}}));
        let by_reference = json!({"$ref": "#/components/schemas/Page"});
        fn parameter(name: &str, schema: &Value) -> Value {
            json!({"name": name, "in": "query", "style": "deepObject", "schema": schema})
        }
        let hand_written = json!({"x-rust-type": "PageParams", "description": "Which page."});
        for schema in [&page, &by_reference] {
            let operation =
                json!({"parameters": [parameter("page", schema), parameter("window", schema)]});
            let properties = &params_schema(&spec, &operation)["properties"];
            assert_eq!(properties["page"], hand_written);
            assert_ne!(properties["window"], hand_written);
        }
        assert_eq!(spec.resolve(&hand_written).rust, "PageParams");
    }

    #[test]
    #[should_panic(expected = "/grants: path-level parameters are not supported")]
    fn path_level_parameters_stop_the_generator() {
        bind_path(
            "",
            r#""", """#,
            json!({
                "parameters": [{"name": "id", "in": "path", "schema": {"type": "string"}}],
                "get": operation(json!({})),
            }),
        );
    }

    #[test]
    fn a_path_can_have_a_summary() {
        let item = json!({"summary": "Grants", "x-order": 1, "get": operation(json!({}))});
        assert_eq!(bind_path("", r#""", """#, item).len(), 1);
    }
}
