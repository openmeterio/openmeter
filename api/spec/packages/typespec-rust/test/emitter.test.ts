import { describe, expect, it } from 'vitest'
import { renderCrate } from '../dist/emitter.js'
import type { RustEmitterOptions } from '../dist/lib.js'
import { compile } from './compile.js'

/** The generated crate without line breaks, as rustfmt has not run yet. */
async function crate(
  operations: string,
  types = '',
  options: RustEmitterOptions = {},
) {
  const program = await compile(operations, types)
  const rendered = await renderCrate(program, options)
  const files = (path: string) =>
    (rendered.get(path) ?? '')
      .replace(/\s*\/\/\/ ?/g, ' /// ')
      .replace(/\s+/g, ' ')
      .replace(/\( (&self[^()]*), \)/g, '($1)')
  return {
    files,
    models: files('src/models/things.rs'),
    resources: files('src/resources/things.rs'),
    blocking: files('src/blocking/resources.rs'),
  }
}

/** The models of an API with one request that contains `Subject`. */
async function sent(types: string, options?: RustEmitterOptions) {
  const operation = '/** Creates. */ @post create(@body body: Subject): void;'
  return (await crate(operation, types, options)).models
}

/** The models of an API with one response that contains `Subject`. */
async function received(types: string, options?: RustEmitterOptions) {
  const operation = '/** Gets. */ @get get(): Subject;'
  return (await crate(operation, types, options)).models
}

