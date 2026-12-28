import { pascal } from './naming.js'
import type { Json } from './openapi.js'

export const REF = '#/components/schemas/'

// The server validates requests. Checking the same limits again on the client would only
// reject responses from a server whose limits have since been relaxed.
const VALIDATION_KEYWORDS = new Set([
  'pattern',
  'minLength',
  'maxLength',
  'minimum',
  'maximum',
  'exclusiveMinimum',
  'exclusiveMaximum',
  'minItems',
  'maxItems',
  'minProperties',
  'maxProperties',
  'uniqueItems',
  'multipleOf',
])
const NOISE_KEYWORDS = new Set(['example', 'examples', 'title'])

// Other formats map to pydantic types that change the value on a round trip:
// AnyUrl appends a slash, SecretStr dumps as asterisks, timedelta turns P1M into P30D.
const KEPT_FORMATS = new Set(['date-time', 'date'])

// Credentials the document describes only in prose, without `format: password`.
const SECRET_PROPERTIES = ['signing_secret', 'custom_headers', 'client_secret']
// Links that open a Stripe session for one customer, for whoever holds them.
const SECRET_LINKS = [
  ['BillingAppStripeCreateCheckoutSessionResult', 'url'],
  ['BillingAppStripeCreateCustomerPortalSessionResult', 'url'],
] as const
// The document types these counts as `number`. The API only sends whole numbers, as the Go SDK expects.
const COUNTS = [
  ['PageMeta', 'number'],
  ['PageMeta', 'size'],
  ['PageMeta', 'total'],
  ['CursorMetaPage', 'size'],
] as const

