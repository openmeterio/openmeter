//! The OpenAPI document, prepared for code generation.

use std::collections::{BTreeMap, BTreeSet};
use std::path::Path;

use serde_json::{Map, Value, json};

use crate::names::pascal;

pub const REF: &str = "#/components/schemas/";

/// Same prefixes the Go and TypeScript emitters strip (api/spec/packages/aip/tspconfig.yaml).
const NAME_PREFIXES: [&str; 3] = ["Billing", "OpenMeter", "Metering"];

/// What a named schema becomes in Rust.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    Struct,
    Enum,
    /// A `oneOf` with a discriminator.
    Union,
    /// A `oneOf` or `anyOf` whose members are told apart by shape.
    Untagged,
    /// No type of its own: a reference resolves to what the schema describes, such as `String`.
    Inline,
}

/// A Rust type and what the emitters need to know about it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Ty {
    pub rust: String,
    /// Passed by value in constructors and setters instead of through `Into`.
    pub copy: bool,
}

impl Ty {
    pub fn new(rust: impl Into<String>) -> Self {
        Self {
            rust: rust.into(),
            copy: false,
        }
    }

    pub fn copy(rust: &str) -> Self {
        Self {
            rust: rust.into(),
            copy: true,
        }
    }
}

pub struct Spec {
    pub root: Value,
    /// Schema name in the document to Rust type name.
    names: BTreeMap<String, String>,
    /// Member of a discriminated union to the property that tells it apart, by schema name in the document.
    tags: BTreeMap<String, String>,
    /// Schemas a request body or a query parameter can contain.
    pub request_reachable: BTreeSet<String>,
    /// Schemas a response can contain.
    pub response_reachable: BTreeSet<String>,
}

impl Spec {
    pub fn load(path: &Path) -> Self {
        let text = std::fs::read_to_string(path)
            .unwrap_or_else(|error| panic!("cannot read {}: {error}", path.display()));
        let root: Value = serde_saphyr::from_str(&text)
            .unwrap_or_else(|error| panic!("cannot parse {}: {error}", path.display()));
        Self::new(root)
    }

    pub fn new(root: Value) -> Self {
        let mut spec = Self {
            root,
            names: BTreeMap::new(),
            tags: BTreeMap::new(),
            request_reachable: BTreeSet::new(),
            response_reachable: BTreeSet::new(),
        };
        collect_tags(&spec.root, &mut spec.tags);
        spec.names = spec.strip_name_prefixes();
        spec
    }

    pub fn schemas(&self) -> &Map<String, Value> {
        self.root["components"]["schemas"]
            .as_object()
            .expect("the document has no schemas")
    }

    pub fn schema(&self, name: &str) -> &Value {
        self.schemas()
            .get(name)
            .unwrap_or_else(|| panic!("no schema named {name}"))
    }

    pub fn rust_name(&self, name: &str) -> &str {
        self.names
            .get(name)
            .unwrap_or_else(|| panic!("no schema named {name}"))
    }

    /// The property that tells `name` apart from the other members of its union, if it is in one.
    pub fn tag(&self, name: &str) -> Option<&str> {
        self.tags.get(name).map(String::as_str)
    }

    /// Adds a schema the document does not have, such as the query parameters of an operation.
    pub fn add_schema(&mut self, name: &str, schema: Value) {
        assert!(
            !self.schemas().contains_key(name) && !self.names.values().any(|taken| taken == name),
            "{name} already exists"
        );
        self.names.insert(name.to_owned(), name.to_owned());
        self.root["components"]["schemas"][name] = schema;
    }

    /// Follows `$ref` until the value itself, for parameters and responses as well as schemas.
    pub fn deref<'a>(&'a self, mut node: &'a Value) -> &'a Value {
        while let Some(reference) = node.get("$ref").and_then(Value::as_str) {
            node = reference
                .trim_start_matches("#/")
                .split('/')
                .fold(&self.root, |value, key| &value[key]);
        }
        node
    }

    /// Shortens schema names the way the Go emitter does: only where the result is unambiguous.
    fn strip_name_prefixes(&self) -> BTreeMap<String, String> {
        fn strip(name: &str) -> &str {
            NAME_PREFIXES
                .iter()
                .filter_map(|prefix| name.strip_prefix(prefix))
                .find(|rest| rest.starts_with(|first: char| first.is_ascii_uppercase()))
                .unwrap_or(name)
        }
        let schemas = self.schemas();
        let mut taken: BTreeMap<&str, usize> = BTreeMap::new();
        for name in schemas.keys() {
            *taken.entry(strip(name)).or_default() += 1;
        }
        schemas
            .keys()
            .map(|name| {
                let target = strip(name);
                let unambiguous = !schemas.contains_key(target) && taken[target] == 1;
                (
                    name.clone(),
                    if unambiguous { target } else { name }.to_owned(),
                )
            })
            .collect()
    }

