import { describe, expect, it } from 'vitest'
import { hoistInlineObjects, prepareSpec, REF, simplify } from '../dist/spec.js'

type Json = Record<string, any>

const text = (): Json => ({ type: 'string' })
const count = (): Json => ({ type: 'number' })

function anonymous(extra: Json = {}): Json {
  return { type: 'object', properties: { key: text() }, ...extra }
}

/** The schemas `simplify` looks up by name. */
function known(): Json {
  return {
    Known: {
      properties: {
        signing_secret: text(),
        custom_headers: text(),
        client_secret: text(),
      },
    },
    BillingAppStripeCreateCheckoutSessionResult: {
      properties: { url: text() },
    },
    BillingAppStripeCreateCustomerPortalSessionResult: {
      properties: { url: text() },
    },
    PageMeta: {
      properties: { number: count(), size: count(), total: count() },
    },
    CursorMetaPage: { properties: { size: count() } },
  }
}

function simplified(schemas: Json = {}): Json {
  const all = { ...known(), ...schemas }
  simplify(all)
  return all
}

describe('hoisting inline objects', () => {
  it('names the anonymous objects of a list and a map after their owner', () => {
    const schemas: Json = {
      Addon: {
        properties: {
          customers: { type: 'array', items: anonymous() },
          plan: { type: 'object', additionalProperties: anonymous() },
        },
      },
    }

    hoistInlineObjects(schemas)

    expect(schemas.Addon.properties.customers.items).toEqual({
      $ref: `${REF}AddonCustomers`,
    })
    expect(schemas.Addon.properties.plan.additionalProperties).toEqual({
      $ref: `${REF}AddonPlan`,
    })
  })

  it('keeps read-only and nullable on the property of an anonymous object', () => {
    const schemas: Json = {
      Cost: {
        properties: {
          resolved: anonymous({ readOnly: true, nullable: true }),
        },
      },
    }

    hoistInlineObjects(schemas)

    expect(schemas.Cost.properties.resolved).toEqual({
      allOf: [{ $ref: `${REF}CostResolved` }],
      nullable: true,
      readOnly: true,
    })
    expect(schemas.CostResolved).toEqual(anonymous())
  })

  it('stops when the name of an anonymous object is taken', () => {
    const schemas: Json = {
      Addon: { properties: { plan: anonymous() } },
      AddonPlan: anonymous(),
    }

    expect(() => hoistInlineObjects(schemas)).toThrow(/AddonPlan/)
  })
})

describe('simplifying schemas', () => {
  it('hides secrets behind a reference, in a list and in a map', () => {
    const password = (): Json => ({ type: 'string', format: 'password' })
    const fields: Json = {
      shared: { allOf: [{ $ref: `${REF}ApiSecret` }] },
      listed: { type: 'array', items: password() },
      mapped: { type: 'object', additionalProperties: password() },
      plain: text(),
    }

    simplified({ ApiSecret: password(), Install: { properties: fields } })

    expect(
      Object.keys(fields).filter((key) => fields[key].repr === false),
    ).toEqual(['shared', 'listed', 'mapped'])
  })

  it('stops when the document no longer has a secret property', () => {
    const schemas = known()
    delete schemas.Known.properties.signing_secret

    expect(() => simplify(schemas)).toThrow(/signing_secret/)
  })

  it('marks only a field the API can clear as nullable', () => {
    const fields: Json = {
      direct: { type: 'string', nullable: true },
      shared: { $ref: `${REF}Clearable` },
      read_only: {
        type: 'string',
        nullable: true,
        json_schema_extra: { readOnly: true },
      },
      plain: text(),
    }

    simplified({
      Clearable: { type: 'string', nullable: true },
      Update: { properties: fields },
    })

    expect(
      Object.fromEntries(
        Object.entries(fields).map(([key, field]) => [
          key,
          field.json_schema_extra,
        ]),
      ),
    ).toEqual({
      direct: { nullable: true },
      shared: { nullable: true },
      read_only: { readOnly: true, nullable: true },
      plain: undefined,
    })
  })

  it('types page counts as whole numbers', () => {
    const schemas = simplified()

    expect(
      [
        schemas.PageMeta.properties.number,
        schemas.PageMeta.properties.size,
        schemas.PageMeta.properties.total,
        schemas.CursorMetaPage.properties.size,
      ].map((property) => property.type),
    ).toEqual(['integer', 'integer', 'integer', 'integer'])
  })

  it('opens enums but keeps the tag of a union variant closed', () => {
    const schemas = simplified({
      Charge: {
        discriminator: { propertyName: 'type' },
        oneOf: [{ $ref: `${REF}Flat` }],
      },
      Flat: {
        type: 'object',
        properties: {
          type: { type: 'string', enum: ['flat'] },
          cadence: { type: 'string', enum: ['month', 'year'] },
        },
      },
    })

    expect(schemas.Flat.properties).toEqual({
      type: { type: 'string', enum: ['flat'] },
      cadence: {
        anyOf: [
          { type: 'string', enum: ['month', 'year'] },
          { type: 'string' },
        ],
      },
    })
  })

  it('drops the default of an optional field and keeps it on a required one', () => {
    const schemas = simplified({
      Plan: {
        required: ['version'],
        properties: {
          version: { type: 'integer', default: 1, minimum: 1 },
          currency: { type: 'string', default: 'USD', example: 'EUR' },
        },
      },
    })

    expect(schemas.Plan.properties).toEqual({
      version: { type: 'integer', default: 1 },
      currency: { type: 'string' },
    })
  })
})

describe('preparing the document', () => {
  it('strips a name prefix only where the short name is free, and flags read-only request fields', () => {
    const spec: Json = {
      paths: {
        '/meters': {
          post: {
            requestBody: {
              content: {
                'application/json': {
                  schema: { $ref: `${REF}MeteringMeter` },
                },
              },
            },
          },
        },
      },
      components: {
        schemas: {
          ...known(),
          MeteringMeter: {
            type: 'object',
            properties: {
              id: { type: 'string', readOnly: true },
              app: { $ref: `${REF}BillingApp` },
            },
          },
          BillingApp: { type: 'object', properties: { id: text() } },
          App: { type: 'object', properties: { id: text() } },
        },
      },
    }

    prepareSpec(spec, ['Billing', 'Metering'])

    const { schemas } = spec.components
    expect(Object.keys(schemas)).toContain('BillingApp')
    expect(Object.keys(schemas)).not.toContain('MeteringMeter')
    expect(schemas.Meter.properties).toEqual({
      id: {
        type: 'string',
        readOnly: true,
        json_schema_extra: { readOnly: true },
      },
      app: { $ref: `${REF}BillingApp` },
    })
    expect(
      spec.paths['/meters'].post.requestBody.content['application/json'].schema,
    ).toEqual({ $ref: `${REF}Meter` })
    expect(Object.keys(schemas)).toContain(
      'AppStripeCreateCheckoutSessionResult',
    )
  })
})
