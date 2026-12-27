import type { Program } from '@typespec/compiler'
import { createTestHost, createTestRunner } from '@typespec/compiler/testing'
import { HttpTestLibrary } from '@typespec/http/testing'
import { OpenAPITestLibrary } from '@typespec/openapi/testing'

/** An API with the given operations under `/things`. */
export async function compile(
  operations: string,
  types = '',
): Promise<Program> {
  const host = await createTestHost({
    libraries: [HttpTestLibrary, OpenAPITestLibrary],
  })
  const runner = await createTestRunner(host)
  await runner.compile(`
    using TypeSpec.Http;
    using TypeSpec.OpenAPI;
    ${types}
    namespace Things {
      interface Operations { ${operations} }
    }
    @service namespace Test {
      @route("/things") @tag("Things")
      interface Endpoints extends Things.Operations {}
    }
  `)
  return runner.program
}
