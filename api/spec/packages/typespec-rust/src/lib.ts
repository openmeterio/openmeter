import { createTypeSpecLibrary, type JSONSchemaType } from '@typespec/compiler'

export interface RustEmitterOptions {
  /** Services to write, by namespace name. All when omitted. */
  'include-services'?: string[]
  /** Prefixes to drop from type names where the result stays unambiguous. */
  'strip-name-prefixes'?: string[]
  /**
   * Properties to leave out of `Debug` output besides every `@secret` one: a wire name for
   * every type, or `Type.name` for one Rust type.
   */
  'secret-properties'?: string[]
}

const stringList = {
  type: 'array',
  items: { type: 'string' },
  nullable: true,
} as const

const optionsSchema: JSONSchemaType<RustEmitterOptions> = {
  type: 'object',
  additionalProperties: false,
  properties: {
    'include-services': stringList,
    'strip-name-prefixes': stringList,
    'secret-properties': stringList,
  },
  required: [],
}

export const $lib = createTypeSpecLibrary({
  name: '@openmeter/typespec-rust',
  emitter: { options: optionsSchema },
  diagnostics: {},
})
