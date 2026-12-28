import * as py from '@alloy-js/python'
import { isKeyword, PRIMITIVES } from './naming.js'
import type { Json } from './openapi.js'
import { Lines, Preamble } from './source.js'
import { REF, refName } from './spec.js'

const TYPE_IMPORTS = [
  'from datetime import date',
  'from typing import Annotated, Any, Literal',
  '',
  'from pydantic import AwareDatetime, Discriminator, Field, Tag',
  'from typing_extensions import TypeAliasType',
  '',
  'from openmeter_v3._base import UNKNOWN_VARIANT, Model, UnknownVariant, variant_tag',
]
const IMPORTS = ['from __future__ import annotations', '', ...TYPE_IMPORTS]
const IMPORTED = new Set(
  TYPE_IMPORTS.flatMap((line) => line.split(' import ')[1]?.split(', ') ?? []),
)
// A field with one of these names would hide the type from the annotations of its class.
const TYPE_NAMES = new Set([
  ...IMPORTED,
  ...Object.values(PRIMITIVES),
  'list',
  'dict',
])

// pydantic warns about a field that shadows one of these attributes of BaseModel.
const BASE_MODEL_ATTRIBUTES = new Set(
  'construct copy dict from_orm json model_computed_fields model_config model_construct model_copy model_dump model_dump_json model_extra model_fields model_fields_set model_json_schema model_parametrized_name model_post_init model_rebuild model_validate model_validate_json model_validate_strings parse_file parse_obj parse_raw schema schema_json update_forward_refs validate'.split(
    ' ',
  ),
)

export function pythonLiteral(value: unknown): string {
  if (value === null) {
    return 'None'
  }
  if (typeof value === 'boolean') {
    return value ? 'True' : 'False'
  }
  if (Array.isArray(value)) {
    return `[${value.map(pythonLiteral).join(', ')}]`
  }
  if (typeof value === 'object') {
    return `{${Object.entries(value)
      .map(([key, item]) => `${JSON.stringify(key)}: ${pythonLiteral(item)}`)
      .join(', ')}}`
  }
  return JSON.stringify(value)
}

/** The Python name of a property; the wire name becomes its alias when they differ. */
export function fieldName(wireName: string): string {
  let name = wireName.replace(/\W/g, '_')
  if (/^[0-9]/.test(name)) {
    name = `field_${name}`
  }
  // pydantic treats a name with a leading underscore as a private attribute.
  if (name.startsWith('_')) {
    name = `field${name}`
  }
  return isKeyword(name) ||
    BASE_MODEL_ATTRIBUTES.has(name) ||
    TYPE_NAMES.has(name)
    ? `${name}_`
    : name
}

type Schemas = Record<string, Json>

function unsupported(schema: Json): Error {
  return new Error(
    `typespec-python: no Python type for schema ${JSON.stringify(schema)}`,
  )
}

function typeOf(schemas: Schemas, schema: Json): string {
  const type = nonNullTypeOf(schemas, schema)
  return isNullable(schemas, schema) ? `${type} | None` : type
}

/** A class cannot take None itself, so a reference to a nullable class does. */
function isNullable(schemas: Schemas, schema: Json): boolean {
  const target = schemas[refName(schema)]
  return Boolean(schema.nullable || (target?.nullable && isClass(target)))
}

function nonNullTypeOf(schemas: Schemas, schema: Json): string {
  if ('$ref' in schema) {
    return refName(schema)
  }
  if (schema.discriminator) {
    return taggedUnion(schemas, schema)
  }
  if (schema.allOf) {
    if (schema.allOf.length !== 1) {
      throw unsupported(schema)
    }
    return typeOf(schemas, schema.allOf[0])
  }
  const members: Json[] | undefined = schema.anyOf ?? schema.oneOf
  if (members) {
    return members.map((member) => typeOf(schemas, member)).join(' | ')
  }
  if (schema.enum) {
    return `Literal[${schema.enum.map(pythonLiteral).join(', ')}]`
  }
  switch (schema.type) {
    case undefined:
      return 'Any'
    case 'string':
      if (schema.format === 'date-time') {
        return 'AwareDatetime'
      }
      return schema.format === 'date' ? 'date' : 'str'
    case 'array':
      return `list[${typeOf(schemas, schema.items ?? {})}]`
    case 'object':
      if (schema.properties) {
        throw unsupported(schema)
      }
      // `additionalProperties: true` takes any value, like the empty schema.
      return `dict[str, ${typeOf(schemas, typeof schema.additionalProperties === 'object' ? schema.additionalProperties : {})}]`
  }
  if (schema.type in PRIMITIVES) {
    return PRIMITIVES[schema.type]!
  }
  throw unsupported(schema)
}

