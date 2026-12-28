import { type Children, Declaration, For, type Refkey } from '@alloy-js/core'
import * as rs from '@alloy-js/rust'
import { pascal } from '../names.js'

interface MacroProps {
  macro: 'string_enum' | 'tagged_union'
  name: string
  refkey: Refkey
  docs: string
  head: string
  variants: { value: string; held?: Children }[]
}

/** An enum written through a macro of `src/support.rs`, which Alloy sees as text. */
export function MacroEnum(props: MacroProps) {
  const names = props.variants.map((variant) => pascal(variant.value))
  if (new Set([...names, 'Unrecognized']).size <= names.length) {
    throw new Error(`typespec-rust: two variants of ${props.name} share a name`)
  }
  // The macro writes `pub`, so the symbol is made public without Alloy printing it.
  const symbol = rs.createEnumSymbol(props.name, {
    refkeys: props.refkey,
    pub: true,
  })
  return (
    <Declaration symbol={symbol}>
      {`${props.macro}! {`}
      <indent>
        <hbr />
        <rs.DocComment>{props.docs}</rs.DocComment>
        <hbr />
        {`${props.head} {`}
        <indent>
          <hbr />
          <For each={props.variants} hardline>
            {({ value, held }) => (
              <>
                <rs.DocComment>{`\`${value}\``}</rs.DocComment>
                <hbr />
                {pascal(value)}
                {held && <>({held})</>}
                {` = "${value}",`}
              </>
            )}
          </For>
        </indent>
        <hbr />
        {'}'}
      </indent>
      <hbr />
      {'}'}
    </Declaration>
  )
}
