import {
  collectHttpOperations,
  describeOperations,
  groupOperations,
  jsonBodyOverrides,
  operationBaseName,
  operationNestPath,
  type SdkOperation,
  type SdkParameter,
  typeKey,
} from '@openmeter/typespec-sdk-common'
import {
  getAllTags,
  type Model,
  type ModelProperty,
  type Operation,
  type Program,
  resolveEncodedName,
  type Type,
} from '@typespec/compiler'
import { isVisible, resolveRequestVisibility } from '@typespec/http'
import { getExtensions, isReadonlyProperty } from '@typespec/openapi'
import type { RustEmitterOptions } from './lib.js'
import { ident, snake, typeName } from './names.js'
import { nameAnonymous, payloadProperties, reachable } from './reach.js'
import { fixedValue, Types } from './types.js'

export interface Service {
  /** Where the service hangs off the client, such as `['Customers', 'Credits']`. */
  path: string[]
  operations: SdkOperation[]
}

export interface Declaration {
  type: Type
  module: string
}

export interface Params {
  name: string
  module: string
  /** The method that takes them, such as `MetersService::list`. */
  method: string
  parameters: SdkParameter[]
}

export interface Plan {
  types: Types
  services: Service[]
  sent: Set<Type>
  received: Set<Type>
  /** The property that tells a member of a union apart from the others. */
  tags: Map<Type, ModelProperty>
  /** The types that hold query parameters, by operation. */
  params: Map<Operation, Params>
  declarations: Declaration[]
}

export function plan(program: Program, options: RustEmitterOptions): Plan {
  const types = new Types(program, options['strip-name-prefixes'] ?? [])
  const services = readServices(program, options['include-services'])
  const operations = services.flatMap((service) => service.operations)
  operations.forEach(checkQuery)

  const sent = reachable(types, operations.flatMap(sentTypes), true)
  const received = reachable(types, operations.flatMap(receivedTypes), false)
  const all = new Set([...sent, ...received])
  types.resolveNames(all)
  checkReceived(types, received)
  operations.forEach((operation) => checkSent(types, operation))
  const params = readParams(types, services)
  nameAnonymous(
    types,
    all,
    [...params.values()].map(({ name, parameters }) => ({
      name,
      properties: parameters.filter(isPayload).map(({ property }) => property),
    })),
  )

  const tags = unionTags(types, all, sent)
  return {
    types,
    services,
    sent,
    received,
    tags,
    params,
    declarations: placeInModules(types, operations, all, tags),
  }
}

/** Every service, parents ahead of the services under them, even if a parent has no operation. */
function readServices(program: Program, include?: string[]): Service[] {
  const bodies = jsonBodyOverrides(program)
  const members = new Map<string, Operation[]>()
  const groups = groupOperations(collectHttpOperations(program, include))
  for (const [root, operations] of groups) {
    members.set(root, [])
    for (const operation of operations) {
      let key = root
      for (const part of operationNestPath(operation, root)) {
        key = `${key}.${part}`
        members.set(key, members.get(key) ?? [])
      }
      members.get(key)!.push(operation)
    }
  }
  const services: Service[] = [{ path: [INTERNAL], operations: [] }]
  for (const [key, operations] of members) {
    const path = key.split('.')
    const [root, ...nest] = path as [string, ...string[]]
    // Described before the split, so that an operation has the same name on either side.
    const all = describeOperations(program, root, operations, bodies, nest)
    const internal = all.filter((one) => markedInternal(program, one.operation))
    services.push(
      { path, operations: all.filter((one) => !internal.includes(one)) },
      { path: [INTERNAL, ...path], operations: internal },
    )
  }
  return services
    .filter(({ path }) =>
      services.some(
        (other) =>
          other.operations.length > 0 &&
          path.every((part, index) => other.path[index] === part),
      ),
    )
    .sort((left, right) => left.path.length - right.path.length)
}

/** The service that holds the operations that are not meant for customers. */
const INTERNAL = 'Internal'

export function isInternal({ path }: Service): boolean {
  return path[0] === INTERNAL
}

function markedInternal(program: Program, operation: Operation): boolean {
  const extensions = getExtensions(program, operation)
  return (
    extensions.get('x-internal') === true ||
    extensions.get('x-private') === true
  )
}

export function serviceName(service: Service): string {
  return `${service.path.join('')}Service`
}

/** `src/query.rs` writes one value, an object as `a[b]=c`, and a list as `a=b,c`. */
function checkQuery({ path, queryParams }: SdkOperation): void {
  for (const { name, type, queryCodec } of queryParams) {
    const supported =
      queryCodec?.kind === 'array'
        ? !queryCodec.explode
        : queryCodec?.kind !== 'scalar' || type.kind !== 'Model'
    if (!supported) {
      throw new Error(
        `${path}: src/query.rs does not write the query parameter ${name} the way the API reads it`,
      )
    }
  }
}

/** One struct serves every request that contains it, so each of them has to accept all it sends. */
function checkSent(
  types: Types,
  { operation, verb, path, body }: SdkOperation,
): void {
  const { program } = types
  const visibility = resolveRequestVisibility(program, operation, verb)
  for (const type of body ? reachable(types, [body], true) : []) {
    const shape = types.shape(type)
    if (shape.kind !== 'struct') {
      continue
    }
    for (const property of payloadProperties(program, shape.model, true)) {
      if (
        !isReadonlyProperty(program, property) &&
        !isVisible(program, property, visibility)
      ) {
        throw new Error(
          `${shape.model.name}.${property.name}: ${verb} ${path} does not accept it`,
        )
      }
    }
  }
}