    /// Moves anonymous objects, enums and unions into named schemas, because every Rust type needs a name.
    /// `received` names the schemas a response can contain.
    pub fn hoist(&mut self, mut received: BTreeSet<String>) {
        let mut queue: Vec<String> = self.schemas().keys().cloned().collect();
        let mut index = 0;
        while index < queue.len() {
            let name = queue[index].clone();
            index += 1;
            let mut schema = self.schema(&name).clone();
            let mut lifted = Vec::new();
            self.hoist_schema(&name, received.contains(&name), &mut schema, &mut lifted);
            self.root["components"]["schemas"][&name] = schema;
            for (lifted_name, lifted_schema) in lifted {
                self.add_schema(&lifted_name, lifted_schema);
                if received.contains(&name) {
                    received.insert(lifted_name.clone());
                }
                queue.push(lifted_name);
            }
        }
    }

    fn hoist_schema(
        &self,
        name: &str,
        received: bool,
        schema: &mut Value,
        lifted: &mut Vec<(String, Value)>,
    ) {
        // A filter is either a bare value or an object of operators. The object can say
        // everything the bare value can, so the Rust type is the object alone.
        if schema.get("discriminator").is_none()
            && let Some(members) = union_members(schema)
        {
            let objects: Vec<&Value> = members
                .iter()
                .filter(|member| member.get("properties").is_some())
                .collect();
            let rest_is_scalar = members
                .iter()
                .all(|member| member.get("properties").is_some() || self.is_scalar(member));
            if objects.len() == 1 && members.len() > 1 && rest_is_scalar {
                assert!(
                    !received,
                    "unsupported union: {name} is a bare value or an object, and a response can contain it"
                );
                let mut object = objects[0].clone();
                if let Some(description) = schema.get("description") {
                    object["description"] = description.clone();
                }
                *schema = object;
            }
        }
        let required = required(schema);
        if let Some(properties) = schema.get_mut("properties").and_then(Value::as_object_mut) {
            for (property, property_schema) in properties.iter_mut() {
                let constant =
                    const_tag(property_schema, required.contains(property)).map(Value::from);
                if let Some(value) = constant {
                    if self.tag(name) == Some(property) {
                        continue;
                    }
                    property_schema["default"] = value;
                }
                lift(
                    &format!("{}{}", self.rust_name(name), pascal(property)),
                    property_schema,
                    lifted,
                );
            }
        }
    }

    fn is_scalar(&self, schema: &Value) -> bool {
        let schema = self.deref(schema);
        let kind = schema.get("type").and_then(Value::as_str);
        matches!(kind, Some("string" | "boolean" | "integer" | "number"))
            && schema.get("enum").is_none()
    }

    pub fn kind(&self, name: &str) -> Kind {
        let schema = self.schema(name);
        if schema.get("discriminator").is_some() {
            Kind::Union
        } else if schema.get("enum").is_some() {
            Kind::Enum
        } else if schema.get("properties").is_some() {
            Kind::Struct
        } else if let Some(members) = union_members(schema) {
            if self.string_union(members).is_some() {
                Kind::Inline
            } else {
                Kind::Untagged
            }
        } else if schema["type"] == "object"
            && schema.get("additionalProperties") == Some(&Value::Bool(false))
        {
            Kind::Struct
        } else {
            Kind::Inline
        }
    }

    /// A union of strings needs no type of its own: an enum already accepts any string.
    fn string_union(&self, members: &[Value]) -> Option<Ty> {
        let types: Vec<Ty> = members
            .iter()
            .map(|member| match member.get("$ref").and_then(Value::as_str) {
                Some(reference)
                    if self.kind(reference.trim_start_matches(REF)) == Kind::Untagged =>
                {
                    None
                }
                _ if member.get("properties").is_some() || union_members(member).is_some() => None,
                _ => Some(self.resolve(member)),
            })
            .collect::<Option<_>>()?;
        let enums: Vec<&Ty> = types.iter().filter(|ty| ty.rust != "String").collect();
        let all_strings = members.iter().all(|member| {
            let member = self.deref(member);
            member["type"] == "string"
                && member
                    .get("format")
                    .is_none_or(|format| format != "date-time")
        });
        match enums.as_slice() {
            _ if !all_strings => None,
            [] => Some(Ty::new("String")),
            [only] => Some((*only).clone()),
            _ => None,
        }
    }