describe('fields', () => {
  it('takes required fields in new and gives optional ones a setter', async () => {
    const models = await sent('model Subject { id: string; size?: int32 }')

    expect(models).toContain(
      '#[serde(skip_serializing_if = "Option::is_none")] pub size: Option<i32>,',
    )
    expect(models).toContain('pub fn new(id: impl Into<String>) -> Self')
    expect(models).toContain('pub fn size(mut self, size: i32) -> Self')
  })

  it('gives a type that only a response contains no constructor and no Default', async () => {
    const subject = 'model Subject { id?: string }'

    const response = await received(subject)
    expect(response).toContain('pub struct Subject')
    expect(response).not.toMatch(/impl Subject|Default/)
    expect(await sent(subject)).toContain('Default')
  })

  it('tells null from absent in a request', async () => {
    const subject =
      'model Subject { name?: string | null; note: string | null }'

    const request = await sent(subject)
    expect(request).toContain('pub name: Option<Option<String>>,')
    expect(request).toContain(
      'deserialize_with = "crate::support::double_option"',
    )
    expect(request).toContain(
      'pub fn name(mut self, name: impl Into<Option<String>>) -> Self { self.name = Some(name.into());',
    )
    expect(request).toContain('pub fn new(note: Option<String>) -> Self')

    expect(await received(subject)).toContain('pub name: Option<String>,')
  })

  it('refuses a NaN in a request', async () => {
    const subject = 'model Subject { amount: float64; limit?: float64 }'

    const request = await sent(subject)
    expect(request).toContain('serialize_with = "crate::support::finite"')
    expect(request).toContain(
      'serialize_with = "crate::support::finite_option"',
    )
    expect(await received(subject)).not.toContain('finite')
  })

  it.each([
    'model Subject { values?: float64[] }',
    'model Subject { values?: Record<float64> }',
    'model Subject { values?: float64 | null }',
  ])('stops where nothing refuses a NaN: %s', async (subject) => {
    await expect(sent(subject)).rejects.toThrow(
      'Subject.values: nothing stops a NaN',
    )
    expect(await received(subject)).toContain('f64')
  })

  it('reads a list the server never filled as empty', async () => {
    const subject = 'model Subject { items: string[] }'

    expect(await received(subject)).toContain('crate::support::null_as_empty')
    expect(await sent(subject)).not.toContain('null_as_empty')
  })

  it('reads a read-only field and never sends it', async () => {
    const models = await sent(
      'model Subject { @visibility(Lifecycle.Read) id: string; name: string }',
    )

    expect(models).toContain(
      '#[serde(skip_serializing)] pub id: Option<String>,',
    )
    expect(models).toContain('pub fn new(name: impl Into<String>) -> Self')
  })

  it('fills in the only value of a field and a default', async () => {
    const models = await sent(
      'model Subject { type: "flat"; count: int32 = 3; amount: string }',
    )

    expect(models).toContain('pub r#type: SubjectType,')
    expect(models).toContain('pub fn new(amount: impl Into<String>) -> Self')
    expect(models).toContain('r#type: "flat".into(), count: 3,')
    expect(models).toContain('/// Sets `count` in place of the default, `3`.')
  })

  it('stops at a default that has no Rust value', async () => {
    await expect(
      sent(
        'model Subject { time: utcDateTime = utcDateTime.fromISO("2026-01-01T00:00:00Z") }',
      ),
    ).rejects.toThrow('Subject.time: there is no Rust value for the default')
  })

  it('gives an optional or nullable constant an enum and no default', async () => {
    const models = await sent('model Subject { kind?: "json" | null }')

    expect(models).toContain('SubjectKind { /// `json` Json = "json", }')
    expect(models).toContain('pub kind: Option<Option<SubjectKind>>,')
    expect(models).toContain('kind: None,')
  })

  it('takes free-form JSON as a value, so that NaN cannot turn into null', async () => {
    const models = await sent(
      'model Subject { value: unknown; extra?: unknown; more?: Record<unknown> }',
    )

    expect(models).toContain('pub fn new(value: Value) -> Self')
    expect(models).toContain('pub fn extra(mut self, extra: Value) -> Self')
    expect(models).toContain('serde_json::Map<String, Value>')
  })

  it('writes nullable items and map values as options', async () => {
    const models = await received(
      'model Subject { list: (string | null)[]; map: Record<string | null> }',
    )

    expect(models).toContain('pub list: Vec<Option<String>>,')
    expect(models).toContain('pub map: BTreeMap<String, Option<String>>,')
  })

  it('renames a field that cannot have its wire name', async () => {
    const models = await received(
      'model Subject { self: string; type: string; fooBar: string }',
    )

    expect(models).toContain('#[serde(rename = "self")] pub self_: String,')
    expect(models).toContain('pub r#type: String,')
    expect(models).not.toContain('rename = "type"')
    expect(models).toContain('#[serde(rename = "fooBar")] pub foo_bar: String,')
  })

  it('leaves out what a response never has', async () => {
    const models = await received(
      'model Subject { id: string; @visibility(Lifecycle.Create) password: string }',
    )

    expect(models).not.toContain('password')
  })

  it('leaves out a property of type never', async () => {
    expect(
      await received('model Subject { id: string; gone: never }'),
    ).not.toContain('gone')
  })

  it('holds every value of an integer', async () => {
    const models = await received(
      'model Subject { a: uint64; b: uint16; c: int8 }',
    )

    expect(models.match(/pub \w: \w+/g)).toEqual([
      'pub a: u64',
      'pub b: u16',
      'pub c: i8',
    ])
  })

  it('stops at a field that one of its requests does not accept', async () => {
    const subject =
      'model Subject { @visibility(Lifecycle.Read, Lifecycle.Create) key: string; name?: string }'
    const create = '/** Creates. */ @post create(@body body: Subject): void;'
    const update =
      '/** Updates. */ @patch update(@path id: string, @body body: Subject): void;'

    expect((await crate(create, subject)).models).toContain('pub key: String,')
    await expect(crate(create + update, subject)).rejects.toThrow(
      'Subject.key: patch /things/{id} does not accept it',
    )
  })

  it.each([
    [
      '@visibility(Lifecycle.Create) password: string',
      'Subject.password: a request needs it and a response never has it',
    ],
    [
      '@visibility(Lifecycle.Read) id: string',
      'Subject.id: a response always has it and a request never does',
    ],
  ])(
    'stops at a required field that only one side of a shared model has: %s',
    async (property, reason) => {
      await expect(
        crate(
          '/** Creates. */ @post create(@body body: Subject): Subject;',
          `model Subject { name: string; ${property} }`,
        ),
      ).rejects.toThrow(reason)
    },
  )

  it.each([
    'model Subject { id: string; ...Record<string> }',
    'model Open is Record<string>; model Subject extends Open { id: string }',
  ])('stops at a model that allows other properties: %s', async (subject) => {
    await expect(received(subject)).rejects.toThrow(
      'Subject has properties besides those it lists',
    )
  })

  it('stops at a model that stands for the ones that extend it', async () => {
    await expect(
      received(`
        @discriminator("kind") model Pet { name: string }
        model Cat extends Pet { kind: "cat"; lives: int32 }
        model Subject { pet: Pet }`),
    ).rejects.toThrow('Pet stands for the models that extend it')
  })

  it.each([
    ['@encode("unixTimestamp", int32) at: utcDateTime', 'unixTimestamp'],
    ['wait: Wait', 'seconds'],
    ['@encode(string) total: int64', 'a value written as string'],
  ])(
    'stops at an encoding it has no type for: %s',
    async (property, encoding) => {
      await expect(
        received(`
        @encode("seconds", int32) scalar Seconds extends duration;
        scalar Wait extends Seconds;
        model Subject { ${property} }`),
      ).rejects.toThrow(`there is no Rust type for ${encoding}`)
    },
  )

  it('reads the counts of a page from any JSON number', async () => {
    const models = await received(
      'model PageMeta { number: numeric } model Subject { meta: PageMeta }',
    )

    expect(models).toContain(
      '#[serde(deserialize_with = "crate::support::count")] pub number: u64,',
    )
  })

  it('stops when two properties get one field name', async () => {
    await expect(
      received('model Subject { fooBar: string; foo_bar: string }'),
    ).rejects.toThrow('two members of Subject get the same Rust name')
  })

  it('describes a field with the next best text', async () => {
    const models = await received(`
      /** Texts to find it by. */ model Labels is Record<string>;
      /** Who owns it. */ model Owner { id: string }
      model Subject {
        /** Its own text. */ own: string;
        @summary("Labels") labels: Labels;
        other: Owner;
        bare: string;
        #deprecated "Use own"
        /** Old. */ old: string;
      }`)

    expect(models).toContain('/// Its own text. pub own')
    expect(models).toContain('/// Texts to find it by. #[serde(')
    expect(models).toContain('/// Who owns it. pub other')
    expect(models).toContain(
      '/// The API description says nothing about this field. pub bare',
    )
    expect(models).toContain('/// Old. /// /// Deprecated in the API. pub old')
  })
})

