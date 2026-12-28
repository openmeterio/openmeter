import { describe, expect, it } from 'vitest'
import { docText, ident, pascal, snake, typeName } from '../dist/names.js'

describe('names', () => {
  it.each([
    ['IngestEventsJSON', 'ingest_events_json'],
    ['QueryCSVStream', 'query_csv_stream'],
    ['LLMCost', 'llm_cost'],
    ['customerId', 'customer_id'],
    ['$eq', 'eq'],
  ])('writes %s as the field or method %s', (name, expected) => {
    expect(snake(name)).toBe(expected)
  })

  it.each([
    ['unique_count', 'UniqueCount'],
    ['entitlements.balance.threshold', 'EntitlementsBalanceThreshold'],
    ['PT1H', 'Pt1H'],
    ['reportUsage', 'ReportUsage'],
    ['1_month', 'V1Month'],
  ])('writes %s as the variant %s', (name, expected) => {
    expect(pascal(name)).toBe(expected)
  })

  it('keeps an initialism in a type name in capitals', () => {
    expect(typeName('ListLlmCostPrices')).toBe('ListLLMCostPrices')
  })

  it('escapes keywords', () => {
    expect(ident('type')).toBe('r#type')
    expect(ident('self')).toBe('self_')
    expect(ident('name')).toBe('name')
  })
})

describe('docText', () => {
  it.each([
    ['Use filter[key]=x or `a[b]`.', 'Use filter\\[key\\]=x or `a[b]`.'],
    ['kong:trace:<id>', 'kong:trace:\\<id>'],
    ['See https://example.com/a.', 'See <https://example.com/a>.'],
    ['See [docs](https://example.com).', 'See [docs](<https://example.com>).'],
    ['- a\nb\n\nc', '- a\n  b\n\nc'],
    ['1. a\nb\n2. c', '1. a\n   b\n2. c'],
  ])('writes %j as rustdoc reads it', (text, expected) => {
    expect(docText(text)).toBe(expected)
  })
})
