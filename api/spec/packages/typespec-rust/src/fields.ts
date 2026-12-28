import { type Children, code } from '@alloy-js/core'
import {
  nullableUnionElement,
  type SdkParameter,
} from '@openmeter/typespec-sdk-common'
import {
  getDeprecationDetails,
  getDoc,
  getEncode,
  getFormat,
  getSummary,
  isSecret,
  type ModelProperty,
  type Program,
  resolveEncodedName,
  serializeValueAsJson,
  type Type,
} from '@typespec/compiler'
import { isVisible, Visibility } from '@typespec/http'
import { isReadonlyProperty } from '@typespec/openapi'
import { docText, ident, snake } from './names.js'
import { writtenType } from './plan.js'
import { fixedValue, type RustType, type Types } from './types.js'

export interface Field {
  /** The Rust identifier, raw if it has to be. */
  name: string
  wire: string
  docs: string
  /** The type of a value, without the `Option` around it. */
  inner: RustType
  type: Children
  /** Whether an `Option` is around the value. */
  optional: boolean
  /** Whether null is different from absent, so that two of them are. */
  clearable: boolean
  serde: string[]
  /** Whether `new` takes it. */
  required: boolean
  /** What `new` gives a required field that has a default: the Rust expression and the JSON. */
  preset?: { rust: string; shown: string }
  settable: boolean
  secret: boolean
}

export interface FieldContext {
  types: Types
  owner: string
  sent: boolean
  received: boolean
  secrets: Secrets
}

/** The `secret-properties` option. */
export class Secrets {
  private readonly unused: Set<string>

  constructor(private readonly listed: readonly string[]) {
    this.unused = new Set(listed)
  }

  has(owner: string, wire: string): boolean {
    const found = [wire, `${owner}.${wire}`].filter((name) =>
      this.listed.includes(name),
    )
    found.forEach((name) => this.unused.delete(name))
    return found.length > 0
  }

  /** A renamed property would show its credential again, so an entry without one is an error. */
  checkUsed(): void {
    if (this.unused.size > 0) {
      throw new Error(
        `no property matches these secret-properties: ${[...this.unused].join(', ')}`,
      )
    }
  }
}

/** Counts that the API declares as `number` and `src/pagination.rs` holds as `u64`. */
const COUNTS = new Set([
  'PageMeta.number',
  'PageMeta.size',
  'PageMeta.total',
  'CursorMetaPage.size',
])

