import { recordDiagEvent, reportDiag } from './diag'
import type {
  Edition,
  EnrollByCodeInput,
  LanNodeInfo,
  MetaView,
  SeatState,
  SessionView,
  UserRole,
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
  return window.go?.main?.Bridge ?? window.go?.voxapp?.Bridge ?? null
}

export function isDesktopTarget(): boolean {
  return typeof __VOX_TARGET__ !== 'undefined' && __VOX_TARGET__ === 'desktop'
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
let lastMetaEdition: Edition | null = null

function resolveEdition(rawEdition: unknown): Edition {
  if (rawEdition === 'onprem' || rawEdition === 'cloud') {
    lastMetaEdition = rawEdition
    return rawEdition
  }
  if (lastMetaEdition) return lastMetaEdition
  return isDesktopTarget() ? 'onprem' : 'cloud'
}

export function normalizeMeta(raw: Record<string, unknown>, fallbackUrl: string): MetaView {
  const brand = (raw.brand as Record<string, unknown> | undefined) ?? {}
  const minVerStr = String(raw.min_client_ver ?? raw.minClientMajor ?? '1')
  const parsedMajor = Number.parseInt(minVerStr.split('.')[0] || '1', 10)
  const edition = resolveEdition(raw.edition)
  const tlsSha = String(raw.tls_cert_sha256 ?? raw.tlsCertSha256 ?? raw.certFingerprint ?? '')
  const serverUnixMs =
    typeof raw.server_unix_ms === 'number' && Number.isFinite(raw.server_unix_ms)
      ? raw.server_unix_ms
      : undefined
  return {
    serverUrl: String(raw.endpoint ?? raw.serverUrl ?? fallbackUrl),
    tenantCode: String(raw.tenant_code ?? raw.tenantCode ?? 'local'),
    edition,
    opsEnabled: Boolean(raw.ops_enabled ?? raw.opsEnabled ?? false),
    brandName: String(brand.name ?? raw.brandName ?? 'Vox 企业协同平台'),
    minClientMajor: Number.isFinite(parsedMajor) ? parsedMajor : 1,
    clientMajor: 1,
    certPinned: typeof raw.pinned_ca === 'boolean' ? raw.pinned_ca : Boolean(raw.certPinned ?? true),
    certFingerprint: tlsSha || 'SHA256:PINNED',
    tlsCertSha256: tlsSha,
    serverUnixMs,
    discoverySource: (raw.source as MetaView['discoverySource']) ?? 'endpoint_json',
  }
}

export function normalizeSession(raw: Record<string, unknown>): SessionView {
  if (raw.enrollment_required === true) {
    throw new ApiError(
      202,
      'device_enrollment_required',
      '当前终端尚未入池，请输入 6 位装机激活码',
      undefined,
      raw,
    )
  }
  const user = (raw.user as Record<string, unknown> | undefined) ?? {}
  const dev = (raw.device as Record<string, unknown> | undefined) ?? {}
  const scope = raw.scope === 'pwd_reset_only' ? 'pwd_reset_only' : 'full'
  const mustChangePwd = Boolean(user.must_change_pwd ?? raw.mustChangePwd ?? false)
  const rooms = Array.isArray(user.allowed_rooms)
    ? user.allowed_rooms.map(String)
    : Array.isArray(raw.allowedRooms)
      ? raw.allowedRooms.map(String)
      : []

  return {
    userId: String(user.id ?? raw.userId ?? ''),
    login: String(user.login ?? raw.login ?? ''),
    displayName: String(user.display_name ?? user.name ?? raw.displayName ?? user.login ?? '专席'),
    role: (user.role ?? raw.role ?? 'agent') as UserRole,
    tenantId: String(user.tenant_id ?? raw.tenantId ?? 'local'),
    tenantName: String(raw.tenantName ?? raw.tenant_name ?? '默认机构'),
    edition: resolveEdition(raw.edition),
    opsEnabled: Boolean(raw.ops_enabled ?? raw.opsEnabled ?? false),
    tlsCertSha256: typeof raw.tls_cert_sha256 === 'string' ? raw.tls_cert_sha256 : undefined,
    scope,
    mustChangePwd,
    deviceId: String(raw.device_id ?? dev.id ?? raw.deviceId ?? ''),
    deviceKind: (raw.device_kind ?? dev.kind ?? raw.deviceKind) === 'vdi_ephemeral' ? 'vdi_ephemeral' : 'physical',
    connId: String(raw.connId ?? raw.conn_id ?? 'ws-init'),
    seatState: (raw.seat_state ?? raw.seatState ?? 'offline') as SeatState,
    licenseLevel: (raw.licenseLevel ?? 'L0') as SessionView['licenseLevel'],
    licenseDaysLeft: Number(raw.licenseDaysLeft ?? 365),
    flagshipCollab: Boolean(raw.flagshipCollab ?? true),
    allowedRooms: rooms,
    mfaBound: Boolean(raw.mfaBound ?? true),
  }
}

export async function discoverMeta(manualInput: string): Promise<MetaView> {
  const bridge = getWailsBridge()
  if (bridge) {
    const raw = await bridge.Discover(manualInput)
    return normalizeMeta(raw, manualInput)
  }
  const base = manualInput.trim() || ''
  const url = base ? `${base.replace(/\/$/, '')}/api/v1/meta` : '/api/v1/meta'
  const res = await fetch(url, { credentials: 'same-origin' })
  const text = await res.text()
  if (!res.ok) {
    const parsedErr = parseApiErrorPayload(text, res.status)
    throw new ApiError(res.status, parsedErr.code, parsedErr.message)
  }
  const parsed = text ? (JSON.parse(text) as Record<string, unknown>) : {}
  return normalizeMeta(parsed, base || (typeof window !== 'undefined' ? window.location.origin : ''))
}

export async function getDevicePubKey(): Promise<DevicePubKeyInfo> {
  const bridge = getWailsBridge()
  if (bridge?.GetDevicePubKey) {
    return bridge.GetDevicePubKey()
  }
  if (typeof crypto !== 'undefined' && crypto.subtle) {
    const kp = await crypto.subtle.generateKey(
      { name: 'ECDSA', namedCurve: 'P-256' },
      true,
      ['sign', 'verify'],
    )
    const spki = new Uint8Array(await crypto.subtle.exportKey('spki', kp.publicKey))
    const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', spki))
    let bin = ''
    for (let i = 0; i < spki.length; i += 1) bin += String.fromCharCode(spki[i])
    const fpHex = Array.from(digest)
      .map((b) => b.toString(16).padStart(2, '0'))
      .join('')
    return {
      pub_der_b64: btoa(bin),
      fp_sha256_hex: fpHex,
      kind: 'physical',
    }
  }
  throw new ApiError(400, 'desktop_client_required', '无法读取本机硬件 P-256 公钥，请在桌面客户端中完成准入')
}

export async function signInSession(input: {
  tenantCode?: string
  login: string
  password: string
  totpCode?: string
  unlockPin?: string
  endpoint?: string
}): Promise<SessionView> {
  const payload: WailsSignInInput = {
    tenant_code: input.tenantCode?.trim() || 'local',
    login: input.login.trim(),
    password_or_sso_code: input.password,
    totp_code: input.totpCode?.trim() || undefined,
    shift_pin_optional: input.unlockPin?.trim() || undefined,
    endpoint: input.endpoint?.trim() || undefined,
  }
  const bridge = getWailsBridge()
  if (bridge) {
    try {
      const view = await bridge.SignIn(payload)
      return normalizeSession(view)
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err)
      const jsonStart = msg.indexOf('{')
      if (jsonStart >= 0) {
        const parsedErr = parseApiErrorPayload(msg.slice(jsonStart), 401)
        throw new ApiError(401, parsedErr.code, parsedErr.message)
      }
      throw new ApiError(401, 'login_failed', msg)
    }
  }
  const res = await fetch('/api/v1/auth/login', {
    method: 'POST',
    credentials: 'same-origin',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(
      await (async () => {
        if (typeof crypto !== 'undefined' && crypto.subtle) {
          const pop = await import('./web-pop')
          const proof = await pop.signWebLoginChallenge(payload.tenant_code, payload.login)
          return {
            ...payload,
            client_mode: 'web_session' as const,
            ...proof,
          }
        }
        return { ...payload, client_mode: 'web_session' as const }
      })(),
    ),
  })
  const raw = await res.text()
  const reqId = res.headers.get('x-request-id') ?? undefined
  if (!res.ok || res.status === 202) {
    const parsedErr = parseApiErrorPayload(raw, res.status, reqId)
    throw new ApiError(res.status, parsedErr.code, parsedErr.message, parsedErr.requestId, parsedErr.data)
  }
  const parsed = raw ? (JSON.parse(raw) as Record<string, unknown>) : {}
  const token = typeof parsed.access_token === 'string' ? parsed.access_token : ''
  if (token) {
    const pop = await import('./web-pop')
    pop.setWebSessionAuth(token, typeof parsed.conn_id === 'string' ? parsed.conn_id : 'BOOTSTRAP')
  }
  return normalizeSession(parsed)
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
  const bridge = getWailsBridge()
  const bodyJSON = body === undefined ? '' : JSON.stringify(body)

  if (bridge) {
    const mergedHeaders: Record<string, string> = { ...(extraHeaders ?? {}) }
    if (stepUpToken) mergedHeaders['X-Vox-StepUp'] = stepUpToken
    const hasExtra = Object.keys(mergedHeaders).length > 0
    const resp =
      hasExtra && bridge.CallAPIWithHeaders
        ? await bridge.CallAPIWithHeaders(method, path, bodyJSON, needPoP, mergedHeaders)
        : await bridge.CallAPI(method, path, bodyJSON, needPoP)
    if (resp.status >= 400) {
      const parsedErr = parseApiErrorPayload(resp.body, resp.status, resp.headers?.['x-request-id'])
      if (resp.status >= 500 && !path.startsWith('/api/v1/diag/report')) {
        recordDiagEvent({
          level: 'error',
          component: 'api',
          errorCode: parsedErr.code || `http_${resp.status}`,
          message: `${method} ${path} -> HTTP ${resp.status}: ${parsedErr.message}`,
        })
        void reportDiag({
          component: 'api',
          errorCode: parsedErr.code || `http_${resp.status}`,
          severity: 'critical',
          summary: `${method} ${path} HTTP ${resp.status}`,
          detail: parsedErr.message,
        })
      }
      throw new ApiError(resp.status, parsedErr.code, parsedErr.message, parsedErr.requestId, parsedErr.data)
    }
    return (resp.body ? JSON.parse(resp.body) : {}) as T
  }

  const headers: Record<string, string> = { ...(extraHeaders ?? {}) }
  if (body !== undefined) headers['content-type'] = 'application/json'
  if (stepUpToken) headers['X-Vox-StepUp'] = stepUpToken
  try {
    const pop = await import('./web-pop')
    const tok = pop.getWebAccessToken()
    if (tok) headers.Authorization = `Bearer ${tok}`
    if (needPoP && pop.isWebCryptoAvailable()) {
      headers['X-Vox-PoP'] = await pop.signWebPoPHeader(method, path, bodyJSON)
    }
  } catch {
    // fallback without web PoP if crypto.subtle unavailable
  }

  const res = await fetch(path, {
    method,
    credentials: 'same-origin',
    headers,
    body: body === undefined ? undefined : bodyJSON,
  })
  const text = await res.text()
  if (!res.ok) {
    const parsedErr = parseApiErrorPayload(text, res.status, res.headers.get('x-request-id') ?? undefined)
    if (res.status >= 500 && !path.startsWith('/api/v1/diag/report')) {
      recordDiagEvent({
        level: 'error',
        component: 'api',
        errorCode: parsedErr.code || `http_${res.status}`,
        message: `${method} ${path} -> HTTP ${res.status}: ${parsedErr.message}`,
      })
      void reportDiag({
        component: 'api',
        errorCode: parsedErr.code || `http_${res.status}`,
        severity: 'critical',
        summary: `${method} ${path} HTTP ${res.status}`,
        detail: parsedErr.message,
      })
    }
    throw new ApiError(res.status, parsedErr.code, parsedErr.message, parsedErr.requestId, parsedErr.data)
  }
  return (text ? JSON.parse(text) : {}) as T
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

export async function fetchDecryptedAudioChunk(callId: string, chunkIdx: number): Promise<Uint8Array> {
  const isFocused = typeof document === 'undefined' ? true : !document.hidden || document.hasFocus()
  const bridge = getWailsBridge()
  if (bridge) {
    bridge.SetWindowFocused?.(isFocused)
    const raw = await bridge.FetchAudioChunk(callId, chunkIdx)
    return raw instanceof Uint8Array ? raw : new Uint8Array(raw)
  }
  const res = await fetch(`/api/v1/calls/${encodeURIComponent(callId)}/stream?chunk=${chunkIdx}`, {
    credentials: 'same-origin',
    headers: {
      'X-Vox-Focused': isFocused ? '1' : '0',
    },
  })
  if (!res.ok) {
    const errText = await res.text()
    const parsedErr = parseApiErrorPayload(errText, res.status)
    throw new ApiError(res.status, parsedErr.code, parsedErr.message)
  }
  const ct = res.headers.get('content-type') || ''
  if (ct.includes('application/json')) {
    const json = (await res.json()) as { ciphertext_b64?: string }
    const bin = atob(json.ciphertext_b64 || '')
    const out = new Uint8Array(bin.length)
    for (let i = 0; i < bin.length; i += 1) out[i] = bin.charCodeAt(i)
    return out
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

export async function setUrgentTopWindow(enable: boolean): Promise<void> {
  const bridge = getWailsBridge()
  if (bridge) {
    await bridge.SetUrgentTop(enable)
  }
}
