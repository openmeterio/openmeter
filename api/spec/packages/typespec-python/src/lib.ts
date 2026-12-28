import { createTypeSpecLibrary, type JSONSchemaType } from '@typespec/compiler'

export interface PythonEmitterOptions {
  /** Service namespace the SDK is generated for, e.g. "OpenMeter". */
  service: string
  /** PascalCase type-name prefixes to strip when doing so is unambiguous. */
  'strip-name-prefixes'?: string[]
}

const EmitterOptionsSchema: JSONSchemaType<PythonEmitterOptions> = {
  type: 'object',
  additionalProperties: true,
  properties: {
    service: {
      type: 'string',
      description: 'Service namespace the SDK is generated for.',
    },
    'strip-name-prefixes': {
      type: 'array',
      items: { type: 'string' },
      nullable: true,
      description:
        'PascalCase type-name prefixes to strip when doing so is unambiguous.',
    },
  },
  required: ['service'],
}

export const $lib = createTypeSpecLibrary({
  name: 'typespec-python',
  emitter: {
    options: EmitterOptionsSchema,
  },
  diagnostics: {},
})
