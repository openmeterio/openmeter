//! Helpers the generated models are built from.

use std::fmt;

use serde::{Deserialize, Deserializer, Serialize, Serializer};
use serde_json::Value;

/// Declares an enum of string values that also accepts values it does not list,
/// because the API can add values at any time.
macro_rules! string_enum {
    (
        $(#[$meta:meta])*
        $name:ident {
            $($(#[$variant_meta:meta])* $variant:ident = $value:literal,)+
        }
    ) => {
        $(#[$meta])*
        #[derive(Debug, Clone, PartialEq, Eq, Hash)]
        #[non_exhaustive]
        pub enum $name {
            $($(#[$variant_meta])* $variant,)+
            /// A value this version of the SDK does not know. [`as_str`](Self::as_str) returns it.
            Unrecognized($crate::UnrecognizedValue),
        }

        impl $name {
            /// The value as the API spells it.
            #[must_use]
            pub fn as_str(&self) -> &str {
                match self {
                    $(Self::$variant => $value,)+
                    Self::Unrecognized(value) => &value.0,
                }
            }
        }

        impl From<&str> for $name {
            fn from(value: &str) -> Self {
                match value {
                    $($value => Self::$variant,)+
                    other => Self::Unrecognized($crate::UnrecognizedValue(other.to_owned())),
                }
            }
        }

        impl std::fmt::Display for $name {
            fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                f.write_str(self.as_str())
            }
        }

        impl serde::Serialize for $name {
            fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
                serializer.serialize_str(self.as_str())
            }
        }

        impl<'de> serde::Deserialize<'de> for $name {
            fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
                let value = <std::borrow::Cow<'de, str> as serde::Deserialize>::deserialize(deserializer)?;
                Ok(Self::from(&*value))
            }
        }
    };
}

/// Declares a union whose variants are told apart by the string field `$tag`.
///
/// A tag the SDK does not know becomes the `Unrecognized` variant instead of an
/// error, because the API can add variants at any time. Each variant sits behind a
/// `Box`, so the union stays small whatever its variants hold.
macro_rules! tagged_union {
    (
        $(#[$meta:meta])*
        $name:ident by $tag:literal {
            $($(#[$variant_meta:meta])* $variant:ident($type:ty) = $value:literal,)+
        }
    ) => {
        $(#[$meta])*
        #[derive(Debug, Clone, PartialEq)]
        #[non_exhaustive]
        pub enum $name {
            $($(#[$variant_meta])* $variant(Box<$type>),)+
            /// A variant this version of the SDK does not know, kept with every field it came with.
            Unrecognized($crate::UnrecognizedVariant),
        }

        $(
            impl From<$type> for $name {
                fn from(value: $type) -> Self {
                    Self::$variant(Box::new(value))
                }
            }
        )+

        impl serde::Serialize for $name {
            fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
                match self {
                    $(Self::$variant(value) => value.serialize(serializer),)+
                    Self::Unrecognized(value) => value.serialize(serializer),
                }
            }
        }

        impl<'de> serde::Deserialize<'de> for $name {
            fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
                use serde::de::Error;

                let value = <serde_json::Value as serde::Deserialize>::deserialize(deserializer)?;
                // No tag at all is a malformed object, so it is refused instead of kept as unknown.
                let tag = value
                    .get($tag)
                    .and_then(serde_json::Value::as_str)
                    .ok_or_else(|| D::Error::missing_field($tag))?;
                match tag {
                    $($value => serde_json::from_value(value).map(Self::$variant).map_err(D::Error::custom),)+
                    _ => Ok(Self::Unrecognized($crate::UnrecognizedVariant::new(value))),
                }
            }
        }
    };
}

pub(crate) use {string_enum, tagged_union};

/// An enum value that this version of the SDK does not know.
///
/// The text is only available from `as_str` of the enum. A later version can list the
/// value, which then no longer arrives as `Unrecognized`. A match on the text works with
/// both versions:
///
/// ```
/// use openmeter_sdk::models::MeterAggregation;
///
/// # let aggregation = MeterAggregation::from("median");
/// let label = match &aggregation {
///     MeterAggregation::Sum => "total",
///     other if other.as_str() == "median" => "middle",
///     other => other.as_str(),
/// };
/// # assert_eq!(label, "middle");
/// ```
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub struct UnrecognizedValue(pub(crate) String);

/// A member of a union that this version of the SDK does not know.
///
/// The API can add variants at any time, for example a new app type. Such an
/// object is kept with every field it came with, so a list that contains one
/// still decodes and the object can be sent back unchanged.
#[derive(Clone, PartialEq, Deserialize)]
pub struct UnrecognizedVariant(Value);

impl UnrecognizedVariant {
    pub(crate) fn new(value: Value) -> Self {
        Self(value)
    }

    /// The object as the API sent it.
    #[must_use]
    pub fn as_value(&self) -> &Value {
        &self.0
    }

    /// Takes the object as the API sent it.
    #[must_use]
    pub fn into_value(self) -> Value {
        self.0
    }
}

// Any field of an object the SDK does not know may be a credential, so only names are printed.
impl fmt::Debug for UnrecognizedVariant {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let fields: Vec<&String> = self
            .0
            .as_object()
            .into_iter()
            .flat_map(|fields| fields.keys())
            .collect();
        f.debug_struct("UnrecognizedVariant")
            .field("fields", &fields)
            .finish()
    }
}

impl Serialize for UnrecognizedVariant {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        self.0.serialize(serializer)
    }
}

/// A request body that is either one value or a list of values.
#[derive(Debug, Clone, PartialEq, Serialize)]
#[serde(untagged)]
pub enum OneOrMany<T> {
    /// A single value, sent as an object.
    One(T),
    /// Several values, sent as an array.
    Many(Vec<T>),
}

impl<T> From<T> for OneOrMany<T> {
    fn from(value: T) -> Self {
        Self::One(value)
    }
}

impl<T> From<Vec<T>> for OneOrMany<T> {
    fn from(values: Vec<T>) -> Self {
        Self::Many(values)
    }
}

/// Stands in for a credential in `Debug` output.
pub(crate) struct Redacted;

impl fmt::Debug for Redacted {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("[redacted]")
    }
}

/// Deserializes a field that tells "absent" from "null": `Some(None)` is an explicit null.
pub(crate) fn double_option<'de, T, D>(deserializer: D) -> Result<Option<Option<T>>, D::Error>
where
    T: Deserialize<'de>,
    D: Deserializer<'de>,
{
    Option::<T>::deserialize(deserializer).map(Some)
}

/// Deserializes a required list or map, which the server writes as `null` when it has no entries.
pub(crate) fn null_as_empty<'de, T, D>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Option::<T>::deserialize(deserializer).map(Option::unwrap_or_default)
}

/// Deserializes a count that the API description types as `number`, where `10.0` is as valid as `10`.
pub(crate) fn count<'de, D: Deserializer<'de>>(deserializer: D) -> Result<u64, D::Error> {
    let number = serde_json::Number::deserialize(deserializer)?;
    // From 2^53 on, a float no longer holds every whole number.
    let whole = |float: &f64| float.fract() == 0.0 && (0.0..9007199254740992.0).contains(float);
    number
        .as_u64()
        .or_else(|| number.as_f64().filter(whole).map(|float| float as u64))
        .ok_or_else(|| serde::de::Error::custom("invalid value, expected a count"))
}

const NOT_FINITE: &str = "NaN and infinity cannot be sent: JSON has no way to write them";

/// Serializes a number, refusing NaN and infinity, which serde_json would write as `null`.
pub(crate) fn finite<S: Serializer>(value: &f64, serializer: S) -> Result<S::Ok, S::Error> {
    if value.is_finite() {
        serializer.serialize_f64(*value)
    } else {
        Err(serde::ser::Error::custom(NOT_FINITE))
    }
}

/// [`finite`] for an optional number.
pub(crate) fn finite_option<S: Serializer>(
    value: &Option<f64>,
    serializer: S,
) -> Result<S::Ok, S::Error> {
    match value {
        Some(value) => finite(value, serializer),
        None => serializer.serialize_none(),
    }
}
