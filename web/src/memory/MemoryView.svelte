<script lang="ts">
  import { onDestroy, onMount } from 'svelte'
  import Button from '../lib/ui/Button.svelte'
  import { notifications } from '../lib/notifications'
  import { memoryApi } from './api'
  import ProjectMemoryManager from './ProjectMemoryManager.svelte'
  import RuntimeControlsBar from './RuntimeControlsBar.svelte'
  import TelemetryCards from './TelemetryCards.svelte'
  import {
    DEFAULT_RUNTIME_CONFIG,
    type MemoryRecord,
    type MemoryScopeFilter,
    type PatchConfigRequest,
    type PinMemoryRequest,
    type RuntimeConfig,
    type StatsSummary,
  } from './types'

  let config = $state<RuntimeConfig>({ ...DEFAULT_RUNTIME_CONFIG })
  let configLoading = $state(true)
  let configSaving = $state(false)
  let configError = $state('')
  let configSavedNotice = $state('')
  let savedNoticeTimer: ReturnType<typeof setTimeout> | null = null

  let stats = $state<StatsSummary | null>(null)
  let statsLoading = $state(true)
  let statsError = $state('')

  let memories = $state<MemoryRecord[]>([])
  let totalMemories = $state(0)
  let knownProjects = $state<string[]>([])
  let memoriesLoading = $state(true)
  let memoriesError = $state('')

  let selectedProject = $state('')
  let selectedScope = $state<MemoryScopeFilter>('all')
  let searchQuery = $state('')
  let searchTimer: ReturnType<typeof setTimeout> | null = null
  let memoryFetchSeq = 0

  const isSearchActive = $derived(searchQuery.trim().length > 0)

  const allProjects = $derived.by(() => {
    const set = new Set<string>()
    for (const p of knownProjects) {
      if (p) set.add(p)
    }
    if (stats?.projects) {
      for (const p of stats.projects) {
        if (p.project_id) set.add(p.project_id)
      }
    }
    if (selectedProject) set.add(selectedProject)
    return Array.from(set).sort((a, b) => a.localeCompare(b))
  })

  function errMessage(err: unknown): string {
    return err instanceof Error ? err.message : String(err)
  }

  async function loadConfig() {
    configLoading = true
    configError = ''
    try {
      config = await memoryApi.getConfig()
    } catch (err) {
      configError = errMessage(err)
    } finally {
      configLoading = false
    }
  }

  async function loadStats() {
    statsLoading = true
    statsError = ''
    try {
      stats = await memoryApi.getStats()
    } catch (err) {
      statsError = errMessage(err)
    } finally {
      statsLoading = false
    }
  }

  async function loadMemories() {
    const seq = ++memoryFetchSeq
    memoriesLoading = true
    memoriesError = ''
    const scopeParam = selectedScope === 'all' ? undefined : selectedScope
    const projectParam = selectedProject || undefined
    const trimmedQuery = searchQuery.trim()
    try {
      if (trimmedQuery) {
        const res = await memoryApi.searchMemories({
          q: trimmedQuery,
          project_id: projectParam,
          scope: scopeParam,
        })
        if (seq !== memoryFetchSeq) return
        memories = res.memories ?? []
        totalMemories = res.total ?? memories.length
      } else {
        const res = await memoryApi.listMemories({
          project_id: projectParam,
          scope: scopeParam,
        })
        if (seq !== memoryFetchSeq) return
        memories = res.memories ?? []
        totalMemories = res.total ?? memories.length
        if (res.projects) {
          knownProjects = res.projects
        }
      }
    } catch (err) {
      if (seq !== memoryFetchSeq) return
      memoriesError = errMessage(err)
    } finally {
      if (seq === memoryFetchSeq) {
        memoriesLoading = false
      }
    }
  }

  async function refreshAll() {
    await Promise.all([loadConfig(), loadStats(), loadMemories()])
  }

  async function handleSaveConfig(patch: PatchConfigRequest) {
    configSaving = true
    configError = ''
    try {
      config = await memoryApi.patchConfig(patch)
      configSavedNotice = 'Saved'
      if (savedNoticeTimer) clearTimeout(savedNoticeTimer)
      savedNoticeTimer = setTimeout(() => {
        configSavedNotice = ''
      }, 2500)
      notifications.success('Memory middleware configuration updated')
    } catch (err) {
      const msg = errMessage(err)
      configError = msg
      notifications.error(msg, 'Failed to update memory config')
    } finally {
      configSaving = false
    }
  }

  function handleProjectChange(projectId: string) {
    selectedProject = projectId
    loadMemories()
  }

  function handleScopeChange(scope: MemoryScopeFilter) {
    selectedScope = scope
    loadMemories()
  }

  function handleSearchChange(query: string) {
    searchQuery = query
    if (searchTimer) clearTimeout(searchTimer)
    searchTimer = setTimeout(() => {
      loadMemories()
    }, 220)
  }

  function handleSearchSubmit() {
    if (searchTimer) clearTimeout(searchTimer)
    loadMemories()
  }

  async function handleCreateMemory(req: PinMemoryRequest): Promise<boolean> {
    try {
      await memoryApi.pinMemory(req)
      notifications.success('Pinned memory saved')
      await Promise.all([loadMemories(), loadStats()])
      return true
    } catch (err) {
      notifications.error(errMessage(err), 'Failed to save pinned memory')
      return false
    }
  }

  async function handleTogglePin(record: MemoryRecord) {
    const nextPinned = !record.pinned
    try {
      const res = await memoryApi.patchMemory(record.id, { pinned: nextPinned })
      const updated = res.memory
      memories = memories.map((item) => (item.id === updated.id ? updated : item))
      notifications.success(nextPinned ? 'Memory pinned' : 'Memory unpinned to episodic')
      await Promise.all([loadMemories(), loadStats()])
    } catch (err) {
      notifications.error(errMessage(err), 'Failed to update memory')
    }
  }

  async function handleDeleteMemory(record: MemoryRecord) {
    try {
      await memoryApi.deleteMemory(record.id)
      memories = memories.filter((item) => item.id !== record.id)
      totalMemories = Math.max(0, totalMemories - 1)
      notifications.success('Memory deleted')
      await loadStats()
    } catch (err) {
      notifications.error(errMessage(err), 'Failed to delete memory')
    }
  }

  onMount(() => {
    refreshAll()
  })

  onDestroy(() => {
    if (searchTimer) clearTimeout(searchTimer)
    if (savedNoticeTimer) clearTimeout(savedNoticeTimer)
  })