describe('credentials', () => {
  it.each([
    '@secret api_key: string',
    'api_key: Secret',
    'api_key: Derived',
    'api_key?: Secret | null',
    'api_key: Secret[]',
    'api_key: Record<Secret[]>',
    '@format("password") api_key: string',
  ])('stay out of Debug output: %s', async (property) => {
    const models = await received(`
      @secret scalar Secret extends string;
      scalar Derived extends Secret;
      model Subject { name: string; ${property} }`)

    expect(models).toContain('.field("api_key", &crate::support::Redacted)')
    expect(models).toContain('.field("name", &self.name)')
    expect(models).not.toContain('derive(Debug')
  })

  it('come from the options too, for one type or for all', async () => {
    const types =
      'model Other { url: string } model Subject { url: string; token: string; other: Other }'
    const models = await received(types, {
      'secret-properties': ['token', 'Other.url'],
    })

    expect(models).toContain('.field("token", &crate::support::Redacted)')
    expect(models).toContain('.field("url", &self.url)')
    expect(models).toContain('.field("url", &crate::support::Redacted)')
  })

  it('stop the emitter when an option matches nothing any more', async () => {
    await expect(
      received('model Subject { id: string }', {
        'secret-properties': ['Subject.url'],
      }),
    ).rejects.toThrow(
      'no property matches these secret-properties: Subject.url',
    )
  })
})

