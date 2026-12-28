import { createComponent, Output, render } from '@alloy-js/core'
import { describe, expect, it } from 'vitest'
import { fieldName, ModelsFile, orderSchemas } from '../dist/models.js'
import { REF } from '../dist/spec.js'

type Json = Record<string, any>

const ref = (name: string): Json => ({ $ref: REF + name })
const object = (properties: Json = {}, extra: Json = {}): Json => ({
  type: 'object',
  properties,
  ...extra,
})

/** `models.py` as the emitter writes it, before ruff formats it. */
function renderModels(schemas: Json): string {
  const directory = render(
    createComponent(Output, {
      printWidth: 1000,
      children: createComponent(ModelsFile, { schemas }),
    }),
  )
  const [file] = directory.contents
  if (file?.kind !== 'file' || !('contents' in file)) {
    throw new Error('models.py was not rendered')
  }
  return file.contents
}

/** The module without the header and the imports. */
function declarations(schemas: Json): string {
  const source = renderModels(schemas)
  return source.slice(source.indexOf('variant_tag\n') + 'variant_tag\n'.length)
}

describe('field names', () => {
  it.each([
    ['name', 'name'],
    ['from', 'from_'],
    ['schema', 'schema_'],
    ['model_config', 'model_config_'],
    ['$eq', 'field_eq'],
    ['_links', 'field_links'],
    ['2fa', 'field_2fa'],
    ['content-type', 'content_type'],
    ['date', 'date_'],
    ['list', 'list_'],
    ['annotations', 'annotations'],
  ])('writes the property %s as %s', (wireName, expected) => {
    expect(fieldName(wireName)).toBe(expected)
  })
})

describe('ordering schemas', () => {
  it('places a schema after the schemas it names and keeps the document order otherwise', () => {
    const { order, rebuild } = orderSchemas({
      Invoice: object({ customer: ref('Customer'), lines: ref('Lines') }),
      Address: object(),
      Lines: { type: 'array', items: ref('Line') },
      Customer: object({ address: ref('Address') }),
      Line: object(),
    })

    expect(order).toEqual(['Address', 'Customer', 'Line', 'Lines', 'Invoice'])
    expect(rebuild).toEqual([])
  })

  it('rebuilds a class that names itself', () => {
    const { order, rebuild } = orderSchemas({
      Filter: object({ and: { type: 'array', items: ref('Filter') } }),
      Plain: object(),
    })

    expect(order).toEqual(['Filter', 'Plain'])
    expect(rebuild).toEqual(['Filter'])
  })

  it('breaks a reference cycle at a class whose bases are placed, and rebuilds it', () => {
    const { order, rebuild } = orderSchemas({
      Child: { allOf: [ref('Parent'), object({ parent: ref('Parent') })] },
      Parent: object({ children: { type: 'array', items: ref('Child') } }),
    })

    expect(order).toEqual(['Parent', 'Child'])
    expect(rebuild).toEqual(['Parent'])
  })

  it('stops on a reference cycle without a class', () => {
    expect(() =>
      orderSchemas({
        Tree: { type: 'array', items: ref('Forest') },
        Forest: { type: 'array', items: ref('Tree') },
      }),
    ).toThrow(/reference cycle: Tree, Forest/)
  })
})

