import assert from 'node:assert/strict'
import { fileURLToPath } from 'node:url'
import { describe, it } from 'node:test'
import { createTester } from '@typespec/compiler/testing'

const tester = createTester(fileURLToPath(new URL('..', import.meta.url)), {
  libraries: [
    '@typespec/http',
    '@typespec/openapi3',
    '@typespec/json-schema',
    '@openmeter/typespec-notification-events',
  ],
})
  .importLibraries()
  .using('TypeSpec.Http', 'TypeSpec.JsonSchema', 'NotificationCodegen')

describe('Notification Rule-config model generation', () => {
  for (const { name, properties } of [
    { name: 'empty configuration', properties: '' },
    {
      name: 'configuration with nested references',
      properties: 'feature: Feature;',
    },
  ]) {
    it(`retains ${name} without exposing it in HTTP operations`, async () => {
      // A decorator argument is a contract dependency, not an HTTP field.
      const { outputs } = await tester.emit('@typespec/openapi3', {
        'output-file': '{service-name}.json',
        'omit-unreachable-types': true,
        'seal-object-schemas': true,
      }).compile(`
          namespace Contracts {
            @friendlyName("WidgetFeature")
            model Feature { id: string; }

            @jsonSchema
            @id("v1.widget.thing.changed.rule_config")
            @friendlyName("WidgetThingChangedV1RuleConfig")
            model Config { ${properties} }

            @jsonSchema
            @id("v1.widget.thing.changed.payload")
            @friendlyName("WidgetThingChangedV1Payload")
            @eventType("v1.widget.thing.changed", Config)
            model Payload { id: string; }

            @friendlyName("Unrelated")
            model Unrelated { unused: string; }
          }

          @service namespace API {
            @get op read(): Contracts.Payload;
          }

          @service namespace Other {
            @get op read(): string;
          }
        `)

      const document = JSON.parse(outputs['API.json'])
      const schemas = document.components.schemas
      assert.ok(schemas.WidgetThingChangedV1RuleConfig)
      assert.equal(schemas.Unrelated, undefined)
      assert.equal(
        JSON.stringify(document).includes('x-codegen-references'),
        false,
      )
      assert.deepEqual(Object.keys(document.paths), ['/'])
      assert.deepEqual(
        document.paths['/'].get.responses['200'].content['application/json']
          .schema,
        { $ref: '#/components/schemas/WidgetThingChangedV1Payload' },
      )
      assert.deepEqual(schemas.WidgetThingChangedV1Payload.properties, {
        id: { type: 'string' },
      })

      // Keep the original sealed config, including its transitive dependencies.
      assert.deepEqual(
        schemas.WidgetThingChangedV1RuleConfig.additionalProperties,
        { not: {} },
      )
      if (properties) {
        assert.deepEqual(
          schemas.WidgetThingChangedV1RuleConfig.properties.feature,
          {
            $ref: '#/components/schemas/WidgetFeature',
          },
        )
        assert.ok(schemas.WidgetFeature)
      }

      // Services that do not expose the payload must not acquire its contracts.
      const other = JSON.parse(outputs['Other.json'])
      assert.equal(
        other.components?.schemas?.WidgetThingChangedV1RuleConfig,
        undefined,
      )
    })
  }
})