describe('unions', () => {
  const prices = `
    @discriminated(#{ envelope: "none", discriminatorPropertyName: "type" })
    union Price { flat: PriceFlat, unit: PriceUnit }
    model PriceUnit { type: "unit" }
  `

  it('lists tagged variants by tag, and the variants write the tag', async () => {
    const models = await sent(`${prices}
      model PriceFlat { type: "flat"; amount: string }
      model Subject { price: Price }`)

    expect(models).toContain(
      'Price by "type" { /// `flat` Flat(PriceFlat) = "flat",',
    )
    expect(models).toContain('#[serde(tag = "type", rename = "flat")]')
    expect(models).not.toContain('PriceFlatType')
  })

  it.each([
    ['type?: "flat"', 'PriceFlat does not fix type to flat'],
    [
      '@encodedName("application/json", "kind") type: "flat"',
      'PriceFlat does not fix type to flat',
    ],
    ['@visibility(Lifecycle.Read) type: "flat"', 'its tag type is read-only'],
  ])(
    'stops at a variant whose tag cannot be relied on: %s',
    async (tag, message) => {
      await expect(
        sent(
          `${prices} model PriceFlat { ${tag} } model Subject { price: Price }`,
        ),
      ).rejects.toThrow(message)
    },
  )

  it('stops at a variant that two unions tell apart by different properties', async () => {
    await expect(
      sent(`${prices}
        model PriceFlat { type: "flat"; kind: "fixed" }
        @discriminated(#{ envelope: "none", discriminatorPropertyName: "kind" })
        union Cost { fixed: PriceFlat }
        model Subject { price: Price; cost: Cost }`),
    ).rejects.toThrow('two unions tell PriceFlat apart by different properties')
  })

  it('stops at a union member without a tag value', async () => {
    await expect(
      received(`
        @discriminated(#{ envelope: "none" }) union Price { flat: PriceFlat, PriceOther }
        model PriceFlat { kind: "flat" }
        model PriceOther { amount: string }
        model Subject { price: Price }`),
    ).rejects.toThrow('Price has a member without a tag value')
  })

  it('stops at a union that wraps its members in an envelope', async () => {
    await expect(
      received(`
        @discriminated union Price { flat: PriceFlat }
        model PriceFlat { amount: string }
        model Subject { price: Price }`),
    ).rejects.toThrow('Price wraps its members in an envelope')
  })

  it('stops at a union whose first member would take the values of the second', async () => {
    await expect(
      received(`
        enum Day { monday } enum Month { may }
        union When { Day, Month }
        model Subject { when: When }`),
    ).rejects.toThrow('When: its first member would take every string')
  })

  it('stops at two enum values with one variant name', async () => {
    await expect(
      received('enum Size { "a-b", "a_b" } model Subject { size: Size }'),
    ).rejects.toThrow('Size')
  })

  it('writes a filter as its object of operators', async () => {
    const filter =
      'union KeyFilter { string, { eq?: string } } model Subject { key: KeyFilter }'

    expect(await sent(filter)).toContain(
      'pub struct KeyFilter { /// The API description says nothing about this field.',
    )
    await expect(received(filter)).rejects.toThrow(
      'KeyFilter is a bare value or an object, and a response can contain it',
    )
  })

  it('writes a union of strings as its enum, which keeps unknown strings', async () => {
    const models = await received(`
      scalar Custom extends string;
      enum Known { day, month }
      union Interval { string, Known }
      union Code { string, Custom }
      model Subject { interval: Interval; code: Code }`)

    expect(models).toContain('pub interval: Known,')
    expect(models).toContain('Known { /// `day` Day = "day",')
    expect(models).toContain('pub code: String,')
  })

  it('tries a point in time before an enum that takes any string', async () => {
    const models = await sent(`
      enum When { immediate }
      union Timing { When, utcDateTime }
      model Subject { timing: Timing }`)

    expect(models).toContain(
      'pub enum Timing { /// A point in time. DateTime(DateTime<Utc>), /// A [`When`]. When(When),',
    )
    expect(models).toContain('impl From<DateTime<Utc>> for Timing')
    expect(models).not.toContain('Box')
  })

  const owner = (whole: string) => `
    model Owner { id: string; ${whole} }
    model OwnerReference { id: string }
    union OwnerOrReference { Owner, OwnerReference }
    model Subject { owner: OwnerOrReference }`

  it('tells an object from its reference by the fields only the object has', async () => {
    const models = await received(
      owner('name: string; created_at: string; note?: string'),
    )

    expect(models).toContain('Owner(Box<Owner>),')
    expect(models).toContain('Self::Owner(Box::new(value))')
    expect(models).toContain('if ["created_at", "name"].iter().all(')
    expect(models).toContain('.map(Self::Owner)')
    expect(models).toContain(
      'Ok(reference) => Self::OwnerReference(reference),',
    )
  })

  it('stops when an object looks like its reference', async () => {
    await expect(received(owner('name?: string'))).rejects.toThrow(
      'OwnerOrReference: Owner requires no field that OwnerReference lacks',
    )
  })

  it('stops at a union it has no rule for', async () => {
    await expect(
      received(`
        model A { a: string } model B { b: string } model C { c: string }
        union Any { A, B, C }
        model Subject { any: Any }`),
    ).rejects.toThrow('Any: no rule tells its members apart')
  })
})

