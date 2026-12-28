import { describe, expect, it } from 'vitest'
import { snake } from '../dist/naming.js'
import { MethodBuilder } from '../dist/resources.js'
import type { Method, Service } from '../dist/services.js'
import { REF } from '../dist/spec.js'

type Json = Record<string, any>

function method(overrides: Partial<Method> = {}): Method {
  return {
    name: 'list',
    verb: 'GET',
    path: '/things',
    contentType: '',
    accept: 'application/json',
    stream: false,
    pagesOf: '',
    ...overrides,
  }
}

function service(...methods: Method[]): Service {
  return { name: 'Things', methods, children: new Map(), doc: '' }
}

const page = { $ref: `${REF}ThingPage` }
const schemas = {
  ThingPage: {
    type: 'object',
    properties: {
      data: { type: 'array', items: { $ref: `${REF}Thing` } },
      meta: {},
    },
  },
}

function listOperation(parameters: Json[]): Json {
  return {
    description: 'List things.',
    parameters,
    responses: {
      '200': { content: { 'application/json': { schema: page } } },
    },
  }
}

function build(operation: Json, target = method(), isAsync = false) {
  const spec = {
    paths: { [target.path]: { [target.verb.toLowerCase()]: operation } },
    components: { schemas },
  }
  return new MethodBuilder(spec).build(service(target), target, isAsync)
}

function buildWithQuery(parameter: Json) {
  return build(listOperation([{ in: 'query', ...parameter }]))
}

describe('query parameters', () => {
  const strings = { type: 'array', items: { type: 'string' } }

  it.each([
    ['inline', strings],
    ['wrapped', { allOf: [strings] }],
  ])('joins an %s array with commas', (_, schema) => {
    const built = buildWithQuery({ name: 'expand', schema, explode: false })

    expect(built.parameters).toEqual([
      '*',
      { name: 'expand', type: 'Sequence[str] | None', default: null },
    ])
    expect(built.lines.at(-1)).toContain('query={"expand": expand}')
  })

  it.each([
    ['exploded', { schema: strings }],
    ['wrapped and exploded', { schema: { allOf: [strings] } }],
    [
      'pipe delimited',
      { schema: strings, explode: false, style: 'pipeDelimited' },
    ],
  ])('stops on an array that is %s', (_, parameter) => {
    expect(() => buildWithQuery({ name: 'expand', ...parameter })).toThrow(
      /encode_query can only join expand with commas/,
    )
  })

  it('stops on a parameter that is not in the path or the query', () => {
    expect(() =>
      buildWithQuery({
        name: 'Idempotency-Key',
        in: 'header',
        schema: { type: 'string' },
      }),
    ).toThrow(/cannot send the header parameter Idempotency-Key/)
  })

  it('gives a Python keyword an underscore', () => {
    const built = buildWithQuery({ name: 'async', schema: { type: 'boolean' } })

    expect(snake('Import')).toBe('import_')
    expect(built.parameters).toEqual([
      '*',
      { name: 'async_', type: 'bool | None', default: null },
    ])
    expect(built.lines.at(-1)).toContain('query={"async": async_}')
  })
})

describe('methods', () => {
  const pageParameter = {
    in: 'query',
    name: 'page',
    schema: {
      type: 'object',
      properties: { size: { type: 'integer' }, number: { type: 'integer' } },
    },
  }

  it('writes a request with its path, body and query', () => {
    const update = method({
      name: 'update',
      verb: 'PUT',
      path: '/things/{thingId}',
      contentType: 'application/json',
    })
    const built = build(
      {
        summary: 'Update a thing.',
        deprecated: true,
        parameters: [
          { in: 'path', name: 'thingId', schema: { type: 'string' } },
          {
            in: 'query',
            name: 'dry_run',
            required: true,
            description: 'Validate only.',
            schema: { type: 'boolean' },
          },
        ],
        requestBody: {
          required: true,
          content: {
            'application/json': { schema: { $ref: `${REF}ThingUpdate` } },
          },
        },
        responses: {
          '200': {
            content: {
              'application/json': { schema: { $ref: `${REF}Thing` } },
            },
          },
        },
      },
      update,
      true,
    )

    expect(built).toEqual({
      name: 'update',
      async: true,
      decorators: [
        '@deprecated("Deprecated in the OpenMeter API.", category=None)',
      ],
      parameters: [
        { name: 'thing_id', type: 'str' },
        { name: 'request', type: 'models.ThingUpdate' },
        '*',
        { name: 'dry_run', type: 'bool' },
      ],
      returnType: 'models.Thing',
      lines: [
        '"""Update a thing.',
        '',
        'Unless documented otherwise, a field you leave out may be cleared: send every field you want to keep.',
        '',
        'Deprecated in the OpenMeter API.',
        '',
        'Args:',
        '    dry_run: Validate only.',
        '"""',
        'return parse(models.Thing, await self._client._request("PUT", "/things/{thing_id}", path_params={"thing_id": thing_id}, query={"dry_run": dry_run}, body=request, accept="application/json"))',
      ],
    })
  })

  it('writes a method that iterates over the pages of a list', () => {
    const list = method()
    const listAll = method({
      name: 'list_all',
      verb: '',
      path: '',
      accept: '',
      pagesOf: 'list',
    })
    const spec = {
      paths: {
        '/things': {
          get: listOperation([
            pageParameter,
            { in: 'query', name: 'sort', schema: { type: 'string' } },
          ]),
        },
      },
      components: { schemas },
    }

    const built = new MethodBuilder(spec).build(
      service(list, listAll),
      listAll,
      true,
    )

    expect(built).toEqual({
      name: 'list_all',
      async: false,
      decorators: [],
      parameters: [
        '*',
        { name: 'page', type: 'PageParams | None', default: null },
        { name: 'sort', type: 'str | None', default: null },
      ],
      returnType: 'AsyncIterator[models.Thing]',
      lines: [
        '"""Iterate over every item of `list`, fetching further pages as needed.',
        '"""',
        'return paginate_async(',
        '    lambda page: self.list(page=page, sort=sort), page, PageParams',
        ')',
      ],
    })
  })

  it('keeps a description from ending its docstring', () => {
    const built = build({
      ...listOperation([]),
      description: 'Ends with """ and a backslash \\',
    })

    expect(built.lines[0]).toBe('"""Ends with \\"\\"\\" and a backslash \\\\')
  })

  it('stops on an operation without a description', () => {
    const { description: _, ...operation } = listOperation([])

    expect(() => build(operation)).toThrow(
      /GET \/things has no description or summary/,
    )
  })

  it('stops on a response that is neither JSON nor text', () => {
    expect(() =>
      build(
        {
          description: 'Download a thing.',
          responses: { '200': { content: { 'application/pdf': {} } } },
        },
        method({ accept: 'application/pdf' }),
      ),
    ).toThrow(/no Python return type for the media type application\/pdf/)
  })

  it('writes a streaming method as a context manager', () => {
    const built = build(
      {
        description: 'Export things.',
        responses: { '200': { content: { 'text/csv': {} } } },
      },
      method({ name: 'export_stream', accept: 'text/csv', stream: true }),
      true,
    )

    expect(built.async).toBe(false)
    expect(built.returnType).toBe('AbstractAsyncContextManager[httpx.Response]')
    expect(built.lines.at(-1)).toBe(
      'return self._client._stream("GET", "/things", accept="text/csv")',
    )
  })
})
