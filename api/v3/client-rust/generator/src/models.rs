//! Emits `src/models`.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::LazyLock;

use regex::Regex;
use serde_json::Value;

use crate::names::{doc, ident, pascal, snake};
use crate::schema::{Kind, REF, Spec, Ty, const_tag, required, union_members};

/// The document types these as `number`, but they are counts.
const COUNTS: [(&str, &str); 4] = [
    ("PageMeta", "number"),
    ("PageMeta", "size"),
    ("PageMeta", "total"),
    ("CursorMetaPage", "size"),
];
/// Properties that hold a credential wherever they appear, besides every `format: password` one.
const SECRET_NAMES: [&str; 3] = ["signing_secret", "custom_headers", "client_secret"];
/// Links that work as a credential: Stripe session links sign their bearer in, and the address
/// of a chat tool's incoming webhook carries its token in the path.
const SECRET_FIELDS: [(&str, &str); 6] = [
    ("BillingAppStripeCreateCheckoutSessionResult", "url"),
    ("BillingAppStripeCreateCustomerPortalSessionResult", "url"),
    ("BillingNotificationChannel", "url"),
    ("BillingNotificationEventDeliveryAttemptResponse", "url"),
    ("CreateNotificationChannelRequest", "url"),
    ("UpdateBillingNotificationChannelRequest", "url"),
];
/// The name the macros in `support.rs` give to the variant for unknown values.
const FALLBACK: &str = "Unrecognized";
const UNDESCRIBED_TYPE: &str = "The API description says nothing about this type.";
const UNDESCRIBED_FIELD: &str = "The API description says nothing about this field.";

/// What the document says about a schema or a property.
fn described(schema: &Value) -> Option<&str> {
    ["description", "title"]
        .into_iter()
        .filter_map(|key| schema[key].as_str())
        .find(|text| !text.trim().is_empty())
}

/// Describes a property the document says nothing about, where its place tells what it is.
fn undescribed(owner: &str, wire: &str, ty: &str) -> Option<String> {
    Some(match (owner, wire) {
        ("PageMeta", "number") => "The number of this page, starting at 1.".to_owned(),
        ("PageMeta", "size") => "The number of items on a page.".to_owned(),
        ("PageMeta", "total") => "The number of items in the whole list.".to_owned(),
        (_, "data") if ty.starts_with("Vec<") => "The items on this page.".to_owned(),
        (_, "meta" | "page") if ty.ends_with("Meta") || ty.ends_with("MetaPage") => {
            "Where this page is in the list.".to_owned()
        }
        _ if ty.contains("FieldFilter") => format!("Filters the list by `{wire}`."),
        _ => return None,
    })
}

struct Field {
    /// The Rust identifier, raw if it has to be.
    name: String,
    wire: String,
    docs: String,
    /// The type of a value, without the `Option` around it.
    inner: Ty,
    ty: String,
    serde: Vec<String>,
    /// Whether `new` takes it.
    required: bool,
    /// The value `new` gives a required field that the document has a default for:
    /// the Rust expression, and the value as the document writes it.
    default: Option<(String, String)>,
    /// Whether it has a setter.
    settable: bool,
    secret: bool,
}

struct File<'a> {
    spec: &'a Spec,
    out: String,
    /// Every type a field or a variant has, for working out the imports.
    types: Vec<String>,
    secrets: &'a mut BTreeSet<String>,
}