describe('type names', () => {
  it('drops a prefix, and stops when the short name is taken', async () => {
    const options = { 'strip-name-prefixes': ['Billing'] }
    const plan = 'model BillingPlan { id: string }'

    expect(
      await received(`${plan} model Subject { plan: BillingPlan }`, options),
    ).toContain('pub struct Plan {')
    await expect(
      received(
        `${plan} model Plan { id: string } model Subject { a: BillingPlan; b: Plan }`,
        options,
      ),
    ).rejects.toThrow('two different types get the Rust name Plan')
  })

  it('takes an ordinary name that ends like a renamed duplicate', async () => {
    expect(
      await received('model Subject { /** Use tier_2. */ address_2: string }'),
    ).toContain('/// Use tier_2. pub address_2: String,')
  })

  it('names an anonymous type after the property that holds it', async () => {
    const models = await received(`model Subject {
      /** Where it came from. */ source: { id: string };
      parts: { size: int32 }[];
      sources: Record<{ @secret token: string }>;
    }`)

    expect(models).toContain('/// Where it came from. #[derive(')
    expect(models).toContain('pub struct SubjectSource {')
    expect(models).toContain('pub parts: Vec<SubjectPartsItem>,')
    expect(models).toContain(
      'pub sources: BTreeMap<String, SubjectSourcesValue>,',
    )
    expect(models).toContain('.field("token", &crate::support::Redacted)')
  })

  it.each([
    'model SubjectSource { a: string } model Subject { source: { b: string }; other: SubjectSource }',
    'model Option { a: string } model Subject { option: Option }',
    `model List<T> { data: T } model A { a: string } model B { b: string }
     model Subject { a: List<A>; b: List<B> }`,
  ])('stops when two types get one name: %s', async (types) => {
    await expect(received(types)).rejects.toThrow(
      'two different types get the Rust name',
    )
  })
})

