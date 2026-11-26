import {
  ApiError,
  getAuthHeaders,
  handleUnauthorized,
  responseErrorMessage,
} from '../api/client'
import type {
  MemoryDeleteResponse,
  MemoryItemResponse,
  MemoryListResponse,
  MemoryScope,
  MemorySearchResponse,
  PatchConfigRequest,
  PatchMemoryRequest,
  PinMemoryRequest,
  RuntimeConfig,
  StatsSummary,
} from './types'

async function memoryRequest<T>(path: string, options: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = {
    ...getAuthHeaders(),
    ...((options.headers as Record<string, string>) || {}),
  }
  const res = await fetch(path, { ...options, headers })
  if (res.status === 401) {
    handleUnauthorized(path)
  }
  if (!res.ok) {
    throw new ApiError(await responseErrorMessage(res), res.status)
  }
  return res.json() as Promise<T>
}

export const memoryApi = {
  getConfig(): Promise<RuntimeConfig> {
    return memoryRequest<RuntimeConfig>('/api/memory/config')
  },

  patchConfig(patch: PatchConfigRequest): Promise<RuntimeConfig> {
    return memoryRequest<RuntimeConfig>('/api/memory/config', {
      method: 'PATCH',
      body: JSON.stringify(patch),
    })
  },

  getStats(projectId?: string): Promise<StatsSummary> {
    const qs = new URLSearchParams()
    if (projectId && projectId.trim()) {
      qs.set('project_id', projectId.trim())
    }
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return memoryRequest<StatsSummary>(`/api/memory/stats${suffix}`)
  },

  listMemories(params?: {
    project_id?: string
    scope?: MemoryScope
    limit?: number
    offset?: number
  }): Promise<MemoryListResponse> {
    const qs = new URLSearchParams()
    if (params?.project_id) qs.set('project_id', params.project_id)
    if (params?.scope) qs.set('scope', params.scope)
    if (params?.limit !== undefined) qs.set('limit', String(params.limit))
    if (params?.offset !== undefined) qs.set('offset', String(params.offset))
    const suffix = qs.toString() ? `?${qs.toString()}` : ''
    return memoryRequest<MemoryListResponse>(`/api/memory${suffix}`)
  },

  searchMemories(params: {
    q: string
    project_id?: string
    scope?: MemoryScope
    limit?: number
  }): Promise<MemorySearchResponse> {
    const qs = new URLSearchParams()
    qs.set('q', params.q)
    if (params.project_id) qs.set('project_id', params.project_id)
    if (params.scope) qs.set('scope', params.scope)
    if (params.limit !== undefined) qs.set('limit', String(params.limit))
    return memoryRequest<MemorySearchResponse>(`/api/memory/search?${qs.toString()}`)
  },

  pinMemory(req: PinMemoryRequest): Promise<MemoryItemResponse> {
    return memoryRequest<MemoryItemResponse>('/api/memory/pin', {
      method: 'POST',
      body: JSON.stringify(req),
    })
  },

  patchMemory(id: string, patch: PatchMemoryRequest): Promise<MemoryItemResponse> {
    return memoryRequest<MemoryItemResponse>(`/api/memory/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(patch),
    })
  },

  deleteMemory(id: string): Promise<MemoryDeleteResponse> {
    return memoryRequest<MemoryDeleteResponse>(`/api/memory/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    })
  },
}
