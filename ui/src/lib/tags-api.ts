import { apiFetch } from './bridge'
import type {
  EntryItem,
  EntryTagsPayload,
  EntryTagsUpdateInput,
  TagDefItem,
  TagEventItem,
  TagKind,
  TagPromoteInput,
  TagUpsertInput,
} from './types'

export interface ListTagsParams {
  dept_id?: string
  kind?: TagKind | 'all'
  include_global?: boolean
  enabled_only?: boolean
}

function normalizeStringList(raw: unknown): string[] {
  if (Array.isArray(raw)) {
    return raw.map((v) => String(v).trim()).filter(Boolean)
  }
  if (typeof raw === 'string' && raw.trim()) {
    return raw
      .split(/[,，]+/)
      .map((s) => s.trim())
      .filter(Boolean)
  }
  return []
}

function normalizeEntryTags(
  entryId: string,
  res: Partial<EntryTagsPayload> & { entry?: Partial<EntryItem>; timeline?: TagEventItem[] },
): EntryTagsPayload {
  const events = Array.isArray(res.events)
    ? res.events
    : Array.isArray(res.timeline)
      ? res.timeline
      : []
  return {
    entry_id: res.entry_id || res.entry?.id || entryId,
    entry_name: res.entry_name || res.entry?.name,
    phone: res.phone || res.entry?.phone,
    tags: normalizeStringList(res.tags ?? res.entry?.tags),
    locked_tags: normalizeStringList(res.locked_tags ?? res.entry?.locked_tags),
    opt_out: typeof res.opt_out === 'boolean' ? res.opt_out : res.entry?.opt_out,
    events,
  }
}

export async function listTags(params?: ListTagsParams): Promise<TagDefItem[]> {
  const qs = new URLSearchParams()
  if (params?.dept_id !== undefined) {
    qs.set('dept_id', params.dept_id)
  }
  if (params?.kind && params.kind !== 'all') {
    qs.set('kind', params.kind)
  }
  if (params?.include_global !== undefined) {
    qs.set('include_global', params.include_global ? 'true' : 'false')
  }
  if (params?.enabled_only !== undefined) {
    qs.set('enabled_only', params.enabled_only ? 'true' : 'false')
  }
  const query = qs.toString()
  const path = query ? `/api/v1/tags?${query}` : '/api/v1/tags'
  const res = await apiFetch<{ items?: TagDefItem[]; tags?: TagDefItem[] }>('GET', path, undefined, true)
  return res.tags ?? res.items ?? []
}

export async function upsertTag(input: TagUpsertInput): Promise<TagDefItem> {
  if (input.id) {
    return updateTag(input.id, input)
  }
  const res = await apiFetch<{ tag?: TagDefItem } & Partial<TagDefItem>>('POST', '/api/v1/tags', input, true)
  return (res.tag ?? res) as TagDefItem
}

export async function updateTag(id: string, input: Partial<TagUpsertInput>): Promise<TagDefItem> {
  const res = await apiFetch<{ tag?: TagDefItem } & Partial<TagDefItem>>(
    'PUT',
    `/api/v1/tags/${encodeURIComponent(id)}`,
    input,
    true,
  )
  return (res.tag ?? res) as TagDefItem
}

export async function deleteTag(id: string): Promise<void> {
  await apiFetch('DELETE', `/api/v1/tags/${encodeURIComponent(id)}`, undefined, true)
}

export async function promoteTag(id: string, input: TagPromoteInput = {}): Promise<TagDefItem> {
  const res = await apiFetch<{ tag?: TagDefItem } & Partial<TagDefItem>>(
    'POST',
    `/api/v1/tags/${encodeURIComponent(id)}/promote`,
    input,
    true,
  )
  return (res.tag ?? res) as TagDefItem
}

export async function mergeTag(
  id: string,
  targetTagId: string,
): Promise<{ merged?: boolean; updated_entries?: number; target?: TagDefItem }> {
  return apiFetch<{ merged?: boolean; updated_entries?: number; target?: TagDefItem }>(
    'POST',
    `/api/v1/tags/${encodeURIComponent(id)}/merge`,
    { target_tag_id: targetTagId },
    true,
  )
}

export async function getEntryTags(entryId: string): Promise<EntryTagsPayload> {
  const res = await apiFetch<
    Partial<EntryTagsPayload> & { entry?: Partial<EntryItem>; timeline?: TagEventItem[] }
  >('GET', `/api/v1/entries/${encodeURIComponent(entryId)}/tags`, undefined, true)
  return normalizeEntryTags(entryId, res)
}

export async function updateEntryTags(
  entryId: string,
  payload: EntryTagsUpdateInput,
): Promise<EntryTagsPayload> {
  const res = await apiFetch<
    Partial<EntryTagsPayload> & { entry?: Partial<EntryItem>; timeline?: TagEventItem[] }
  >('POST', `/api/v1/entries/${encodeURIComponent(entryId)}/tags`, payload, true)
  return normalizeEntryTags(entryId, res)
}

export async function previewTagEntries(
  includeTags: string[],
  excludeTags: string[] = [],
): Promise<{ total: number; items: EntryItem[] }> {
  const qs = new URLSearchParams()
  const cleanInclude = includeTags.map((s) => s.trim()).filter(Boolean)
  const cleanExclude = excludeTags.map((s) => s.trim()).filter(Boolean)
  if (cleanInclude.length > 0) {
    qs.set('include_tags', cleanInclude.join(','))
  }
  if (cleanExclude.length > 0) {
    qs.set('exclude_tags', cleanExclude.join(','))
  }
  qs.set('opt_out', 'false')
  const query = qs.toString()
  const path = query ? `/api/v1/entries?${query}` : '/api/v1/entries'
  const res = await apiFetch<{
    items?: EntryItem[]
    entries?: EntryItem[]
    total?: number
    count?: number
  }>('GET', path, undefined, true)
  const items = res.items ?? res.entries ?? []
  const total = typeof res.total === 'number' ? res.total : typeof res.count === 'number' ? res.count : items.length
  return { total, items }
}