describe('services', () => {
  const page = `
    model PageMeta { number: integer; size: integer; total?: integer }
    model Meta { page: PageMeta }
    model Subject { id: string }
    model Page { data: Subject[]; meta: Meta }`

  it('writes a list, its pager and their blocking twins', async () => {
    const { models, resources, blocking } = await crate(
      `/** Lists. */ @operationId("list-things") @get list(
        @query(#{ style: "deepObject", explode: true }) page?: { size?: integer; number?: integer },
        @query(#{ style: "deepObject", explode: true }) filter?: { id?: string },
      ): Page;`,
      page.replace('total?: integer', ''),
    )

    expect(models).toContain('pub struct ListThingsParams {')
    expect(models).toContain('pub page: Option<PageParams>,')
    expect(models).toContain('pub struct ListThingsParamsFilter {')
    expect(resources).toContain(
      'pub async fn list(&self, params: &models::ListThingsParams) -> Result<models::Page, Error>',
    )
    expect(resources).toContain(
      'pub fn list_all(&self, params: &models::ListThingsParams) -> Pager<models::Subject>',
    )
    expect(resources).toContain('Pager::numbered(params.page.clone()')
    expect(blocking).toContain('self.runtime.block_on(self.inner.list(params))')
    expect(blocking).toContain(
      'Pager::new(self.runtime.clone(), self.inner.list_all(params))',
    )
  })

  it('gives each operation its own parameters, even if another takes the same', async () => {
    const query =
      '@query(#{ style: "deepObject", explode: true }) page?: { size?: integer; number?: integer }'
    const { models } = await crate(
      `/** Lists. */ @operationId("list-things") @get list(${query}): Page;
      /** Lists some. */ @operationId("list-some-things") @route("/some") @get some(${query}): Page;`,
      page.replace('total?: integer', ''),
    )

    expect(models).toContain('pub struct ListThingsParams {')
    expect(models).toContain('pub struct ListSomeThingsParams {')
  })

  it('follows a cursor, and writes no pager where a page has more than its items', async () => {
    const { models, resources } = await crate(
      `/** Lists. */ @get list(
        @query(#{ style: "deepObject", explode: true }) page?: { size?: integer; after?: string; before?: string },
      ): Page;
      /** Queries. */ @route("/query") @get query(
        @query(#{ style: "deepObject", explode: true }) page?: { size?: integer; number?: integer },
      ): PageWithWarning;`,
      `model Subject { id: string }
       model Page { data: Subject[]; meta: { page: { size: integer } } }
       model PageWithWarning { ...Page; warning: string }`,
    )

    expect(models).toContain('pub page: Option<CursorPageParams>,')
    expect(resources).toContain('Pager::cursor(params.page.clone()')
    expect(resources).not.toContain('query_all')
  })

  it('writes sort as a type of its own and a comma-delimited list as a string, under their HTTP names', async () => {
    const { models } = await crate(`/** Lists. */ @get list(
      @query("sort") orderBy?: { by: string },
      @query("page_size") pageSize?: int32,
      @query(#{ style: "deepObject", explode: true }) filter?: {
        @encode(ArrayEncoding.commaDelimited) id?: string[];
      },
    ): void;`)

    expect(models).toContain('use crate::{Sort};')
    expect(models).toContain('pub sort: Option<Sort>,')
    expect(models).toContain('pub page_size: Option<i32>,')
    expect(models).toContain('pub id: Option<String>,')
    expect(models).not.toMatch(/orderBy|pageSize/)
  })

  it('takes one or many in a body', async () => {
    const { resources } = await crate(
      '/** Sends. */ @post send(@body body: Subject | Subject[]): void;',
      'model Subject { id: string }',
    )

    expect(resources).toContain('request: &OneOrMany<models::Subject>')
  })

  it('puts a type that two tags use in the shared module', async () => {
    const { files, models } = await crate(
      '/** Gets. */ @get get(): Subject;',
      `model Subject { id: string }
       namespace Others { interface Operations { /** Gets. */ @get get(): Subject } }
       namespace Test {
         @route("/others") @tag("Others") interface Others extends global.Others.Operations {}
       }`,
    )

    expect(files('src/models/shared.rs')).toContain('pub struct Subject {')
    expect(models).toBe('')
  })

  it.each([
    [
      '@post send(@header contentType: "application/x-www-form-urlencoded", @body body: Subject): void',
      'no body can be application/x-www-form-urlencoded',
    ],
    [
      '@get get(): Subject | { @statusCode _: 204 }',
      '/things: a success can come without its body',
    ],
    [
      '@get get(): { @header contentType: "application/problem+json"; @body body: Subject }',
      'the crate does not read application/problem+json',
    ],
    [
      '@post @route("/{request}") send(@path request: string, @body body: Subject): void',
      '/things/{request}: two arguments get the same Rust name',
    ],
  ])(
    'stops at a body the crate cannot handle: %s',
    async (operation, message) => {
      await expect(
        crate(`/** Calls. */ ${operation};`, 'model Subject { id: string }'),
      ).rejects.toThrow(message)
    },
  )

  it('fills in path parameters and sends an optional body', async () => {
    const { resources } = await crate(
      `/** Cancels. */ @route("/{thingId}/cancel") @post cancel(
        @path thingId: string, @body body?: Subject,
      ): void;`,
      'model Subject { reason?: string }',
    )

    expect(resources).toContain(
      'pub async fn cancel(&self, thing_id: &str, request: Option<&models::Subject>) -> Result<(), Error>',
    )
    expect(resources).toContain(
      'self.client.request(Method::POST, "/things/{thing_id}/cancel", &[("thing_id", thing_id)])?.optional_body("application/json", request)?.empty().await',
    )
  })

  it('reads a response that is not JSON as text or as a stream', async () => {
    const { resources, blocking } = await crate(
      '/** Exports. */ @get export(): { @header contentType: "text/csv"; @body body: string };',
    )

    expect(resources).toContain('.accept("text/csv").text().await')
    expect(resources).toContain(
      'pub async fn export_stream(&self) -> Result<ByteStream, Error>',
    )
    expect(blocking).toContain(
      '.map(|stream| ByteStream::new(self.runtime.clone(), stream))',
    )
  })

  it.each([
    '@query(#{ explode: true }) expand?: string[]',
    '@query filter?: { id?: string }',
  ])('stops at a query style it does not write: %s', async (parameter) => {
    await expect(
      crate(`/** Lists. */ @get list(${parameter}): void;`),
    ).rejects.toThrow('src/query.rs does not write the query parameter')
  })

  it('keeps internal operations out of the public services', async () => {
    const { files, blocking } = await crate(`
      /** Gets. */ @get get(): void;
      /** Runs. */ @extension("x-internal", true) @post run(): void;
      /** Wipes. */ @extension("x-private", true) @delete wipe(): void;
      /** Reads. */ @extension("x-internal", false) @head read(): void;`)

    const open = files('src/resources/things.rs')
    expect(open).toContain('pub async fn get(')
    expect(open).toContain('pub async fn read(')
    expect(open).not.toMatch(/fn (run|wipe)/)

    const internal = files('src/resources/internal_things.rs')
    expect(internal).toContain('pub async fn run(')
    expect(internal).toContain('pub async fn wipe(')
    expect(internal).not.toContain('fn get(')
    expect(internal).toContain('/// The API marks them as internal.')

    expect(files('src/resources/mod.rs')).toContain(
      'pub fn internal(&self) -> InternalService',
    )
    expect(blocking).toContain('pub struct InternalThingsService {')
  })

  it('hangs a nested service off its parent, which can be empty', async () => {
    const { files, blocking } = await crate(
      '',
      `namespace Things.Parts.Screws {
         interface Operations {
           /** Lists. */ @get list(): void;
           /** Runs. */ @extension("x-internal", true) @post run(): void;
         }
       }
       namespace Test {
         @route("/screws") @tag("Things")
         interface Screws extends Things.Parts.Screws.Operations {}
       }`,
    )

    expect(files('src/resources/things_parts.rs')).toContain(
      'pub fn screws(&self) -> super::ThingsPartsScrewsService { super::ThingsPartsScrewsService { client: self.client.clone() } }',
    )
    expect(files('src/resources/things_parts_screws.rs')).toContain(
      '/// The operations under `client.things().parts().screws()`.',
    )
    expect(files('src/resources/internal_things_parts_screws.rs')).toContain(
      '/// The operations under `client.internal().things().parts().screws()`.',
    )
    expect(blocking).toContain(
      'pub fn screws(&self) -> ThingsPartsScrewsService { ThingsPartsScrewsService { inner: self.inner.screws(), runtime: self.runtime.clone() } }',
    )
  })

  it('writes no public service when every operation is internal, and the other way around', async () => {
    const internal = await crate(
      '/** Runs. */ @extension("x-internal", true) @post run(): void;',
    )
    expect(internal.files('src/resources/mod.rs')).not.toContain(
      ' ThingsService',
    )

    const open = await crate('/** Gets. */ @get get(): void;')
    expect(open.files('src/resources/mod.rs')).not.toContain('nternal')
  })

  it('stops at a response body that has no name, instead of reading its envelope', async () => {
    await expect(
      crate(
        '/** Gets. */ @get get(): Reply;',
        'model Reply { @body body: { id: string } }',
      ),
    ).rejects.toThrow(
      'an anonymous Model is used where Rust needs a named type',
    )
  })

  it('stops at an operation without a description', async () => {
    await expect(crate('@get get(): void;')).rejects.toThrow(
      '/things has no description',
    )
  })
})
