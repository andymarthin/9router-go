<script lang="ts">
  import Badge from '../lib/ui/Badge.svelte'
  import Button from '../lib/ui/Button.svelte'
  import {
    CREATE_MEMORY_SCOPES,
    MEMORY_SCOPE_FILTERS,
    estimateTokens,
    formatRelativeTime,
    parseTagsInput,
    type CreateMemoryScope,
    type MemoryRecord,
    type MemoryScope,
    type MemoryScopeFilter,
    type PinMemoryRequest,
  } from './types'

  interface Props {
    memories: MemoryRecord[]
    total: number
    projects: string[]
    selectedProject: string
    selectedScope: MemoryScopeFilter
    searchQuery: string
    isSearchActive: boolean
    loading?: boolean
    error?: string
    onProjectChange: (projectId: string) => void
    onScopeChange: (scope: MemoryScopeFilter) => void
    onSearchChange: (query: string) => void
    onSearchSubmit: () => void
    onCreateMemory: (req: PinMemoryRequest) => Promise<boolean>
    onTogglePin: (record: MemoryRecord) => Promise<void>
    onDeleteMemory: (record: MemoryRecord) => Promise<void>
  }

  let {
    memories,
    total,
    projects,
    selectedProject,
    selectedScope,
    searchQuery,
    isSearchActive,
    loading = false,
    error = '',
    onProjectChange,
    onScopeChange,
    onSearchChange,
    onSearchSubmit,
    onCreateMemory,
    onTogglePin,
    onDeleteMemory,
  }: Props = $props()

  // Inline "+ Add Pinned Memory" form state
  let showCreateForm = $state(false)
  let newProjectId = $state('global')
  let newScope = $state<CreateMemoryScope>('pinned')
  let newContent = $state('')
  let newTags = $state('')
  let creating = $state(false)
  let createError = $state('')

  // Row-level busy & delete-confirmation state
  let busyRowIds = $state<Record<string, 'pin' | 'delete'>>({})
  let confirmDeleteId = $state<string | null>(null)
  let expandedIds = $state<Record<string, boolean>>({})

  const estimatedNewTokens = $derived(estimateTokens(newContent.trim()))

  function openCreateForm() {
    showCreateForm = !showCreateForm
    if (showCreateForm) {
      newProjectId = selectedProject || 'global'
      newScope = selectedScope === 'global' ? 'global' : 'pinned'
      createError = ''
    }
  }

  async function handleCreateSubmit(e: SubmitEvent) {
    e.preventDefault()
    const content = newContent.trim()
    if (!content) {
      createError = 'Memory content is required.'
      return
    }
    createError = ''
    creating = true
    try {
      const ok = await onCreateMemory({
        project_id: newScope === 'global' ? 'global' : newProjectId.trim() || 'global',
        scope: newScope,
        content,
        tags: parseTagsInput(newTags),
      })
      if (ok) {
        newContent = ''
        newTags = ''
        showCreateForm = false
      }
    } finally {
      creating = false
    }
  }

  async function handleTogglePin(record: MemoryRecord) {
    busyRowIds = { ...busyRowIds, [record.id]: 'pin' }
    try {
      await onTogglePin(record)
    } finally {
      const next = { ...busyRowIds }
      delete next[record.id]
      busyRowIds = next
    }
  }

  async function handleDelete(record: MemoryRecord) {
    if (confirmDeleteId !== record.id) {
      confirmDeleteId = record.id
      return
    }
    confirmDeleteId = null
    busyRowIds = { ...busyRowIds, [record.id]: 'delete' }
    try {
      await onDeleteMemory(record)
    } finally {
      const next = { ...busyRowIds }
      delete next[record.id]
      busyRowIds = next
    }
  }

  function scopeBadgeTone(scope: MemoryScope): 'primary' | 'info' | 'warning' {
    if (scope === 'pinned') return 'primary'
    if (scope === 'global') return 'warning'
    return 'info'
  }

  function toggleExpand(id: string) {
    expandedIds = { ...expandedIds, [id]: !expandedIds[id] }
  }
