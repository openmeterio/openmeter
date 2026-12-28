import { nullableUnionElement } from '@openmeter/typespec-sdk-common'
import {
  isNeverType,
  type Model,
  type ModelProperty,
  type Program,
  type Type,
  walkPropertiesInherited,
} from '@typespec/compiler'
import { $ } from '@typespec/compiler/typekit'
import { isHeader, isStatusCode, isVisible, Visibility } from '@typespec/http'
import { pascal } from './names.js'
import { constantOf, type Types, unionMembers } from './types.js'

export function payloadProperties(
  program: Program,
  model: Model,
  sent: boolean,
): ModelProperty[] {
  return [...walkPropertiesInherited(model)].filter(
    (property) =>
      !isHeader(program, property) &&
      !isStatusCode(program, property) &&
      !isNeverType(property.type) &&
      (sent || isVisible(program, property, Visibility.Read)),
  )
}

/** Every type with a declaration of its own that a value of the given types can contain. */
export function reachable(
  types: Types,
  roots: Iterable<Type>,
  sent: boolean,
): Set<Type> {
  const found = new Set<Type>()
  const seen = new Set<Type>()
  const queue = [...roots]
  for (let type = queue.pop(); type; type = queue.pop()) {
    if (seen.has(type)) {
      continue
    }
    seen.add(type)
    if (types.shape(type).kind !== 'inline') {
      found.add(type)
    }
    queue.push(...contained(types, type, sent))
  }
  return found
}

function contained(types: Types, type: Type, sent: boolean): Type[] {
  const element = types.wrapped(type)
  if (element) {
    return [element]
  }
  const shape = types.shape(type)
  switch (shape.kind) {
    case 'struct':
      return payloadProperties(types.program, shape.model, sent).map(valueType)
    case 'tagged':
      return [...shape.union.variants.values()]
    case 'untagged':
      return shape.members
    case 'inline':
      return type.kind === 'Model'
        ? [type.indexer!.value]
        : type.kind === 'Union'
          ? unionMembers(type)
          : []
    case 'enum':
      return []
  }
}

/** A property with only one possible value stands for the enum of that value. */
function valueType(property: ModelProperty): Type {
  return constantOf(property) === undefined ? property.type : property
}

export interface Owner {
  name: string
  properties: ModelProperty[]
}

/**
 * Names the types that have none after the property that holds them. Two properties can hold the
 * same type, and then the owner that sorts first names it.
 */
export function nameAnonymous(
  types: Types,
  declared: Iterable<Type>,
  params: Owner[],
): void {
  const ownerOf = (type: Type): Owner => {
    const shape = types.shape(type)
    return {
      name: types.name(type),
      properties:
        shape.kind === 'struct'
          ? payloadProperties(types.program, shape.model, true)
          : [],
    }
  }
  const queue = [...declared]
    .filter((type) => types.has(type))
    .map(ownerOf)
    .concat(params)
    .sort((left, right) => (left.name < right.name ? -1 : 1))
  for (let owner = queue.shift(); owner; owner = queue.shift()) {
    for (const property of owner.properties) {
      let name = `${owner.name}${pascal(property.name)}`
      let type = valueType(property)
      while (types.shape(type).kind === 'inline') {
        const element = types.wrapped(type)
        if (element) {
          type = element
        } else if (type.kind === 'Model') {
          name += $(types.program).array.is(type) ? 'Item' : 'Value'
          type = type.indexer!.value
        } else {
          break
        }
      }
      if (types.shape(type).kind !== 'inline' && !types.has(type)) {
        types.setName(type, name)
        if (type === (nullableUnionElement(property.type) ?? property.type)) {
          types.holders.set(type, property)
        }
        queue.push(ownerOf(type))
      }
    }
  }
}
