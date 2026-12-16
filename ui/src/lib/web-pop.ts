export interface WebSessionKeyInfo {
  pubDerB64: string
  fpSha256Hex: string
}

interface WebSessionState {
  keyPair: CryptoKeyPair | null
  pubDerB64: string
  fpSha256Hex: string
  accessToken: string
  connId: string
}

const state: WebSessionState = {
  keyPair: null,
  pubDerB64: '',
  fpSha256Hex: '',
  accessToken: '',
  connId: 'BOOTSTRAP',
}

function bytesToBase64(bytes: Uint8Array): string {
  let bin = ''
  for (let i = 0; i < bytes.length; i += 1) {
    bin += String.fromCharCode(bytes[i])
  }
  return btoa(bin)
}

function bytesToBase64Url(bytes: Uint8Array): string {
  return bytesToBase64(bytes).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

function bytesToHex(bytes: Uint8Array): string {
  let out = ''
  for (let i = 0; i < bytes.length; i += 1) {
    out += bytes[i].toString(16).padStart(2, '0')
  }
  return out
}

function encodeDerInt(raw: Uint8Array): Uint8Array {
  let start = 0
  while (start < raw.length - 1 && raw[start] === 0) {
    start += 1
  }
  const trimmed = raw.subarray(start)
  const needsPad = (trimmed[0] & 0x80) !== 0
  const out = new Uint8Array(2 + (needsPad ? 1 : 0) + trimmed.length)
  out[0] = 0x02
  out[1] = trimmed.length + (needsPad ? 1 : 0)
  if (needsPad) {
    out[2] = 0x00
    out.set(trimmed, 3)
  } else {
    out.set(trimmed, 2)
  }
  return out
}

// Converts 64-byte WebCrypto IEEE P1363 (r || s) ECDSA P-256 signature to ASN.1 DER for Go ecdsa.VerifyASN1
export function p1363ToDer(sig: Uint8Array): Uint8Array {
  if (sig.length === 64) {
    const r = encodeDerInt(sig.subarray(0, 32))
    const s = encodeDerInt(sig.subarray(32, 64))
    const out = new Uint8Array(2 + r.length + s.length)
    out[0] = 0x30
    out[1] = r.length + s.length
    out.set(r, 2)
    out.set(s, 2 + r.length)
    return out
  }
  // Already DER encoded
  if (sig.length > 8 && sig[0] === 0x30) {
    return sig
  }
  throw new Error(`unexpected ECDSA P-256 signature length: ${sig.length}`)
}

export function derToP1363(der: Uint8Array): Uint8Array {
  if (der.length === 64) return der
  if (der.length < 8 || der[0] !== 0x30) {
    throw new Error('invalid ASN.1 DER ECDSA signature')
  }
  let idx = 2
  if (der[1] & 0x80) {
    idx += der[1] & 0x7f
  }
  if (der[idx] !== 0x02) throw new Error('invalid DER r tag')
  const rLen = der[idx + 1]
  const rBytes = der.subarray(idx + 2, idx + 2 + rLen)
  idx = idx + 2 + rLen
  if (der[idx] !== 0x02) throw new Error('invalid DER s tag')
  const sLen = der[idx + 1]
  const sBytes = der.subarray(idx + 2, idx + 2 + sLen)

  const out = new Uint8Array(64)
  const rTrim = rBytes.length > 32 ? rBytes.subarray(rBytes.length - 32) : rBytes
  const sTrim = sBytes.length > 32 ? sBytes.subarray(sBytes.length - 32) : sBytes
  out.set(rTrim, 32 - rTrim.length)
  out.set(sTrim, 64 - sTrim.length)
  return out
}

export function isWebCryptoAvailable(): boolean {
  return typeof crypto !== 'undefined' && Boolean(crypto.subtle)
}

export async function ensureWebSessionKey(): Promise<WebSessionKeyInfo> {
  if (state.keyPair && state.pubDerB64 && state.fpSha256Hex) {
    return { pubDerB64: state.pubDerB64, fpSha256Hex: state.fpSha256Hex }
  }
  if (!isWebCryptoAvailable()) {
    throw new Error('web_crypto_unavailable')
  }
  // Non-extractable private key held strictly in JS memory closure (zero localStorage persistence)
  const kp = await crypto.subtle.generateKey(
    { name: 'ECDSA', namedCurve: 'P-256' },
    false,
    ['sign', 'verify'],
  )
  const spki = new Uint8Array(await crypto.subtle.exportKey('spki', kp.publicKey))
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', spki))
  state.keyPair = kp
  state.pubDerB64 = bytesToBase64(spki)
  state.fpSha256Hex = bytesToHex(digest)
  return { pubDerB64: state.pubDerB64, fpSha256Hex: state.fpSha256Hex }
}

export function setWebSessionAuth(accessToken: string, connId?: string): void {
  state.accessToken = accessToken
  if (connId) state.connId = connId
}

export function setWebSessionConnId(connId: string): void {
  if (connId) state.connId = connId
}

export function getWebAccessToken(): string {
  return state.accessToken
}

export function clearWebSession(): void {
  state.keyPair = null
  state.pubDerB64 = ''
  state.fpSha256Hex = ''
  state.accessToken = ''
  state.connId = 'BOOTSTRAP'
}

export async function signWebPoPHeader(
  method: string,
  pathWithQuery: string,
  bodyStr = '',
  connIdOverride?: string,
): Promise<string> {
  if (!state.keyPair) {
    await ensureWebSessionKey()
  }
  if (!state.keyPair || !isWebCryptoAvailable()) {
    throw new Error('web_crypto_unavailable')
  }
  const tsMS = Date.now()
  const nonceBytes = new Uint8Array(12)
  crypto.getRandomValues(nonceBytes)
  const nonceB64 = bytesToBase64Url(nonceBytes)
  const cid = connIdOverride || state.connId || 'BOOTSTRAP'

  const bodyBytes = new TextEncoder().encode(bodyStr)
  const bodyDigest = new Uint8Array(await crypto.subtle.digest('SHA-256', bodyBytes))
  const bodyHex = bytesToHex(bodyDigest)

  const canonical = [
    method.trim().toUpperCase(),
    pathWithQuery,
    String(tsMS),
    nonceB64,
    cid,
    bodyHex,
  ].join('\n')

  const sigRaw = new Uint8Array(
    await crypto.subtle.sign(
      { name: 'ECDSA', hash: 'SHA-256' },
      state.keyPair.privateKey,
      new TextEncoder().encode(canonical),
    ),
  )
  const sigDer = p1363ToDer(sigRaw)
  return `v1;ts=${tsMS};nonce=${nonceB64};cid=${cid};sig=${bytesToBase64Url(sigDer)}`
}

export async function signWebLoginChallenge(tenantCode: string, login: string): Promise<{
  device_pub_der_b64: string
  fp_sha256_hex: string
  challenge_sig_b64: string
}> {
  const key = await ensureWebSessionKey()
  if (!state.keyPair || !isWebCryptoAvailable()) {
    throw new Error('web_crypto_unavailable')
  }
  const msg = `${tenantCode}|${login}|${key.fpSha256Hex}`
  const sigRaw = new Uint8Array(
    await crypto.subtle.sign(
      { name: 'ECDSA', hash: 'SHA-256' },
      state.keyPair.privateKey,
      new TextEncoder().encode(msg),
    ),
  )
  const sigDer = p1363ToDer(sigRaw)
  return {
    device_pub_der_b64: key.pubDerB64,
    fp_sha256_hex: key.fpSha256Hex,
    challenge_sig_b64: bytesToBase64(sigDer),
  }
}

export async function signWebEnrollChallenge(
  enrollTicket: string,
  code6: string,
): Promise<{
  pub_der_b64: string
  fp_sha256_hex: string
  challenge_sig_b64: string
}> {
  const key = await ensureWebSessionKey()
  if (!state.keyPair || !isWebCryptoAvailable()) {
    throw new Error('web_crypto_unavailable')
  }
  const msg = `${enrollTicket}|${code6}|${key.fpSha256Hex}`
  const sigRaw = new Uint8Array(
    await crypto.subtle.sign(
      { name: 'ECDSA', hash: 'SHA-256' },
      state.keyPair.privateKey,
      new TextEncoder().encode(msg),
    ),
  )
  const sigDer = p1363ToDer(sigRaw)
  return {
    pub_der_b64: key.pubDerB64,
    fp_sha256_hex: key.fpSha256Hex,
    challenge_sig_b64: bytesToBase64(sigDer),
  }
}
