import * as ay from '@alloy-js/core'
import * as py from '@alloy-js/python'
import type { ParameterDescriptor } from '@alloy-js/python'
import { isKeyword, PRIMITIVES, snake } from './naming.js'
import type { Json } from './openapi.js'
import { type Method, type Service, targetOf } from './services.js'
import { Lines, Preamble } from './source.js'
import { refName } from './spec.js'

const DEPRECATED = 'Deprecated in the OpenMeter API.'

type Parameter = ParameterDescriptor | '*'

interface Signature {
  parameters: Parameter[]
  /** The positional arguments, as a paging method passes them on. */
  positional: string[]
  /** Wire name to Python name of every query parameter. */
  query: Map<string, string>
  pageType: string
}

interface PythonMethod {
  name: string
  async: boolean
  decorators: string[]
  parameters: Parameter[]
  returnType: string
  /** The docstring and the statements of the body. */
  lines: string[]
}

/** Turns the methods of a service into Python methods over the prepared OpenAPI document. */
export class MethodBuilder {
  constructor(private readonly spec: Json) {}

  private operation(method: Method): Json {
    return this.spec.paths[method.path][method.verb.toLowerCase()]
  }

  private resolve = (node: Json): Json => {
    while ('$ref' in node) {
      let target = this.spec
      for (const part of node.$ref.replace(/^#\//, '').split('/')) {
        target = target[part]
      }
      node = target
    }
    return node
  }

  private annotation(schema: Json): string {
    if ('$ref' in schema) {
      return `models.${refName(schema)}`
    }
    if (schema.allOf?.length === 1) {
      return this.annotation(schema.allOf[0])
    }
    for (const key of ['anyOf', 'oneOf']) {
      if (key in schema) {
        return schema[key]
          .map((member: Json) => this.annotation(member))
          .join(' | ')
      }
    }
    const kind = schema.type
    if (kind === 'array') {
      return `Sequence[${this.annotation(schema.items)}]`
    }
    const properties = Object.keys(schema.properties ?? {})
    if (
      kind === 'object' &&
      properties.length === 2 &&
      properties.includes('size') &&
      properties.includes('number')
    ) {
      return 'PageParams'
    }
    if (kind in PRIMITIVES && !('enum' in schema)) {
      return PRIMITIVES[kind]!
    }
    throw new Error(
      `typespec-python: no Python type for schema ${JSON.stringify(schema)}`,
    )
  }

  private signature(method: Method): Signature {
    const operation = this.operation(method)
    const positional = pathParameters(method.path).map(snake)
    const parameters: Parameter[] = positional.map((name) => ({
      name,
      type: 'str',
    }))

    const body = operation.requestBody
    if (body) {
      const annotation = this.annotation(
        body.content[method.contentType || 'application/json'].schema,
      )
      parameters.push(
        body.required
          ? { name: 'request', type: annotation }
          : { name: 'request', type: `${annotation} | None`, default: null },
      )
      positional.push('request')
    }

    const query = new Map<string, string>()
    const required: Parameter[] = []
    const optional: Parameter[] = []
    let pageType = ''
    for (const parameter of (operation.parameters ?? []).map(this.resolve)) {
      if (parameter.in === 'path') {
        continue
      }
      const wireName: string = parameter.name
      if (parameter.in !== 'query') {
        throw new Error(
          `typespec-python: ${method.verb} ${method.path}: cannot send the ${parameter.in} parameter ${wireName}`,
        )
      }
      let schema = this.resolve(parameter.schema)
      while (schema.allOf?.length === 1) {
        schema = this.resolve(schema.allOf[0])
      }
      const joined =
        (parameter.style ?? 'form') === 'form' && !(parameter.explode ?? true)
      if (schema.type === 'array' && !joined) {
        throw new Error(
          `typespec-python: ${method.verb} ${method.path}: encode_query can only join ${wireName} with commas`,
        )
      }
      const name = isKeyword(wireName) ? `${wireName}_` : wireName
      query.set(wireName, name)
      const annotation = this.annotation(parameter.schema)
      if (wireName === 'page') {
        pageType = annotation
      }
      if (parameter.required) {
        required.push({ name, type: annotation })
      } else {
        optional.push({ name, type: `${annotation} | None`, default: null })
      }
    }
    if (query.size > 0) {
      parameters.push('*', ...required, ...optional)
    }
    return { parameters, positional, query, pageType }
  }

  build(service: Service, method: Method, isAsync: boolean): PythonMethod {
    const target = targetOf(service, method)
    const { parameters, positional, query, pageType } = this.signature(target)
    const operation = this.operation(target)
    const path = target.path.replace(
      /\{(\w+)\}/g,
      (_, name: string) => `{${snake(name)}}`,
    )
    let call = isAsync ? 'await ' : ''
    let returnType: string
    let doc: string
    let body: string[]

    if (method.pagesOf) {
      const page = this.resolve(
        operation.responses['200'].content['application/json'].schema,
      )
      const item = this.annotation(page.properties.data.items)
      returnType = `${isAsync ? 'AsyncIterator' : 'Iterator'}[${item}]`
      doc = `Iterate over every item of \`${target.name}\`, fetching further pages as needed.`
      const passed = [
        ...positional,
        'page=page',
        ...[...query]
          .filter(([wireName]) => wireName !== 'page')
          .map(([, name]) => `${name}=${name}`),
      ]
      body = [
        `return paginate${isAsync ? '_async' : ''}(`,
        `    lambda page: self.${target.name}(${passed.join(', ')}), page, ${pageType}`,
        ')',
      ]
    } else {
      const options = [`"${target.verb}"`, `"${path}"`]
      const names = pathParameters(path)
      if (names.length > 0) {
        options.push(
          `path_params={${names.map((name) => `"${name}": ${name}`).join(', ')}}`,
        )
      }
      if (query.size > 0) {
        options.push(
          `query={${[...query].map(([wireName, name]) => `"${wireName}": ${name}`).join(', ')}}`,
        )
      }
      if (positional.includes('request')) {
        options.push('body=request')
        if (target.contentType !== 'application/json') {
          options.push(`content_type="${target.contentType}"`)
        }
      }
      if (target.accept) {
        options.push(`accept="${target.accept}"`)
      }
      const request = `self._client._request(${options.join(', ')})`

      doc = operation.description || operation.summary
      if (!doc) {
        throw new Error(
          `typespec-python: ${target.verb} ${target.path} has no description or summary`,
        )
      }
      // An operation with several media types has one method for each, and they share its description.
      if (Object.keys(operation.requestBody?.content ?? {}).length > 1) {
        doc += `\n\nThis method sends \`Content-Type: ${target.contentType}\`.`
      }
      const responses: Json[] = Object.values(operation.responses)
      if (
        responses.some(
          (response) =>
            Object.keys(this.resolve(response).content ?? {}).length > 1,
        )
      ) {
        doc += `\n\nThis method sends \`Accept: ${target.accept}\`.`
      }
      if (target.verb === 'PUT') {
        doc +=
          '\n\nUnless documented otherwise, a field you leave out may be cleared: ' +
          'send every field you want to keep.'
      }
      if (target.stream) {
        returnType = `Abstract${isAsync ? 'Async' : ''}ContextManager[httpx.Response]`
        doc +=
          '\n\nStreams the response. Use it as a context manager and read the body in chunks.'
        body = [`return self._client._stream(${options.join(', ')})`]
        call = ''
      } else if (target.accept === 'application/json') {
        const [, success] = Object.entries<Json>(operation.responses).find(
          ([code]) => code.startsWith('2'),
        )!
        returnType = this.annotation(
          this.resolve(success).content['application/json'].schema,
        )
        // The body is not given a name: a crash reporter sends the variables of every frame.
        body = [`return parse(${returnType}, ${call}${request})`]
      } else if (target.accept.startsWith('text/')) {
        returnType = 'str'
        body = [
          `content = ${call}${request}`,
          'return content.decode(errors="replace")',
        ]
      } else if (target.accept) {
        throw new Error(
          `typespec-python: ${target.verb} ${target.path}: no Python return type for the media type ${target.accept}`,
        )
      } else {
        returnType = 'None'
        body = [`${call}${request}`]
      }
    }

    const decorators: string[] = []
    if (operation.deprecated) {
      // No runtime warning: a `list_all` method would raise one for every page it fetches.
      decorators.push(`@deprecated("${DEPRECATED}", category=None)`)
      doc += `\n\n${DEPRECATED}`
    }
    // The texts of `page` and `filter` describe the URL (`filter[key]=my-meter-key`), not the Python argument.
    const documented = (operation.parameters ?? [])
      .map(this.resolve)
      .filter(
        (parameter: Json) =>
          parameter.in === 'query' &&
          parameter.name !== 'page' &&
          parameter.name !== 'filter' &&
          'description' in parameter,
      )
      .map(
        (parameter: Json) =>
          `    ${query.get(parameter.name)}: ${parameter.description
            .trim()
            .split('\n')
            .map((line: string, index: number) =>
              index > 0 && line.trim() ? `        ${line}` : line,
            )
            .join('\n')}`,
      )
    if (documented.length > 0) {
      doc += `\n\nArgs:\n${documented.join('\n')}`
    }
    doc = doc.trim().replaceAll('\\', '\\\\').replaceAll('"""', '\\"\\"\\"')

    return {
      name: method.name,
      async: isAsync && !target.stream && !method.pagesOf,
      decorators,
      parameters,
      returnType,
      lines: [...`"""${doc}`.split('\n'), '"""', ...body],
    }
  }
}

function pathParameters(path: string): string[] {
  return [...path.matchAll(/\{(\w+)\}/g)].map((match) => match[1]!)
}

function className(service: string, isAsync: boolean): string {
  return (isAsync ? 'Async' : '') + service
}

interface AccessorsProps {
  /** Attribute name to service name. */
  children: Map<string, string>
  services: Map<string, Service>
  isAsync: boolean
  /** The expression for the client the child service is built on. */
  client: string
}

function accessors(props: AccessorsProps) {
  return [...props.children].map(([attribute, child]) => {
    const name = className(child, props.isAsync)
    const doc = props.services.get(child)!.doc
    return (
      <py.MethodDeclaration
        name={attribute}
        decorators={['@cached_property']}
        returnType={name}
      >
        <Lines
          lines={[
            ...(doc ? [`"""${doc}"""`] : []),
            `return ${name}(${props.client})`,
          ]}
        />
      </py.MethodDeclaration>
    )
  })
}

export interface ResourceFileProps {
  service: Service
  services: Map<string, Service>
  builder: MethodBuilder
}

export function ResourceFile(props: ResourceFileProps) {
  const { service, services, builder } = props
  const imports = [
    'from __future__ import annotations',
    '',
    'from collections.abc import AsyncIterator, Iterator, Sequence',
    'from contextlib import AbstractAsyncContextManager, AbstractContextManager',
    'from functools import cached_property',
    '',
    'import httpx',
    'from typing_extensions import deprecated',
    '',
    'from .. import models',
    'from .._base import AsyncResource, PageParams, Resource, paginate, paginate_async, parse',
    ...[...service.children.values()].map(
      (child) => `from .${snake(child)} import Async${child}, ${child}`,
    ),
  ]
  return (
    <py.SourceFile
      path={`resources/${snake(service.name)}.py`}
      header={<Preamble imports={imports} />}
    >
      {[false, true].map((isAsync) => (
        <py.ClassDeclaration
          name={className(service.name, isAsync)}
          bases={[isAsync ? 'AsyncResource' : 'Resource']}
        >
          <ay.List hardline>
            {service.doc ? `"""${service.doc}"""` : undefined}
            {accessors({
              children: service.children,
              services,
              isAsync,
              client: 'self._client',
            })}
            {service.methods.map((method) => {
              const built = builder.build(service, method, isAsync)
              return (
                <py.MethodDeclaration
                  name={built.name}
                  async={built.async}
                  decorators={built.decorators}
                  parameters={built.parameters}
                  returnType={built.returnType}
                >
                  <Lines lines={built.lines} />
                </py.MethodDeclaration>
              )
            })}
          </ay.List>
        </py.ClassDeclaration>
      ))}
    </py.SourceFile>
  )
}

export function ResourcesInitFile(props: { services: Map<string, Service> }) {
  const names = [...props.services.keys()].sort()
  return (
    <py.SourceFile
      path="resources/__init__.py"
      header={
        <Preamble
          imports={names.map(
            (name) => `from .${snake(name)} import Async${name}, ${name}`,
          )}
        />
      }
    >
      <py.VariableDeclaration
        name="__all__"
        initializer={
          <py.Atom
            jsValue={names.flatMap((name) => [name, `Async${name}`]).sort()}
          />
        }
      />
    </py.SourceFile>
  )
}

export interface ClientFileProps {
  roots: Map<string, string>
  services: Map<string, Service>
}

export function ClientFile(props: ClientFileProps) {
  const names = [...props.roots.values()].sort()
  const imports = [
    'from __future__ import annotations',
    '',
    'from functools import cached_property',
    '',
    'from ._base import AsyncBaseClient, BaseClient',
    `from .resources import ${names.map((name) => `Async${name}, ${name}`).join(', ')}`,
  ]
  return (
    <py.SourceFile path="_client.py" header={<Preamble imports={imports} />}>
      {[false, true].map((isAsync) => (
        <py.ClassDeclaration
          name={isAsync ? 'AsyncClient' : 'Client'}
          bases={[isAsync ? 'AsyncBaseClient' : 'BaseClient']}
        >
          <ay.List hardline>
            <Lines
              lines={[
                `"""${isAsync ? 'Asynchronous' : 'Synchronous'} client for the OpenMeter API.`,
                '',
                `Use it as a context manager, or call \`${isAsync ? 'await client.aclose()' : 'client.close()'}\` when done.`,
                '"""',
              ]}
            />
            {accessors({
              children: props.roots,
              services: props.services,
              isAsync,
              client: 'self',
            })}
          </ay.List>
        </py.ClassDeclaration>
      ))}
    </py.SourceFile>
  )
}
