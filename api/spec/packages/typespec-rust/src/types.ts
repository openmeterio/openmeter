import { type Children, code, type Refkey, refkey } from '@alloy-js/core'
import { std } from '@alloy-js/rust/builtins/std'
import {
  declaredTypeName,
  nullableUnionElement,
  oneOrManyElement,
} from '@openmeter/typespec-sdk-common'
import {
  type DiscriminatedUnion,
  getDiscriminatedUnion,
  getDiscriminator,
  getEncode,
  getTypeName,
  type Model,
  type ModelProperty,
  type Program,
  type Scalar,
  type Type,
  type Union,
} from '@typespec/compiler'
import { $ } from '@typespec/compiler/typekit'
import { chrono, serdeJson } from './crates.js'

/** What a TypeSpec type becomes in Rust. */
export type Shape =
  | { kind: 'struct'; model: Model }
  | { kind: 'enum'; values: string[] }
  | { kind: 'tagged'; union: DiscriminatedUnion }
  /** A union whose members are told apart by their shape. */
  | { kind: 'untagged'; members: Type[] }
  /** No type of its own: it is written where it is used, such as `String`. */
  | { kind: 'inline' }

export interface RustType {
  node: Children
  /**
   * `copy` and `json` are passed by value in constructors and setters, and the others through
   * `Into`. `Into<Value>` would take an f64 and turn NaN into null before the SDK sees it.
   */
  kind: 'copy' | 'json' | 'text' | 'time' | 'collection' | 'declared'
  /** Whether it holds an f64, which can be a NaN that JSON cannot write. */
  float: boolean
}

const STRING: RustType = { node: 'String', kind: 'text', float: false }
const INTEGERS: Record<string, string> = {
  integer: 'i64',
  safeint: 'i64',
  int64: 'i64',
  int32: 'i32',
  int16: 'i16',
  int8: 'i8',
  uint64: 'u64',
  uint32: 'u32',
  uint16: 'u16',
  uint8: 'u8',
}
/** The names the generated code takes from outside the API, which no type of it can have. */
const RESERVED =
  'BTreeMap Box CursorPageParams DateTime Error Into Option PageParams Result Self String UnrecognizedVariant Utc Value Vec'
const DEFAULT_ENCODINGS = new Set(['rfc3339', 'ISO8601'])
const FLOATS = new Set(['numeric', 'float', 'float64', 'float32', 'decimal'])

export class Types {
  private readonly names = new Map<Type, string>()
  /** The property that an anonymous type is the type of. */
  readonly holders = new Map<Type, ModelProperty>()
  private readonly taken = new Map<string, Type | string>(
    RESERVED.split(' ').map((name) => [name, 'a type the SDK needs']),
  )

  constructor(
    readonly program: Program,
    private readonly prefixes: readonly string[],
  ) {}

  /** The name of the type in the API definition. */
  declaredName(type: Type): string | undefined {
    return type.kind === 'ModelProperty'
      ? undefined
      : declaredTypeName(this.program, type)
  }

  name(type: Type): string {
    const name = this.names.get(type)
    if (!name) {
      throw new Error(
        `an anonymous ${type.kind} is used where Rust needs a named type`,
      )
    }
    return name
  }

  has(type: Type): boolean {
    return this.names.has(type)
  }

  setName(type: Type, name: string): void {
    this.claim(name, type)
    this.names.set(type, name)
  }

  /** Reserves a type name. The same holder can ask twice. */
  claim(name: string, holder: Type | string): void {
    const other = this.taken.get(name) ?? holder
    if (other !== holder) {
      const [first, second] = [other, holder].map((one) =>
        typeof one === 'string' ? one : getTypeName(one),
      )
      throw new Error(
        `two different types get the Rust name ${name}: ${first} and ${second}; add a @friendlyName to one of them`,
      )
    }
    this.taken.set(name, holder)
  }

  refkey(type: Type): Refkey {
    return refkey('typespec-rust', this.name(type))
  }

