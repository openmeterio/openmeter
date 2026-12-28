import { type Children, For, type Refkey } from '@alloy-js/core'
import * as rs from '@alloy-js/rust'
import { serde } from '../crates.js'

interface UntaggedProps {
  name: string
  refkey: Refkey
  docs: string
  members: Member[]
  /** Given when the union is an object or a reference to that object. */
  reference?: WholeOrReference
}

export interface Member {
  variant: string
  docs: string
  type: Children
  /** An object sits behind a `Box`, so the union stays small whatever its members hold. */
  boxed: boolean
}

export interface WholeOrReference {
  whole: string
  reference: string
  /** The wire names of the fields that the whole object requires and the reference lacks. */
  onlyWhole: string[]
}

/** An enum that tries its members in order. */
export function Untagged(props: UntaggedProps) {
  const names = new Set(props.members.map(({ variant }) => variant))
  if (names.add('Unrecognized').size <= props.members.length) {
    throw new Error(`two variants of ${props.name} share a name`)
  }
  return (
    <>
      <rs.EnumDeclaration
        name={props.name}
        refkey={props.refkey}
        pub
        derives={[
          'Debug',
          'Clone',
          'PartialEq',
          serde.Serialize,
          ...(props.reference ? [] : [serde.Deserialize]),
        ]}
        attributes={[{ name: 'serde', args: ['untagged'] }, 'non_exhaustive']}
        doc={props.docs}
      >
        <For each={props.members} hardline>
          {({ variant, docs, type, boxed }) => (
            <>
              <rs.EnumVariant
                name={variant}
                doc={docs}
                tuple={[
                  boxed ? (
                    <>
                      Box{'<'}
                      {type}
                      {'>'}
                    </>
                  ) : (
                    type
                  ),
                ]}
              />
              ,
            </>
          )}
        </For>
        <hbr />
        <rs.EnumVariant
          name="Unrecognized"
          doc="A value this version of the SDK does not know."
          tuple={['UnrecognizedVariant']}
        />
        ,
      </rs.EnumDeclaration>
      {props.reference && deserialize(props.name, props.reference)}
      <For each={props.members} joiner="">
        {({ variant, type, boxed }) => (
          <>
            {'\n\n'}
            impl From{'<'}
            {type}
            {'>'} for {props.name} {'{'}
            <hbr />
            fn from(value: {type}) {'->'} Self {'{'} Self::{variant}(
            {boxed ? 'Box::new(value)' : 'value'}) {'}'}
            <hbr />
            {'}'}
          </>
        )}
      </For>
    </>
  )
}

/**
 * serde's own untagged reading takes the first member that fits. A reference fits every object
 * that has its few fields, so an object the SDK failed to read would come back as a reference,
 * without an error and without its other fields. The fields that only the whole object requires
 * decide instead.
 */
function deserialize(name: string, union: WholeOrReference): string {
  const fields = union.onlyWhole.map((field) => `"${field}"`).join(', ')
  return `

impl<'de> serde::Deserialize<'de> for ${name} {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let value = <serde_json::Value as serde::Deserialize>::deserialize(deserializer)?;
        // serde would read an array as the fields of a struct in order.
        if !value.is_object() {
            return Ok(Self::Unrecognized(UnrecognizedVariant::new(value)));
        }
        // Only the whole object has all of these fields, so failing to read it is an error.
        if [${fields}].iter().all(|field| value.get(field).is_some()) {
            return serde_json::from_value(value)
                .map(Self::${union.whole})
                .map_err(serde::de::Error::custom);
        }
        Ok(match serde_json::from_value(value.clone()) {
            Ok(reference) => Self::${union.reference}(reference),
            Err(_) => Self::Unrecognized(UnrecognizedVariant::new(value)),
        })
    }
}`
}
