import { describe, expect, it } from 'vitest'
import { removeStaleResources } from '../dist/emitter.js'

describe('removing stale resources', () => {
  it('deletes the modules that were not written and nothing else', async () => {
    const removed: string[] = []
    const host = {
      readDir: async () => ['__init__.py', 'meters.py', 'plans.py', 'py.typed'],
      rm: async (path: string) => {
        removed.push(path)
      },
    }

    await removeStaleResources(
      host,
      '/sdk/resources',
      new Set(['__init__.py', 'meters.py']),
    )

    expect(removed).toEqual(['/sdk/resources/plans.py'])
  })
})
