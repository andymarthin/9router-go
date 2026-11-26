import { describe, expect, it } from 'bun:test'
import {
  computePrefixCacheHitPct,
  computeTokensSavedPct,
  DEFAULT_RUNTIME_CONFIG,
  estimateTokens,
  parseTagsInput,
  validateRuntimeConfig,
} from './types'

describe('memory helpers', () => {
  it('estimates tokens deterministically (~4 chars per token)', () => {
    expect(estimateTokens('')).toBe(0)
    expect(estimateTokens('a')).toBe(1)
    expect(estimateTokens('abcd')).toBe(1)
    expect(estimateTokens('abcde')).toBe(2)
  })

  it('parses and deduplicates comma-separated tags', () => {
    expect(parseTagsInput(' sqlite, wal , sqlite, , arch ')).toEqual(['sqlite', 'wal', 'arch'])
    expect(parseTagsInput('')).toEqual([])
  })

  it('computes token saved percentage and prefix cache hit rate accurately', () => {
    expect(
      computeTokensSavedPct({ raw_tokens: 10000, tokens_saved: 2500, tokens_saved_pct: 25 })
    ).toBe(25)
    expect(
      computePrefixCacheHitPct({
        forwarded_tokens: 4000,
        cached_tokens: 3000,
        prefix_cache_hit_rate: 0.75,
      })
    ).toBe(75)
    expect(
      computePrefixCacheHitPct({
        forwarded_tokens: 0,
        cached_tokens: 0,
        prefix_cache_hit_rate: 0.42,
      })
    ).toBeCloseTo(42, 5)
  })

  it('validates runtime config bounds matching backend rules', () => {
    expect(validateRuntimeConfig(DEFAULT_RUNTIME_CONFIG)).toBeNull()
    expect(
      validateRuntimeConfig({ ...DEFAULT_RUNTIME_CONFIG, compaction_threshold: 999 })
    ).toBeTruthy()
    expect(
      validateRuntimeConfig({ ...DEFAULT_RUNTIME_CONFIG, keep_recent_turns: 0 })
    ).toBeTruthy()
    expect(
      validateRuntimeConfig({ ...DEFAULT_RUNTIME_CONFIG, max_injected_tokens: -1 })
    ).toBeTruthy()
  })
})
