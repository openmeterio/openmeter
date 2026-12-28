import {
  isPlainPageEnvelope,
  oneOrManyElement,
  type SdkOperation,
} from '@openmeter/typespec-sdk-common'
import {
  getDeprecationDetails,
  type Model,
  type Operation,
  type Program,
  type Type,
} from '@typespec/compiler'
import { $ } from '@typespec/compiler/typekit'
import { described } from './fields.js'
import { docText, ident, snake } from './names.js'
import { type Plan, type Service, serviceName } from './plan.js'
import type { Types } from './types.js'

export interface Method {
  name: string
  docs: string
  args: { name: string; type: string }[]
  returns: string
  body: string
  async?: boolean
  mustUse?: boolean
}

/** A method that calls the API. */
interface Call extends Method {
  /** The body of the blocking method that wraps `call`, the call of the async one. */
  wrap: (call: string) => string
}

const JSON_TYPE = 'application/json'
const ERRORS = `# Errors

Returns an [\`Error\`](crate::Error) when the SDK refuses the request, the request cannot be sent, the API answers with a status outside the 2xx range, or the response cannot be read.`

/** The methods of a service, or of `Client` when there is none, in both clients. */
export function methods(
  plan: Plan,
  service?: Service,
): { async: Method[]; blocking: Method[] } {
  const depth = service?.path.length ?? 0
  const children = plan.services.filter(
    ({ path }) =>
      path.length === depth + 1 &&
      (service?.path ?? []).every((part, index) => path[index] === part),
  )
  const calls = service
    ? service.operations.flatMap((operation) => {
        const list = request(plan, service, operation)
        return operation.pagination &&
          isPlainPageEnvelope(plan.types.program, operation.response)
          ? [...list, pager(plan, operation, list[0]!)]
          : list
      })
    : []
  const names = [
    ...children.map(accessorName),
    ...calls.map(({ name }) => name),
  ]
  const twice = names.find((name, index) => names.indexOf(name) !== index)
  if (twice) {
    const owner = service ? serviceName(service) : 'Client'
    throw new Error(`${owner} has two members named ${twice}`)
  }
  return {
    async: [
      ...children.map((child) => accessor(child, service !== undefined)),
      ...calls,
    ],
    blocking: [...children.map(blockingAccessor), ...calls.map(blocking)],
  }
}

function accessorName({ path }: Service): string {
  return snake(path.at(-1)!)
}

function accessor(child: Service, nested: boolean): Method {
  const name = serviceName(child)
  const type = nested ? `super::${name}` : name
  return {
    name: accessorName(child),
    docs: `Returns the [\`${name}\`]${nested ? `(${type})` : ''}.`,
    args: [],
    returns: type,
    body: `${type} { client: self${nested ? '.client' : ''}.clone() }`,
    mustUse: true,
  }
}

function blockingAccessor(child: Service): Method {
  const name = serviceName(child)
  return {
    name: accessorName(child),
    docs: `Returns the [\`${name}\`].`,
    args: [],
    returns: name,
    body: `${name} { inner: self.inner.${accessorName(child)}(), runtime: self.runtime.clone() }`,
    mustUse: true,
  }
}

function blocking({ wrap, async: _, ...method }: Call): Method {
  const args = method.args.map(({ name }) => name).join(', ')
  return { ...method, body: wrap(`self.inner.${method.name}(${args})`) }
}

const wait = (call: string) => `self.runtime.block_on(${call})`

/** One method, and a second one that streams if the response is not JSON. */
function request(
  plan: Plan,
  service: Service,
  operation: SdkOperation,
): Call[] {
  const { types } = plan
  const name = ident(snake(operation.methodName))
  const siblings = service.operations.filter(
    ({ verb, path }) => verb === operation.verb && path === operation.path,
  )
  const notes = operationNotes(types.program, operation, siblings)
  const common = {
    args: arguments_(plan, operation),
    async: true,
  }
  const docs = (...more: string[]) =>
    [
      summary(types.program, operation, siblings),
      ...notes,
      ...more,
      ERRORS,
    ].join('\n\n')
  const chain = requestChain(operation)
  const accept = operation.responseContentType ?? JSON_TYPE

  if (operation.responseOptional) {
    throw new Error(`${operation.path}: a success can come without its body`)
  }
  if (accept !== JSON_TYPE && accept.endsWith('json')) {
    throw new Error(`${operation.path}: the crate does not read ${accept}`)
  }
  if (accept !== JSON_TYPE) {
    return [
      {
        ...common,
        name,
        docs: docs(`Returns the \`${accept}\` response as text.`),
        returns: 'Result<String, Error>',
        body: `${chain}.accept("${accept}").text().await`,
        wrap: wait,
      },
      {
        ...common,
        name: `${name.replace(/^r#/, '')}_stream`,
        docs: docs(
          `Returns the \`${accept}\` response as a stream, without reading it into memory.`,
        ),
        returns: 'Result<ByteStream, Error>',
        body: `${chain}.accept("${accept}").stream().await`,
        wrap: (call) =>
          `${wait(call)}.map(|stream| ByteStream::new(self.runtime.clone(), stream))`,
      },
    ]
  }
  const returns = operation.response
    ? bodyType(types, operation.response)
    : '()'
  return [
    {
      ...common,
      name,
      docs: docs(),
      returns: `Result<${returns}, Error>`,
      body: `${chain}.${operation.response ? 'json' : 'empty'}().await`,
      wrap: wait,
    },
  ]
}