</script>

<div class="space-y-6">
  <!-- Top action strip -->
  <div class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
    <p class="text-sm text-text-muted">
      Project-scoped persistent memory and deterministic context pruning across gateway sessions.
    </p>
    <div class="flex items-center gap-2 shrink-0">
      <Button
        variant="secondary"
        size="sm"
        icon="refresh"
        loading={configLoading || statsLoading || memoriesLoading}
        onclick={refreshAll}
      >
        Refresh
      </Button>
    </div>
  </div>

  <!-- 1. Runtime Controls Bar -->
  <RuntimeControlsBar
    {config}
    loading={configLoading}
    saving={configSaving}
    error={configError}
    savedNotice={configSavedNotice}
    onSave={handleSaveConfig}
  />

  <!-- 2. Telemetry Cards & Per-Project Breakdown -->
  {#if statsError}
    <div
      class="flex items-center gap-2 rounded-xl border border-red-500/30 bg-red-500/10 px-4 py-3 text-xs text-red-500"
      role="alert"
    >
      <span class="material-symbols-outlined text-[16px] shrink-0">error</span>
      <span>Failed to load telemetry stats: {statsError}</span>
    </div>
  {/if}

  <TelemetryCards
    {stats}
    loading={statsLoading}
    {selectedProject}
    onSelectProject={handleProjectChange}
  />

  <!-- 3. Project Memory Manager -->
  <ProjectMemoryManager
    {memories}
    total={totalMemories}
    projects={allProjects}
    {selectedProject}
    {selectedScope}
    {searchQuery}
    {isSearchActive}
    loading={memoriesLoading}
    error={memoriesError}
    onProjectChange={handleProjectChange}
    onScopeChange={handleScopeChange}
    onSearchChange={handleSearchChange}
    onSearchSubmit={handleSearchSubmit}
    onCreateMemory={handleCreateMemory}
    onTogglePin={handleTogglePin}
    onDeleteMemory={handleDeleteMemory}
  />
</div>
