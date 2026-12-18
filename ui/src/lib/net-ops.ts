import {
  ApiError,
  getWailsBridge,
  isDesktopTarget,
  parseApiErrorPayload,
  type DevicePubKeyInfo,
  type WailsSignInInput,
} from './bridge'
import { recordDiagEvent, reportDiag } from './diag'
import type {
  Edition,
  EnrollByCodeInput,
  LanNodeInfo,
  LoopbackTicketResponse,
  MetaView,
  SeatState,
  SessionView,
  UserRole,
} from './types'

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
    brandName: String(brand.name ?? raw.brandName ?? 'Tone 企业协同平台'),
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

export async function discoverMetaImpl(manualInput: string): Promise<MetaView> {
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

export async function getDevicePubKeyImpl(): Promise<DevicePubKeyInfo> {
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

export async function signInSessionImpl(input: {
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
  if (res.status === 202) {
    const parsedErr = parseApiErrorPayload(raw, 202, reqId)
    throw new ApiError(
      202,
      parsedErr.code || 'device_enrollment_required',
      parsedErr.message || '当前终端尚未入池，请输入 6 位装机激活码',
      parsedErr.requestId,
      parsedErr.data,
    )
  }
  if (!res.ok) {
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

export async function enrollDeviceByCodeImpl(input: EnrollByCodeInput): Promise<SessionView> {
  const code6 = input.code6.trim()
  const label = (input.label ?? '').trim()
  const bridge = getWailsBridge()
  if (bridge?.EnrollWithCode) {
    try {
      const view = await bridge.EnrollWithCode(input.enrollTicket, code6, label)
      return normalizeSession(view)
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err)
      const jsonStart = msg.indexOf('{')
      if (jsonStart >= 0) {
        const parsedErr = parseApiErrorPayload(msg.slice(jsonStart), 401)
        throw new ApiError(401, parsedErr.code, parsedErr.message, parsedErr.requestId, parsedErr.data)
      }
      throw new ApiError(401, 'enroll_code_invalid', msg)
    }
  }

  if (typeof crypto === 'undefined' || !crypto.subtle) {
    throw new ApiError(400, 'web_crypto_unavailable', '当前连接未启用安全加密通道')
  }
  const pop = await import('./web-pop')
  const proof = await pop.signWebEnrollChallenge(input.enrollTicket, code6)
  const slotKey = input.slotKey?.trim() || `slot-${proof.fp_sha256_hex.slice(0, 12)}`
  const res = await fetch('/api/v1/devices/enroll-by-code', {
    method: 'POST',
    credentials: 'same-origin',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({
      enroll_ticket: input.enrollTicket,
      code6,
      slot_key: slotKey,
      label,
      os_info: typeof navigator !== 'undefined' ? navigator.platform || 'web' : 'web',
      pub_der_b64: proof.pub_der_b64,
      fp_sha256_hex: proof.fp_sha256_hex,
      challenge_sig_b64: proof.challenge_sig_b64,
      shift_pin_optional: input.shiftPinOptional?.trim() || undefined,
    }),
  })
  const raw = await res.text()
  const reqId = res.headers.get('x-request-id') ?? undefined
  if (!res.ok) {
    const parsedErr = parseApiErrorPayload(raw, res.status, reqId)
    throw new ApiError(res.status, parsedErr.code, parsedErr.message, parsedErr.requestId, parsedErr.data)
  }
  const parsed = raw ? (JSON.parse(raw) as Record<string, unknown>) : {}
  const token = typeof parsed.access_token === 'string' ? parsed.access_token : ''
  if (token) {
    pop.setWebSessionAuth(token, typeof parsed.conn_id === 'string' ? parsed.conn_id : 'BOOTSTRAP')
  }
  return normalizeSession(parsed)
}

export async function probeLanNodesImpl(): Promise<LanNodeInfo[]> {
  const bridge = getWailsBridge()
  if (!bridge?.ProbeLANNodes) return []
  const list = await bridge.ProbeLANNodes()
  if (!Array.isArray(list)) return []
  return list.map((item) => ({
    endpoint: String(item.endpoint ?? item.server_url ?? ''),
    brandName: String(item.brand_name ?? item.brandName ?? 'Tone 企业协同平台'),
    tenantCode: String(item.tenant_code ?? item.tenantCode ?? 'local'),
    edition: item.edition === 'cloud' ? 'cloud' : 'onprem',
    tlsCertSha256: String(item.tls_cert_sha256 ?? item.tlsCertSha256 ?? ''),
    latencyMs: Number(item.latency_ms ?? item.latencyMs ?? 0),
  }))
}

export async function selectLanEndpointImpl(
  endpoint: string,
  certSha256: string,
  tenantCode = 'local',
): Promise<MetaView> {
  const bridge = getWailsBridge()
  if (bridge?.ConnectLANNode) {
    const raw = await bridge.ConnectLANNode(endpoint, tenantCode, certSha256)
    return normalizeMeta(raw, endpoint)
  }
  return discoverMetaImpl(endpoint)
}

export async function apiFetchImpl<T>(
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
    if (stepUpToken) mergedHeaders['X-Tone-StepUp'] = stepUpToken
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
  if (stepUpToken) headers['X-Tone-StepUp'] = stepUpToken
  try {
    const pop = await import('./web-pop')
    const tok = pop.getWebAccessToken()
    if (tok) headers.Authorization = `Bearer ${tok}`
    if (needPoP && pop.isWebCryptoAvailable()) {
      headers['X-Tone-PoP'] = await pop.signWebPoPHeader(method, path, bodyJSON)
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

function parseFilenameFromDisposition(headerVal: string | null | undefined, fallback: string): string {
  if (!headerVal) return fallback
  const utf8Match = /filename\*=UTF-8''([^;\s]+)/i.exec(headerVal)
  if (utf8Match?.[1]) {
    try {
      return decodeURIComponent(utf8Match[1])
    } catch {
      return utf8Match[1]
    }
  }
  const plainMatch = /filename="?([^";\n]+)"?/i.exec(headerVal)
  return plainMatch?.[1]?.trim() || fallback
}

function decodeBase64ToBytes(b64: string): Uint8Array<ArrayBuffer> {
  const bin = atob(b64 || '')
  const bytes = new Uint8Array(new ArrayBuffer(bin.length))
  for (let i = 0; i < bin.length; i += 1) {
    bytes[i] = bin.charCodeAt(i)
  }
  return bytes
}

export async function fetchBlobWithPoPImpl(
  method: 'GET' | 'POST',
  path: string,
  body?: unknown,
): Promise<{ blob: Blob; filename: string; contentType: string }> {
  const bodyJSON = body === undefined ? '' : JSON.stringify(body)
  const bridge = getWailsBridge()
  if (bridge) {
    if (typeof bridge.CallAPIBinary === 'function') {
      const resp = await bridge.CallAPIBinary(method, path, bodyJSON, true)
      const reqId = resp.headers?.['x-request-id'] || resp.headers?.['X-Request-Id']
      if (resp.status >= 400) {
        let errText = resp.err || ''
        if (!errText && resp.body_b64) {
          try {
            errText = new TextDecoder().decode(decodeBase64ToBytes(resp.body_b64))
          } catch {
            errText = ''
          }
        }
        const parsedErr = parseApiErrorPayload(errText, resp.status, reqId)
        throw new ApiError(resp.status, parsedErr.code, parsedErr.message, parsedErr.requestId, parsedErr.data)
      }
      const ct =
        resp.content_type ||
        resp.headers?.['content-type'] ||
        resp.headers?.['Content-Type'] ||
        'application/octet-stream'
      const disp = resp.headers?.['content-disposition'] || resp.headers?.['Content-Disposition']
      const filename = parseFilenameFromDisposition(disp, 'export.dat')
      const bytes = decodeBase64ToBytes(resp.body_b64)
      return { blob: new Blob([bytes], { type: ct }), filename, contentType: ct }
    }
    const resp = await bridge.CallAPI(method, path, bodyJSON, true)
    if (resp.status >= 400) {
      const parsedErr = parseApiErrorPayload(resp.body, resp.status, resp.headers?.['x-request-id'])
      throw new ApiError(resp.status, parsedErr.code, parsedErr.message, parsedErr.requestId, parsedErr.data)
    }
    const ct = resp.headers?.['content-type'] || resp.headers?.['Content-Type'] || 'application/octet-stream'
    const disp = resp.headers?.['content-disposition'] || resp.headers?.['Content-Disposition']
    const filename = parseFilenameFromDisposition(disp, 'export.dat')
    return { blob: new Blob([resp.body], { type: ct }), filename, contentType: ct }
  }

  const headers: Record<string, string> = {}
  if (body !== undefined) headers['content-type'] = 'application/json'
  try {
    const pop = await import('./web-pop')
    const tok = pop.getWebAccessToken()
    if (tok) headers.Authorization = `Bearer ${tok}`
    if (pop.isWebCryptoAvailable()) {
      headers['X-Tone-PoP'] = await pop.signWebPoPHeader(method, path, bodyJSON)
    }
  } catch {
    // fallback if crypto.subtle unavailable
  }

  const res = await fetch(path, {
    method,
    credentials: 'same-origin',
    headers,
    body: body === undefined ? undefined : bodyJSON,
  })
  if (!res.ok) {
    const errText = await res.text()
    const parsedErr = parseApiErrorPayload(errText, res.status, res.headers.get('x-request-id') ?? undefined)
    throw new ApiError(res.status, parsedErr.code, parsedErr.message, parsedErr.requestId, parsedErr.data)
  }
  const ct = res.headers.get('content-type') || 'application/octet-stream'
  const filename = parseFilenameFromDisposition(res.headers.get('content-disposition'), 'export.dat')
  return { blob: await res.blob(), filename, contentType: ct }
}

export async function downloadWithPoPImpl(
  path: string,
  filename?: string,
  method: 'GET' | 'POST' = 'GET',
  body?: unknown,
): Promise<void> {
  const { blob, filename: serverName } = await fetchBlobWithPoPImpl(method, path, body)
  const targetName = filename?.trim() || serverName
  if (typeof document === 'undefined' || typeof URL === 'undefined') return
  const url = URL.createObjectURL(blob)
  try {
    const a = document.createElement('a')
    a.href = url
    a.download = targetName
    a.style.display = 'none'
    document.body.appendChild(a)
    a.click()
    a.remove()
  } finally {
    setTimeout(() => URL.revokeObjectURL(url), 1000)
  }
}

export async function postLoopbackTicketImpl(routeId?: string): Promise<LoopbackTicketResponse> {
  return apiFetchImpl<LoopbackTicketResponse>(
    'POST',
    '/api/v1/calls/loopback/ticket',
    routeId ? { route_id: routeId } : {},
    true,
  )
}

export async function fetchDecryptedAudioChunkImpl(callId: string, chunkIdx: number): Promise<Uint8Array> {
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
      'X-Tone-Focused': isFocused ? '1' : '0',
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
