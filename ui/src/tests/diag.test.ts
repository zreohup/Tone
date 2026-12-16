// @vitest-environment node
import { afterEach, describe, expect, it } from 'vitest'
import { apiFetch } from '../lib/bridge'
import {
  clearDiagState,
  getDiagRingSnapshot,
  recordDiagEvent,
  reportDiag,
} from '../lib/diag'
import { ackDiagIncident, scrubDiagText, setDiagSilence } from '../lib/diag-send'

describe('diag ring buffer, scrubber, debounce & anti-loop', () => {
  const g = globalThis as unknown as {
    fetch?: unknown
    window?: { go?: Record<string, unknown> }
  }
  const origFetch = g.fetch
  const origWindow = g.window

  afterEach(() => {
    clearDiagState()
    g.fetch = origFetch
    g.window = origWindow
  })

  it('caps ring buffer at 40 entries and evicts oldest', () => {
    for (let i = 1; i <= 45; i += 1) {
      recordDiagEvent({
        level: 'error',
        component: 'sip',
        errorCode: 'err_seq',
        message: `event_${i}`,
      })
    }
    const snap = getDiagRingSnapshot()
    expect(snap.length).toBe(40)
    expect(snap[0].message).toBe('event_6')
    expect(snap[39].message).toBe('event_45')
  })

  it('scrubs tokens, JSON secrets, inline credentials, CN mobiles, and intl phones idempotently', () => {
    const raw = [
      'Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig',
      'dsb=dsb_live_1234abcd_secretValue',
      'openai=sk-1234567890abcdef sk-123 sk-proj-abc.def_123',
      'tickets=vst_alpha123 vct_part1.part2.part3 vrt_gamma789',
      '{"api_key":"super_secret_val","token":"tok_xyz","safe":"ok"}',
      '{"msg":"err: {\\"token\\":\\"secret123\\",\\"api_key\\":\\"sk-abc999\\"}"}',
      '{"token":"abc\\"defSecret"}',
      'token="raw_secret" password=\'raw_pwd\'',
      'password=MyPass123&db_secret:TopSecret9',
      'caller 13800138000 and +86-13912345678 and +1 415 555 0199',
    ].join(' | ')

    const cleaned = scrubDiagText(raw)
    expect(cleaned).not.toContain('eyJhbGciOiJIUzI1NiJ9')
    expect(cleaned).not.toContain('dsb_live_1234abcd')
    expect(cleaned).not.toContain('sk-1234567890abcdef')
    expect(cleaned).not.toContain('sk-123')
    expect(cleaned).not.toContain('sk-proj-abc.def_123')
    expect(cleaned).not.toContain('vst_alpha123')
    expect(cleaned).not.toContain('vct_part1')
    expect(cleaned).not.toContain('part2')
    expect(cleaned).not.toContain('part3')
    expect(cleaned).not.toContain('vrt_gamma789')
    expect(cleaned).not.toContain('super_secret_val')
    expect(cleaned).not.toContain('tok_xyz')
    expect(cleaned).not.toContain('secret123')
    expect(cleaned).not.toContain('sk-abc999')
    expect(cleaned).not.toContain('defSecret')
    expect(cleaned).not.toContain('raw_secret')
    expect(cleaned).not.toContain('raw_pwd')
    expect(cleaned).not.toContain('MyPass123')
    expect(cleaned).not.toContain('TopSecret9')
    expect(cleaned).not.toContain('13800138000')
    expect(cleaned).not.toContain('13912345678')
    expect(cleaned).not.toContain('555')
    expect(cleaned).toContain('Bearer [REDACTED]')
    expect(cleaned).toContain('"api_key":"[REDACTED]"')
    expect(cleaned).toContain('"safe":"ok"')
    expect(cleaned).toContain('\\"token\\":\\"[REDACTED]\\"')
    expect(cleaned).toContain('\\"api_key\\":\\"[REDACTED]\\"')
    expect(cleaned).toContain('{"token":"[REDACTED]"}')
    expect(cleaned).toContain('token="[REDACTED]"')
    expect(cleaned).toContain("password='[REDACTED]'")
    expect(cleaned).toContain('password=[REDACTED]&db_secret:[REDACTED]')
    expect(cleaned).toContain('138****8000')
    expect(cleaned).toContain('+86-139****5678')
    expect(cleaned).toContain('+1 415****0199')
    expect(scrubDiagText(cleaned)).toBe(cleaned)
  })

  it('lazily scrubs ring logs in diag-send and caps pre-auth logs to 10 entries', async () => {
    const sent: Array<{ url: string; body: string }> = []
    g.fetch = async (url: string, init?: { body?: string }) => {
      sent.push({ url, body: init?.body ?? '' })
      return { ok: true, status: 202, text: async () => '{"accepted":true}' }
    }

    for (let i = 1; i <= 15; i += 1) {
      recordDiagEvent({ message: `req_${i} Bearer abc.def.ghi 13800138000` })
    }
    const ok = await reportDiag(
      { component: 'auth', errorCode: 'login_failed', summary: 'failed with sk-abc123456', preauth: true },
      50_000,
    )
    expect(ok).toBe(true)
    expect(sent.length).toBe(1)
    const body = JSON.parse(sent[0].body) as { summary: string; logs: Array<{ message: string }> }
    expect(body.summary).toBe('failed with [REDACTED]')
    expect(body.logs.length).toBe(10)
    expect(body.logs[0].message).toBe('req_6 Bearer [REDACTED] 138****8000')
    expect(body.logs[9].message).toBe('req_15 Bearer [REDACTED] 138****8000')
  })

  it('calls /api/v1/diag/silence and /api/v1/diag/ack with exact Wave 7.1 schemas', async () => {
    const requests: Array<{ url: string; method?: string; body?: string }> = []
    g.fetch = async (url: string, init?: { method?: string; body?: string }) => {
      requests.push({ url, method: init?.method, body: init?.body })
      if (url === '/api/v1/diag/silence') {
        return {
          ok: true,
          status: 200,
          text: async () => JSON.stringify({ silenced: true, silenced_until: '2026-12-16T15:00:00Z', minutes: 60 }),
        }
      }
      if (url === '/api/v1/diag/ack') {
        return {
          ok: true,
          status: 200,
          text: async () => JSON.stringify({ incident: { id: 'inc-1', status: 'acked' }, status: 'acked' }),
        }
      }
      return { ok: true, status: 200, text: async () => '{}' }
    }

    const sil = await setDiagSilence(60)
    expect(sil.silenced).toBe(true)
    expect(sil.minutes).toBe(60)
    expect(JSON.parse(requests[0].body || '{}')).toEqual({ minutes: 60 })

    const ack = await ackDiagIncident('inc-1', 'ack')
    expect(ack.status).toBe('acked')
    expect(JSON.parse(requests[1].body || '{}')).toEqual({ incident_id: 'inc-1', action: 'ack' })
  })

  it('enforces 10s per-fingerprint debounce and 5 reports/min throttle', async () => {
    const sent: Array<{ url: string; body: string }> = []
    g.fetch = async (url: string, init?: { body?: string }) => {
      sent.push({ url, body: init?.body ?? '' })
      return { ok: true, status: 202, text: async () => '{"accepted":true}' }
    }

    expect(
      await reportDiag(
        { component: 'sip', errorCode: 'reg_fail', severity: 'critical', summary: 'reg fail 1' },
        10_000,
      ),
    ).toBe(true)
    expect(
      await reportDiag(
        { component: 'sip', errorCode: 'reg_fail', severity: 'critical', summary: 'reg fail 2' },
        15_000,
      ),
    ).toBe(false)
    expect(
      await reportDiag(
        { component: 'sip', errorCode: 'reg_fail', severity: 'critical', summary: 'reg fail 3' },
        20_500,
      ),
    ).toBe(true)

    // 3 more distinct fingerprints fit within 5/min, 6th is throttled
    expect(await reportDiag({ component: 'a', errorCode: 'e1', summary: 's1' }, 21_000)).toBe(true)
    expect(await reportDiag({ component: 'b', errorCode: 'e2', summary: 's2' }, 22_000)).toBe(true)
    expect(await reportDiag({ component: 'c', errorCode: 'e3', summary: 's3' }, 23_000)).toBe(true)
    expect(await reportDiag({ component: 'd', errorCode: 'e4', summary: 's4' }, 24_000)).toBe(false)
    expect(sent.length).toBe(5)
  })

  it('drops /api/v1/diag/report anti-loop events and excludes them in apiFetch', async () => {
    let calls = 0
    g.fetch = async (url: string) => {
      calls += 1
      if (url === '/api/v1/diag/report') {
        return { ok: false, status: 500, text: async () => '{"code":"internal_error","message":"boom"}' }
      }
      return { ok: true, status: 200, text: async () => '{}' }
    }

    expect(
      await reportDiag(
        { component: 'api', errorCode: 'http_500', summary: 'POST /api/v1/diag/report HTTP 500' },
        10_000,
      ),
    ).toBe(false)
    expect(calls).toBe(0)

    await expect(apiFetch('POST', '/api/v1/diag/report', { component: 'x' }, false)).rejects.toThrow()
    // Only the single apiFetch call happened; no recursive diag report was fired
    expect(calls).toBe(1)
  })

  it('routes through Wails ReportDiag when desktop bridge is present', async () => {
    const bridgeCalls: Array<{ component: string; code: string; severity: string; summary: string }> = []
    let fetchCalls = 0
    g.fetch = async () => {
      fetchCalls += 1
      return { ok: true, status: 202, text: async () => '{}' }
    }
    g.window = {
      go: {
        main: {
          Bridge: {
            ReportDiag: async (component: string, errorCode: string, severity: string, summary: string) => {
              bridgeCalls.push({ component, code: errorCode, severity, summary })
            },
          },
        },
      },
    }

    const ok = await reportDiag(
      {
        component: 'media',
        errorCode: 'mic_capture_failed',
        severity: 'warn',
        summary: 'mic failed with sk-secret123456',
      },
      30_000,
    )
    expect(ok).toBe(true)
    expect(fetchCalls).toBe(0)
    expect(bridgeCalls).toEqual([
      {
        component: 'media',
        code: 'mic_capture_failed',
        severity: 'warn',
        summary: 'mic failed with [REDACTED]',
      },
    ])
  })
})