</script>

<section
  class="rounded-2xl border border-border bg-surface shadow-[var(--shadow-soft)] overflow-hidden"
  aria-label="Project Memory Manager"
>
  <!-- Header & Filters -->
  <div class="p-4 sm:p-5 border-b border-border-subtle space-y-4">
    <div class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
      <div>
        <h2 class="text-sm font-semibold text-text-main flex items-center gap-2">
          <span class="material-symbols-outlined text-[20px] text-brand-500">memory</span>
          Project Memory Manager
          <span class="text-xs font-normal text-text-subtle font-code">
            ({total})
          </span>
        </h2>
        <p class="text-xs text-text-muted mt-0.5">
          Inspect, search (FTS5), pin, or prune memories injected into project sessions.
        </p>
      </div>

      <Button
        variant={showCreateForm ? 'secondary' : 'primary'}
        size="sm"
        icon={showCreateForm ? 'close' : 'add'}
        onclick={openCreateForm}
      >
        {showCreateForm ? 'Cancel' : 'Add Pinned Memory'}
      </Button>
    </div>

    <!-- Filter Toolbar -->
    <div class="flex flex-col gap-3 lg:flex-row lg:items-center">
      <!-- Project dropdown -->
      <div class="flex items-center gap-2 shrink-0">
        <label class="text-xs font-medium text-text-muted" for="memory-project-select">
          Project
        </label>
        <select
          id="memory-project-select"
          value={selectedProject}
          onchange={(e) => onProjectChange((e.currentTarget as HTMLSelectElement).value)}
          class="h-9 min-w-[160px] max-w-[240px] rounded-[10px] bg-surface-2 border border-border px-3 text-xs font-code text-text-main focus:outline-none focus:ring-2 focus:ring-brand-500/30 focus:border-brand-500/50 cursor-pointer"
        >
          <option value="">All Projects</option>
          {#each projects as proj (proj)}
            <option value={proj}>{proj}</option>
          {/each}
        </select>
      </div>

      <!-- Scope segmented filter -->
      <div
        class="inline-flex items-center rounded-[10px] bg-surface-2 p-0.5 border border-border-subtle self-start"
        role="tablist"
        aria-label="Filter by memory scope"
      >
        {#each MEMORY_SCOPE_FILTERS as opt (opt.value)}
          {@const active = selectedScope === opt.value}
          <button
            type="button"
            role="tab"
            aria-selected={active}
            onclick={() => onScopeChange(opt.value)}
            class="px-3 py-1.5 text-xs font-medium rounded-[8px] transition-colors cursor-pointer {active
              ? 'bg-surface text-text-main shadow-sm'
              : 'text-text-muted hover:text-text-main'}"
          >
            {opt.label}
          </button>
        {/each}
      </div>

      <!-- FTS5 Search Input -->
      <form
        class="relative flex-1 min-w-[200px]"
        onsubmit={(e) => {
          e.preventDefault()
          onSearchSubmit()
        }}
      >
        <span
          class="material-symbols-outlined text-[18px] text-text-muted pointer-events-none absolute left-3 top-1/2 -translate-y-1/2"
        >
          search
        </span>
        <input
          type="search"
          value={searchQuery}
          oninput={(e) => onSearchChange((e.currentTarget as HTMLInputElement).value)}
          placeholder="Search memories with FTS5 (e.g. sqlite WAL, auth, middleware)..."
          aria-label="Search memories"
          class="w-full h-9 pl-9 pr-16 rounded-[10px] bg-surface-2 border border-border text-xs text-text-main placeholder-text-subtle focus:outline-none focus:ring-2 focus:ring-brand-500/30 focus:border-brand-500/50"
        />
        {#if searchQuery}
          <button
            type="button"
            onclick={() => onSearchChange('')}
            aria-label="Clear search"
            class="absolute right-2.5 top-1/2 -translate-y-1/2 text-text-muted hover:text-text-main p-0.5 cursor-pointer"
          >
            <span class="material-symbols-outlined text-[16px]">close</span>
          </button>
        {/if}
      </form>
    </div>

    <!-- Inline "+ Add Pinned Memory" Form -->
    {#if showCreateForm}
      <form
        onsubmit={handleCreateSubmit}
        class="rounded-xl border border-brand-500/25 bg-surface-2/60 p-4 space-y-3"
      >
        <div class="flex items-center justify-between">
          <h3 class="text-xs font-semibold text-text-main flex items-center gap-1.5">
            <span class="material-symbols-outlined text-[16px] text-brand-500">push_pin</span>
            New Pinned Memory
          </h3>
          <span class="text-[11px] font-code text-text-subtle">
            ~{estimatedNewTokens} tokens
          </span>
        </div>

        <div class="grid grid-cols-1 sm:grid-cols-3 gap-3">
          <label class="flex flex-col gap-1">
            <span class="text-[11px] font-medium text-text-muted">Scope</span>
            <select
              bind:value={newScope}
              class="h-9 rounded-[10px] bg-surface border border-border px-3 text-xs text-text-main focus:outline-none focus:ring-2 focus:ring-brand-500/30"
            >
              {#each CREATE_MEMORY_SCOPES as opt (opt.value)}
                <option value={opt.value}>{opt.label}</option>
              {/each}
            </select>
          </label>

          <label class="flex flex-col gap-1">
            <span class="text-[11px] font-medium text-text-muted">Project ID</span>
            <input
              type="text"
              list="memory-project-suggestions"
              bind:value={newProjectId}
              disabled={newScope === 'global'}
              placeholder="e.g. 9router-go"
              class="h-9 rounded-[10px] bg-surface border border-border px-3 text-xs font-code text-text-main placeholder-text-subtle focus:outline-none focus:ring-2 focus:ring-brand-500/30 disabled:opacity-50"
            />
            <datalist id="memory-project-suggestions">
              {#each projects as proj (proj)}
                <option value={proj}></option>
              {/each}
            </datalist>
          </label>

          <label class="flex flex-col gap-1">
            <span class="text-[11px] font-medium text-text-muted">Tags (comma-separated)</span>
            <input
              type="text"
              bind:value={newTags}
              placeholder="architecture, conventions, sqlite"
              class="h-9 rounded-[10px] bg-surface border border-border px-3 text-xs text-text-main placeholder-text-subtle focus:outline-none focus:ring-2 focus:ring-brand-500/30"
            />
          </label>
        </div>

        <label class="flex flex-col gap-1">
          <span class="text-[11px] font-medium text-text-muted">Memory Content</span>
          <textarea
            rows="3"
            bind:value={newContent}
            oninput={() => (createError = '')}
            placeholder="Concise fact, convention, or architectural decision to inject into matching project sessions..."
            class="w-full rounded-[10px] bg-surface border border-border p-3 text-xs text-text-main placeholder-text-subtle focus:outline-none focus:ring-2 focus:ring-brand-500/30 resize-y"
          ></textarea>
        </label>

        {#if createError}
          <p class="text-xs text-red-500 flex items-center gap-1" role="alert">
            <span class="material-symbols-outlined text-[14px]">error</span>
            {createError}
          </p>
        {/if}

        <div class="flex items-center justify-end gap-2">
          <Button
            type="button"
            variant="ghost"
            size="sm"
            disabled={creating}
            onclick={() => (showCreateForm = false)}
          >
            Cancel
          </Button>
          <Button
            type="submit"
            variant="primary"
            size="sm"
            icon="push_pin"
            loading={creating}
            disabled={creating || !newContent.trim()}
          >
            Save Pinned Memory
          </Button>
        </div>
      </form>
    {/if}
  </div>

  <!-- Error State -->
  {#if error}
    <div class="p-4 border-b border-border-subtle bg-red-500/10 text-xs text-red-500 flex items-center gap-2" role="alert">
      <span class="material-symbols-outlined text-[16px] shrink-0">error</span>
      <span>{error}</span>
    </div>
  {/if}

  <!-- Active Search Indicator -->
  {#if isSearchActive}
    <div class="px-4 py-2 bg-brand-500/5 border-b border-border-subtle flex items-center justify-between text-xs">
      <span class="text-text-muted">
        FTS5 search results for <strong class="font-code text-text-main">"{searchQuery.trim()}"</strong>
        — {total} {total === 1 ? 'match' : 'matches'}
      </span>
      <button
        type="button"
        onclick={() => onSearchChange('')}
        class="text-brand-500 hover:underline font-medium cursor-pointer"
      >
        Clear search
      </button>
    </div>
  {/if}

  <!-- Memory List / Table -->
  {#if loading && memories.length === 0}
    <div class="py-14 flex flex-col items-center justify-center gap-2 text-text-muted">
      <span class="material-symbols-outlined text-[24px] animate-spin text-brand-500">progress_activity</span>
      <span class="text-xs">Loading memories…</span>
    </div>
  {:else if memories.length === 0}
    <div class="py-14 px-6 flex flex-col items-center justify-center text-center gap-2">
      <div class="size-11 rounded-xl bg-surface-2 border border-border-subtle flex items-center justify-center text-text-muted">
        <span class="material-symbols-outlined text-[22px]">
          {isSearchActive ? 'search_off' : 'memory'}
        </span>
      </div>
      <h3 class="text-sm font-semibold text-text-main mt-1">
        {isSearchActive ? 'No matching memories found' : 'No memories stored yet'}
      </h3>
      <p class="text-xs text-text-muted max-w-md">
        {isSearchActive
          ? 'Try a broader FTS5 query, switch scope back to All, or clear the project filter.'
          : 'Memories are automatically extracted as episodic facts from chat sessions, or you can pin project rules manually.'}
      </p>
      {#if !isSearchActive && !showCreateForm}
        <div class="mt-2">
          <Button variant="outline" size="sm" icon="add" onclick={openCreateForm}>
            Add Pinned Memory
          </Button>
        </div>
      {/if}
    </div>
  {:else}
    <div class="overflow-x-auto">
      <table class="w-full text-left text-xs">
        <thead>
          <tr class="border-b border-border-subtle bg-surface-2/50 text-text-muted">
            <th class="py-2.5 px-4 font-semibold w-28">Scope</th>
            <th class="py-2.5 px-3 font-semibold w-36">Project</th>
            <th class="py-2.5 px-3 font-semibold">Content & Tags</th>
            <th class="py-2.5 px-3 font-semibold text-right w-24">Tokens</th>
            <th class="py-2.5 px-3 font-semibold text-right w-28">Last Used</th>
            <th class="py-2.5 px-4 font-semibold text-right w-36">Actions</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-border-subtle">
          {#each memories as rec (rec.id)}
            {@const rowBusy = busyRowIds[rec.id]}
            {@const isLong = rec.content.length > 220}
            {@const isExpanded = !!expandedIds[rec.id]}
            <tr class="hover:bg-surface-2/35 transition-colors align-top">
              <td class="py-3 px-4">
                <Badge tone={scopeBadgeTone(rec.scope)} size="sm" dot>
                  {rec.scope}
                </Badge>
              </td>

              <td class="py-3 px-3">
                <span
                  class="inline-block max-w-[140px] truncate font-code text-[11px] px-2 py-0.5 rounded-md bg-surface-2 border border-border-subtle text-text-main"
                  title={rec.project_id}
                >
                  {rec.project_id}
                </span>
              </td>

              <td class="py-3 px-3 max-w-xl">
                <p class="text-xs text-text-main whitespace-pre-wrap break-words leading-relaxed">
                  {isLong && !isExpanded ? `${rec.content.slice(0, 220)}…` : rec.content}
                </p>
                {#if isLong}
                  <button
                    type="button"
                    onclick={() => toggleExpand(rec.id)}
                    class="mt-1 text-[11px] font-medium text-brand-500 hover:underline cursor-pointer"
                  >
                    {isExpanded ? 'Show less' : 'Show more'}
                  </button>
                {/if}
                {#if rec.tags && rec.tags.length > 0}
                  <div class="flex flex-wrap gap-1 mt-2">
                    {#each rec.tags as tag (tag)}
                      <span class="px-1.5 py-0.5 rounded bg-surface-2 border border-border-subtle text-[10px] font-code text-text-muted">
                        #{tag}
                      </span>
                    {/each}
                  </div>
                {/if}
              </td>

              <td class="py-3 px-3 text-right font-code text-text-muted whitespace-nowrap">
                {rec.token_count.toLocaleString()}
              </td>

              <td
                class="py-3 px-3 text-right text-text-subtle whitespace-nowrap"
                title={rec.last_used_at || rec.created_at}
              >
                {formatRelativeTime(rec.last_used_at || rec.created_at)}
              </td>

              <td class="py-3 px-4 text-right whitespace-nowrap">
                <div class="inline-flex items-center justify-end gap-1.5">
                  <button
                    type="button"
                    disabled={!!rowBusy}
                    onclick={() => handleTogglePin(rec)}
                    title={rec.pinned ? 'Unpin to episodic' : 'Pin memory'}
                    class="inline-flex items-center gap-1 h-7 px-2 rounded-[8px] border text-[11px] font-medium transition-colors cursor-pointer disabled:opacity-50 {rec.pinned
                      ? 'border-brand-500/30 bg-brand-500/10 text-brand-500 hover:bg-brand-500/20'
                      : 'border-border bg-surface-2 text-text-muted hover:text-text-main hover:border-brand-500/40'}"
                  >
                    <span class="material-symbols-outlined text-[14px] {rowBusy === 'pin' ? 'animate-spin' : ''}">
                      {rowBusy === 'pin' ? 'progress_activity' : rec.pinned ? 'keep_off' : 'push_pin'}
                    </span>
                    <span>{rec.pinned ? 'Unpin' : 'Pin'}</span>
                  </button>

                  {#if confirmDeleteId === rec.id}
                    <button
                      type="button"
                      disabled={!!rowBusy}
                      onclick={() => handleDelete(rec)}
                      class="inline-flex items-center gap-1 h-7 px-2 rounded-[8px] bg-danger text-white text-[11px] font-semibold hover:bg-danger/85 cursor-pointer disabled:opacity-50"
                    >
                      Confirm
                    </button>
                    <button
                      type="button"
                      onclick={() => (confirmDeleteId = null)}
                      class="inline-flex items-center h-7 px-1.5 rounded-[8px] text-[11px] text-text-muted hover:text-text-main cursor-pointer"
                    >
                      Cancel
                    </button>
                  {:else}
                    <button
                      type="button"
                      disabled={!!rowBusy}
                      onclick={() => handleDelete(rec)}
                      title="Delete memory"
                      aria-label="Delete memory"
                      class="inline-flex items-center justify-center size-7 rounded-[8px] border border-border bg-surface-2 text-text-muted hover:text-red-500 hover:border-red-500/40 hover:bg-red-500/10 transition-colors cursor-pointer disabled:opacity-50"
                    >
                      <span class="material-symbols-outlined text-[15px] {rowBusy === 'delete' ? 'animate-spin' : ''}">
                        {rowBusy === 'delete' ? 'progress_activity' : 'delete'}
                      </span>
                    </button>
                  {/if}
                </div>
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {/if}
</section>