/** A filter is written as its object of operators, so a bare value would fail to be read. */
function checkReceived(types: Types, received: Set<Type>): void {
  for (const type of received) {
    if (type.kind === 'Union' && types.shape(type).kind === 'struct') {
      throw new Error(
        `${types.name(type)} is a bare value or an object, and a response can contain it`,
      )
    }
  }
}

/** Operations share one type for their query parameters if they list the same thing the same way. */
function readParams(types: Types, services: Service[]): Map<Operation, Params> {
  const { program } = types
  const described = services.flatMap((service) =>
    service.operations
      .filter(({ queryParams }) => queryParams.length > 0)
      .map((operation) => ({
        service,
        operation,
        element: listElement(types, operation),
        signature: operation.queryParams
          .map((parameter) => parameterKey(program, parameter))
          .join(', '),
      })),
  )
  const params = new Map<Operation, Params>()
  for (const { service, operation, element, signature } of described) {
    const shared =
      element !== undefined &&
      described.every(
        (other) => other.element !== element || other.signature === signature,
      )
    const name = shared
      ? `${element}ListParams`
      : `${typeName(operationBaseName(program, operation.operation))}Params`
    types.claim(name, signature)
    const method = ident(snake(operation.methodName))
    params.set(operation.operation, {
      name,
      module: moduleName(tagOf(program, operation.operation)),
      method: `${serviceName(service)}::${method}`,
      parameters: operation.queryParams,
    })
  }
  return params
}

function listElement(
  types: Types,
  operation: SdkOperation,
): string | undefined {
  const { pagination, response } = operation
  if (!pagination || response?.kind !== 'Model') {
    return undefined
  }
  const element = (response.properties.get('data')?.type as Model | undefined)
    ?.indexer?.value
  return element && types.has(element) ? types.name(element) : undefined
}

function parameterKey(program: Program, parameter: SdkParameter): string {
  const { name, type, property, queryCodec } = parameter
  const written =
    type.kind === 'Model' && type.indexer ? type.indexer.value : type
  return `${name}${property.optional ? '?' : ''}: ${queryCodec?.kind} ${typeKey(program, written)}`
}

/** The Rust types of the query parameters that are not written the way the API declares them. */
const WRITTEN: Record<string, string> = {
  page: 'PageParams',
  cursorPage: 'CursorPageParams',
  sort: 'String',
}

export function writtenType({ queryCodec }: SdkParameter): string | undefined {
  return queryCodec && WRITTEN[queryCodec.kind]
}

function isPayload(parameter: SdkParameter): boolean {
  return writtenType(parameter) === undefined
}

function tagOf(program: Program, operation: Operation): string {
  const [tag] = getAllTags(program, operation) ?? []
  if (!tag) {
    throw new Error(`the operation ${operation.name} has no @tag`)
  }
  return tag
}

function sentTypes(operation: SdkOperation): Type[] {
  const query = operation.queryParams
    .filter(isPayload)
    .map((parameter) => parameter.type)
  return operation.body ? [operation.body, ...query] : query
}

function receivedTypes(operation: SdkOperation): Type[] {
  return operation.response ? [operation.response] : []
}

function unionTags(
  types: Types,
  all: Set<Type>,
  sent: Set<Type>,
): Map<Type, ModelProperty> {
  const tags = new Map<Type, ModelProperty>()
  for (const type of all) {
    const shape = types.shape(type)
    if (shape.kind !== 'tagged') {
      continue
    }
    const { discriminatorPropertyName } = shape.union.options
    for (const [value, member] of shape.union.variants) {
      const tag =
        member.kind === 'Model'
          ? member.properties.get(discriminatorPropertyName)
          : undefined
      if (
        !tag ||
        fixedValue(tag) !== value ||
        resolveEncodedName(types.program, tag, 'application/json') !== tag.name
      ) {
        throw new Error(
          `${types.name(member)} does not fix ${discriminatorPropertyName} to ${value}, so ${types.name(type)} could not tell it apart`,
        )
      }
      if (sent.has(member) && isReadonlyProperty(types.program, tag)) {
        throw new Error(
          `${types.name(member)} is sent in a request, and its tag ${tag.name} is read-only`,
        )
      }
      if ((tags.get(member) ?? tag) !== tag) {
        throw new Error(
          `two unions tell ${types.name(member)} apart by different properties`,
        )
      }
      tags.set(member, tag)
    }
  }
  return tags
}

/** A type lives in the module of the one tag that uses it, or in `shared`. */
function placeInModules(
  types: Types,
  operations: SdkOperation[],
  all: Set<Type>,
  tags: Map<Type, ModelProperty>,
): Declaration[] {
  const modules = new Map<Type, Set<string>>()
  for (const operation of operations) {
    const module = moduleName(tagOf(types.program, operation.operation))
    const used = [
      ...reachable(types, sentTypes(operation), true),
      ...reachable(types, receivedTypes(operation), false),
    ]
    for (const type of used) {
      modules.set(type, (modules.get(type) ?? new Set()).add(module))
    }
  }
  // The struct writes its tag as an attribute, so the tag needs no type.
  const written = new Set<Type>(tags.values())
  return [...all]
    .filter((type) => !written.has(type))
    .map((type) => {
      const [module, ...others] = modules.get(type)!
      return { type, module: others.length === 0 ? module! : 'shared' }
    })
}

/** `OpenMeter Product Catalog` becomes `product_catalog`. */
function moduleName(tag: string): string {
  const name = snake(tag.replace(/^OpenMeter /, '').replace(/^Metering /, ''))
  if (name === 'shared') {
    throw new Error(`the tag ${tag} is named like the module for shared types`)
  }
  return name
}