/// Returns the generated files by their path under `src`. `files` lists the schemas of each module.
pub fn emit(spec: &Spec, files: &BTreeMap<String, Vec<String>>) -> BTreeMap<String, String> {
    static IDENTIFIER: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"[A-Za-z_]\w*").unwrap());

    let home: BTreeMap<&str, &str> = files
        .iter()
        .flat_map(|(module, names)| {
            names
                .iter()
                .map(move |name| (spec.rust_name(name), module.as_str()))
        })
        .collect();
    let mut secrets = BTreeSet::new();
    let mut out = BTreeMap::new();
    let mut modules = String::new();

    for (module, names) in files {
        let mut file = File {
            spec,
            out: String::new(),
            types: Vec::new(),
            secrets: &mut secrets,
        };
        for name in names {
            match spec.kind(name) {
                Kind::Struct => file.emit_struct(name),
                Kind::Enum => file.emit_enum(name),
                Kind::Union => file.emit_union(name),
                Kind::Untagged => file.emit_untagged(name),
                Kind::Inline => panic!("{name} has no type of its own"),
            }
        }

        let types = file.types.join(" ");
        let used: BTreeSet<&str> = IDENTIFIER
            .find_iter(&types)
            .map(|found| found.as_str())
            .collect();
        let mut imports = String::new();
        if used.contains("BTreeMap") {
            imports.push_str("use std::collections::BTreeMap;\n");
        }
        if used.contains("DateTime") {
            imports.push_str("use chrono::{DateTime, Utc};\n");
        }
        if file.out.contains("Serialize, Deserialize") {
            imports.push_str("use serde::{Deserialize, Serialize};\n");
        }
        if used.contains("Value") {
            imports.push_str("use serde_json::Value;\n");
        }
        let siblings: Vec<&str> = used
            .iter()
            .filter(|name| home.get(*name).is_some_and(|other| other != module))
            .copied()
            .collect();
        if !siblings.is_empty() {
            imports.push_str(&format!("use super::{{{}}};\n", siblings.join(", ")));
        }
        let macros: Vec<&str> = ["string_enum", "tagged_union"]
            .into_iter()
            .filter(|name| file.out.contains(&format!("{name}! {{")))
            .collect();
        if !macros.is_empty() {
            imports.push_str(&format!("use crate::support::{{{}}};\n", macros.join(", ")));
        }
        let shared: Vec<&str> = ["CursorPageParams", "PageParams", "UnrecognizedVariant"]
            .into_iter()
            .filter(|name| used.contains(name))
            .collect();
        if !shared.is_empty() {
            imports.push_str(&format!("use crate::{{{}}};\n", shared.join(", ")));
        }

        out.insert(
            format!("models/{module}.rs"),
            format!("{imports}\n{}", file.out),
        );
        modules.push_str(&format!("mod {module};\npub use {module}::*;\n"));
    }

    for name in SECRET_NAMES {
        assert!(
            secrets.contains(name),
            "no property is named {name} any more"
        );
    }
    for (owner, property) in SECRET_FIELDS {
        assert!(
            secrets.contains(&format!("{owner}.{property}")),
            "{owner}.{property} is gone"
        );
    }
    out.insert(
        "models/mod.rs".to_owned(),
        format!(
            "//! The request and response types of the API.
            //!
            //! The API can grow between two releases of the SDK, so every type accepts data it does
            //! not know. Structs ignore unknown fields. Enums keep an unknown value in their
            //! `{FALLBACK}` variant, and unions keep an unknown variant as an
            //! [`UnrecognizedVariant`](crate::UnrecognizedVariant).
            //!
            //! A type that can be sent has a `new` function that takes its required fields and one
            //! method for each optional field. `Debug` output leaves credentials out.

            {modules}"
        ),
    );
    out
}

