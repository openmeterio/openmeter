import { isPlainPageEnvelope } from '@openmeter/typespec-go/components/GoResource'
import {
  groupOperations,
  operationNestPath,
} from '@openmeter/typespec-go/grouping'
import {
  collectHttpOperations,
  describeOperations,
  jsonBodyOverrides,
  type GoOperation,
} from '@openmeter/typespec-go/operations'
import type { Operation, Program } from '@typespec/compiler'
import { snake } from './naming.js'
import type { Json } from './openapi.js'

const HTTP_VERBS = ['GET', 'POST', 'PUT', 'PATCH', 'DELETE']
const INTERNAL =
  'Operations the API marks internal. They are not part of the stable API and can change without notice.'

/** One method of a service, bound to the OpenAPI operation it calls. */
export interface Method {
  name: string
  verb: string
  path: string
  contentType: string
  accept: string
  stream: boolean
  /** Set on a method that iterates over the pages of another method of its service. */
  pagesOf: string
}

export interface Service {
  name: string
  methods: Method[]
  /** Attribute name to service name. */
  children: Map<string, string>
  doc: string
}

export interface ServiceTree {
  services: Map<string, Service>
  roots: Map<string, string>
}

/**
 * Read the service tree and the methods of every service the way the Go
 * emitter lays them out, so both SDKs expose the same operations under the
 * same names.
 */
export function readServices(program: Program, service: string): ServiceTree {
  const bodyOverrides = jsonBodyOverrides(program)
  const services = new Map<string, Service>()
  const roots = new Map<string, string>()

  for (const [root, operations] of groupOperations(
    collectHttpOperations(program, [service]),
  )) {
    const byNestPath = new Map<string, Operation[]>([['', []]])
    for (const operation of operations) {
      const nestPath = operationNestPath(operation, root)
      for (let depth = 1; depth <= nestPath.length; depth++) {
        const ancestor = nestPath.slice(0, depth).join('\0')
        if (!byNestPath.has(ancestor)) {
          byNestPath.set(ancestor, [])
        }
      }
      byNestPath.get(nestPath.join('\0'))!.push(operation)
    }

    for (const [key, nodeOperations] of byNestPath) {
      const nestPath = key ? key.split('\0') : []
      const name = [root, ...nestPath].join('')
      services.set(name, {
        name,
        methods: describeOperations(
          program,
          root,
          nodeOperations,
          bodyOverrides,
          nestPath,
        ).flatMap((operation) => methodsOf(program, operation)),
        children: new Map(),
        doc: '',
      })
      const attribute = nestPath.at(-1)
      if (attribute === undefined) {
        roots.set(snake(root), name)
      } else {
        services
          .get([root, ...nestPath.slice(0, -1)].join(''))!
          .children.set(snake(attribute), name)
      }
    }
  }
  return { services, roots }
}

function methodsOf(program: Program, operation: GoOperation): Method[] {
  const verb = operation.verb.toUpperCase()
  const methods: Method[] = [
    {
      name: snake(operation.methodName),
      verb,
      path: operation.path,
      contentType: operation.body
        ? (operation.requestContentType ?? 'application/json')
        : '',
      accept:
        operation.responseContentType ??
        (operation.response ? 'application/json' : ''),
      stream: false,
      pagesOf: '',
    },
  ]
  if (
    operation.pagination &&
    isPlainPageEnvelope(program, operation.response)
  ) {
    methods.push({
      name: snake(`${operation.methodName}All`),
      verb: '',
      path: '',
      contentType: '',
      accept: '',
      stream: false,
      pagesOf: snake(operation.methodName),
    })
  }
  if (operation.responseContentType?.startsWith('text/')) {
    methods.push({
      name: snake(`${operation.methodName}Stream`),
      verb,
      path: operation.path,
      contentType: operation.requestContentType ?? 'application/json',
      accept: operation.responseContentType,
      stream: true,
      pagesOf: '',
    })
  }
  return methods
}

/** The operation a method calls: its own, or the one of the method it pages over. */
export function targetOf(service: Service, method: Method): Method {
  return method.pagesOf
    ? service.methods.find((candidate) => candidate.name === method.pagesOf)!
    : method
}

/**
 * A method is written from the service tree and from the OpenAPI document, so
 * both must hold the same operations.
 */
export function checkOperations(spec: Json, tree: ServiceTree): void {
  const documented = Object.entries<Json>(spec.paths).flatMap(([path, item]) =>
    HTTP_VERBS.filter((verb) => verb.toLowerCase() in item).map(
      (verb) => `${verb} ${path}`,
    ),
  )
  const called = [...tree.services.values()].flatMap((service) =>
    service.methods
      .filter((method) => !method.pagesOf)
      .map((method) => `${method.verb} ${method.path}`),
  )
  const missing = (from: string[], operations: string[]) =>
    operations.filter((operation) => !from.includes(operation)).sort()

  const withoutMethod = missing(called, documented)
  if (withoutMethod.length > 0) {
    throw new Error(
      `typespec-python: operations without an SDK method: ${withoutMethod.join(', ')}`,
    )
  }
  const undocumented = missing(documented, called)
  if (undocumented.length > 0) {
    throw new Error(
      `typespec-python: SDK methods without an operation in the OpenAPI document: ${undocumented.join(', ')}`,
    )
  }
}

/** Move the operations the API marks internal under `client.internal`, as the TypeScript SDK does. */
export function splitInternal(spec: Json, tree: ServiceTree): void {
  const { services, roots } = tree

  const isInternal = (service: Service, method: Method): boolean => {
    const target = targetOf(service, method)
    const operation = spec.paths[target.path][target.verb.toLowerCase()]
    return Boolean(operation['x-internal'] || operation['x-private'])
  }

  /** Split each child service and return the internal twins, keyed by attribute. */
  const split = (children: Map<string, string>): Map<string, string> => {
    const twins = new Map<string, string>()
    for (const [attribute, name] of [...children]) {
      const service = services.get(name)!
      const twin: Service = {
        name: `Internal${name}`,
        methods: service.methods.filter((method) =>
          isInternal(service, method),
        ),
        children: new Map(),
        doc: INTERNAL,
      }
      service.methods = service.methods.filter(
        (method) => !twin.methods.includes(method),
      )
      twin.children = split(service.children)
      if (twin.methods.length > 0 || twin.children.size > 0) {
        services.set(twin.name, twin)
        twins.set(attribute, twin.name)
      }
      if (service.methods.length === 0 && service.children.size === 0) {
        children.delete(attribute)
        services.delete(name)
      }
    }
    return twins
  }

  services.set('Internal', {
    name: 'Internal',
    methods: [],
    children: split(roots),
    doc: INTERNAL,
  })
  roots.set('internal', 'Internal')
}
