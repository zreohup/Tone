// @vitest-environment node
import { afterEach, describe, expect, it } from 'vitest'
import {
  clearWebSession,
  derToP1363,
  ensureWebSessionKey,
  getWebAccessToken,
  p1363ToDer,
  setWebSessionAuth,
  signWebLoginChallenge,
  signWebPoPHeader,
} from '../lib/web-pop'
import { connectControlWs } from '../lib/ws'

describe('web-pop WebCrypto ECDSA P-256 session & IEEE P1363 <-> ASN.1 DER', () => {
  afterEach(() => {
    clearWebSession()
  })

  it('round-trips IEEE P1363 64-byte signatures through ASN.1 DER with high-bit padding', () => {
    const raw = new Uint8Array(64)
    raw[0] = 0x85 // high bit set -> needs 0x00 DER prefix
    raw[31] = 0x11
    raw[32] = 0x00 // leading zero -> trimmed in DER
    raw[33] = 0x92 // high bit set -> needs 0x00 DER prefix
    raw[63] = 0x22

    const der = p1363ToDer(raw)
    expect(der[0]).toBe(0x30)
    expect(der[2]).toBe(0x02)

    const back = derToP1363(der)
    expect(Array.from(back)).toEqual(Array.from(raw))
  })

  it('generates in-memory P-256 keypair, signs login challenge & X-Tone-PoP, and verifies via WebCrypto', async () => {
    const key = await ensureWebSessionKey()
    expect(key.pubDerB64.length).toBeGreaterThan(40)
    expect(key.fpSha256Hex).toMatch(/^[0-9a-f]{64}$/)

    const challenge = await signWebLoginChallenge('ops', 'superadmin')
    expect(challenge.device_pub_der_b64).toBe(key.pubDerB64)
    expect(challenge.fp_sha256_hex).toBe(key.fpSha256Hex)
    expect(challenge.challenge_sig_b64.length).toBeGreaterThan(40)

    // Verify DER challenge signature against exported SPKI public key
    const spkiBytes = Uint8Array.from(atob(key.pubDerB64), (c) => c.charCodeAt(0))
    const pubKey = await crypto.subtle.importKey(
      'spki',
      spkiBytes,
      { name: 'ECDSA', namedCurve: 'P-256' },
      false,
      ['verify'],
    )
    const derSig = Uint8Array.from(atob(challenge.challenge_sig_b64), (c) => c.charCodeAt(0))
    const p1363Sig = new Uint8Array(derToP1363(derSig))
    const validChallenge = await crypto.subtle.verify(
      { name: 'ECDSA', hash: 'SHA-256' },
      pubKey,
      p1363Sig,
      new TextEncoder().encode(`ops|superadmin|${key.fpSha256Hex}`),
    )
    expect(validChallenge).toBe(true)

    setWebSessionAuth('tok_mem_123', 'ws_conn_9')
    expect(getWebAccessToken()).toBe('tok_mem_123')

    const pop = await signWebPoPHeader('POST', '/api/v1/ops/tenants', '{"code":"T1"}')
    expect(pop).toMatch(/^v1;ts=\d+;nonce=[A-Za-z0-9_-]+;cid=ws_conn_9;sig=[A-Za-z0-9_-]+$/)

    clearWebSession()
    expect(getWebAccessToken()).toBe('')
  })

  it('connectControlWs attaches ?token & ?pop (BOOTSTRAP) for web sessions and binds conn_id on ws.hello', async () => {
    const g = globalThis as unknown as Record<string, unknown>
    const origWindow = g.window
    const origWS = g.WebSocket

    let capturedUrl = ''
    const created: FakeControlWS[] = []
    class FakeControlWS {
      onopen: (() => void) | null = null
      onclose: ((ev: { code?: number }) => void) | null = null
      onerror: (() => void) | null = null
      onmessage: ((ev: { data: string }) => void) | null = null
      constructor(url: string) {
        capturedUrl = url
        created.push(this)
      }
      close() {}
    }

    g.window = { location: { protocol: 'https:', host: 'tone.local:8443' } }
    g.WebSocket = FakeControlWS

    try {
      await ensureWebSessionKey()
      setWebSessionAuth('jwt_web_tok_42', 'BOOTSTRAP')

      const disconnect = connectControlWs(() => {})
      await new Promise((r) => setTimeout(r, 20))

      expect(capturedUrl).toContain('wss://tone.local:8443/api/v1/ws?')
      const parsedUrl = new URL(capturedUrl)
      expect(parsedUrl.searchParams.get('token')).toBe('jwt_web_tok_42')
      const popParam = parsedUrl.searchParams.get('pop') || ''
      expect(popParam).toMatch(/^v1;ts=\d+;nonce=[A-Za-z0-9_-]+;cid=BOOTSTRAP;sig=[A-Za-z0-9_-]+$/)

      // Simulate server ws.hello -> updates in-memory conn_id for subsequent REST X-Tone-PoP headers
      created[0]?.onmessage?.({ data: JSON.stringify({ type: 'ws.hello', conn_id: 'ws_live_777' }) })
      await new Promise((r) => setTimeout(r, 20))

      const nextPop = await signWebPoPHeader('GET', '/api/v1/speech-configs', '')
      expect(nextPop).toContain('cid=ws_live_777')

      disconnect()
    } finally {
      g.window = origWindow
      g.WebSocket = origWS
    }
  })
})