/** A union that also takes a variant this SDK does not know: the API can add one at any time. */
function taggedUnion(schemas: Schemas, schema: Json): string {
  if (!Array.isArray(schema.oneOf)) {
    throw unsupported(schema)
  }
  const property: string = schema.discriminator.propertyName
  const tagged = (schema.oneOf as Json[]).flatMap((member) => {
    const variant = refName(member)
    const tags: unknown[] | undefined =
      schemas[variant]?.properties?.[property]?.enum
    if (!tags) {
      throw new Error(
        `typespec-python: ${variant} does not declare the discriminator ${property}`,
      )
    }
    return tags.map((tag) => ({ variant, tag: pythonLiteral(tag) }))
  })
  const variants = [
    ...tagged.map(({ variant, tag }) => `Annotated[${variant}, Tag(${tag})]`),
    'Annotated[UnknownVariant, Tag(UNKNOWN_VARIANT)]',
  ]
  const known = [pythonLiteral(property), ...tagged.map(({ tag }) => tag)]
  return `Annotated[${variants.join(' | ')}, Discriminator(variant_tag(${known.join(', ')}))]`
}

function references(node: unknown, found = new Set<string>()): Set<string> {
  if (Array.isArray(node)) {
    for (const item of node) {
      references(item, found)
    }
  } else if (typeof node === 'object' && node !== null) {
    for (const [key, value] of Object.entries(node)) {
      if (key === '$ref') {
        found.add(value.slice(REF.length))
      } else {
        references(value, found)
      }
    }
  }
  return found
}

function isClass(schema: Json): boolean {
  return (
    !schema.discriminator &&
    ('allOf' in schema ||
      (schema.type === 'object' &&
        ('properties' in schema || !schema.additionalProperties)))
  )
}

function basesOf(schema: Json): string[] {
  return (schema.allOf ?? [])
    .filter((member: Json) => '$ref' in member)
    .map(refName)
}

/** The object schemas that declare the fields of a class itself. */
function ownMembers(schema: Json): Json[] {
  // TypeSpec writes the properties of a model that extends another next to `allOf`.
  const members: Json[] = schema.allOf
    ? [...schema.allOf, ...(schema.properties ? [schema] : [])]
    : [schema]
  return members.filter((member) => !('$ref' in member))
}

/** The object schemas a class inherits fields from, each base after its own bases. */
function inheritedMembers(schemas: Schemas, schema: Json): Json[] {
  return basesOf(schema).flatMap((base) => [
    ...inheritedMembers(schemas, schemas[base]!),
    ...ownMembers(schemas[base]!),
  ])
}

/**
 * Order the schemas so that each follows the schemas it names, keeping the
 * order of the document where it is free. The second list holds the classes
 * that name themselves, or a class of a reference cycle, in a field: pydantic
 * resolves those names in `model_rebuild()` once every class exists.
 */
export function orderSchemas(schemas: Schemas): {
  order: string[]
  rebuild: string[]
} {
  const needs = new Map(
    Object.entries(schemas).map(([name, schema]) => [name, references(schema)]),
  )
  const rebuild = new Set(
    Object.keys(schemas).filter(
      (name) => isClass(schemas[name]!) && needs.get(name)!.delete(name),
    ),
  )
  const placed = new Set<string>()
  const isPlaced = (name: string) => placed.has(name)
  let waiting = Object.keys(schemas)
  while (waiting.length > 0) {
    let blocked: string[] = []
    for (const name of waiting) {
      if ([...needs.get(name)!].every(isPlaced)) {
        placed.add(name)
      } else {
        blocked.push(name)
      }
    }
    if (blocked.length === waiting.length) {
      // Only reference cycles are left. A class needs its bases, and its fields can name a later class.
      const cyclic = blocked.filter(
        (name) =>
          isClass(schemas[name]!) && basesOf(schemas[name]!).every(isPlaced),
      )
      if (cyclic.length === 0) {
        throw new Error(
          `typespec-python: cannot order the schemas of a reference cycle: ${blocked.join(', ')}`,
        )
      }
      for (const name of cyclic) {
        placed.add(name)
        rebuild.add(name)
      }
      blocked = blocked.filter((name) => !isPlaced(name))
    }
    waiting = blocked
  }
  const order = [...placed]
  return { order, rebuild: order.filter((name) => rebuild.has(name)) }
}

interface Field {
  name: string
  type: string
  /** Python source of the default; a field without one is required. */
  initializer?: string
  description?: string
}