    /// The Rust type of a schema that appears where a type is needed: a property, an array item, a body.
    pub fn resolve(&self, schema: &Value) -> Ty {
        if let Some(reference) = schema.get("$ref").and_then(Value::as_str) {
            let name = reference.trim_start_matches(REF);
            return match self.kind(name) {
                Kind::Inline => self.resolve(self.schema(name)),
                _ => Ty::new(self.rust_name(name)),
            };
        }
        if let Some(page) = schema["x-rust-type"].as_str() {
            return Ty::new(page);
        }
        if let Some(members) = schema.get("allOf").and_then(Value::as_array) {
            assert_eq!(members.len(), 1, "cannot name this composition: {schema}");
            return self.resolve(&members[0]);
        }
        if let Some(members) = union_members(schema) {
            return self
                .string_union(members)
                .unwrap_or_else(|| panic!("this union was not hoisted: {schema}"));
        }
        let format = schema.get("format").and_then(Value::as_str);
        match schema.get("type").and_then(Value::as_str) {
            Some("string") => {
                assert!(
                    schema.get("enum").is_none(),
                    "this enum was not hoisted: {schema}"
                );
                Ty::new(if format == Some("date-time") {
                    "DateTime<Utc>"
                } else {
                    "String"
                })
            }
            Some("boolean") => Ty::copy("bool"),
            Some("number") => Ty::copy("f64"),
            Some("integer") => Ty::copy(match format {
                None | Some("int64") => "i64",
                Some("int32") => "i32",
                Some("int16") => "i16",
                Some("uint8") => "u8",
                Some("uint32") => "u32",
                Some(other) => panic!("no Rust type for integer format {other}"),
            }),
            Some("array") => Ty::new(format!("Vec<{}>", self.element(&schema["items"]))),
            Some("object") => {
                assert!(
                    schema.get("properties").is_none(),
                    "this object was not hoisted: {schema}"
                );
                match schema.get("additionalProperties") {
                    Some(values @ Value::Object(keys)) if !keys.is_empty() => {
                        Ty::new(format!("BTreeMap<String, {}>", self.element(values)))
                    }
                    _ => Ty::new("serde_json::Map<String, Value>"),
                }
            }
            None if schema
                .as_object()
                .is_some_and(|keys| !keys.contains_key("properties")) =>
            {
                // `Into<Value>` would take an f64 and turn NaN into null before the SDK sees it.
                Ty::copy("Value")
            }
            other => panic!("no Rust type for {other:?}: {schema}"),
        }
    }

    /// The Rust type of an array item or a map value.
    fn element(&self, schema: &Value) -> String {
        let ty = self.resolve(schema).rust;
        if self.layers(schema).any(|layer| layer["nullable"] == true) {
            format!("Option<{ty}>")
        } else {
            ty
        }
    }

    /// The name of the schema that `schema` stands for, if it does nothing but refer to one.
    pub fn reference<'a>(&self, schema: &'a Value) -> Option<&'a str> {
        let schema = match schema.get("allOf").and_then(Value::as_array) {
            Some(members) if members.len() == 1 => &members[0],
            _ => schema,
        };
        Some(schema.get("$ref")?.as_str()?.trim_start_matches(REF))
    }

    /// The schema itself, then every schema behind it through `$ref` and single-member `allOf`.
    /// Each of them can carry `format` and `nullable`.
    pub fn layers<'a>(&'a self, schema: &'a Value) -> impl Iterator<Item = &'a Value> {
        std::iter::successors(Some(schema), |schema| {
            match schema.get("allOf").and_then(Value::as_array) {
                Some(members) if members.len() == 1 => Some(&members[0]),
                _ => schema.get("$ref").map(|_| self.deref(schema)),
            }
        })
    }

    /// Every schema that `roots` refer to, directly or through other schemas.
    pub fn reachable<'a>(&self, roots: impl IntoIterator<Item = &'a Value>) -> BTreeSet<String> {
        let mut found = BTreeSet::new();
        let mut queue: Vec<String> = Vec::new();
        for root in roots {
            refs(root, &mut queue);
        }
        while let Some(name) = queue.pop() {
            if found.insert(name.clone()) {
                refs(self.schema(&name), &mut queue);
            }
        }
        found
    }
}