describe('models module', () => {
  it('writes every kind of field', () => {
    expect(
      declarations({
        Meter: object(
          {
            id: { type: 'string', description: 'The ID.\n\nRead only.' },
            from: { type: 'string', format: 'date-time' },
            created: { type: 'string', format: 'date', nullable: true },
            kind: { type: 'string', enum: ['meter'] },
            version: { type: 'integer', default: 1 },
            labels: {
              type: 'object',
              additionalProperties: { type: 'string' },
            },
            values: { type: 'array', items: {} },
            ratio: { type: 'number' },
            unit: {
              anyOf: [{ type: 'string', enum: ['a', 'b'] }, { type: 'string' }],
            },
            secret: {
              type: 'string',
              repr: false,
              deprecated: true,
              json_schema_extra: { nullable: true },
              nullable: true,
            },
          },
          {
            required: ['id', 'kind', 'version', 'created'],
            description: 'A meter.',
          },
        ),
      }),
    ).toMatchInlineSnapshot(`
      "
      class Meter(Model):
          """
          A meter.
          """
          id: str
          """
          The ID.

          Read only.
          """
          from_: Annotated[AwareDatetime | None, Field(alias="from")] = None
          created: date | None
          kind: Literal["meter"] = "meter"
          version: int = 1
          labels: dict[str, str] | None = None
          values: list[Any] | None = None
          ratio: float | None = None
          unit: Literal["a", "b"] | str | None = None
          secret: Annotated[str | None, Field(deprecated=True, json_schema_extra={"nullable": True}, repr=False)] = None
      "
    `)
  })

  it('writes aliases, classes with bases and open unions', () => {
    expect(
      declarations({
        Usage: object(
          { type: { type: 'string', enum: ['usage'] } },
          { required: ['type'] },
        ),
        Charge: {
          discriminator: { propertyName: 'type' },
          oneOf: [ref('Flat'), ref('Usage')],
          description: 'A charge.',
        },
        Flat: object({ type: { type: 'string', enum: ['flat', 'flat_fee'] } }),
        NotFound: {
          allOf: [ref('BaseError'), object({ status: {}, detail: {} })],
        },
        BaseError: object(
          {
            status: { type: 'integer', description: 'The HTTP status.' },
            detail: { type: 'string', description: 'More.' },
          },
          { required: ['status'] },
        ),
        Labels: {
          type: 'object',
          additionalProperties: { type: 'string' },
          description: 'Labels of a resource.',
        },
        Empty: { type: 'object' },
        Node: object({ next: ref('Node') }),
      }),
    ).toMatchInlineSnapshot(`
      "
      class Usage(Model):
          type: Literal["usage"] = "usage"



      class Flat(Model):
          type: Literal["flat", "flat_fee"] | None = None



      class BaseError(Model):
          status: int
          """
          The HTTP status.
          """
          detail: str | None = None
          """
          More.
          """



      Labels = TypeAliasType("Labels", dict[str, str])
      """
      Labels of a resource.
      """


      class Empty(Model):
          pass



      class Node(Model):
          next: Node | None = None



      Charge = TypeAliasType("Charge", Annotated[Annotated[Flat, Tag("flat")] | Annotated[Flat, Tag("flat_fee")] | Annotated[Usage, Tag("usage")] | Annotated[UnknownVariant, Tag(UNKNOWN_VARIANT)], Discriminator(variant_tag("type", "flat", "flat_fee", "usage"))])
      """
      A charge.
      """


      class NotFound(BaseError):
          status: int
          """
          The HTTP status.
          """
          detail: str | None = None
          """
          More.
          """



      Node.model_rebuild()
      "
    `)
  })

  it('writes the own fields of a model that extends another, with what every base says about them', () => {
    expect(
      declarations({
        Base: object(
          { status: { type: 'integer', description: 'The HTTP status.' } },
          { required: ['status'] },
        ),
        Mid: { type: 'object', allOf: [ref('Base')] },
        Leaf: {
          type: 'object',
          allOf: [ref('Mid')],
          properties: { status: {}, tier: { type: 'string' } },
          required: ['tier'],
        },
      }),
    ).toMatchInlineSnapshot(`
      "
      class Base(Model):
          status: int
          """
          The HTTP status.
          """



      class Mid(Base):
          pass



      class Leaf(Mid):
          status: int
          """
          The HTTP status.
          """
          tier: str
      "
    `)
  })

  it('lets a reference to a nullable class take None', () => {
    expect(
      declarations({
        Bar: object(),
        MaybeBar: { allOf: [ref('Bar')], nullable: true },
        Foo: object(
          { required: ref('MaybeBar'), optional: ref('MaybeBar') },
          { required: ['required'] },
        ),
      }),
    ).toContain(
      [
        '    required: MaybeBar | None',
        '    optional: MaybeBar | None = None',
      ].join('\n'),
    )
  })

  it('writes a map of any value', () => {
    expect(
      declarations({
        Metadata: { type: 'object', additionalProperties: true },
      }),
    ).toContain('Metadata = TypeAliasType("Metadata", dict[str, Any])')
  })

  it('keeps a description from ending its docstring', () => {
    expect(
      declarations({
        Quoted: object({}, { description: 'Ends with """ and a backslash \\' }),
      }),
    ).toContain('    Ends with \\"\\"\\" and a backslash \\\\\n')
  })

  it('stops on a discriminator without variants', () => {
    expect(() =>
      renderModels({
        Pet: object(
          { kind: { type: 'string' } },
          { discriminator: { propertyName: 'kind' } },
        ),
      }),
    ).toThrow(/no Python type for schema .*"discriminator"/)
  })

  it.each([
    ['a keyword', { class: object() }, /class/],
    ['an imported name', { Field: object() }, /Field/],
    ['not an identifier', { 'Page.Meta': object() }, /Page\.Meta/],
  ])('stops on a schema name that is %s', (_, schemas, message) => {
    expect(() => renderModels(schemas)).toThrow(message)
  })

  it('stops on two properties that map to one field', () => {
    expect(() =>
      renderModels({ Filter: object({ $eq: {}, _eq: {} }) }),
    ).toThrow(/two properties of Filter map to the field field_eq/)
  })

  it('stops on a union variant without the discriminator', () => {
    expect(() =>
      renderModels({
        Charge: {
          discriminator: { propertyName: 'type' },
          oneOf: [ref('Flat')],
        },
        Flat: object({ amount: { type: 'string' } }),
      }),
    ).toThrow(/Flat does not declare the discriminator type/)
  })
})
