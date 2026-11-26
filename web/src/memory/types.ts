// TypeScript contract for /api/memory/* matching internal/memory/types.go.

export type MemoryScope = 'pinned' | 'episodic' | 'global'
export type MemoryScopeFilter = 'all' | MemoryScope
export type CreateMemoryScope = 'pinned' | 'global'

export const MEMORY_SCOPE_FILTERS: readonly { value: MemoryScopeFilter; label: string }[] = [
  { value: 'all', label: 'All' },
  { value: 'pinned', label: 'Pinned' },
  { value: 'episodic', label: 'Episodic' },
  { value: 'global', label: 'Global' },
]

export const CREATE_MEMORY_SCOPES: readonly { value: CreateMemoryScope; label: string }[] = [
  { value: 'pinned', label: 'Pinned (Project)' },
  { value: 'global', label: 'Global (All Projects)' },
]

export const DEFAULT_RUNTIME_CONFIG: RuntimeConfig = {
  enabled: true,
  shadow_mode: true,
  compaction_threshold: 32000,
  keep_recent_turns: 6,
  max_injected_tokens: 1000,
}

export interface MemoryRecord {
  id: string
  project_id: string
  scope: MemoryScope
  content: string
  content_hash: string
  tags: string[]
  token_count: number
  pinned: boolean
  created_at: string
  last_used_at: string
}

export interface RuntimeConfig {
  enabled: boolean
  shadow_mode: boolean
  compaction_threshold: number
  keep_recent_turns: number
  max_injected_tokens: number
}

export interface PatchConfigRequest {
  enabled?: boolean
  shadow_mode?: boolean
  compaction_threshold?: number
  keep_recent_turns?: number
  max_injected_tokens?: number
}

export interface ProjectStats {
  project_id: string
  memory_count: number
  pinned_count: number
  episodic_count: number
  total_requests: number
  raw_tokens: number
  forwarded_tokens: number
  tokens_saved: number
  tokens_saved_pct: number
  cached_tokens: number
  prefix_cache_hit_rate: number
  redundant_refetches: number
  avg_latency_ms: number
}

export interface StatsSummary {
  total_requests: number
  raw_tokens: number
  forwarded_tokens: number
  tokens_saved: number
  tokens_saved_pct: number
  cached_tokens: number
  prefix_cache_hit_rate: number
  redundant_refetches: number
  avg_latency_ms: number
  projects: ProjectStats[]
}

export interface MemoryListResponse {
  memories: MemoryRecord[]
  projects: string[]
  total: number
}

export interface MemorySearchResponse {
  query: string
  memories: MemoryRecord[]
  total: number
}

export interface PinMemoryRequest {
  id?: string
  project_id?: string
  scope?: CreateMemoryScope
  content?: string
  tags?: string[]
}

export interface PatchMemoryRequest {
  pinned?: boolean
  scope?: MemoryScope
  content?: string
  tags?: string[]
}

export interface MemoryItemResponse {
  memory: MemoryRecord
}

export interface MemoryDeleteResponse {
  deleted: boolean
  id: string
}

export function estimateTokens(text: string): number {
  const n = text.length
  if (n === 0) return 0
  return Math.floor((n + 3) / 4)
}

export function parseTagsInput(raw: string): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  for (const part of raw.split(',')) {
    const tag = part.trim()
    if (!tag || seen.has(tag)) continue
    seen.add(tag)
    out.push(tag)
  }
  return out
}

export function computeTokensSavedPct(stats: {
  raw_tokens: number
  tokens_saved: number
  tokens_saved_pct: number
}): number {
  if (stats.raw_tokens > 0) {
    return Math.max(0, Math.min(100, (stats.tokens_saved / stats.raw_tokens) * 100))
  }
  if (!Number.isFinite(stats.tokens_saved_pct) || stats.tokens_saved_pct <= 0) return 0
  return stats.tokens_saved_pct <= 1 ? stats.tokens_saved_pct * 100 : stats.tokens_saved_pct
}

export function computePrefixCacheHitPct(stats: {
  forwarded_tokens: number
  cached_tokens: number
  prefix_cache_hit_rate: number
}): number {
  if (stats.forwarded_tokens > 0) {
    return Math.max(0, Math.min(100, (stats.cached_tokens / stats.forwarded_tokens) * 100))
  }
  if (!Number.isFinite(stats.prefix_cache_hit_rate) || stats.prefix_cache_hit_rate <= 0) return 0
  return stats.prefix_cache_hit_rate <= 1
    ? stats.prefix_cache_hit_rate * 100
    : stats.prefix_cache_hit_rate
}

export function validateRuntimeConfig(cfg: RuntimeConfig): string | null {
  if (!Number.isFinite(cfg.compaction_threshold) || cfg.compaction_threshold < 1000) {
    return 'Compaction threshold must be at least 1,000 tokens.'
  }
  if (!Number.isFinite(cfg.keep_recent_turns) || cfg.keep_recent_turns < 1) {
    return 'Keep recent turns must be at least 1.'
  }
  if (!Number.isFinite(cfg.max_injected_tokens) || cfg.max_injected_tokens < 0) {
    return 'Max injected tokens must be 0 or greater.'
  }
  return null
}

export function formatRelativeTime(iso: string): string {
  if (!iso) return '—'
  const ts = Date.parse(iso)
  if (Number.isNaN(ts)) return iso
  const diffSec = Math.floor((Date.now() - ts) / 1000)
  if (diffSec < 60) return 'just now'
  if (diffSec < 3600) return `${Math.floor(diffSec / 60)}m ago`
  if (diffSec < 86400) return `${Math.floor(diffSec / 3600)}h ago`
  if (diffSec < 86400 * 30) return `${Math.floor(diffSec / 86400)}d ago`
  return new Date(ts).toLocaleDateString()
}
