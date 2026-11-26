<script lang="ts">
  import { fmtTokens } from '../lib/compactNumber'
  import {
    computePrefixCacheHitPct,
    computeTokensSavedPct,
    type StatsSummary,
  } from './types'

  interface Props {
    stats: StatsSummary | null
    loading?: boolean
    selectedProject?: string
    onSelectProject?: (projectId: string) => void
  }

  let {
    stats,
    loading = false,
    selectedProject = '',
    onSelectProject,
  }: Props = $props()

  const tokensSavedPct = $derived(stats ? computeTokensSavedPct(stats) : 0)
  const prefixCacheHitPct = $derived(stats ? computePrefixCacheHitPct(stats) : 0)
  const projects = $derived(stats?.projects ?? [])
</script>

<section class="space-y-4" aria-label="Memory Telemetry">
  <!-- KPI Cards -->
  <div class="grid grid-cols-2 gap-3 sm:gap-4 lg:grid-cols-4">
    <!-- Tokens Saved -->
    <div class="rounded-2xl border border-border bg-surface p-4 shadow-[var(--shadow-soft)] flex flex-col justify-between">
      <div class="flex items-center justify-between text-text-muted">
        <span class="text-xs font-medium uppercase tracking-wider">Tokens Saved</span>
        <span class="material-symbols-outlined text-[20px] text-emerald-500">savings</span>
      </div>
      <div class="mt-3">
        <div class="flex items-baseline gap-2">
          <span class="text-2xl font-bold text-text-main font-code">
            {loading && !stats ? '—' : fmtTokens(stats?.tokens_saved ?? 0)}
          </span>
          {#if stats}
            <span class="text-xs font-semibold text-emerald-500 font-code">
              {tokensSavedPct.toFixed(1)}%
            </span>
          {/if}
        </div>
        <p class="text-xs text-text-subtle mt-1 truncate">
          {fmtTokens(stats?.raw_tokens ?? 0)} raw → {fmtTokens(stats?.forwarded_tokens ?? 0)} forwarded
        </p>
      </div>
    </div>

    <!-- Prefix Cache Hit Rate -->
    <div class="rounded-2xl border border-border bg-surface p-4 shadow-[var(--shadow-soft)] flex flex-col justify-between">
      <div class="flex items-center justify-between text-text-muted">
        <span class="text-xs font-medium uppercase tracking-wider">Prefix Cache Hit</span>
        <span class="material-symbols-outlined text-[20px] text-cyan-400">cached</span>
      </div>
      <div class="mt-3">
        <div class="text-2xl font-bold text-text-main font-code">
          {loading && !stats ? '—' : `${prefixCacheHitPct.toFixed(1)}%`}
        </div>
        <p class="text-xs text-text-subtle mt-1 truncate">
          {fmtTokens(stats?.cached_tokens ?? 0)} cached / {fmtTokens(stats?.forwarded_tokens ?? 0)} forwarded
        </p>
      </div>
    </div>

    <!-- Redundant Re-fetch Count -->
    <div class="rounded-2xl border border-border bg-surface p-4 shadow-[var(--shadow-soft)] flex flex-col justify-between">
      <div class="flex items-center justify-between text-text-muted">
        <span class="text-xs font-medium uppercase tracking-wider">Redundant Re-fetches</span>
        <span class="material-symbols-outlined text-[20px] text-amber-400">repeat</span>
      </div>
      <div class="mt-3">
        <div class="text-2xl font-bold text-text-main font-code">
          {loading && !stats ? '—' : (stats?.redundant_refetches ?? 0).toLocaleString()}
        </div>
        <p class="text-xs text-text-subtle mt-1 truncate">
          Across {(stats?.total_requests ?? 0).toLocaleString()} requests
        </p>
      </div>
    </div>

    <!-- Avg Proxy Latency -->
    <div class="rounded-2xl border border-border bg-surface p-4 shadow-[var(--shadow-soft)] flex flex-col justify-between">
      <div class="flex items-center justify-between text-text-muted">
        <span class="text-xs font-medium uppercase tracking-wider">Avg Proxy Latency</span>
        <span class="material-symbols-outlined text-[20px] text-brand-500">speed</span>
      </div>
      <div class="mt-3">
        <div class="flex items-baseline gap-1">
          <span class="text-2xl font-bold text-text-main font-code">
            {loading && !stats ? '—' : (stats?.avg_latency_ms ?? 0).toFixed(1)}
          </span>
          <span class="text-xs text-text-muted font-code">ms</span>
        </div>
        <p class="text-xs text-text-subtle mt-1 truncate">
          Memory & pruning overhead
        </p>
      </div>
    </div>
  </div>

  <!-- Per-Project Breakdown -->
  {#if projects.length > 0}
    <div class="rounded-2xl border border-border bg-surface shadow-[var(--shadow-soft)] overflow-hidden">
      <div class="px-4 py-3 border-b border-border-subtle flex items-center justify-between gap-2">
        <div class="flex items-center gap-2">
          <span class="material-symbols-outlined text-[18px] text-brand-500">folder_data</span>
          <h3 class="text-xs font-semibold uppercase tracking-wider text-text-muted">
            Per-Project Breakdown
          </h3>
        </div>
        <span class="text-xs text-text-subtle">
          {projects.length} {projects.length === 1 ? 'project' : 'projects'}
        </span>
      </div>

      <div class="overflow-x-auto">
        <table class="w-full text-left text-xs">
          <thead>
            <tr class="border-b border-border-subtle bg-surface-2/50 text-text-muted">
              <th class="py-2.5 px-4 font-semibold">Project</th>
              <th class="py-2.5 px-3 font-semibold text-right">Memories</th>
              <th class="py-2.5 px-3 font-semibold text-right">Requests</th>
              <th class="py-2.5 px-3 font-semibold text-right">Tokens Saved</th>
              <th class="py-2.5 px-3 font-semibold text-right">Cache Hit</th>
              <th class="py-2.5 px-3 font-semibold text-right">Re-fetches</th>
              <th class="py-2.5 px-4 font-semibold text-right">Avg Latency</th>
            </tr>
          </thead>
          <tbody class="divide-y divide-border-subtle">
            {#each projects as proj (proj.project_id)}
              {@const savedPct = computeTokensSavedPct(proj)}
              {@const hitPct = computePrefixCacheHitPct(proj)}
              {@const isActive = selectedProject === proj.project_id}
              <tr class="transition-colors {isActive ? 'bg-brand-500/8' : 'hover:bg-surface-2/40'}">
                <td class="py-2.5 px-4">
                  {#if onSelectProject}
                    <button
                      type="button"
                      onclick={() => onSelectProject(isActive ? '' : proj.project_id)}
                      class="inline-flex items-center gap-1.5 font-code font-medium text-text-main hover:text-brand-500 cursor-pointer transition-colors"
                      title={isActive ? 'Clear project filter' : `Filter by ${proj.project_id}`}
                    >
                      <span class="truncate max-w-[200px]">{proj.project_id}</span>
                      {#if isActive}
                        <span class="text-[10px] px-1.5 py-0.5 rounded bg-brand-500/15 text-brand-500 font-sans">
                          filtered
                        </span>
                      {/if}
                    </button>
                  {:else}
                    <span class="font-code text-text-main">{proj.project_id}</span>
                  {/if}
                </td>
                <td class="py-2.5 px-3 text-right font-code text-text-muted">
                  <span class="text-text-main font-medium">{proj.memory_count}</span>
                  <span class="text-[11px] text-text-subtle ml-1">
                    ({proj.pinned_count}p / {proj.episodic_count}e)
                  </span>
                </td>
                <td class="py-2.5 px-3 text-right font-code text-text-main">
                  {proj.total_requests.toLocaleString()}
                </td>
                <td class="py-2.5 px-3 text-right font-code">
                  <span class="text-text-main">{fmtTokens(proj.tokens_saved)}</span>
                  <span class="text-emerald-500 ml-1">({savedPct.toFixed(1)}%)</span>
                </td>
                <td class="py-2.5 px-3 text-right font-code text-cyan-400">
                  {hitPct.toFixed(1)}%
                </td>
                <td class="py-2.5 px-3 text-right font-code text-text-main">
                  {proj.redundant_refetches.toLocaleString()}
                </td>
                <td class="py-2.5 px-4 text-right font-code text-text-muted">
                  {proj.avg_latency_ms.toFixed(1)} ms
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    </div>
  {/if}
</section>
