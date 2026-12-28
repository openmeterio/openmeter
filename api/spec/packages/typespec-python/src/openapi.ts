import {
  getDirectoryPath,
  resolvePath,
  type CompilerHost,
  type Program,
} from '@typespec/compiler'
import { getOpenAPI3 } from '@typespec/openapi3'
import { parse } from 'yaml'

export type Json = { [key: string]: any }

const OPENAPI_EMITTER = '@typespec/openapi3'

/**
 * The OpenAPI document of one service, as `api/v3/openapi.yaml` holds it.
 *
 * The OpenAPI emitter sorts the document when it writes it, and the bundle
 * step that follows copies in the components the document references in other
 * files. Both are repeated here, in the same order, because the order of the
 * schemas decides the order of the models.
 */
export async function loadDocument(
  program: Program,
  service: string,
): Promise<Json> {
  const options = (program.compilerOptions.options?.[OPENAPI_EMITTER] ??
    {}) as Json
  const outputDir = options['emitter-output-dir']
  if (typeof outputDir !== 'string') {
    throw new Error(
      `typespec-python: ${OPENAPI_EMITTER} must be configured with an emitter-output-dir: the references of its document to other files are relative to it`,
    )
  }
  const { 'emitter-output-dir': _, ...emitOptions } = options
  const records = await getOpenAPI3(program, emitOptions)
  const record = records.find((r) => r.service.type.name === service)
  if (!record) {
    throw new Error(
      `typespec-python: no service named ${service}; found ${records.map((r) => r.service.type.name).join(', ')}`,
    )
  }
  if (record.versioned) {
    throw new Error(`typespec-python: service ${service} is versioned`)
  }

  // A JSON round trip gives the document as the OpenAPI emitter writes it: without the keys it leaves undefined.
  const document = JSON.parse(JSON.stringify(record.document)) as Json
  document.paths = sortedByKey(document.paths)
  for (const section of ['schemas', 'parameters']) {
    if (document.components?.[section]) {
      document.components[section] = sortedByKey(document.components[section])
    }
  }
  await bundle(program.host, document, outputDir)
  return document
}

function sortedByKey(object: Json): Json {
  return Object.fromEntries(
    Object.keys(object)
      .sort()
      .map((key) => [key, object[key]]),
  )
}

function isSealed(value: unknown): boolean {
  return (
    typeof value === 'object' &&
    value !== null &&
    JSON.stringify(value) === '{"not":{}}'
  )
}

/**
 * Copy the components referenced in other files into the document, each one
 * after the components it references itself.
 */
export async function bundle(
  host: Pick<CompilerHost, 'readFile'>,
  document: Json,
  documentDir: string,
): Promise<void> {
  const files = new Map<string, Json>()
  const load = async (path: string) => {
    if (!files.has(path)) {
      files.set(path, parse((await host.readFile(path)).text))
    }
    return files.get(path)!
  }
  const visited = new Set<string>()

  const visit = async (node: unknown, file?: string): Promise<void> => {
    if (Array.isArray(node)) {
      for (const item of node) {
        await visit(item, file)
      }
      return
    }
    if (typeof node !== 'object' || node === null) {
      return
    }
    const owner = node as Json
    if (typeof owner.$ref === 'string') {
      const [target, pointer = ''] = owner.$ref.split('#')
      const source = target
        ? resolvePath(file ? getDirectoryPath(file) : documentDir, target)
        : file
      const [, components, section, name, ...rest] = pointer.split('/')
      if (components !== 'components' || !section || !name || rest.length) {
        throw new Error(
          `typespec-python: cannot follow the reference ${owner.$ref}`,
        )
      }
      const key = `${source ?? ''}#${section}/${name}`
      if (!visited.has(key)) {
        visited.add(key)
        if (source) {
          const component = (await load(source)).components?.[section]?.[name]
          if (component === undefined) {
            throw new Error(`typespec-python: ${source} has no ${pointer}`)
          }
          const copy = structuredClone(component)
          await visit(copy, source)
          const bundled = ((document.components ??= {})[section] ??= {}) as Json
          if (name in bundled) {
            throw new Error(
              `typespec-python: ${owner.$ref} and the document both define ${section}/${name}`,
            )
          }
          bundled[name] = copy
        } else {
          await visit(document.components?.[section]?.[name])
        }
      }
      owner.$ref = `#/components/${section}/${name}`
    }
    // The OpenAPI emitter seals an object with `{ not: {} }`. The published
    // document says `false`, which means the same.
    if (isSealed(owner.additionalProperties)) {
      owner.additionalProperties = false
    }
    for (const [key, value] of Object.entries(owner)) {
      if (key !== '$ref') {
        await visit(value, file)
      }
    }
  }

  await visit(document)
}
