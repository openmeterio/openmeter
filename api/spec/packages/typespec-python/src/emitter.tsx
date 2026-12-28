import { execFile, type ExecFileException } from 'node:child_process'
import { promisify } from 'node:util'
import {
  type CompilerHost,
  type EmitContext,
  resolvePath,
} from '@typespec/compiler'
import { Output, writeOutput } from '@typespec/emitter-framework'
import type { PythonEmitterOptions } from './lib.js'
import { snake } from './naming.js'
import { ModelsFile } from './models.js'
import { loadDocument } from './openapi.js'
import {
  ClientFile,
  MethodBuilder,
  ResourceFile,
  ResourcesInitFile,
} from './resources.js'
import { checkOperations, readServices, splitInternal } from './services.js'
import { prepareSpec } from './spec.js'

const execFileAsync = promisify(execFile)

/**
 * Emits the generated part of the OpenMeter Python SDK: the resource classes,
 * the client and the models. The runtime (`_base.py`, `errors.py`) is written
 * by hand and stays in place.
 */
export async function $onEmit(context: EmitContext<PythonEmitterOptions>) {
  const { program, emitterOutputDir } = context
  const spec = await loadDocument(program, context.options.service)
  prepareSpec(spec, context.options['strip-name-prefixes'] ?? [])
  const tree = readServices(program, context.options.service)
  checkOperations(spec, tree)
  splitInternal(spec, tree)
  const builder = new MethodBuilder(spec)

  await writeOutput(
    program,
    <Output program={program} printWidth={1000}>
      <ModelsFile schemas={spec.components.schemas} />
      {[...tree.services.values()].map((service) => (
        <ResourceFile
          service={service}
          services={tree.services}
          builder={builder}
        />
      ))}
      <ResourcesInitFile services={tree.services} />
      <ClientFile roots={tree.roots} services={tree.services} />
    </Output>,
    emitterOutputDir,
  )
  await removeStaleResources(
    program.host,
    resolvePath(emitterOutputDir, 'resources'),
    new Set([
      '__init__.py',
      ...[...tree.services.keys()].map((name) => `${snake(name)}.py`),
    ]),
  )

  const generated = ['models.py', '_client.py', 'resources']
  await ruff(emitterOutputDir, [
    'check',
    '--quiet',
    '--fix',
    '--select',
    'F401,I',
    ...generated,
  ])
  await ruff(emitterOutputDir, ['format', '--quiet', ...generated])
}

/** Delete the modules of services that no longer exist. */
export async function removeStaleResources(
  host: Pick<CompilerHost, 'readDir' | 'rm'>,
  directory: string,
  written: Set<string>,
): Promise<void> {
  for (const entry of await host.readDir(directory)) {
    if (entry.endsWith('.py') && !written.has(entry)) {
      await host.rm(resolvePath(directory, entry))
    }
  }
}

// Alloy leaves import cleanup and line wrapping to ruff, which runs from the
// SDK's locked environment so every machine formats with the same version.
async function ruff(directory: string, args: string[]): Promise<void> {
  try {
    await execFileAsync('uv', ['run', '--locked', 'ruff', ...args], {
      cwd: directory,
    })
  } catch (error) {
    const { code, stdout, stderr } = error as ExecFileException
    if (code === 'ENOENT') {
      throw new Error(
        'typespec-python: uv is not on PATH. The emitter runs ruff through it to format the generated Python SDK.',
      )
    }
    throw new Error(
      `typespec-python: ruff ${args[0]} failed on the generated Python SDK:\n${stdout}${stderr}`,
    )
  }
}
