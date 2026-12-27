const KEYWORDS = new Set(
  (
    'abstract as async await become box break const continue do dyn else enum extern false final ' +
    'fn for gen if impl in let loop macro match mod move mut override priv pub ref return static ' +
    'struct trait true try type typeof unsafe unsized use virtual where while yield'
  ).split(' '),
)
const NEVER_RAW = new Set(['crate', 'self', 'Self', 'super'])

/** `MeterID` becomes `meter_id`, `$eq` becomes `eq`. */
export function snake(name: string): string {
  return name
    .replace(/([A-Z])([A-Z][a-z])/g, '$1_$2')
    .replace(/([a-z0-9])([A-Z])/g, '$1_$2')
    .replace(/[^A-Za-z0-9]+/g, '_')
    .replace(/^_+|_+$/g, '')
    .toLowerCase()
}

/** `unique_count` becomes `UniqueCount`, `PT1H` becomes `Pt1H`. */
export function pascal(name: string): string {
  const words = snake(name)
    .split('_')
    .map((word) => word.charAt(0).toUpperCase() + word.slice(1))
    .join('')
  return /^[0-9]/.test(words) ? `V${words}` : words
}

/** `list-llm-cost-prices` becomes `ListLLMCostPrices`, as the API definition writes `LLMCostPrice`. */
export function typeName(name: string): string {
  return pascal(name).replace(/Llm(?![a-z])/g, 'LLM')
}

export function ident(name: string): string {
  if (NEVER_RAW.has(name)) {
    return `${name}_`
  }
  return KEYWORDS.has(name) ? `r#${name}` : name
}

/** Escapes text outside code spans, which rustdoc would read as links and HTML. */
export function docText(text: string): string {
  let itemIndent: number | undefined
  const lines = text
    .trim()
    .split('\n')
    .map((original) => {
      let line = original.trimEnd()
      const marker = line.match(/^\s*(?:[-*+]|\d+[.)])\s+/)
      if (line === '') {
        itemIndent = undefined
      } else if (marker) {
        itemIndent = marker[0].length
      } else if (
        itemIndent !== undefined &&
        line.length - line.trimStart().length < itemIndent
      ) {
        line = ' '.repeat(itemIndent) + line.trimStart()
      }
      return line
        .split('`')
        .map((part, index) => (index % 2 === 1 ? part : escapeProse(part)))
        .join('`')
    })
  return lines.join('\n')
}

function escapeProse(text: string): string {
  return text
    .replace(/<([A-Za-z/])/g, '\\<$1')
    .replace(/\[([^\]]*)\](\()?/g, (found, inner, link) =>
      link ? found : `\\[${inner}\\]`,
    )
    .replace(/(^|[\s(])(https?:\/\/[^\s<>)]*[^\s<>).,;:])/g, '$1<$2>')
}
