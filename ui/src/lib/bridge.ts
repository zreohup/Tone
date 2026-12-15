import type { MetaView, SessionView } from './types'

export interface WailsBridge {
  DiscoverAndMeta: (manualInput: string) => Promise<MetaView>
  SignIn: (req: {
    login: string
    password: string
    totpCode?: string
    unlockPin?: string
    trustDevice: boolean
  }) => Promise<SessionView>
  CallAPI: (
    method: string,
    path: string,
    bodyJSON: string,
    needPoP: boolean,
  ) => Promise<{ status: number; body: string }>
  FetchAudioChunk: (callId: string, chunkIdx: number) => Promise<number[] | Uint8Array>
  StashLockDraft: (briefId: string, text: string) => Promise<void>
  PopLockDraft: (briefId: string) => Promise<string>
  PopEmergencyTop: (enable: boolean) => Promise<void>
}

declare global {
  interface Window {
    go?: {
      voxapp?: {
        Bridge?: WailsBridge
      }
    }
    runtime?: {
      EventsOn?: (event: string, cb: (...args: unknown[]) => void) => () => void
    }
  }
}

export class ApiError extends Error {
  status: number
  code: string

  constructor(status: number, code: string, message: string) {
    super(message)
    this.status = status
    this.code = code
  }
}

export function getWailsBridge(): WailsBridge | null {
  if (typeof window === 'undefined') return null
  return window.go?.voxapp?.Bridge ?? null
}

export function isDesktopTarget(): boolean {
  return typeof __VOX_TARGET__ !== 'undefined' && __VOX_TARGET__ === 'desktop'
}

const memoryDrafts = new Map<string, string>()

export async function discoverMeta(manualInput: string): Promise<MetaView> {
  const bridge = getWailsBridge()
  if (bridge) {
    return bridge.DiscoverAndMeta(manualInput)
  }
  const base = manualInput.trim() || ''
  const url = base ? `${base.replace(/\/$/, '')}/api/v1/meta` : '/api/v1/meta'
  const res = await fetch(url, { credentials: 'same-origin' })
  if (!res.ok) {
    throw new ApiError(res.status, 'discover_failed', `连接失败 (${res.status})`)
  }
  return (await res.json()) as MetaView
}

export async function signInSession(input: {
  login: string
  password: string
  totpCode?: string
  unlockPin?: string
  trustDevice: boolean
}): Promise<SessionView> {
  const bridge = getWailsBridge()
  if (bridge) {
    return bridge.SignIn(input)
  }
  const res = await fetch('/api/v1/auth/login', {
    method: 'POST',
    credentials: 'same-origin',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(input),
  })
  const raw = await res.text()
  let parsed: Record<string, unknown> = {}
  try {
    parsed = raw ? (JSON.parse(raw) as Record<string, unknown>) : {}
  } catch {
    parsed = {}
  }
  if (!res.ok) {
    const code = typeof parsed.code === 'string' ? parsed.code : 'login_failed'
    const msg = typeof parsed.message === 'string' ? parsed.message : `认证失败 (${res.status})`
    throw new ApiError(res.status, code, msg)
  }
  return parsed as unknown as SessionView
}

export async function callVoxApi<T>(
  method: 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE',
  path: string,
  body?: unknown,
  needPoP = true,
  stepUpToken?: string,
): Promise<T> {
  const bridge = getWailsBridge()
  const bodyJSON = body === undefined ? '' : JSON.stringify(body)
  if (bridge) {
    const resp = await bridge.CallAPI(method, path, bodyJSON, needPoP)
    const parsed = resp.body ? JSON.parse(resp.body) : {}
    if (resp.status >= 400) {
      throw new ApiError(
        resp.status,
        parsed.code ?? 'api_error',
        parsed.message ?? `请求失败 (${resp.status})`,
      )
    }
    return parsed as T
  }
  const headers: Record<string, string> = {}
  if (body !== undefined) headers['content-type'] = 'application/json'
  if (stepUpToken) headers['X-Vox-StepUp'] = stepUpToken

  const res = await fetch(path, {
    method,
    credentials: 'same-origin',
    headers,
    body: body === undefined ? undefined : bodyJSON,
  })
  const text = await res.text()
  const parsed = text ? JSON.parse(text) : {}
  if (!res.ok) {
    throw new ApiError(
      res.status,
      parsed.code ?? 'api_error',
      parsed.message ?? `请求失败 (${res.status})`,
    )
  }
  return parsed as T
}

export async function fetchDecryptedAudioChunk(callId: string, chunkIdx: number): Promise<Uint8Array> {
  const bridge = getWailsBridge()
  if (bridge) {
    const raw = await bridge.FetchAudioChunk(callId, chunkIdx)
    return raw instanceof Uint8Array ? raw : new Uint8Array(raw)
  }
  const res = await fetch(`/api/v1/calls/${encodeURIComponent(callId)}/stream?chunk=${chunkIdx}`, {
    credentials: 'same-origin',
  })
  if (!res.ok) {
    throw new ApiError(res.status, 'audio_fetch_failed', '音频分片拉取失败')
  }
  const buf = await res.arrayBuffer()
  return new Uint8Array(buf)
}

export async function stashDraftToHost(briefId: string, text: string): Promise<void> {
  const bridge = getWailsBridge()
  if (bridge) {
    await bridge.StashLockDraft(briefId, text)
    return
  }
  memoryDrafts.set(briefId, text.slice(0, 2048))
}

export async function popDraftFromHost(briefId: string): Promise<string> {
  const bridge = getWailsBridge()
  if (bridge) {
    return bridge.PopLockDraft(briefId)
  }
  const val = memoryDrafts.get(briefId) ?? ''
  memoryDrafts.delete(briefId)
  return val
}

export function clearMemoryDrafts(): void {
  memoryDrafts.clear()
}

export async function setEmergencyTopWindow(enable: boolean): Promise<void> {
  const bridge = getWailsBridge()
  if (bridge) {
    await bridge.PopEmergencyTop(enable)
  }
}
