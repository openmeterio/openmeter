import { createTestHost, createTestRunner } from '@typespec/compiler/testing'
import { HttpTestLibrary } from '@typespec/http/testing'
import { OpenAPITestLibrary } from '@typespec/openapi/testing'
import { describe, expect, it } from 'vitest'
import {
  checkOperations,
  readServices,
  splitInternal,
  type Method,
  type ServiceTree,
} from '../dist/services.js'

type Json = Record<string, any>

async function compileServices(code: string): Promise<ServiceTree> {
  const host = await createTestHost({
    libraries: [HttpTestLibrary, OpenAPITestLibrary],
  })
  const runner = await createTestRunner(host)
  await runner.compile(`
    using TypeSpec.Http;
    using TypeSpec.OpenAPI;
    ${code}
  `)
  return readServices(runner.program, 'Test')
}

function method(name: string, verb: string, path: string): Method {
  return {
    name,
    verb,
    path,
    contentType: '',
    accept: '',
    stream: false,
    pagesOf: '',
  }
}

function tree(services: Record<string, Method[]>): ServiceTree {
  return {
    services: new Map(
      Object.entries(services).map(([name, methods]) => [
        name,
        { name, methods, children: new Map(), doc: '' },
      ]),
    ),
    roots: new Map(
      Object.keys(services).map((name) => [name.toLowerCase(), name]),
    ),
  }
}

describe('reading the service tree', () => {
  it('nests services by namespace and adds paging and streaming methods', async () => {
    const { services, roots } = await compileServices(`
      @service
      namespace Test {
        interface ItemsEndpoints extends Items.Operations {}
        interface ItemTagsEndpoints extends Items.Tags.Operations {}
      }

      model Item {
        id: string;
      }

      model ItemPage {
        data: Item[];
        meta: {
          total: int32;
        };
      }

      namespace Items {
        interface Operations {
          @get
          @route("/items")
          @operationId("list-items")
          list(
            @query(#{ style: "deepObject", explode: true })
            page?: {
              size?: integer;
              number?: integer;
            },
          ): ItemPage;

          @post
          @route("/items")
          @operationId("create-item")
          create(@body item: Item): Item;

          @get
          @route("/items/export")
          @operationId("export-items")
          export(): {
            @header contentType: "text/csv";
            @body body: string;
          };
        }

        namespace Tags {
          interface Operations {
            @delete
            @route("/items/{id}/tags")
            @operationId("delete-item-tags")
            delete(@path id: string): void;
          }
        }
      }
    `)

    expect([...roots]).toEqual([['items', 'Items']])
    expect([...services.keys()]).toEqual(['Items', 'ItemsTags'])
    expect([...services.get('Items')!.children]).toEqual([
      ['tags', 'ItemsTags'],
    ])
    expect(services.get('Items')!.methods).toEqual([
      {
        name: 'list',
        verb: 'GET',
        path: '/items',
        contentType: '',
        accept: 'application/json',
        stream: false,
        pagesOf: '',
      },
      {
        name: 'list_all',
        verb: '',
        path: '',
        contentType: '',
        accept: '',
        stream: false,
        pagesOf: 'list',
      },
      {
        name: 'create',
        verb: 'POST',
        path: '/items',
        contentType: 'application/json',
        accept: 'application/json',
        stream: false,
        pagesOf: '',
      },
      {
        name: 'export',
        verb: 'GET',
        path: '/items/export',
        contentType: '',
        accept: 'text/csv',
        stream: false,
        pagesOf: '',
      },
      {
        name: 'export_stream',
        verb: 'GET',
        path: '/items/export',
        contentType: 'application/json',
        accept: 'text/csv',
        stream: true,
        pagesOf: '',
      },
    ])
    expect(services.get('ItemsTags')!.methods).toEqual([
      {
        name: 'delete',
        verb: 'DELETE',
        path: '/items/{id}/tags',
        contentType: '',
        accept: '',
        stream: false,
        pagesOf: '',
      },
    ])
  })
})

describe('checking the operations', () => {
  const spec: Json = { paths: { '/items': { get: {}, parameters: [] } } }

  it('accepts a tree that calls every operation of the document', () => {
    expect(() =>
      checkOperations(spec, tree({ Items: [method('list', 'GET', '/items')] })),
    ).not.toThrow()
  })

  it('stops on an operation without a method', () => {
    expect(() => checkOperations(spec, tree({ Items: [] }))).toThrow(
      /operations without an SDK method: GET \/items/,
    )
  })

  it('stops on a method without an operation', () => {
    expect(() =>
      checkOperations(
        spec,
        tree({
          Items: [
            method('list', 'GET', '/items'),
            method('create', 'POST', '/items'),
          ],
        }),
      ),
    ).toThrow(/SDK methods without an operation.*: POST \/items/)
  })
})

describe('splitting off internal operations', () => {
  it('moves them under an internal service and drops a service left empty', () => {
    const spec: Json = {
      paths: {
        '/items': { get: {}, post: { 'x-internal': true } },
        '/secrets': { get: { 'x-private': true } },
      },
    }
    const split = tree({
      Items: [
        method('list', 'GET', '/items'),
        method('create', 'POST', '/items'),
      ],
      Secrets: [method('list', 'GET', '/secrets')],
    })

    splitInternal(spec, split)

    expect([...split.roots]).toEqual([
      ['items', 'Items'],
      ['internal', 'Internal'],
    ])
    expect(
      [...split.services].map(([name, service]) => [
        name,
        service.methods.map((item) => item.name),
        [...service.children],
      ]),
    ).toEqual([
      ['Items', ['list'], []],
      ['InternalItems', ['create'], []],
      ['InternalSecrets', ['list'], []],
      [
        'Internal',
        [],
        [
          ['items', 'InternalItems'],
          ['secrets', 'InternalSecrets'],
        ],
      ],
    ])
  })
})
