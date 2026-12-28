import { describe, expect, it } from 'vitest'
import { bundle } from '../dist/openapi.js'

type Json = Record<string, any>

const ERRORS = `
components:
  schemas:
    NotFound:
      allOf:
        - $ref: '#/components/schemas/BaseError'
    BaseError:
      type: object
      additionalProperties:
        not: {}
  responses:
    NotFound:
      content:
        application/problem+json:
          schema:
            $ref: './errors.yaml#/components/schemas/NotFound'
`

const host = {
  readFile: async (path: string) => {
    if (path !== '/spec/common/errors.yaml') {
      throw new Error(`unexpected file ${path}`)
    }
    return { text: ERRORS }
  },
}

function documentWith(ref: string, schemas: Json = {}): Json {
  return {
    paths: { '/items': { get: { responses: { '404': { $ref: ref } } } } },
    components: { schemas },
  }
}

describe('bundling the document', () => {
  it('copies the components of other files in, each after the ones it references', async () => {
    const document = documentWith(
      '../common/errors.yaml#/components/responses/NotFound',
      { Item: { type: 'object', additionalProperties: { not: {} } } },
    )

    await bundle(host, document, '/spec/output')

    expect(document.paths['/items'].get.responses['404']).toEqual({
      $ref: '#/components/responses/NotFound',
    })
    expect(document.components).toEqual({
      schemas: {
        Item: { type: 'object', additionalProperties: false },
        BaseError: { type: 'object', additionalProperties: false },
        NotFound: { allOf: [{ $ref: '#/components/schemas/BaseError' }] },
      },
      responses: {
        NotFound: {
          content: {
            'application/problem+json': {
              schema: { $ref: '#/components/schemas/NotFound' },
            },
          },
        },
      },
    })
    expect(Object.keys(document.components.schemas)).toEqual([
      'Item',
      'BaseError',
      'NotFound',
    ])
  })

  it('stops when another file and the document define the same component', async () => {
    const document = documentWith(
      '../common/errors.yaml#/components/schemas/NotFound',
      { BaseError: { type: 'string' } },
    )

    await expect(bundle(host, document, '/spec/output')).rejects.toThrow(
      /both define schemas\/BaseError/,
    )
  })

  it.each([
    [
      'a missing component',
      '../common/errors.yaml#/components/schemas/Gone',
      /has no \/components\/schemas\/Gone/,
    ],
    [
      'a pointer outside the components',
      '../common/errors.yaml#/paths/~1items',
      /cannot follow the reference/,
    ],
  ])('stops on %s', async (_, ref, message) => {
    await expect(
      bundle(host, documentWith(ref), '/spec/output'),
    ).rejects.toThrow(message)
  })
})
