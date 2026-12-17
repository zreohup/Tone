import { apiFetch } from './bridge'
import type { DeptItem, DeptUpsertInput, QueuesLiveSnapshot } from './types'

export async function listDepts(): Promise<DeptItem[]> {
  const res = await apiFetch<{ items?: DeptItem[]; depts?: DeptItem[] }>(
    'GET',
    '/api/v1/depts',
    undefined,
    true,
  )
  return res.depts ?? res.items ?? []
}

export async function upsertDept(input: DeptUpsertInput): Promise<DeptItem> {
  const path = input.id ? `/api/v1/depts/${encodeURIComponent(input.id)}` : '/api/v1/depts'
  const method = input.id ? 'PUT' : 'POST'
  const res = await apiFetch<{ dept?: DeptItem } & Partial<DeptItem>>(method, path, input, true)
  return (res.dept ?? res) as DeptItem
}

export async function deleteDept(id: string): Promise<void> {
  await apiFetch('DELETE', `/api/v1/depts/${encodeURIComponent(id)}`, undefined, true)
}

export async function getQueuesLive(): Promise<QueuesLiveSnapshot> {
  const res = await apiFetch<Partial<QueuesLiveSnapshot>>('GET', '/api/v1/queues/live', undefined, true)
  return {
    trunks: Array.isArray(res.trunks) ? res.trunks : [],
    queues: Array.isArray(res.queues) ? res.queues : [],
    active_calls: Array.isArray(res.active_calls) ? res.active_calls : [],
    server_ts: typeof res.server_ts === 'number' ? res.server_ts : undefined,
  }
}

export async function pauseQueue(queueKey: string): Promise<{ paused?: boolean; queue_key?: string }> {
  return apiFetch<{ paused?: boolean; queue_key?: string }>(
    'POST',
    `/api/v1/queues/${encodeURIComponent(queueKey)}/pause`,
    {},
    true,
  )
}

export async function resumeQueue(queueKey: string): Promise<{ paused?: boolean; queue_key?: string }> {
  return apiFetch<{ paused?: boolean; queue_key?: string }>(
    'POST',
    `/api/v1/queues/${encodeURIComponent(queueKey)}/resume`,
    {},
    true,
  )
}

export async function steerLiveCall(
  callId: string,
  directive: string,
  speakNow = false,
): Promise<void> {
  await apiFetch(
    'POST',
    `/api/v1/calls/${encodeURIComponent(callId)}/steer`,
    { directive: directive.trim(), speak_now: speakNow },
    true,
  )
}

export async function transferLiveCall(
  callId: string,
  mode: 'seat' | 'duty_phone',
  reason: string,
  target?: string,
): Promise<void> {
  const payload: Record<string, unknown> = {
    mode,
    reason: reason.trim(),
  }
  if (target?.trim()) {
    payload.target = target.trim()
  }
  await apiFetch('POST', `/api/v1/calls/${encodeURIComponent(callId)}/transfer`, payload, true)
}