impl File<'_> {
    /// The description or the title of a schema, or `fallback` where the document has neither.
    fn docs(&self, schema: &Value, fallback: &str) -> String {
        let mut docs = doc(described(schema).unwrap_or(fallback));
        if schema["deprecated"] == true {
            docs.push_str("///\n/// Deprecated in the API.\n");
        }
        docs
    }

    fn emit_struct(&mut self, name: &str) {
        let spec = self.spec;
        let schema = spec.schema(name);
        let rust = spec.rust_name(name);
        let sent = spec.request_reachable.contains(name);
        let required = required(schema);

        let mut tag = None;
        let mut fields = Vec::new();
        for (wire, property) in schema["properties"].as_object().into_iter().flatten() {
            if spec.tag(name) == Some(wire)
                && let Some(value) = const_tag(property, required.contains(wire))
            {
                assert!(
                    !sent || property["readOnly"] != true,
                    "{name} is sent in a request, and its tag {wire} is read-only"
                );
                tag = Some((wire, value));
                continue;
            }
            fields.push(self.field(name, wire, property, required.contains(wire), sent));
        }
        let names: BTreeSet<&str> = fields.iter().map(|field| field.name.as_str()).collect();
        assert_eq!(
            names.len(),
            fields.len(),
            "two properties of {name} get the same field name"
        );
        assert!(!names.contains("new"), "{name} has a property named new");

        let redacted = fields.iter().any(|field| field.secret);
        let defaulted = fields.iter().all(|field| !field.required);
        let mut derives = vec!["Clone", "PartialEq", "Serialize", "Deserialize"];
        if !redacted {
            derives.insert(0, "Debug");
        }
        if defaulted {
            derives.push("Default");
        }
        self.out.push_str(&self.docs(schema, UNDESCRIBED_TYPE));
        self.out.push_str(&format!(
            "#[derive({})]\n#[non_exhaustive]\n",
            derives.join(", ")
        ));
        if let Some((property, value)) = tag {
            self.out.push_str(&format!(
                "#[serde(tag = \"{property}\", rename = \"{value}\")]\n"
            ));
        }
        self.out.push_str(&format!("pub struct {rust} {{\n"));
        for field in &fields {
            self.out.push_str(&field.docs);
            if !field.serde.is_empty() {
                self.out
                    .push_str(&format!("#[serde({})]\n", field.serde.join(", ")));
            }
            self.out
                .push_str(&format!("pub {}: {},\n", field.name, field.ty));
        }
        self.out.push_str("}\n\n");

        if redacted {
            let entries: String = fields
                .iter()
                .map(|field| {
                    let value = if field.secret {
                        "crate::support::Redacted".to_owned()
                    } else {
                        format!("self.{}", field.name)
                    };
                    format!(".field(\"{}\", &{value})\n", snake(&field.wire))
                })
                .collect();
            self.out.push_str(&format!(
                "impl std::fmt::Debug for {rust} {{
                    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {{
                        f.debug_struct(\"{rust}\"){entries}.finish()
                    }}
                }}\n\n"
            ));
        }
        if sent {
            self.emit_constructor(rust, &fields);
        }
    }

    fn emit_constructor(&mut self, rust: &str, fields: &[Field]) {
        let mut args = Vec::new();
        let mut inits = String::new();
        let mut setters = String::new();
        for field in fields {
            let Field { name, inner, .. } = field;
            let by_value = inner.copy || field.ty.starts_with("Option<");
            if field.required && field.default.is_none() {
                args.push(if by_value {
                    format!("{name}: {}", field.ty)
                } else {
                    format!("{name}: impl Into<{}>", field.ty)
                });
                inits.push_str(&if by_value {
                    format!("{name},\n")
                } else {
                    format!("{name}: {name}.into(),\n")
                });
                continue;
            }
            let init = field
                .default
                .as_ref()
                .map_or("None", |(value, _)| value.as_str());
            inits.push_str(&format!("{name}: {init},\n"));
            if !field.settable {
                continue;
            }
            let nullable = field.ty.starts_with("Option<Option<");
            let (arg, value) = if nullable && inner.rust == "Value" {
                ("Option<Value>".to_owned(), name.clone())
            } else if nullable {
                (
                    format!("impl Into<Option<{}>>", inner.rust),
                    format!("{name}.into()"),
                )
            } else if inner.copy {
                (inner.rust.clone(), name.clone())
            } else {
                (
                    format!("impl Into<{}>", inner.rust),
                    format!("{name}.into()"),
                )
            };
            let (docs, value) = match &field.default {
                Some((_, shown)) => (
                    format!("Sets `{}` in place of the default, `{shown}`.", field.wire),
                    value,
                ),
                None if nullable => (
                    format!("Sets `{}`. `None` sends `null`.", field.wire),
                    format!("Some({value})"),
                ),
                None => (format!("Sets `{}`.", field.wire), format!("Some({value})")),
            };
            setters.push_str(&format!(
                "/// {docs}
                #[must_use]
                pub fn {name}(mut self, {name}: {arg}) -> Self {{
                    self.{name} = {value};
                    self
                }}\n\n"
            ));
        }
        let summary = if args.is_empty() {
            format!("Creates a new `{rust}` with no field set.")
        } else {
            format!("Creates a new `{rust}` from its required fields.")
        };
        self.out.push_str(&format!(
            "impl {rust} {{
                /// {summary}
                #[must_use]
                pub fn new({}) -> Self {{
                    Self {{ {inits} }}
                }}

                {setters}
            }}\n\n",
            args.join(", ")
        ));
    }

    fn field(
        &mut self,
        owner: &str,
        wire: &str,
        schema: &Value,
        required: bool,
        sent: bool,
    ) -> Field {
        let spec = self.spec;
        let count = COUNTS.contains(&(owner, wire));
        let inner = if count {
            Ty::copy("u64")
        } else {
            spec.resolve(schema)
        };
        self.types.push(inner.rust.clone());
        let nullable = spec.layers(schema).any(|layer| layer["nullable"] == true);
        let read_only = sent && schema["readOnly"] == true;
        let float = sent && inner.rust == "f64";
        assert!(
            !count || (required && !nullable && !read_only),
            "{owner}.{wire}: only a required count has a reader"
        );
        assert!(
            float || !sent || !inner.rust.contains("f64"),
            "{owner}.{wire}: nothing stops a NaN in {}",
            inner.rust
        );

        let mut serde = Vec::new();
        let name = ident(&snake(wire));
        if name.trim_start_matches("r#") != wire {
            serde.push(format!("rename = \"{wire}\""));
        }
        let skip_none = "skip_serializing_if = \"Option::is_none\"".to_owned();
        let ty = if read_only {
            // The server answers 400 to a read-only property, so it is read but never written.
            serde.push("skip_serializing".to_owned());
            format!("Option<{}>", inner.rust)
        } else if required && !nullable {
            if float {
                serde.push("serialize_with = \"crate::support::finite\"".to_owned());
            }
            if count {
                serde.push("deserialize_with = \"crate::support::count\"".to_owned());
            }
            // The Go server writes a list or map that it never filled as null. A model that only
            // a request contains stays strict, so that null is not sent as an empty list.
            if spec.response_reachable.contains(owner)
                && ["Vec<", "BTreeMap<", "serde_json::Map<"]
                    .iter()
                    .any(|collection| inner.rust.starts_with(collection))
            {
                serde.push("deserialize_with = \"crate::support::null_as_empty\"".to_owned());
            }
            inner.rust.clone()
        } else if required {
            assert!(
                !float,
                "{owner}.{wire}: nothing stops a NaN in a nullable number"
            );
            format!("Option<{}>", inner.rust)
        } else if nullable && sent {
            assert!(
                !float,
                "{owner}.{wire}: nothing stops a NaN in a nullable number"
            );
            serde.push("default".to_owned());
            serde.push(skip_none);
            serde.push("deserialize_with = \"crate::support::double_option\"".to_owned());
            format!("Option<Option<{}>>", inner.rust)
        } else {
            serde.push(skip_none);
            if float {
                serde.push("serialize_with = \"crate::support::finite_option\"".to_owned());
            }
            format!("Option<{}>", inner.rust)
        };

        let secret = holds_password(spec, schema)
            || SECRET_NAMES.contains(&wire)
            || SECRET_FIELDS.contains(&(owner, wire));
        if secret {
            self.secrets.insert(wire.to_owned());
            self.secrets.insert(format!("{owner}.{wire}"));
        }
        let reference = spec.reference(schema);
        let referred = reference.map(|reference| spec.schema(reference));
        // A schema without a Rust type has no page of its own, so its description goes on
        // the field, ahead of a title that only repeats the name.
        let mut shown = schema.clone();
        let blank = |text: &Value| text.as_str().is_none_or(|text| text.trim().is_empty());
        if blank(&schema["description"])
            && reference.is_some_and(|reference| spec.kind(reference) == Kind::Inline)
            && let Some(description) = referred.and_then(|referred| referred.get("description"))
        {
            shown["description"] = description.clone();
        }
        let fallback = undescribed(owner, wire, &inner.rust)
            .or_else(|| referred.and_then(described).map(str::to_owned))
            .unwrap_or_else(|| UNDESCRIBED_FIELD.to_owned());
        let default = schema
            .get("default")
            .filter(|_| sent && required && !nullable && !read_only)
            .map(|value| {
                let is_text = inner.rust == "String"
                    || reference.is_some_and(|reference| spec.kind(reference) == Kind::Enum);
                let rust = match value {
                    Value::String(text) if is_text => format!("{text:?}.into()"),
                    Value::Bool(_) => value.to_string(),
                    Value::Number(_) if !float => value.to_string(),
                    other => panic!("{owner}.{wire}: no Rust value for the default {other}"),
                };
                (rust, value.to_string())
            });
        Field {
            name,
            wire: wire.to_owned(),
            docs: self.docs(&shown, &fallback),
            inner,
            ty,
            serde,
            required: required && !read_only,
            default,
            settable: !read_only,
            secret,
        }
    }

    fn emit_enum(&mut self, name: &str) {
        let schema = self.spec.schema(name);
        let mut variants = String::new();
        let mut taken = BTreeSet::from([FALLBACK.to_owned()]);
        for value in schema["enum"].as_array().expect("an enum has values") {
            let value = value
                .as_str()
                .unwrap_or_else(|| panic!("{name} has a value that is not a string"));
            let variant = pascal(value);
            assert!(
                taken.insert(variant.clone()),
                "two values of {name} get the variant name {variant}"
            );
            variants.push_str(&format!("/// `{value}`\n{variant} = \"{value}\",\n"));
        }
        let head = format!(
            "{}{} {{\n",
            self.docs(schema, UNDESCRIBED_TYPE),
            self.spec.rust_name(name)
        );
        self.out.push_str(&format!(
            "string_enum! {{\n{}{}    }}\n}}\n\n",
            indent(&head, 1),
            indent(&variants, 2)
        ));
    }

    fn emit_union(&mut self, name: &str) {
        let schema = self.spec.schema(name);
        let discriminator = &schema["discriminator"];
        let mapping = discriminator["mapping"]
            .as_object()
            .expect("a union maps tags to variants");
        assert_eq!(
            mapping.len(),
            union_members(schema).map_or(0, Vec::len),
            "{name}: the mapping does not cover every variant"
        );
        let tag = discriminator["propertyName"]
            .as_str()
            .expect("a union names its tag");
        let mut variants = String::new();
        let mut taken = BTreeSet::from([FALLBACK.to_owned()]);
        for (value, reference) in mapping {
            let variant = pascal(value);
            assert!(
                taken.insert(variant.clone()),
                "two tags of {name} get the variant name {variant}"
            );
            let reference = reference
                .as_str()
                .expect("a mapping points at a schema")
                .trim_start_matches(REF);
            // The variant writes its tag itself, so it has to be a property with that one value.
            let member = self.spec.schema(reference);
            let property = &member["properties"][tag];
            assert_eq!(
                const_tag(property, required(member).contains(tag)),
                Some(value.as_str()),
                "{reference} does not fix {tag} to {value}, so {name} could not tell it apart"
            );
            let ty = self.spec.rust_name(reference);
            self.types.push(ty.to_owned());
            variants.push_str(&format!("/// `{value}`\n{variant}({ty}) = \"{value}\",\n"));
        }
        let head = format!(
            "{}{} by \"{tag}\" {{\n",
            self.docs(schema, UNDESCRIBED_TYPE),
            self.spec.rust_name(name),
        );
        self.out.push_str(&format!(
            "tagged_union! {{\n{}{}    }}\n}}\n\n",
            indent(&head, 1),
            indent(&variants, 2)
        ));
    }

    fn emit_untagged(&mut self, name: &str) {
        let spec = self.spec;
        let schema = spec.schema(name);
        let rust = spec.rust_name(name);
        let references = union_members(schema).expect("a union has members");
        let mut members: Vec<(Ty, bool)> = references
            .iter()
            .map(|member| {
                assert!(
                    member.get("$ref").is_some(),
                    "{name} has a member without a name: {member}"
                );
                let object = spec
                    .reference(member)
                    .is_some_and(|member| spec.kind(member) == Kind::Struct);
                (spec.resolve(member), object)
            })
            .collect();
        // serde takes the first member that fits, and an enum of strings fits every string.
        members.sort_by_key(|(member, _)| !member.rust.starts_with("DateTime<"));

        let mut variants = String::new();
        let mut conversions = String::new();
        let mut taken = BTreeSet::from([FALLBACK.to_owned()]);
        for (member, object) in &members {
            let ty = &member.rust;
            let variant = ty.split('<').next().expect("a type has a name");
            assert!(
                taken.insert(variant.to_owned()),
                "two members of {name} get the variant name {variant}"
            );
            self.types.push(ty.clone());
            let docs = if variant == "DateTime" {
                "A point in time.".to_owned()
            } else {
                format!("A [`{ty}`].")
            };
            // An object sits behind a `Box`, so the union stays small whatever its members hold.
            let (held, value) = if *object {
                (format!("Box<{ty}>"), "Box::new(value)")
            } else {
                (ty.clone(), "value")
            };
            variants.push_str(&format!("/// {docs}\n{variant}({held}),\n"));
            conversions.push_str(&format!(
                "impl From<{ty}> for {rust} {{
                    fn from(value: {ty}) -> Self {{
                        Self::{variant}({value})
                    }}
                }}\n\n"
            ));
        }
        let objects: Vec<&str> = references
            .iter()
            .filter_map(|member| spec.reference(member))
            .filter(|member| spec.kind(member) == Kind::Struct)
            .collect();
        let (derive, decode) = match objects.as_slice() {
            [] => ("Serialize, Deserialize", String::new()),
            [first, second] if references.len() == 2 => (
                "serde::Serialize",
                self.decode_whole_or_reference(name, first, second),
            ),
            _ => panic!("{name}: no rule tells its {} objects apart", objects.len()),
        };
        self.types.push("UnrecognizedVariant".to_owned());
        self.out.push_str(&format!(
            "{}#[derive(Debug, Clone, PartialEq, {derive})]
            #[serde(untagged)]
            #[non_exhaustive]
            pub enum {rust} {{
                {variants}/// A value this version of the SDK does not know.
                {FALLBACK}(UnrecognizedVariant),
            }}

            {decode}{conversions}",
            self.docs(schema, UNDESCRIBED_TYPE)
        ));
    }

    /// The `Deserialize` of a union of an object and a reference to that object.
    ///
    /// serde's own untagged reading takes the first member that fits. A reference fits every
    /// object that has its few fields, so an object the SDK failed to read would come back as
    /// a reference, without an error and without its other fields. The fields that the whole
    /// object requires and the reference does not declare decide instead.
    fn decode_whole_or_reference(&self, name: &str, first: &str, second: &str) -> String {
        let spec = self.spec;
        let properties = |member: &str| -> BTreeSet<&str> {
            spec.schema(member)["properties"]
                .as_object()
                .into_iter()
                .flatten()
                .map(|(property, _)| property.as_str())
                .collect()
        };
        let (whole, reference) = if properties(first).len() >= properties(second).len() {
            (first, second)
        } else {
            (second, first)
        };
        let declared = properties(reference);
        let only_whole: Vec<String> = required(spec.schema(whole))
            .iter()
            .filter(|property| !declared.contains(property.as_str()))
            .map(|property| format!("{property:?}"))
            .collect();
        assert!(
            !only_whole.is_empty(),
            "{name}: {whole} requires no field that {reference} lacks"
        );
        format!(
            "impl<'de> serde::Deserialize<'de> for {rust} {{
                fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {{
                    let value = <serde_json::Value as serde::Deserialize>::deserialize(deserializer)?;
                    // serde would read an array as the fields of a struct in order.
                    if !value.is_object() {{
                        return Ok(Self::{FALLBACK}(UnrecognizedVariant::new(value)));
                    }}
                    // Only the whole object has all of these fields, so failing to read it is an error.
                    if [{fields}].iter().all(|field| value.get(field).is_some()) {{
                        return serde_json::from_value(value)
                            .map(Self::{whole})
                            .map_err(serde::de::Error::custom);
                    }}
                    Ok(match serde_json::from_value(value.clone()) {{
                        Ok(reference) => Self::{reference}(reference),
                        Err(_) => Self::{FALLBACK}(UnrecognizedVariant::new(value)),
                    }})
                }}
            }}\n\n",
            rust = spec.rust_name(name),
            fields = only_whole.join(", "),
            whole = spec.rust_name(whole),
            reference = spec.rust_name(reference),
        )
    }
}

