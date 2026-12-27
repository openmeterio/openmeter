import { type Children, List } from '@alloy-js/core'
import * as rs from '@alloy-js/rust'
import type { Method } from '../methods.js'

/** One service. `methods.ts` has worked out every signature and body. */
export function Service(props: {
  name: string
  docs: string
  fields: Children
  methods: Method[]
}) {
  return (
    <>
      <rs.StructDeclaration
        name={props.name}
        pub
        derives={['Debug', 'Clone']}
        doc={props.docs}
      >
        {props.fields}
      </rs.StructDeclaration>
      {'\n\n'}
      <Methods type={props.name} methods={props.methods} />
    </>
  )
}

export function Methods(props: { type: string; methods: Method[] }) {
  return (
    <rs.ImplBlock type={props.type}>
      <List joiner={'\n\n'}>
        {props.methods.map((method) => (
          <rs.FunctionDeclaration
            name={method.name}
            pub
            async={method.async}
            doc={method.docs}
            attributes={method.mustUse ? ['must_use'] : []}
            receiver="&self"
            parameters={method.args}
            returnType={method.returns}
          >
            {method.body}
          </rs.FunctionDeclaration>
        ))}
      </List>
    </rs.ImplBlock>
  )
}