fn collect_tags(value: &Value, tags: &mut BTreeMap<String, String>) {
    match value {
        Value::Object(fields) => {
            let discriminator = &value["discriminator"];
            if let Some(tag) = discriminator["propertyName"].as_str() {
                let mapping = discriminator["mapping"].as_object();
                for member in mapping.into_iter().flat_map(Map::values) {
                    let member = member
                        .as_str()
                        .expect("a mapping points at a schema")
                        .trim_start_matches(REF);
                    let previous = tags.insert(member.to_owned(), tag.to_owned());
                    assert!(
                        previous.is_none_or(|previous| previous == tag),
                        "two unions tell {member} apart by different properties"
                    );
                }
            }
            fields.values().for_each(|value| collect_tags(value, tags));
        }
        Value::Array(items) => items.iter().for_each(|item| collect_tags(item, tags)),
        _ => {}
    }
}

fn refs(value: &Value, out: &mut Vec<String>) {
    match value {
        Value::Object(fields) => {
            for (key, value) in fields {
                match value.as_str() {
                    Some(reference) if key == "$ref" && reference.starts_with(REF) => {
                        out.push(reference.trim_start_matches(REF).to_owned());
                    }
                    _ => refs(value, out),
                }
            }
        }
        Value::Array(items) => items.iter().for_each(|item| refs(item, out)),
        _ => {}
    }
}

fn lift(name: &str, schema: &mut Value, lifted: &mut Vec<(String, Value)>) {
    if schema["type"] == "array" {
        if let Some(items) = schema.get_mut("items") {
            lift(&format!("{name}Item"), items, lifted);
        }
        return;
    }
    if schema.get("properties").is_none()
        && let Some(values @ Value::Object(_)) = schema.get_mut("additionalProperties")
    {
        lift(&format!("{name}Value"), values, lifted);
        return;
    }
    let anonymous = schema.get("properties").is_some()
        || schema.get("enum").is_some()
        || union_members(schema).is_some();
    if !anonymous {
        return;
    }
    let mut property = Map::new();
    let mut target = schema.clone();
    for key in [
        "description",
        "title",
        "default",
        "nullable",
        "readOnly",
        "deprecated",
    ] {
        if let Some(value) = schema.get(key) {
            property.insert(key.to_owned(), value.clone());
        }
        if !matches!(key, "description" | "title") {
            target
                .as_object_mut()
                .expect("a schema is an object")
                .remove(key);
        }
    }
    property.insert(
        "allOf".to_owned(),
        json!([{"$ref": format!("{REF}{name}")}]),
    );
    lifted.push((name.to_owned(), target));
    *schema = Value::Object(property);
}

pub fn required(schema: &Value) -> BTreeSet<String> {
    schema
        .get("required")
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
        .filter_map(|name| name.as_str().map(str::to_owned))
        .collect()
}

pub fn union_members(schema: &Value) -> Option<&Vec<Value>> {
    schema
        .get("oneOf")
        .or_else(|| schema.get("anyOf"))
        .and_then(Value::as_array)
}

/// The value of a property that can hold only one: the tag of a union variant.
pub fn const_tag(property: &Value, required: bool) -> Option<&str> {
    let values = property.get("enum")?.as_array()?;
    let fixed =
        required && values.len() == 1 && property.get("nullable") != Some(&Value::Bool(true));
    values[0].as_str().filter(|_| fixed)
}

