import { createCrate } from '@alloy-js/rust'

export const chrono = createCrate({
  name: 'chrono',
  version: '0.4',
  modules: { DateTime: { kind: 'struct' }, Utc: { kind: 'struct' } },
})

export const serde = createCrate({
  name: 'serde',
  version: '1',
  modules: { Deserialize: { kind: 'trait' }, Serialize: { kind: 'trait' } },
})

export const serdeJson = createCrate({
  name: 'serde_json',
  version: '1',
  modules: { Value: { kind: 'enum' } },
})
