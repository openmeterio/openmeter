import {
  type Model,
  type Program,
  type Type,
  walkPropertiesInherited,
} from '@typespec/compiler'
import { $ } from '@typespec/compiler/typekit'
import { isHeader, isStatusCode } from '@typespec/http'

export function nullableUnionElement(type: Type): Type | undefined {
  if (type.kind !== 'Union') {
    return undefined
  }

  const variants = [...type.variants.values()].map((variant) => variant.type)
  const hasNull = variants.some(
    (variant) => variant.kind === 'Intrinsic' && variant.name === 'null',
  )
  if (!hasNull) {
    return undefined
  }

  const concrete = variants.filter(
    (variant) => !(variant.kind === 'Intrinsic' && variant.name === 'null'),
  )
  return concrete.length === 1 ? concrete[0] : undefined
}

export function oneOrManyElement(
  program: Program,
  type: Type,
): Type | undefined {
  if (type.kind !== 'Union') {
    return undefined
  }

  const variants = [...type.variants.values()]
    .map((variant) => variant.type)
    .filter((variant) => variant.kind !== 'Intrinsic')
  if (variants.length !== 2) {
    return undefined
  }

  const typekit = $(program)
  const array = variants.find(
    (variant): variant is Model =>
      variant.kind === 'Model' && typekit.array.is(variant),
  )
  const single = variants.find((variant) => variant !== array)
  const element = array?.indexer?.value
  if (!array || !single || !element) {
    return undefined
  }

  return element === single ? single : undefined
}

/**
 * All-iterators surface only the page elements, so they are emitted only for
 * the canonical {data, meta} page envelope. Any extra response field (for
 * example EntitlementAccessQueryResponse.errors, which reports partial failures)
 * would be silently dropped from the iteration; such operations only get the
 * plain method that returns the full envelope.
 */
export function isPlainPageEnvelope(
  program: Program,
  response: Type | undefined,
): boolean {
  if (response?.kind !== 'Model') {
    return false
  }

  const properties = [...walkPropertiesInherited(response)].filter(
    (property) =>
      !isStatusCode(program, property) && !isHeader(program, property),
  )

  return (
    properties.length === 2 &&
    properties.some(
      (property) =>
        property.name === 'data' &&
        property.type.kind === 'Model' &&
        $(program).array.is(property.type),
    ) &&
    properties.some((property) => property.name === 'meta')
  )
}