  /** Drops the configured prefixes where the result stays unambiguous. */
  resolveNames(types: Iterable<Type>): void {
    const targets = new Map<string, string>()
    const declared = [...types].filter((type) => this.declaredName(type))
    for (const type of declared) {
      const name = this.declaredName(type)!
      targets.set(name, this.stripPrefix(name))
    }
    const wanted = [...targets.values()]
    for (const type of declared) {
      const name = this.declaredName(type)!
      const target = targets.get(name)!
      const ambiguous =
        target !== name &&
        (targets.has(target) ||
          wanted.filter((other) => other === target).length > 1)
      this.setName(type, ambiguous ? name : target)
    }
  }

  private stripPrefix(name: string): string {
    const prefix = this.prefixes.find(
      (candidate) =>
        name.startsWith(candidate) &&
        /^[A-Z]/.test(name.slice(candidate.length)),
    )
    return prefix ? name.slice(prefix.length) : name
  }

  /** The type inside `T | null`, and inside the `T | T[]` of a request body. */
  wrapped(type: Type): Type | undefined {
    return nullableUnionElement(type) ?? oneOrManyElement(this.program, type)
  }

  shape(type: Type): Shape {
    switch (type.kind) {
      case 'Enum':
        return {
          kind: 'enum',
          values: [...type.members.values()].map((member) =>
            text(member.value ?? member.name),
          ),
        }
      case 'ModelProperty':
        return { kind: 'enum', values: [constantOf(type)!] }
      case 'Union':
        return this.unionShape(type)
      case 'Model':
        if (this.isCollection(type)) {
          return { kind: 'inline' }
        }
        this.checkClosed(type)
        return { kind: 'struct', model: type }
      default:
        return { kind: 'inline' }
    }
  }

  /** A struct ignores fields it does not list, so a model that allows more would lose them. */
  private checkClosed(model: Model): void {
    for (let at: Model | undefined = model; at; at = at.baseModel) {
      if (at.indexer) {
        throw new Error(`${model.name} has properties besides those it lists`)
      }
    }
    if (
      getDiscriminator(this.program, model) &&
      model.derivedModels.length > 0
    ) {
      throw new Error(
        `${model.name} stands for the models that extend it; make it a @discriminated union`,
      )
    }
  }

  private isCollection(model: Model): boolean {
    const { array, record } = $(this.program)
    return array.is(model) || (record.is(model) && model.properties.size === 0)
  }

  private unionShape(union: Union): Shape {
    if (this.wrapped(union)) {
      return { kind: 'inline' }
    }
    const [discriminated] = getDiscriminatedUnion(this.program, union)
    if (discriminated) {
      if (discriminated.options.envelope !== 'none') {
        throw new Error(
          `${union.name} wraps its members in an envelope, which tagged_union does not read`,
        )
      }
      if (discriminated.defaultVariant) {
        throw new Error(`${union.name} has a member without a tag value`)
      }
      return { kind: 'tagged', union: discriminated }
    }
    const members = unionMembers(union)
    const literals = members.filter((member) => member.kind === 'String')
    if (literals.length === members.length) {
      return { kind: 'enum', values: literals.map((literal) => literal.value) }
    }
    const operators = this.filterOperators(members)
    if (operators) {
      return { kind: 'struct', model: operators }
    }
    return this.textMember(union)
      ? { kind: 'inline' }
      : { kind: 'untagged', members }
  }

  /** A filter is a bare value or an object of operators, and the object can say everything. */
  private filterOperators(members: Type[]): Model | undefined {
    const objects = members.filter(
      (member): member is Model =>
        member.kind === 'Model' && this.declaredName(member) === undefined,
    )
    const others = members.filter((member) => member.kind === 'Scalar')
    return objects.length === 1 && others.length === members.length - 1
      ? objects[0]
      : undefined
  }

  /**
   * The member that can hold every value of a union of strings: its one enum, because an enum
   * keeps strings it does not know, or else any of the plain strings.
   */
  private textMember(union: Union): Type | undefined {
    const members = unionMembers(union)
    const enums = members.filter((member) => this.shape(member).kind === 'enum')
    const plain = members.filter(
      (member) => member.kind === 'Scalar' && scalar(member) === STRING,
    )
    return enums.length <= 1 && enums.length + plain.length === members.length
      ? (enums[0] ?? plain[0])
      : undefined
  }

