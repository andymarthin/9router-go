<script lang="ts">
  import Badge from '../lib/ui/Badge.svelte'
  import Button from '../lib/ui/Button.svelte'
  import Toggle from '../lib/ui/Toggle.svelte'
  import {
    validateRuntimeConfig,
    type PatchConfigRequest,
    type RuntimeConfig,
  } from './types'

  interface Props {
    config: RuntimeConfig
    loading?: boolean
    saving?: boolean
    error?: string
    savedNotice?: string
    onSave: (patch: PatchConfigRequest) => Promise<void>
  }

  let {
    config,
    loading = false,
    saving = false,
    error = '',
    savedNotice = '',
    onSave,
  }: Props = $props()

  let compactionThreshold = $state(32000)
  let keepRecentTurns = $state(6)
  let maxInjectedTokens = $state(1000)
  let togglingKey = $state<'enabled' | 'shadow_mode' | null>(null)
  let localValidationError = $state('')

  $effect(() => {
    compactionThreshold = config.compaction_threshold
    keepRecentTurns = config.keep_recent_turns
    maxInjectedTokens = config.max_injected_tokens
  })

  const hasNumericChanges = $derived(
    Number(compactionThreshold) !== config.compaction_threshold ||
      Number(keepRecentTurns) !== config.keep_recent_turns ||
      Number(maxInjectedTokens) !== config.max_injected_tokens
  )

  const displayError = $derived(localValidationError || error)

  async function handleToggle(field: 'enabled' | 'shadow_mode', nextValue: boolean) {
    localValidationError = ''
    togglingKey = field
    try {
      await onSave({ [field]: nextValue })
    } finally {
      togglingKey = null
    }
  }

  async function handleSaveNumeric(e: SubmitEvent) {
    e.preventDefault()
    const candidate: RuntimeConfig = {
      enabled: config.enabled,
      shadow_mode: config.shadow_mode,
      compaction_threshold: Math.trunc(Number(compactionThreshold)),
      keep_recent_turns: Math.trunc(Number(keepRecentTurns)),
      max_injected_tokens: Math.trunc(Number(maxInjectedTokens)),
    }
    const validationErr = validateRuntimeConfig(candidate)
    if (validationErr) {
      localValidationError = validationErr
      return
    }
    localValidationError = ''
    await onSave({
      compaction_threshold: candidate.compaction_threshold,
      keep_recent_turns: candidate.keep_recent_turns,
      max_injected_tokens: candidate.max_injected_tokens,
    })
  }
</script>

<section
  class="rounded-2xl border border-border bg-surface p-4 sm:p-5 shadow-[var(--shadow-soft)] space-y-4"
  aria-label="Runtime Controls"