function fieldOf(
  schemas: Schemas,
  wireName: string,
  schema: Json,
  required: boolean,
): Field {
  const name = fieldName(wireName)
  let type = typeOf(schemas, schema)
  if (!required && !isNullable(schemas, schema)) {
    type += ' | None'
  }
  const args: string[] = []
  if (name !== wireName) {
    args.push(`alias=${pythonLiteral(wireName)}`)
  }
  if (schema.deprecated) {
    args.push('deprecated=True')
  }
  if (schema.json_schema_extra) {
    args.push(`json_schema_extra=${pythonLiteral(schema.json_schema_extra)}`)
  }
  if (schema.repr === false) {
    args.push('repr=False')
  }
  if (args.length > 0) {
    type = `Annotated[${type}, Field(${args.join(', ')})]`
  }

  let initializer: string | undefined
  if (!required) {
    initializer = 'None'
  } else if ('default' in schema) {
    initializer = pythonLiteral(schema.default)
  } else if (schema.enum?.length === 1) {
    initializer = pythonLiteral(schema.enum[0])
  }
  return { name, type, initializer, description: schema.description }
}

function docstring(description: string | undefined): string[] {
  if (description === undefined) {
    return []
  }
  const text = description
    .replaceAll('\\', '\\\\')
    .replaceAll('"""', '\\"\\"\\"')
  return ['"""', ...text.split('\n'), '"""']
}

interface DeclarationProps {
  name: string
  schema: Json
  schemas: Schemas
}

function ModelClass(props: DeclarationProps) {
  const { name, schema, schemas } = props
  const bases = basesOf(schema)
  const notClass = bases.find((base) => !isClass(schemas[base]!))
  if (notClass) {
    throw new Error(
      `typespec-python: ${name} extends ${notClass}, which is not a class`,
    )
  }
  const inherited = inheritedMembers(schemas, schema)
  const fields = ownMembers(schema).flatMap((member) => {
    if (member.type !== 'object' || member.additionalProperties) {
      throw new Error(
        `typespec-python: no Python class for schema ${name}: ${JSON.stringify(member)}`,
      )
    }
    return Object.entries<Json>(member.properties ?? {}).map(
      ([wireName, property]) => {
        // A property that a base declares too narrows it, so the base's schema still applies.
        const declared = inherited.filter((base) => base.properties?.[wireName])
        return fieldOf(
          schemas,
          wireName,
          Object.assign(
            {},
            ...declared.map((base) => base.properties[wireName]),
            property,
          ),
          [member, ...declared].some((owner) =>
            owner.required?.includes(wireName),
          ),
        )
      },
    )
  })
  const duplicate = fields.find(
    (field, index) =>
      fields.findIndex((other) => other.name === field.name) !== index,
  )
  if (duplicate) {
    throw new Error(
      `typespec-python: two properties of ${name} map to the field ${duplicate.name}`,
    )
  }

  const body = [
    ...docstring(schema.description).map((line) => [line]),
    ...fields.map((field) => [
      <py.VariableDeclaration
        name={field.name}
        type={field.type}
        omitNone={field.initializer === undefined}
        initializer={field.initializer && [field.initializer]}
      />,
      ...docstring(field.description).map((line) => [<hbr />, line]),
    ]),
  ]
  return (
    <py.ClassDeclaration
      name={name}
      bases={bases.length > 0 ? bases : ['Model']}
    >
      {body.map((item, index) => [index > 0 && <hbr />, item])}
    </py.ClassDeclaration>
  )
}

function Alias(props: DeclarationProps) {
  const { name, schema, schemas } = props
  return (
    <>
      <py.VariableDeclaration
        name={name}
        initializer={[
          `TypeAliasType(${pythonLiteral(name)}, ${typeOf(schemas, schema)})`,
        ]}
      />
      {docstring(schema.description).map((line) => [<hbr />, line])}
    </>
  )
}

export function ModelsFile(props: { schemas: Schemas }) {
  const { schemas } = props
  const invalid = Object.keys(schemas).filter(
    (name) =>
      !/^[A-Za-z_]\w*$/.test(name) || isKeyword(name) || IMPORTED.has(name),
  )
  if (invalid.length > 0) {
    throw new Error(
      `typespec-python: these schema names cannot name a Python model: ${invalid.join(', ')}`,
    )
  }
  const { order, rebuild } = orderSchemas(schemas)
  const declarations = order.map((name) => {
    const schema = schemas[name]!
    const Declaration = isClass(schema) ? ModelClass : Alias
    return <Declaration name={name} schema={schema} schemas={schemas} />
  })
  if (rebuild.length > 0) {
    declarations.push(
      <Lines lines={rebuild.map((name) => `${name}.model_rebuild()`)} />,
    )
  }
  return (
    <py.SourceFile path="models.py" header={<Preamble imports={IMPORTS} />}>
      {declarations.map((declaration, index) => [
        index > 0 && <hbr />,
        declaration,
      ])}
    </py.SourceFile>
  )
}
