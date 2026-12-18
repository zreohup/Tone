import type {
  EnrollByCodeInput,
  LanNodeInfo,
  LoopbackTicketResponse,
  MetaView,
  SeatState,
  SessionView,
} from './types'

export interface WailsSignInInput {
  tenant_code: string
  login: string
  password_or_sso_code: string
  totp_code?: string
  shift_pin_optional?: string
  endpoint?: string
  client_mode?: 'desktop' | 'web_session'
  device_pub_der_b64?: string
  fp_sha256_hex?: string
  challenge_sig_b64?: string
}

export interface WailsUnlockInput {
  credential_kind: 'password' | 'shift_pin' | 'sso_ticket'
  secret: string
}

export interface DevicePubKeyInfo {
  pub_der_b64: string
  fp_sha256_hex: string
  kind: string
}

export interface WailsBinResp {
  status: number
  content_type?: string
  body_b64: string
  err?: string
  headers?: Record<string, string>
}

export interface WailsBridge {
  Discover: (manualInput: string) => Promise<Record<string, unknown>>
  ProbeLANNodes?: () => Promise<Array<Record<string, unknown>>>
  ConnectLANNode?: (endpoint: string, tenantCode: string, certSHA256: string) => Promise<Record<string, unknown>>
  SignIn: (req: WailsSignInInput) => Promise<Record<string, unknown>>
  EnrollWithCode?: (enrollTicket: string, code6: string, label: string) => Promise<Record<string, unknown>>
  IsInCall?: () => Promise<boolean>
  UnlockSession?: (req: WailsUnlockInput) => Promise<{ unlocked: boolean; seat_state: SeatState; wiped?: boolean }>
  SwitchAccount?: () => Promise<void>
  SetCallState?: (state: string) => void
  SetWindowFocused?: (focused: boolean) => void
  GetDevicePubKey?: () => Promise<DevicePubKeyInfo>
  CallAPI: (
    method: string,
    path: string,
    bodyJSON: string,
    needPoP: boolean,
  ) => Promise<{ status: number; body: string; headers?: Record<string, string> }>
  CallAPIWithHeaders?: (
    method: string,
    path: string,
    bodyJSON: string,
    needPoP: boolean,
    extraHeaders: Record<string, string>,
  ) => Promise<{ status: number; body: string; headers?: Record<string, string> }>
  CallAPIBinary?: (
    method: string,
    path: string,
    bodyJSON: string,
    needPoP: boolean,
  ) => Promise<WailsBinResp>
  FetchAudioChunk: (callId: string, chunkIdx: number) => Promise<number[] | Uint8Array>
  StashLockDraft: (briefId: string, text: string) => Promise<void>
  PopLockDraft: (briefId: string) => Promise<string>
  SetUrgentTop: (enable: boolean) => Promise<void>
  ReportDiag?: (
    component: string,
    errorCode: string,
    severity: 'info' | 'warn' | 'critical',
    summary: string,
    detail: string,
  ) => Promise<unknown>
}