>
  <div class="flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
    <div class="flex flex-wrap items-center gap-3">
      <div class="flex items-center gap-2">
        <span class="material-symbols-outlined text-[20px] text-brand-500">tune</span>
        <h2 class="text-sm font-semibold text-text-main">Runtime Controls</h2>
      </div>

      {#if !config.enabled}
        <Badge tone="neutral" dot size="sm">Middleware Off</Badge>
      {:else if config.shadow_mode}
        <Badge tone="warning" dot size="sm">Shadow Mode (Observe Only)</Badge>
      {:else}
        <Badge tone="success" dot size="sm">Active Pruning</Badge>
      {/if}
    </div>

    <!-- Live switches -->
    <div class="flex flex-wrap items-center gap-4 sm:gap-6">
      <div class="flex items-center gap-2.5">
        <Toggle
          checked={config.enabled}
          disabled={loading || togglingKey !== null}
          label="Enable Memory Middleware"
          title="Enable or disable project memory and context pruning"
          onChange={(v) => handleToggle('enabled', v)}
        />
        <div class="leading-tight">
          <div class="text-xs font-semibold text-text-main">Enabled</div>
          <div class="text-[11px] text-text-subtle">Process chat requests</div>
        </div>
      </div>

      <div class="h-6 w-px bg-border-subtle hidden sm:block" aria-hidden="true"></div>

      <div class="flex items-center gap-2.5">
        <Toggle
          checked={config.shadow_mode}
          disabled={loading || !config.enabled || togglingKey !== null}
          label="Toggle Shadow Mode"
          title="Log telemetry without mutating upstream requests"
          onChange={(v) => handleToggle('shadow_mode', v)}
        />
        <div class="leading-tight">
          <div class="text-xs font-semibold text-text-main">Shadow Mode</div>
          <div class="text-[11px] text-text-subtle">Dry-run telemetry only</div>
        </div>
      </div>
    </div>
  </div>

  <!-- Numeric threshold controls -->
  <form
    onsubmit={handleSaveNumeric}
    class="pt-3 border-t border-border-subtle flex flex-col gap-3 lg:flex-row lg:items-end lg:justify-between"
  >
    <div class="grid grid-cols-1 sm:grid-cols-3 gap-3 flex-1">
      <label class="flex flex-col gap-1">
        <span class="text-xs font-medium text-text-muted">Compaction Threshold</span>
        <div class="relative">
          <input
            type="number"
            min="1000"
            step="500"
            disabled={loading || saving}
            bind:value={compactionThreshold}
            oninput={() => (localValidationError = '')}
            class="w-full h-9 pl-3 pr-16 rounded-[10px] bg-surface-2 border border-border text-sm font-code text-text-main focus:outline-none focus:ring-2 focus:ring-brand-500/30 focus:border-brand-500/50 disabled:opacity-50"
          />
          <span class="pointer-events-none absolute inset-y-0 right-3 flex items-center text-[11px] text-text-subtle">
            tokens
          </span>
        </div>
      </label>

      <label class="flex flex-col gap-1">
        <span class="text-xs font-medium text-text-muted">Keep Recent Turns</span>
        <div class="relative">
          <input
            type="number"
            min="1"
            step="1"
            disabled={loading || saving}
            bind:value={keepRecentTurns}
            oninput={() => (localValidationError = '')}
            class="w-full h-9 pl-3 pr-14 rounded-[10px] bg-surface-2 border border-border text-sm font-code text-text-main focus:outline-none focus:ring-2 focus:ring-brand-500/30 focus:border-brand-500/50 disabled:opacity-50"
          />
          <span class="pointer-events-none absolute inset-y-0 right-3 flex items-center text-[11px] text-text-subtle">
            turns
          </span>
        </div>
      </label>

      <label class="flex flex-col gap-1">
        <span class="text-xs font-medium text-text-muted">Max Injected Tokens</span>
        <div class="relative">
          <input
            type="number"
            min="0"
            step="100"
            disabled={loading || saving}
            bind:value={maxInjectedTokens}
            oninput={() => (localValidationError = '')}
            class="w-full h-9 pl-3 pr-16 rounded-[10px] bg-surface-2 border border-border text-sm font-code text-text-main focus:outline-none focus:ring-2 focus:ring-brand-500/30 focus:border-brand-500/50 disabled:opacity-50"
          />
          <span class="pointer-events-none absolute inset-y-0 right-3 flex items-center text-[11px] text-text-subtle">
            tokens
          </span>
        </div>
      </label>
    </div>

    <div class="flex items-center gap-3 shrink-0">
      {#if savedNotice && !hasNumericChanges && !displayError}
        <span class="inline-flex items-center gap-1 text-xs text-success font-medium">
          <span class="material-symbols-outlined text-[16px]">check_circle</span>
          {savedNotice}
        </span>
      {/if}
      <Button
        type="submit"
        variant="primary"
        size="md"
        icon="save"
        loading={saving && togglingKey === null}
        disabled={loading || saving || !hasNumericChanges}
      >
        Save Limits
      </Button>
    </div>
  </form>

  {#if displayError}
    <div
      class="flex items-center gap-2 rounded-[10px] border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-500"
      role="alert"
    >
      <span class="material-symbols-outlined text-[16px] shrink-0">error</span>
      <span>{displayError}</span>
    </div>
  {/if}
</section>