/// Whether `schema` is a password, or a list or a map of them.
fn holds_password(spec: &Spec, schema: &Value) -> bool {
    spec.layers(schema).any(|layer| {
        layer["format"] == "password"
            || ["items", "additionalProperties"]
                .iter()
                .any(|inner| layer[inner].is_object() && holds_password(spec, &layer[inner]))
    })
}

/// Indents the body of a macro call, which rustfmt leaves as it is written.
fn indent(text: &str, levels: usize) -> String {
    text.lines()
        .map(|line| format!("{}{line}\n", "    ".repeat(levels)))
        .collect()
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    /// The Rust code of the schema `name` when a request can contain the schemas in `sent`.
    fn emitted(schemas: &Value, sent: &[&str], name: &str) -> String {
        let mut spec = Spec::new(json!({"components": {"schemas": schemas}}));
        spec.hoist(BTreeSet::new());
        spec.request_reachable = sent.iter().map(|name| name.to_string()).collect();
        let mut file = File {
            spec: &spec,
            out: String::new(),
            types: Vec::new(),
            secrets: &mut BTreeSet::new(),
        };
        match spec.kind(name) {
            Kind::Struct => file.emit_struct(name),
            Kind::Enum => file.emit_enum(name),
            Kind::Union => file.emit_union(name),
            Kind::Untagged => file.emit_untagged(name),
            Kind::Inline => panic!("{name} has no type of its own"),
        }
        file.out
    }

    #[track_caller]
    fn assert_contains(out: &str, expected: &str) {
        assert!(out.contains(expected), "no `{expected}` in:\n{out}");
    }

    /// `Price` with the one member `PriceFlat`, whose tag has the given schema, and the same
    /// object outside of any union.
    fn prices(tag: Value) -> Value {
        let flat = json!({
            "type": "object",
            "required": ["type", "amount"],
            "properties": {"type": tag, "amount": {"type": "string"}},
        });
        json!({
            "Price": {
                "oneOf": [{"$ref": "#/components/schemas/PriceFlat"}],
                "discriminator": {
                    "propertyName": "type",
                    "mapping": {"flat": "#/components/schemas/PriceFlat"},
                },
            },
            "PriceFlat": flat,
            "TierPrice": flat,
        })
    }

    #[test]
    fn a_union_lists_its_variants_by_tag() {
        let prices = prices(json!({"type": "string", "enum": ["flat"]}));
        let out = emitted(&prices, &[], "Price");
        assert_contains(&out, "Price by \"type\" {");
        assert_contains(&out, "Flat(PriceFlat) = \"flat\",");
    }

    #[test]
    #[should_panic(expected = "PriceFlat does not fix type to flat")]
    fn a_union_member_without_its_tag_stops_the_generator() {
        emitted(&prices(json!({"type": "string"})), &[], "Price");
    }

    #[test]
    fn only_a_union_member_has_a_fixed_tag() {
        let prices = prices(json!({"type": "string", "enum": ["flat"]}));
        let member = emitted(&prices, &[], "PriceFlat");
        assert_contains(&member, "#[serde(tag = \"type\", rename = \"flat\")]");
        assert!(!member.contains("r#type"), "{member}");

        let standalone = emitted(&prices, &[], "TierPrice");
        assert_contains(&standalone, "pub r#type: TierPriceType,");
        assert!(!standalone.contains("tag ="), "{standalone}");
    }

    #[test]
    fn new_fills_in_the_only_value_of_a_field() {
        let prices = prices(json!({"type": "string", "enum": ["flat"]}));
        let out = emitted(&prices, &["TierPrice"], "TierPrice");
        assert_contains(&out, "pub fn new(amount: impl Into<String>) -> Self");
        assert_contains(&out, "r#type: \"flat\".into(),");
    }

    #[test]
    #[should_panic(expected = "PriceFlat is sent in a request, and its tag type is read-only")]
    fn a_read_only_tag_in_a_request_stops_the_generator() {
        let prices = prices(json!({"type": "string", "enum": ["flat"], "readOnly": true}));
        emitted(&prices, &["Price", "PriceFlat"], "PriceFlat");
    }

    #[test]
    fn a_read_only_field_with_one_value_is_not_sent() {
        let prices = prices(json!({"type": "string", "enum": ["flat"], "readOnly": true}));
        let out = emitted(&prices, &["TierPrice"], "TierPrice");
        assert_contains(
            &out,
            "#[serde(skip_serializing)]\npub r#type: Option<TierPriceType>,",
        );
        assert_contains(&out, "pub fn new(amount: impl Into<String>) -> Self");
    }

    #[test]
    fn a_field_is_nullable_when_the_schema_it_refers_to_is() {
        let note = json!({"$ref": "#/components/schemas/Note"});
        let schemas = json!({
            "Note": {"type": "string", "nullable": true},
            "Grant": {
                "type": "object",
                "required": ["note"],
                "properties": {"note": note, "memo": {"allOf": [note]}},
            },
        });
        let out = emitted(&schemas, &["Grant"], "Grant");
        assert_contains(&out, "pub note: Option<String>,");
        assert_contains(&out, "pub memo: Option<Option<String>>,");
    }

    #[test]
    fn free_form_json_is_taken_as_a_value() {
        let config = json!({"Config": {
            "type": "object",
            "required": ["value", "fallback"],
            "properties": {
                "value": {},
                "fallback": {"nullable": true},
                "extra": {},
                "override": {"nullable": true},
            },
        }});
        let out = emitted(&config, &["Config"], "Config");
        assert_contains(
            &out,
            "pub fn new(value: Value, fallback: Option<Value>) -> Self",
        );
        assert_contains(&out, "pub fn extra(mut self, extra: Value) -> Self");
        assert_contains(
            &out,
            "pub fn r#override(mut self, r#override: Option<Value>) -> Self",
        );
        assert!(!out.contains("impl Into"), "{out}");
    }

    #[test]
    #[should_panic(expected = "Reading.values: nothing stops a NaN in Vec<Option<f64>>")]
    fn a_nullable_number_in_a_list_in_a_request_stops_the_generator() {
        let reading = json!({"Reading": {
            "type": "object",
            "properties": {
                "values": {"type": "array", "items": {"type": "number", "nullable": true}},
            },
        }});
        emitted(&reading, &["Reading"], "Reading");
    }

    #[test]
    fn a_password_behind_other_schemas_stays_out_of_debug_output() {
        let plain = json!({"$ref": "#/components/schemas/Plain"});
        for api_key in [
            json!({"type": "string", "format": "password"}),
            json!({"type": "string", "format": "password", "allOf": [plain]}),
            json!({"$ref": "#/components/schemas/Secret"}),
            json!({"allOf": [{"$ref": "#/components/schemas/Secret"}]}),
            json!({"type": "array", "items": {"type": "string", "format": "password"}}),
            json!({"type": "object", "additionalProperties": {
                "type": "array",
                "items": {"$ref": "#/components/schemas/Secret"},
            }}),
        ] {
            let schemas = json!({
                "Plain": {"type": "string"},
                "Secret": {"format": "password", "allOf": [plain]},
                "App": {"type": "object", "properties": {"api_key": api_key}},
            });
            let out = emitted(&schemas, &[], "App");
            assert_contains(&out, ".field(\"api_key\", &crate::support::Redacted)");
            assert!(!out.contains("derive(Debug"), "{out}");
        }
    }

    #[test]
    fn an_object_in_a_map_gets_a_type_of_its_own() {
        let event = json!({"Event": {
            "type": "object",
            "properties": {"sources": {
                "type": "object",
                "additionalProperties": {
                    "type": "object",
                    "properties": {
                        "id": {"type": "string", "readOnly": true},
                        "access_token": {"type": "string", "format": "password"},
                    },
                },
            }},
        }});
        let sent = ["Event", "EventSourcesValue"];
        assert_contains(
            &emitted(&event, &sent, "Event"),
            "pub sources: Option<BTreeMap<String, EventSourcesValue>>,",
        );
        let value = emitted(&event, &sent, "EventSourcesValue");
        assert_contains(
            &value,
            "#[serde(skip_serializing)]\npub id: Option<String>,",
        );
        assert_contains(
            &value,
            ".field(\"access_token\", &crate::support::Redacted)",
        );
    }

    #[test]
    fn a_field_that_cannot_have_its_wire_name_is_renamed() {
        let link = json!({"Link": {
            "type": "object",
            "properties": {"self": {"type": "string"}, "type": {"type": "string"}},
        }});
        let out = emitted(&link, &[], "Link");
        assert_contains(&out, "rename = \"self\"");
        assert_contains(&out, "pub self_: Option<String>,");
        assert_contains(&out, "pub r#type: Option<String>,");
        assert!(!out.contains("rename = \"type\""), "{out}");
    }

    #[test]
    fn a_field_without_a_description_takes_the_next_best_text() {
        let schemas = json!({
            "KeyFieldFilter": {
                "type": "object",
                "description": "A filter on a text.",
                "properties": {"eq": {"type": "string"}},
            },
            "Owner": {"type": "object", "description": "Who owns it.", "properties": {}},
            "Query": {
                "type": "object",
                "title": "What to look for",
                "properties": {
                    "owner": {"title": "The owner", "allOf": [{"$ref": "#/components/schemas/KeyFieldFilter"}]},
                    "key": {"$ref": "#/components/schemas/KeyFieldFilter"},
                    "other": {"$ref": "#/components/schemas/Owner"},
                    "meta": {"title": "About the query", "properties": {"id": {"type": "string"}}},
                    "bare": {"type": "string"},
                    "labels": {"title": "Labels", "allOf": [{"$ref": "#/components/schemas/Labels"}]},
                },
            },
            "Labels": {
                "type": "object",
                "description": "Texts to find it by.",
                "additionalProperties": {"type": "string"},
            },
        });
        let out = emitted(&schemas, &[], "Query");
        let docs: Vec<&str> = out
            .lines()
            .filter_map(|line| line.strip_prefix("/// "))
            .collect();
        assert_eq!(
            docs,
            [
                "What to look for",
                "The owner",
                "Filters the list by `key`.",
                "Who owns it.",
                "About the query",
                UNDESCRIBED_FIELD,
                "Texts to find it by.",
            ]
        );
    }

    #[test]
    #[should_panic(expected = "Event.time: no Rust value for the default")]
    fn a_text_default_for_a_field_that_is_not_text_stops_the_generator() {
        let event = json!({"Event": {
            "type": "object",
            "required": ["time"],
            "properties": {"time": {
                "type": "string",
                "format": "date-time",
                "default": "2026-01-01T00:00:00Z",
            }},
        }});
        emitted(&event, &["Event"], "Event");
    }

    /// A union of an object with the given required properties and a reference that has an `id`.
    fn whole_or_reference(required: Value) -> Value {
        json!({
            "CustomerOrReference": {"oneOf": [
                {"$ref": "#/components/schemas/Customer"},
                {"$ref": "#/components/schemas/CustomerReference"},
            ]},
            "Customer": {
                "type": "object",
                "required": required,
                "properties": {"id": {"type": "string"}, "name": {"type": "string"}},
            },
            "CustomerReference": {
                "type": "object",
                "required": ["id"],
                "properties": {"id": {"type": "string"}},
            },
        })
    }

    #[test]
    fn a_union_holds_an_object_behind_a_box_and_other_members_as_they_are() {
        let customer = whole_or_reference(json!(["id", "name"]));
        let out = emitted(&customer, &[], "CustomerOrReference");
        assert_contains(&out, "Customer(Box<Customer>),");
        assert_contains(&out, "CustomerReference(Box<CustomerReference>),");
        assert_contains(&out, "Self::Customer(Box::new(value))");

        let timing = json!({
            "Timing": {"oneOf": [
                {"$ref": "#/components/schemas/TimingEnum"},
                {"$ref": "#/components/schemas/DateTime"},
            ]},
            "TimingEnum": {"type": "string", "enum": ["immediate"]},
            "DateTime": {"type": "string", "format": "date-time"},
        });
        let out = emitted(&timing, &[], "Timing");
        assert_contains(&out, "pub enum Timing {");
        assert!(!out.contains("Box"), "{out}");
    }

    #[test]
    #[should_panic(
        expected = "CustomerOrReference: Customer requires no field that CustomerReference lacks"
    )]
    fn an_object_that_looks_like_its_reference_stops_the_generator() {
        emitted(
            &whole_or_reference(json!(["id"])),
            &[],
            "CustomerOrReference",
        );
    }
}