declare global {
  interface Window {
    go?: {
      main?: {
        Bridge?: WailsBridge
      }
      toneapp?: {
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
  requestId?: string
  data?: Record<string, unknown>

  constructor(
    status: number,
    code: string,
    message: string,
    requestId?: string,
    data?: Record<string, unknown>,
  ) {
    super(message)
    this.status = status
    this.code = code
    this.requestId = requestId
    this.data = data
  }
}

export function getWailsBridge(): WailsBridge | null {
  if (typeof window === 'undefined') return null
  return window.go?.main?.Bridge ?? window.go?.toneapp?.Bridge ?? null
}

export function isDesktopTarget(): boolean {
  return typeof __TONE_TARGET__ !== 'undefined' && __TONE_TARGET__ === 'desktop'
}

export function formatYuan(micros: number): string {
  const safe = Number.isFinite(micros) ? micros : 0
  return `¥ ${(safe / 1_000_000).toFixed(2)}`
}

export function parseApiErrorPayload(
  raw: string,
  status: number,
  headerReqId?: string,
): { code: string; message: string; requestId?: string; data?: Record<string, unknown> } {
  if (!raw) {
    return { code: 'api_error', message: `请求失败 (${status})`, requestId: headerReqId || undefined }
  }
  try {
    const parsed = JSON.parse(raw) as Record<string, unknown> & {
      code?: unknown
      message?: unknown
      request_id?: unknown
      error?: { code?: unknown; message?: unknown; request_id?: unknown }
    }
    const nestedCode = typeof parsed?.error?.code === 'string' ? parsed.error.code : ''
    const nestedMsg = typeof parsed?.error?.message === 'string' ? parsed.error.message : ''
    const flatCode = typeof parsed?.code === 'string' ? parsed.code : ''
    const flatMsg = typeof parsed?.message === 'string' ? parsed.message : ''
    const reqId =
      (typeof parsed?.request_id === 'string' && parsed.request_id) ||
      (typeof parsed?.error?.request_id === 'string' && parsed.error.request_id) ||
      headerReqId ||
      undefined
    return {
      code: nestedCode || flatCode || 'api_error',
      message: nestedMsg || flatMsg || `请求失败 (${status})`,
      requestId: reqId,
      data: parsed,
    }
  } catch {
    return {
      code: 'api_error',
      message: raw.slice(0, 200) || `请求失败 (${status})`,
      requestId: headerReqId || undefined,
    }
  }
}

const memoryDrafts = new Map<string, string>()

export async function discoverMeta(manualInput: string): Promise<MetaView> {
  const m = await import('./net-ops')
  return m.discoverMetaImpl(manualInput)
}

export async function getDevicePubKey(): Promise<DevicePubKeyInfo> {
  const m = await import('./net-ops')
  return m.getDevicePubKeyImpl()
}

export async function signInSession(input: {
  tenantCode?: string
  login: string
  password: string
  totpCode?: string
  unlockPin?: string
  endpoint?: string
}): Promise<SessionView> {
  const m = await import('./net-ops')
  return m.signInSessionImpl(input)
}

export async function enrollDeviceByCode(input: EnrollByCodeInput): Promise<SessionView> {
  const m = await import('./net-ops')
  return m.enrollDeviceByCodeImpl(input)
}

export async function probeLanNodes(): Promise<LanNodeInfo[]> {
  const m = await import('./net-ops')
  return m.probeLanNodesImpl()
}

export async function selectLanEndpoint(
  endpoint: string,
  certSha256: string,
  tenantCode = 'local',
): Promise<MetaView> {
  const m = await import('./net-ops')
  return m.selectLanEndpointImpl(endpoint, certSha256, tenantCode)
}

export async function clearWebAuthSession(): Promise<void> {
  if (getWailsBridge()) return
  try {
    const pop = await import('./web-pop')
    pop.clearWebSession()
  } catch {
    // ignore
  }
}

export async function apiFetch<T>(
  method: 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE',
  path: string,
  body?: unknown,
  needPoP = true,
  stepUpToken?: string,
  extraHeaders?: Record<string, string>,
): Promise<T> {
  const m = await import('./net-ops')
  return m.apiFetchImpl<T>(method, path, body, needPoP, stepUpToken, extraHeaders)
}

export async function fetchBlobWithPoP(
  method: 'GET' | 'POST',
  path: string,
  body?: unknown,
): Promise<{ blob: Blob; filename: string; contentType: string }> {
  const m = await import('./net-ops')
  return m.fetchBlobWithPoPImpl(method, path, body)
}

export async function downloadWithPoP(
  path: string,
  filename?: string,
  method: 'GET' | 'POST' = 'GET',
  body?: unknown,
): Promise<void> {
  const m = await import('./net-ops')
  return m.downloadWithPoPImpl(path, filename, method, body)
}

export async function postLoopbackTicket(routeId?: string): Promise<LoopbackTicketResponse> {
  const m = await import('./net-ops')
  return m.postLoopbackTicketImpl(routeId)
}

export async function fetchDecryptedAudioChunk(callId: string, chunkIdx: number): Promise<Uint8Array> {
  const m = await import('./net-ops')
  return m.fetchDecryptedAudioChunkImpl(callId, chunkIdx)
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

export async function setUrgentTopWindow(enable: boolean): Promise<void> {
  const bridge = getWailsBridge()
  if (bridge) {
    await bridge.SetUrgentTop(enable)
  }
}