/** `query` is given for a query parameter, which has a name of its own and can have a hand-written type. */
export function field(
  context: FieldContext,
  property: ModelProperty,
  query?: SdkParameter,
): Field {
  const { types, owner, sent, received } = context
  const { program } = types
  const wire =
    query?.name ?? resolveEncodedName(program, property, 'application/json')
  const written = query && writtenType(query)
  const count = COUNTS.has(`${owner}.${wire}`)
  const inner = valueType(types, property, count ? 'u64' : written)
  const nullable = nullableUnionElement(property.type) !== undefined
  const readOnly = sent && isReadonlyProperty(program, property)
  const required = !property.optional
  const clearable = sent && nullable && !required && !readOnly
  const optional = readOnly || !required || nullable
  const fail = (reason: string) => new Error(`${owner}.${wire}: ${reason}`)

  if (
    sent &&
    received &&
    required &&
    !isVisible(program, property, Visibility.Read)
  ) {
    throw fail('a request needs it and a response never has it')
  }
  if (received && required && readOnly) {
    throw fail(
      'a response always has it and a request never does; give the request a model of its own',
    )
  }
  if (count && optional) {
    throw fail('only a required count has a reader')
  }
  if (
    sent &&
    inner.float &&
    (inner.kind === 'collection' || (nullable && !readOnly))
  ) {
    throw fail('nothing stops a NaN in a list or a nullable number')
  }

  const name = ident(snake(wire))
  const serde: string[] = []
  if (name.replace(/^r#/, '') !== wire) {
    serde.push(`rename = "${wire}"`)
  }
  if (readOnly) {
    // The server answers 400 to a read-only property, so it is read but never written.
    serde.push('skip_serializing')
  } else if (clearable) {
    serde.push('default', SKIP_NONE, support('deserialize', 'double_option'))
  } else if (!required) {
    serde.push(SKIP_NONE)
    if (sent && inner.float) {
      serde.push(support('serialize', 'finite_option'))
    }
  } else if (!nullable) {
    if (sent && inner.float) {
      serde.push(support('serialize', 'finite'))
    }
    if (count) {
      serde.push(support('deserialize', 'count'))
    }
    // The Go server writes a list or map that it never filled as null. A model that only a
    // request contains stays strict, so that null is not sent as an empty list.
    if (received && inner.kind === 'collection') {
      serde.push(support('deserialize', 'null_as_empty'))
    }
  }

  return {
    name,
    wire,
    docs: fieldDocs(types, property, wire),
    inner,
    type: clearable
      ? code`Option<Option<${inner.node}>>`
      : optional
        ? code`Option<${inner.node}>`
        : inner.node,
    optional,
    clearable,
    serde,
    required: required && !readOnly,
    preset:
      sent && !optional ? preset(program, property, inner, fail) : undefined,
    settable: !readOnly,
    secret:
      [property, property.type].some((type) => holdsSecret(program, type)) ||
      context.secrets.has(owner, wire),
  }
}

const SKIP_NONE = 'skip_serializing_if = "Option::is_none"'

function support(direction: 'serialize' | 'deserialize', name: string): string {
  return `${direction}_with = "crate::support::${name}"`
}

function valueType(
  types: Types,
  property: ModelProperty,
  written?: string,
): RustType {
  if (written === 'u64') {
    return { node: written, kind: 'copy', float: false }
  }
  if (written) {
    return {
      node: written,
      kind: written === 'String' ? 'text' : 'declared',
      float: false,
    }
  }
  const encoding = getEncode(types.program, property)?.encoding
  return encoding === 'ArrayEncoding.commaDelimited'
    ? { node: 'String', kind: 'text', float: false }
    : types.resolve(property)
}

/** Whether `type` is a credential, or a list or a map of them. */
function holdsSecret(program: Program, type: Type): boolean {
  if (type.kind === 'ModelProperty') {
    return isSecret(program, type) || getFormat(program, type) === 'password'
  }
  const element =
    nullableUnionElement(type) ??
    (type.kind === 'Model' ? type.indexer?.value : undefined)
  if (element) {
    return holdsSecret(program, element)
  }
  return (
    type.kind === 'Scalar' &&
    (isSecret(program, type) ||
      getFormat(program, type) === 'password' ||
      (type.baseScalar !== undefined && holdsSecret(program, type.baseScalar)))
  )
}

function preset(
  program: Program,
  property: ModelProperty,
  inner: RustType,
  fail: (reason: string) => Error,
): Field['preset'] {
  const value =
    fixedValue(property) ??
    (property.defaultValue &&
      serializeValueAsJson(program, property.defaultValue, property.type))
  if (value === undefined) {
    return undefined
  }
  const shown = JSON.stringify(value)
  if (typeof value === 'string' && inner.kind === 'text') {
    return { rust: `${shown}.into()`, shown }
  }
  if (inner.kind === 'copy' && !inner.float) {
    return { rust: shown, shown }
  }
  throw fail(`there is no Rust value for the default ${shown}`)
}

export function described(program: Program, type: Type): string | undefined {
  return [ownDoc(program, type), getSummary(program, type)].find((text) =>
    text?.trim(),
  )
}

/** The text of `type`, unless it is a type of the language: "A sequence of textual characters." */
function ownDoc(program: Program, type: Type): string | undefined {
  return type.kind === 'Scalar' && program.checker.isStdType(type)
    ? undefined
    : getDoc(program, type)
}

const DEPRECATED = 'Deprecated in the API.'

export function typeDocs(types: Types, type: Type): string {
  const { program } = types
  const shape = types.shape(type)
  const holder = types.holders.get(type)
  const text =
    described(program, type) ??
    (shape.kind === 'struct' ? described(program, shape.model) : undefined) ??
    (holder && described(program, holder)) ??
    'The API description says nothing about this type.'
  const deprecated =
    type.kind !== 'ModelProperty' && getDeprecationDetails(program, type)
  return [docText(text), ...(deprecated ? [DEPRECATED] : [])].join('\n\n')
}

function fieldDocs(
  types: Types,
  property: ModelProperty,
  wire: string,
): string {
  const { program } = types
  const type = nullableUnionElement(property.type) ?? property.type
  // A type that is written inline has no page of its own, so its description goes on the field,
  // ahead of a title that only repeats the name.
  const inline =
    types.shape(type).kind === 'inline' ? ownDoc(program, type) : undefined
  const text =
    getDoc(program, property) ||
    inline ||
    getSummary(program, property) ||
    undescribed(types, type, wire) ||
    described(program, type) ||
    'The API description says nothing about this field.'
  const deprecated = getDeprecationDetails(program, property)
  return [docText(text), ...(deprecated ? [DEPRECATED] : [])].join('\n\n')
}

/** Describes a property the API definition says nothing about, where its place tells what it is. */
function undescribed(
  types: Types,
  type: Type,
  wire: string,
): string | undefined {
  if (wire === 'data' && type.kind === 'Model' && type.indexer) {
    return 'The items on this page.'
  }
  return types.has(type) && types.name(type).includes('FieldFilter')
    ? `Filters the list by \`${wire}\`.`
    : undefined
}
