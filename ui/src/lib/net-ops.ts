import {
  ApiError,
  discoverMeta,
  getWailsBridge,
  normalizeMeta,
  normalizeSession,
  parseApiErrorPayload,
} from './bridge'
import type { EnrollByCodeInput, LanNodeInfo, MetaView, SessionView } from './types'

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
    brandName: String(item.brand_name ?? item.brandName ?? 'Vox 企业协同平台'),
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
  return discoverMeta(endpoint)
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

export async function fetchBlobWithPoPImpl(
  method: 'GET' | 'POST',
  path: string,
  body?: unknown,
): Promise<{ blob: Blob; filename: string; contentType: string }> {
  const bodyJSON = body === undefined ? '' : JSON.stringify(body)
  const bridge = getWailsBridge()
  if (bridge) {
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
      headers['X-Vox-PoP'] = await pop.signWebPoPHeader(method, path, bodyJSON)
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