function isObject(value: unknown): value is Json {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

/** A schema and every schema nested in it. */
function walk(schema: Json): Json[] {
  const nodes = [schema]
  const children: Json[] = Object.values(schema.properties ?? {})
  for (const key of ['items', 'additionalProperties', 'not']) {
    if (isObject(schema[key])) {
      children.push(schema[key])
    }
  }
  for (const key of ['allOf', 'anyOf', 'oneOf']) {
    children.push(...(schema[key] ?? []))
  }
  for (const child of children) {
    nodes.push(...walk(child))
  }
  return nodes
}

/**
 * Move anonymous object schemas into named components.
 *
 * Left inline, a model would be named after its property alone (`Customer`,
 * `Plan`), which collides with real schemas once prefixes are stripped.
 */
export function hoistInlineObjects(schemas: Json): void {
  const lift = (name: string, schema: Json): Json => {
    if (schema.type !== 'object' || !('properties' in schema)) {
      return schema
    }
    if (name in schemas) {
      throw new Error(
        `typespec-python: cannot hoist inline object: ${name} already exists`,
      )
    }
    // These describe the property, not the object it holds.
    const kept: Json = {}
    for (const key of ['nullable', 'readOnly']) {
      if (key in schema) {
        kept[key] = schema[key]
        delete schema[key]
      }
    }
    schemas[name] = schema
    hoist(name, schema)
    const ref = { $ref: REF + name }
    return Object.keys(kept).length > 0 ? { allOf: [ref], ...kept } : ref
  }

  const hoist = (owner: string, schema: Json): void => {
    for (const [key, prop] of Object.entries<Json>(schema.properties ?? {})) {
      for (const inner of ['items', 'additionalProperties']) {
        if (isObject(prop[inner])) {
          prop[inner] = lift(owner + pascal(key), prop[inner])
        }
      }
      schema.properties[key] = lift(owner + pascal(key), prop)
    }
    for (const [index, member] of (schema.anyOf ?? []).entries()) {
      schema.anyOf[index] = lift(`${owner}Object`, member)
    }
  }

  for (const name of Object.keys(schemas)) {
    hoist(name, schemas[name])
  }
}

/**
 * Flag the read-only properties that a request body can carry, so the client leaves them out.
 *
 * The server refuses a request that contains one. Without the flag, a model taken from a
 * response and sent back, such as the unit cost of a feature, would carry its resolved pricing.
 */
function markReadOnlyRequestFields(spec: Json): void {
  const schemas = spec.components.schemas
  const seen = new Set<string>()

  const visit = (schema: Json): void => {
    for (const node of walk(schema)) {
      for (const prop of Object.values<Json>(node.properties ?? {})) {
        if (prop.readOnly) {
          prop.json_schema_extra = { readOnly: true }
        }
      }
      const name = refName(node)
      if (name && !seen.has(name)) {
        seen.add(name)
        visit(schemas[name])
      }
    }
  }

  for (const item of Object.values<Json>(spec.paths)) {
    for (const operation of Object.values(item)) {
      if (isObject(operation)) {
        for (const media of Object.values<Json>(
          operation.requestBody?.content ?? {},
        )) {
          visit(media.schema ?? {})
        }
      }
    }
  }
}

export function refName(schema: Json): string {
  const ref: string = schema.$ref ?? ''
  return ref.startsWith(REF) ? ref.slice(REF.length) : ref
}

/** The property schemas that tag a variant of a discriminated union. */
function discriminatorProperties(schemas: Json): Set<Json> {
  const tagged = new Set<Json>()
  for (const schema of Object.values<Json>(schemas)) {
    for (const node of walk(schema)) {
      if (!('discriminator' in node)) {
        continue
      }
      for (const member of node.oneOf ?? []) {
        const variant = schemas[refName(member)]
        tagged.add(variant.properties[node.discriminator.propertyName])
      }
    }
  }
  return tagged
}

export function simplify(schemas: Json): void {
  const tags = discriminatorProperties(schemas)
  const properties = new Set(
    Object.values<Json>(schemas).flatMap((schema) =>
      walk(schema).flatMap((node) => Object.keys(node.properties ?? {})),
    ),
  )
  const missing = SECRET_PROPERTIES.filter((key) => !properties.has(key))
  if (missing.length > 0) {
    throw new Error(
      `typespec-python: no schema has these secret properties: ${missing.sort().join(', ')}`,
    )
  }
  for (const [name, key] of SECRET_LINKS) {
    schemas[name].properties[key].repr = false
  }
  for (const [name, key] of COUNTS) {
    schemas[name].properties[key].type = 'integer'
  }
  const passwords = new Set(
    Object.entries<Json>(schemas)
      .filter(([, schema]) => schema.format === 'password')
      .map(([name]) => REF + name),
  )
  for (const schema of Object.values<Json>(schemas)) {
    for (const node of walk(schema)) {
      for (const key of Object.keys(node)) {
        if (
          VALIDATION_KEYWORDS.has(key) ||
          NOISE_KEYWORDS.has(key) ||
          key.startsWith('x-')
        ) {
          delete node[key]
        }
      }
      if (node.additionalProperties === false) {
        delete node.additionalProperties
      }
      if (!KEPT_FORMATS.has(node.format)) {
        delete node.format
      }
      // An optional field left unset must not reach the wire as its documented default:
      // that would pin today's default on a server that later changes it.
      for (const [key, prop] of Object.entries<Json>(node.properties ?? {})) {
        if (!(node.required ?? []).includes(key)) {
          delete prop.default
        }
        if (
          SECRET_PROPERTIES.includes(key) ||
          walk(prop).some(
            (part) => part.format === 'password' || passwords.has(part.$ref),
          )
        ) {
          prop.repr = false
        }
        // The API refuses a null on any other field, so only these can be cleared with None.
        if (prop.nullable || schemas[refName(prop)]?.nullable) {
          ;(prop.json_schema_extra ??= {}).nullable = true
        }
      }
      // The API may add enum values at any time, so an unknown value must still parse.
      // Tags of discriminated unions stay closed because pydantic needs literals there.
      if (node.type === 'string' && node.enum?.length && !tags.has(node)) {
        const { enum: values, type } = node
        delete node.enum
        delete node.type
        node.anyOf = [{ type: 'string', enum: values }, { type }]
      }
    }
  }
}

/** Shorten schema names the way the Go emitter does: only where the result is unambiguous. */
function stripNamePrefixes(spec: Json, prefixes: string[]): void {
  const schemas: Json = spec.components.schemas
  const strip = (name: string): string => {
    for (const prefix of prefixes) {
      if (name.startsWith(prefix) && /^[A-Z]/.test(name.slice(prefix.length))) {
        return name.slice(prefix.length)
      }
    }
    return name
  }

  const targets = Object.keys(schemas).map((name): [string, string] => [
    name,
    strip(name),
  ])
  const taken = new Map<string, number>()
  for (const [, target] of targets) {
    taken.set(target, (taken.get(target) ?? 0) + 1)
  }
  const renames = new Map(
    targets.filter(
      ([name, target]) =>
        target !== name && !(target in schemas) && taken.get(target) === 1,
    ),
  )
  spec.components.schemas = Object.fromEntries(
    Object.entries(schemas).map(([name, schema]) => [
      renames.get(name) ?? name,
      schema,
    ]),
  )

  const rewrite = (node: unknown): unknown => {
    if (Array.isArray(node)) {
      return node.map(rewrite)
    }
    if (isObject(node)) {
      return Object.fromEntries(
        Object.entries(node).map(([key, value]) => [key, rewrite(value)]),
      )
    }
    if (typeof node === 'string' && node.startsWith(REF)) {
      const name = node.slice(REF.length)
      return REF + (renames.get(name) ?? name)
    }
    return node
  }
  Object.assign(spec, rewrite(spec))
}

/** Shape the OpenAPI document into the one the Python models and resources are written from. */
export function prepareSpec(spec: Json, namePrefixes: string[]): void {
  const schemas = spec.components.schemas
  hoistInlineObjects(schemas)
  markReadOnlyRequestFields(spec)
  simplify(schemas)
  stripNamePrefixes(spec, namePrefixes)
}
