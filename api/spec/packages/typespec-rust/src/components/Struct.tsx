import { type Children, For, type Refkey } from '@alloy-js/core'
import * as rs from '@alloy-js/rust'
import { serde } from '../crates.js'
import type { Field } from '../fields.js'
import { snake } from '../names.js'

interface StructProps {
  name: string
  refkey: Refkey
  docs: string
  fields: Field[]
  /** The property and value that tell the struct apart from other members of its union. */
  tag?: { property: string; value: string }
  /** Whether a request can contain it, so that it gets a constructor and setters. */
  sent: boolean
}

export function Struct(props: StructProps) {
  const { tag, name, fields } = props
  const names = new Set(fields.map((field) => field.name))
  if (names.size < fields.length || names.has('new')) {
    throw new Error(`two members of ${name} get the same Rust name`)
  }
  const redacted = fields.some((field) => field.secret)
  // A response can get a required field at any time, and a type that has one loses its Default.
  const defaulted = props.sent && fields.every((field) => !field.required)
  return (
    <>
      <rs.StructDeclaration
        name={name}
        refkey={props.refkey}
        kind="struct"
        pub
        derives={[
          ...(redacted ? [] : ['Debug']),
          'Clone',
          'PartialEq',
          serde.Serialize,
          serde.Deserialize,
          ...(defaulted ? ['Default'] : []),
        ]}
        attributes={[
          'non_exhaustive',
          tag && {
            name: 'serde',
            args: [`tag = "${tag.property}"`, `rename = "${tag.value}"`],
          },
        ]}
        doc={props.docs}
      >
        <For each={fields} comma hardline enderPunctuation>
          {(field) => (
            <rs.Field
              name={field.name}
              type={field.type}
              pub
              doc={field.docs}
              attributes={
                field.serde.length > 0
                  ? [{ name: 'serde', args: field.serde }]
                  : []
              }
            />
          )}
        </For>
      </rs.StructDeclaration>
      {redacted && debug(name, fields)}
      {props.sent && (
        <>
          {'\n\n'}
          <Constructor {...props} />
        </>
      )}
    </>
  )
}

/** Writes a `Debug` that leaves credentials out. */
function debug(name: string, fields: Field[]): string {
  const entries = fields.map((field) => {
    const value = field.secret
      ? 'crate::support::Redacted'
      : `self.${field.name}`
    return `.field("${snake(field.wire)}", &${value})`
  })
  return `

impl std::fmt::Debug for ${name} {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("${name}")${entries.join('')}.finish()
    }
}`
}

function Constructor(props: StructProps) {
  const args = props.fields.filter(isArgument)
  const setters = props.fields.filter(
    (field) => field.settable && !isArgument(field),
  )
  return (
    <rs.ImplBlock type={props.refkey}>
      <rs.FunctionDeclaration
        name="new"
        pub
        doc={
          args.length > 0
            ? `Creates a new \`${props.name}\` from its required fields.`
            : `Creates a new \`${props.name}\` with no field set.`
        }
        attributes={['must_use']}
        parameters={args.map((field) => ({
          name: field.name,
          type: isMoved(field) ? field.type : into(field.type),
        }))}
        returnType="Self"
      >
        Self {'{'} {props.fields.map((field) => `${initial(field)}, `)} {'}'}
      </rs.FunctionDeclaration>
      <For each={setters} joiner="">
        {(field) => (
          <>
            {'\n\n'}
            <Setter field={field} />
          </>
        )}
      </For>
    </rs.ImplBlock>
  )
}

function into(type: Children): Children {
  return (
    <>
      impl Into{'<'}
      {type}
      {'>'}
    </>
  )
}

function isArgument(field: Field): boolean {
  return field.required && !field.preset
}

/** Whether `new` takes the field as it is. An `Into` would only be in the way of a `None`. */
function isMoved({ inner, optional }: Field): boolean {
  return inner.kind === 'copy' || inner.kind === 'json' || optional
}

function initial(field: Field): string {
  if (isArgument(field)) {
    return isMoved(field) ? field.name : `${field.name}: ${field.name}.into()`
  }
  return `${field.name}: ${field.preset?.rust ?? 'None'}`
}

function Setter({ field }: { field: Field }) {
  const { name, wire, preset } = field
  const { type, value } = setterArgument(field)
  const docs = preset
    ? `Sets \`${wire}\` in place of the default, \`${preset.shown}\`.`
    : field.clearable
      ? `Sets \`${wire}\`. \`None\` sends \`null\`.`
      : `Sets \`${wire}\`.`
  return (
    <rs.FunctionDeclaration
      name={name}
      pub
      doc={docs}
      attributes={['must_use']}
      receiver="mut self"
      parameters={[{ name, type }]}
      returnType="Self"
    >
      self.{name} = {preset ? value : `Some(${value})`};
      <hbr />
      self
    </rs.FunctionDeclaration>
  )
}

function setterArgument({ name, inner, clearable }: Field): {
  type: Children
  value: string
} {
  const type = clearable ? (
    <>
      Option{'<'}
      {inner.node}
      {'>'}
    </>
  ) : (
    inner.node
  )
  const moved = inner.kind === 'json' || (inner.kind === 'copy' && !clearable)
  return moved
    ? { type, value: name }
    : { type: into(type), value: `${name}.into()` }
}