/// The hand-written type for the `page` query parameter, recognized by its properties and their
/// types. The same object anywhere else is a model like any other.
pub fn page_type(schema: &Value) -> Option<&'static str> {
    const INTEGER: Option<&str> = Some("integer");
    const STRING: Option<&str> = Some("string");
    let mut properties: Vec<(&str, Option<&str>)> = schema
        .get("properties")?
        .as_object()?
        .iter()
        .map(|(name, property)| (name.as_str(), property["type"].as_str()))
        .collect();
    properties.sort_unstable();
    match properties.as_slice() {
        [("number", INTEGER), ("size", INTEGER)] => Some("PageParams"),
        [("after", STRING), ("before", STRING), ("size", INTEGER)] => Some("CursorPageParams"),
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn spec(schemas: Value) -> Spec {
        Spec::new(json!({"components": {"schemas": schemas}}))
    }

    #[test]
    #[should_panic(expected = "BillingSubscriptionListParams already exists")]
    fn a_schema_does_not_replace_a_component_with_a_shorter_rust_name() {
        let mut spec = spec(json!({"BillingSubscriptionListParams": {
            "type": "object",
            "required": ["marker"],
            "properties": {"marker": {"type": "boolean"}},
        }}));
        assert_eq!(
            spec.rust_name("BillingSubscriptionListParams"),
            "SubscriptionListParams"
        );
        spec.add_schema("BillingSubscriptionListParams", json!({"type": "object"}));
    }

    fn text_or_object() -> Value {
        json!({"oneOf": [
            {"type": "string"},
            {"type": "object", "properties": {"id": {"type": "string"}}},
        ]})
    }

    #[test]
    #[should_panic(expected = "two unions tell Cat apart by different properties")]
    fn a_member_of_two_unions_with_different_tags_stops_the_generator() {
        let union = |tag: &str| {
            json!({
                "oneOf": [{"$ref": "#/components/schemas/Cat"}],
                "discriminator": {
                    "propertyName": tag,
                    "mapping": {"cat": "#/components/schemas/Cat"},
                },
            })
        };
        spec(json!({"Pet": union("type"), "Animal": union("kind"), "Cat": {"type": "object"}}));
    }

    #[test]
    fn a_filter_becomes_its_object_of_operators() {
        let mut spec = spec(json!({"KeyFilter": text_or_object()}));
        spec.hoist(BTreeSet::new());
        assert_eq!(spec.kind("KeyFilter"), Kind::Struct);
    }

    #[test]
    #[should_panic(expected = "unsupported union: EventSourceAlias")]
    fn a_response_with_a_text_or_an_object_stops_the_generator() {
        let mut spec = spec(json!({"Event": {
            "type": "object",
            "properties": {"source_alias": text_or_object()},
        }}));
        spec.hoist(BTreeSet::from(["Event".to_owned()]));
    }

    #[test]
    #[should_panic(expected = "this object was not hoisted")]
    fn an_object_without_a_name_stops_the_generator() {
        let mut spec = spec(json!({"Tokens": {
            "type": "object",
            "additionalProperties": {
                "type": "object",
                "properties": {"access_token": {"type": "string", "format": "password"}},
            },
        }}));
        spec.hoist(BTreeSet::new());
        spec.resolve(&json!({"$ref": "#/components/schemas/Tokens"}));
    }

    #[test]
    fn a_free_form_map_holds_any_json() {
        let spec = spec(json!({}));
        for schema in [
            json!({"type": "object"}),
            json!({"type": "object", "additionalProperties": {}}),
            json!({"type": "object", "additionalProperties": true}),
        ] {
            assert_eq!(
                spec.resolve(&schema).rust,
                "serde_json::Map<String, Value>",
                "{schema}"
            );
        }
    }

    #[test]
    fn a_nullable_item_or_map_value_is_an_option() {
        let spec = spec(json!({"Label": {"type": "string", "nullable": true}}));
        let label = json!({"$ref": "#/components/schemas/Label"});
        let cases = [
            (
                json!({"type": "array", "items": {"type": "string", "nullable": true}}),
                "Vec<Option<String>>",
            ),
            (
                json!({"type": "array", "items": label}),
                "Vec<Option<String>>",
            ),
            (
                json!({"type": "object", "additionalProperties": label}),
                "BTreeMap<String, Option<String>>",
            ),
            (
                json!({"type": "array", "items": {"type": "string"}}),
                "Vec<String>",
            ),
        ];
        for (schema, expected) in cases {
            assert_eq!(spec.resolve(&schema).rust, expected, "{schema}");
        }
    }

    #[test]
    fn an_object_is_the_page_parameter_only_with_its_types() {
        let object = |fields: &[(&str, &str)]| {
            let properties: Map<String, Value> = fields
                .iter()
                .map(|(name, ty)| (name.to_string(), json!({"type": ty})))
                .collect();
            json!({"type": "object", "properties": properties})
        };
        let cursor = [
            ("size", "integer"),
            ("after", "string"),
            ("before", "string"),
        ];
        assert_eq!(
            page_type(&object(&[("size", "integer"), ("number", "integer")])),
            Some("PageParams")
        );
        assert_eq!(page_type(&object(&cursor)), Some("CursorPageParams"));
        assert_eq!(
            page_type(&object(&[
                ("size", "integer"),
                ("after", "integer"),
                ("before", "string")
            ])),
            None
        );

        let mut spec = spec(json!({"Event": {
            "type": "object",
            "properties": {"receipt": object(&[("number", "integer"), ("size", "integer")])},
        }}));
        spec.hoist(BTreeSet::new());
        assert_eq!(spec.kind("EventReceipt"), Kind::Struct);
    }
}