function requestChain(operation: SdkOperation): string {
  const { verb, body, bodyOptional, requestContentType } = operation
  const names = operation.pathParams.map(({ name }) => ({
    name,
    arg: ident(snake(name)),
  }))
  const path = names.reduce(
    (route, { name, arg }) => route.replace(`{${name}}`, `{${arg}}`),
    operation.path,
  )
  if (path.split('{').length - 1 !== names.length) {
    throw new Error(`${operation.path}: a path parameter is not filled in`)
  }
  // The crate writes every body as JSON.
  if (body && !requestContentType?.endsWith('json')) {
    throw new Error(`${operation.path}: no body can be ${requestContentType}`)
  }
  const pairs = names.map(({ arg }) => `("${arg}", ${arg})`).join(', ')
  return [
    `self.client.request(Method::${verb.toUpperCase()}, "${path}", &[${pairs}])?`,
    body &&
      `.${bodyOptional ? 'optional_body' : 'body'}("${requestContentType}", request)?`,
    operation.queryParams.length > 0 && '.query(params)?',
  ]
    .filter(Boolean)
    .join('')
}

/** A variant of a shared route can leave its description to the other variants. */
function summary(
  program: Program,
  { operation, path }: SdkOperation,
  siblings: SdkOperation[],
): string {
  const text =
    described(program, operation) ??
    siblings
      .map((sibling) => described(program, sibling.operation))
      .find(Boolean)
  if (!text) {
    throw new Error(`${path} has no description`)
  }
  return docText(text)
}

function operationNotes(
  program: Program,
  { operation, requestContentType }: SdkOperation,
  siblings: SdkOperation[],
): string[] {
  const contentTypes = new Set(
    siblings.map((sibling) => sibling.requestContentType),
  )
  return [
    contentTypes.size > 1 && `Sends the body as \`${requestContentType}\`.`,
    isDeprecated(program, operation) && 'Deprecated in the API.',
  ].filter((note) => typeof note === 'string')
}

function isDeprecated(program: Program, operation: Operation): boolean {
  return [operation, operation.interface].some(
    (type) => type && getDeprecationDetails(program, type),
  )
}

function arguments_(plan: Plan, operation: SdkOperation): Method['args'] {
  const args = operation.pathParams.map(({ name }) => ({
    name: ident(snake(name)),
    type: '&str',
  }))
  if (operation.body) {
    const body = bodyType(plan.types, operation.body).replace(
      /^Vec<(.*)>$/,
      '[$1]',
    )
    const type = operation.bodyOptional ? `Option<&${body}>` : `&${body}`
    args.push({ name: 'request', type })
  }
  if (operation.queryParams.length > 0) {
    const { name } = plan.params.get(operation.operation)!
    args.push({ name: 'params', type: `&models::${name}` })
  }
  if (new Set(args.map(({ name }) => name)).size < args.length) {
    throw new Error(`${operation.path}: two arguments get the same Rust name`)
  }
  return args
}

/** The type of a body: a model, a list of one, or one-or-many of one. */
function bodyType(types: Types, type: Type): string {
  if (types.has(type)) {
    return `models::${types.name(type)}`
  }
  const either = oneOrManyElement(types.program, type)
  if (either) {
    return `OneOrMany<${bodyType(types, either)}>`
  }
  if (type.kind === 'Model' && $(types.program).array.is(type)) {
    return `Vec<${bodyType(types, type.indexer!.value)}>`
  }
  throw new Error(`there is no Rust type for a ${type.kind} body`)
}

function pager(plan: Plan, operation: SdkOperation, list: Call): Call {
  const { args, name } = list
  const paths = args.map((arg) => arg.name).filter((arg) => arg !== 'params')
  const data = (operation.response as Model).properties.get('data')!
  const item = bodyType(plan.types, (data.type as Model).indexer!.value)
  const constructor = operation.pagination === 'cursor' ? 'cursor' : 'numbered'
  const each = (write: (arg: string) => string) => paths.map(write).join('')
  return {
    name: `${name.replace(/^r#/, '')}_all`,
    docs: [
      `Returns every item of [\`${name}\`](Self::${name}), requesting pages as the pager is read.`,
      'The page in `params` is where the pager starts. A page holds 100 items unless `params` sets a size.',
    ].join('\n\n'),
    args,
    returns: `Pager<${item}>`,
    body: `let service = self.clone();
${each((arg) => `let ${arg} = ${arg}.to_owned();\n`)}let params = params.clone();
Pager::${constructor}(params.page.clone(), move |page| {
let service = service.clone();
${each((arg) => `let ${arg} = ${arg}.clone();\n`)}let mut params = params.clone();
params.page = Some(page);
async move {
let response = service.${name}(${each((arg) => `&${arg}, `)}&params).await?;
Ok((response.data, response.meta.page))
}
})`,
    wrap: (call) => `Pager::new(self.runtime.clone(), ${call})`,
  }
}