  /** The Rust type of a value of `type`, without the `Option` a nullable one needs. */
  resolve(type: Type): RustType {
    this.checkEncoding(type)
    if (type.kind === 'ModelProperty' && constantOf(type) === undefined) {
      return this.resolve(type.type)
    }
    const element = nullableUnionElement(type)
    if (element) {
      return this.resolve(element)
    }
    const { kind } = this.shape(type)
    if (kind !== 'inline') {
      return {
        node: this.refkey(type),
        kind: kind === 'enum' ? 'text' : 'declared',
        float: false,
      }
    }
    switch (type.kind) {
      case 'Boolean':
        return { node: 'bool', kind: 'copy', float: false }
      case 'Scalar':
        return scalar(type)
      case 'Intrinsic':
        return { node: serdeJson.Value, kind: 'json', float: false }
      case 'Model':
        return this.collection(type)
      case 'Union': {
        const member = this.textMember(type)
        if (member) {
          return this.resolve(member)
        }
      }
    }
    throw new Error(`there is no Rust type for a ${type.kind} value`)
  }

  /** The types below are the default encodings, and a list with another one is not resolved here. */
  private checkEncoding(type: Type): void {
    let at: Type | undefined = type
    while (at?.kind === 'ModelProperty' || at?.kind === 'Scalar') {
      const encode = getEncode(this.program, at)
      if (encode && !DEFAULT_ENCODINGS.has(encode.encoding ?? '')) {
        const encoding =
          encode.encoding ?? `a value written as ${getTypeName(encode.type)}`
        throw new Error(`${at.name}: there is no Rust type for ${encoding}`)
      }
      at = at.kind === 'Scalar' ? at.baseScalar : undefined
    }
  }

  private collection(model: Model): RustType {
    const element = model.indexer!.value
    const isList = $(this.program).array.is(model)
    if (!isList && element.kind === 'Intrinsic' && element.name === 'unknown') {
      const node = code`serde_json::Map<String, ${serdeJson.Value}>`
      return { node, kind: 'collection', float: false }
    }
    const inner = this.resolve(element)
    const value = nullableUnionElement(element)
      ? code`Option<${inner.node}>`
      : inner.node
    const node = isList
      ? code`Vec<${value}>`
      : code`${std.collections.BTreeMap}<String, ${value}>`
    return { node, kind: 'collection', float: inner.float }
  }
}

function scalar(type: Scalar): RustType {
  for (let at: Scalar | undefined = type; at; at = at.baseScalar) {
    const integer = INTEGERS[at.name]
    if (integer) {
      return { node: integer, kind: 'copy', float: false }
    }
    if (FLOATS.has(at.name)) {
      return { node: 'f64', kind: 'copy', float: true }
    }
    switch (at.name) {
      case 'boolean':
        return { node: 'bool', kind: 'copy', float: false }
      case 'utcDateTime':
      case 'offsetDateTime':
        return {
          node: code`${chrono.DateTime}<${chrono.Utc}>`,
          kind: 'time',
          float: false,
        }
      case 'string':
      case 'url':
      case 'plainDate':
      case 'plainTime':
      case 'duration':
        return STRING
    }
  }
  throw new Error(`there is no Rust type for the scalar ${type.name}`)
}

export function unionMembers(union: Union): Type[] {
  return [...union.variants.values()].map((variant) => variant.type)
}

function text(value: string | number): string {
  if (typeof value === 'number') {
    throw new Error(`the enum value ${value} is a number, not a string`)
  }
  return value
}

/** The value of a property that can hold only one. Such a property gets an enum of its own. */
export function constantOf(property: ModelProperty): string | undefined {
  const type = nullableUnionElement(property.type) ?? property.type
  switch (type.kind) {
    case 'String':
      return type.value
    case 'EnumMember':
      return text(type.value ?? type.name)
    default:
      return undefined
  }
}

/** The value a property always has: it can hold only one, and it cannot be left out. */
export function fixedValue(property: ModelProperty): string | undefined {
  return property.optional || nullableUnionElement(property.type)
    ? undefined
    : constantOf(property)
}
