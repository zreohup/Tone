import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { type ReactNode, useEffect } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { App } from '../App'
import { GlassEnvProvider } from '../components/controls-gate'
import { DotMatrixCheck, type DotCheckItem } from '../components/dot-check'
import { ToneAura } from '../components/tone-aura'
import { ToneMark } from '../components/tone-mark'
import { AppStoreProvider, useAppStore } from '../lib/store'
import type { SessionView } from '../lib/types'
import { CallsPage } from '../pages/admin/calls'
import { DiagPage } from '../pages/admin/diag'
import { SpeechPage } from '../pages/admin/speech'
import { TenantsPage } from '../pages/ops/tenants'

type BridgeReply = { status: number; body: string }
type BridgeHandler = (method: string, path: string, body: string) => BridgeReply

function installBridge(
  handler: BridgeHandler,
  overrides: Record<string, unknown> = {},
): () => void {
  const g = globalThis as unknown as {
    window?: Window & { go?: Record<string, unknown>; runtime?: Record<string, unknown> }
  }
  const prevGo = g.window?.go
  const bridge = {
    Discover: async () => ({
      edition: 'onprem',
      brand: { name: 'Tone' },
      features: { collab: true },
    }),
    ProbeLANNodes: async () => [],
    SignIn: async () => ({ authenticated: false }),
    UnlockSession: async () => ({ unlocked: true, seat_state: 'active_ready' as const }),
    GetDevicePubKey: async () => ({
      pub_der_b64: 'MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEtest',
      fp_sha256_hex: 'a'.repeat(64),
      kind: 'physical',
    }),
    CallAPI: async (method: string, path: string, body: string) => handler(method, path, body),
    CallAPIWithHeaders: async (method: string, path: string, body: string) => handler(method, path, body),
    SetWindowFocused: () => {},
    FetchAudioChunk: async () => new Uint8Array([]),
    StashLockDraft: async () => {},
    PopLockDraft: async () => '',
    SetUrgentTop: async () => {},
    ...overrides,
  }
  if (g.window) {
    g.window.go = { main: { Bridge: bridge } }
  }
  return () => {
    if (g.window) {
      g.window.go = prevGo
    }
  }
}

const TEST_SESSION: SessionView = {
  userId: 'usr_tone_1',
  login: 'admin',
  displayName: '系统管理员',
  role: 'org_admin',
  tenantId: 'local',
  tenantName: '测试机构',
  edition: 'onprem',
  scope: 'full',
  mustChangePwd: false,
  deviceId: 'dev_tone_1',
  deviceKind: 'physical',
  connId: 'conn_tone_1',
  seatState: 'active_ready',
  licenseLevel: 'L3',
  licenseDaysLeft: 365,
  flagshipCollab: true,
  allowedRooms: [],
  mfaBound: false,
}

function SessionHydrator({
  children,
  edition = 'onprem',
}: {
  children: ReactNode
  edition?: 'onprem' | 'cloud'
}) {
  const { setSession } = useAppStore()
  useEffect(() => {
    setSession({ ...TEST_SESSION, edition })
  }, [setSession, edition])
  return <>{children}</>
}

function renderWithProviders(
  node: ReactNode,
  withSession = true,
  edition: 'onprem' | 'cloud' = 'onprem',
) {
  return render(
    <GlassEnvProvider initialLite={true}>
      <AppStoreProvider>
        {withSession ? <SessionHydrator edition={edition}>{node}</SessionHydrator> : node}
      </AppStoreProvider>
    </GlassEnvProvider>,
  )
}

const FORBIDDEN_DOM_TOKENS = [
  'local_omni',
  'ws_realtime',
  'http_audio',
  'hybrid_tts',
  'native_audio',
  'provider_creds',
  'DRR',
  '微元',
  '$',
  'USD',
]

function assertDeAiAndCurrencyHygiene(container: HTMLElement) {
  const inputs = container.querySelectorAll('input, textarea')
  for (const el of inputs) {
    expect(el.hasAttribute('placeholder')).toBe(false)
  }
  const headings = container.querySelectorAll('h1, h2, h3')
  for (const h of headings) {
    expect((h.textContent ?? '').includes('/')).toBe(false)
  }
  const text = container.textContent ?? ''
  for (const token of FORBIDDEN_DOM_TOKENS) {
    expect(text).not.toContain(token)
  }
}

function spyWebGL2Creation() {
  let webgl2Calls = 0
  const spy = vi
    .spyOn(HTMLCanvasElement.prototype, 'getContext')
    .mockImplementation((contextId: string) => {
      if (contextId === 'webgl2') webgl2Calls += 1
      return null
    })
  return {
    get count() {
      return webgl2Calls
    },
    restore() {
      spy.mockRestore()
    },
  }
}

const SIX_CHECK_ITEMS: DotCheckItem[] = [
  { id: 'cert', label: '节点证书', detail: '指纹已锁定', status: 'ok', latencyMs: 4 },
  { id: 'sig', label: '信令通道', detail: '内网连接正常', status: 'checking', latencyMs: 12 },
  { id: 'key', label: '本机密钥', detail: '硬件签名已就绪', status: 'ok' },
  { id: 'voice', label: '语音引擎', detail: '全模态直通已就绪', status: 'ok', latencyMs: 28 },
  { id: 'trunk', label: '中继线路', detail: '待补录保底外线', status: 'warn', latencyMs: 45 },
  { id: 'seat', label: '当班席位', detail: '坐席链路异常', status: 'err' },
]

describe('Wave 15 Tone industrial acoustic UI & zero-ASR local omni', () => {
  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('ToneMark renders crisp tuning-fork T SVG and industrial status LEDs with 0 WebGL2 contexts', () => {
    const gl = spyWebGL2Creation()
    try {
      const { rerender, container } = render(<ToneMark size={36} status="ready" />)
      const mark = container.querySelector('[data-tone-mark="true"]') as HTMLElement
      expect(mark).not.toBeNull()
      expect(mark.getAttribute('data-status')).toBe('ready')
      expect(mark.querySelector('svg')).not.toBeNull()
      const ledReady = mark.querySelector('[data-tone-led="ready"]') as HTMLElement
      expect(ledReady).not.toBeNull()
      expect(ledReady.style.backgroundColor).toBe('rgb(16, 185, 129)')

      rerender(<ToneMark size={36} status="active" />)
      const ledActive = container.querySelector('[data-tone-led="active"]') as HTMLElement
      expect(ledActive).not.toBeNull()
      expect(ledActive.style.backgroundColor).toBe('rgb(255, 90, 31)')

      rerender(<ToneMark size={36} status="offline" />)
      const ledOffline = container.querySelector('[data-tone-led="offline"]') as HTMLElement
      expect(ledOffline).not.toBeNull()
      expect(ledOffline.style.backgroundColor).toBe('rgb(100, 116, 139)')

      expect(gl.count).toBe(0)
    } finally {
      gl.restore()
    }
  })

  it('DotMatrixCheck renders compact & full 6-card matrices, all statuses, VDI liteMode degradation, and 0 WebGL2', () => {
    const gl = spyWebGL2Creation()
    try {
      const { rerender, container } = render(
        <DotMatrixCheck items={SIX_CHECK_ITEMS} variant="compact" liteMode={false} />,
      )
      const root = container.querySelector('[data-dot-check="true"]') as HTMLElement
      expect(root).not.toBeNull()
      expect(root.getAttribute('data-variant')).toBe('compact')
      expect(root.getAttribute('data-lite')).toBe('false')
      const cards = container.querySelectorAll('[data-check-id]')
      expect(cards.length).toBe(6)
      for (const label of ['节点证书', '信令通道', '本机密钥', '语音引擎', '中继线路', '当班席位']) {
        expect(screen.getByText(label)).toBeTruthy()
      }
      expect(container.querySelector('[data-check-status="checking"]')).not.toBeNull()
      expect(container.querySelector('[data-check-status="ok"]')).not.toBeNull()
      expect(container.querySelector('[data-check-status="warn"]')).not.toBeNull()
      expect(container.querySelector('[data-check-status="err"]')).not.toBeNull()
      expect(container.querySelectorAll('svg').length).toBe(6)

      rerender(<DotMatrixCheck items={SIX_CHECK_ITEMS} variant="full" liteMode={true} />)
      const fullRoot = container.querySelector('[data-dot-check="true"]') as HTMLElement
      expect(fullRoot.getAttribute('data-variant')).toBe('full')
      expect(fullRoot.getAttribute('data-lite')).toBe('true')
      const firstSvg = container.querySelector('svg') as SVGSVGElement
      expect(firstSvg.style.transform).toBe('none')
      assertDeAiAndCurrencyHygiene(container)
      expect(gl.count).toBe(0)
    } finally {
      gl.restore()
    }
  })

  it('ToneAura renders idle/listening/speaking/attention across viewport & panel scopes with liteMode static border and 0 WebGL2', () => {
    const gl = spyWebGL2Creation()
    try {
      const { rerender, container } = render(<ToneAura state="idle" scope="viewport" />)
      let el = container.querySelector('[data-tone-aura="idle"]') as HTMLElement
      expect(el).not.toBeNull()
      expect(el.getAttribute('data-scope')).toBe('viewport')
      expect(el.style.pointerEvents).toBe('none')

      rerender(<ToneAura state="listening" scope="viewport" liteMode={false} />)
      el = container.querySelector('[data-tone-aura="listening"]') as HTMLElement
      expect(el).not.toBeNull()
      expect(el.style.animation).toContain('tone-aura-breathe')

      rerender(<ToneAura state="speaking" scope="panel" liteMode={false} />)
      el = container.querySelector('[data-tone-aura="speaking"]') as HTMLElement
      expect(el).not.toBeNull()
      expect(el.getAttribute('data-scope')).toBe('panel')
      expect(el.style.animation).toContain('tone-aura-speak')

      rerender(<ToneAura state="attention" scope="panel" liteMode={true} />)
      el = container.querySelector('[data-tone-aura="attention"]') as HTMLElement
      expect(el).not.toBeNull()
      expect(el.getAttribute('data-lite')).toBe('true')
      expect(el.style.animation).toBe('none')
      expect(el.style.border).toContain('1.5px solid')

      expect(gl.count).toBe(0)
    } finally {
      gl.restore()
    }
  })

  it('SpeechPage supports zero-ASR 本地原生全模态语音 scan, transport/voiceOut selection, probe, and save', async () => {
    const capturedCalls: Array<{ method: string; path: string; body: Record<string, unknown> | null }> = []
    const uninstall = installBridge((method, path, body) => {
      const parsed = body ? (JSON.parse(body) as Record<string, unknown>) : null
      capturedCalls.push({ method, path, body: parsed })
      if (path === '/api/v1/voices') return { status: 200, body: JSON.stringify({ voices: [] }) }
      if (path === '/api/v1/guards') return { status: 200, body: JSON.stringify({ guards: [] }) }
      if (path === '/api/v1/speech-configs') return { status: 200, body: JSON.stringify({ configs: [] }) }
      if (path === '/api/v1/creds' && method === 'GET') {
        return { status: 200, body: JSON.stringify({ items: [] }) }
      }
      if (path === '/api/v1/providers/scan' && method === 'POST') {
        return {
          status: 200,
          body: JSON.stringify({
            items: [
              {
                category: 'realtime',
                protocol: 'local_omni',
                name: '本地原生全模态节点',
                base_url: 'ws://192.168.10.20:8007/v1/realtime',
                models: ['Qwen3-Omni-30B-A3B'],
                transport: 'ws_realtime',
                latency_ms: 19,
              },
            ],
          }),
        }
      }
      if (path === '/api/v1/providers/test' && method === 'POST') {
        return { status: 200, body: JSON.stringify({ ok: true, latency_ms: 21 }) }
      }
      if (path === '/api/v1/creds' && method === 'POST') {
        return { status: 201, body: JSON.stringify({ id: 'crd_omni_1', ok: true }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { container } = renderWithProviders(<SpeechPage />)
      await waitFor(() => {
        expect(screen.getByTestId('local-omni-panel')).toBeTruthy()
      })
      expect(screen.getByText('本地原生全模态语音')).toBeTruthy()

      fireEvent.click(screen.getByRole('button', { name: '一键扫描内网全模态' }))
      await waitFor(() => {
        expect(screen.getByText('本地原生全模态节点')).toBeTruthy()
      })

      fireEvent.click(screen.getByRole('button', { name: '填入表单' }))
      const transportSelect = screen.getByLabelText('传输方式') as HTMLSelectElement
      const voiceOutSelect = screen.getByLabelText('发声方式') as HTMLSelectElement

      fireEvent.change(transportSelect, { target: { value: 'ws_realtime' } })
      fireEvent.change(voiceOutSelect, { target: { value: 'native_audio' } })
      expect(transportSelect.value).toBe('ws_realtime')
      expect(voiceOutSelect.value).toBe('native_audio')

      fireEvent.click(screen.getByRole('button', { name: '连通探活' }))
      await waitFor(() => {
        const panel = screen.getByTestId('local-omni-panel')
        expect(within(panel).getByRole('status').textContent).toContain('探活通过')
      })

      fireEvent.change(transportSelect, { target: { value: 'http_audio' } })
      fireEvent.change(voiceOutSelect, { target: { value: 'hybrid_tts' } })
      fireEvent.click(screen.getByRole('button', { name: '保存全模态引擎' }))

      await waitFor(() => {
        const saveReq = capturedCalls.find((c) => c.method === 'POST' && c.path === '/api/v1/creds')
        expect(saveReq).toBeTruthy()
        expect(saveReq?.body?.category).toBe('realtime')
        expect(saveReq?.body?.protocol).toBe('local_omni')
        const extra = saveReq?.body?.extra_cfg as Record<string, unknown>
        expect(extra.transport).toBe('http_audio')
        expect(extra.voice_out).toBe('hybrid_tts')
      })

      const asrSave = capturedCalls.find(
        (c) => c.method === 'POST' && c.path === '/api/v1/creds' && c.body?.category === 'asr',
      )
      expect(asrSave).toBeUndefined()
      assertDeAiAndCurrencyHygiene(container)
    } finally {
      uninstall()
    }
  })

  it('DiagPage renders 6-card full DotMatrixCheck with natural Chinese engine labels and zero raw tokens', async () => {
    const uninstall = installBridge((_method, path) => {
      if (path.startsWith('/api/v1/diag/incidents')) {
        return {
          status: 200,
          body: JSON.stringify({
            incidents: [],
            voice_engine_mode: 'local_omni_native',
            probes: [
              { name: 'pg', status: 'ok', detail: '数据库正常', latency_ms: 3 },
              { name: 'voice_engine', status: 'ok', detail: 'local_omni_native 就绪', latency_ms: 18 },
              { name: 'esl', status: 'ok', detail: '中继通道已连接', latency_ms: 9 },
            ],
          }),
        }
      }
      if (path === '/api/v1/admin/diag') {
        return {
          status: 200,
          body: JSON.stringify({
            voice_engine_mode: 'local_omni_native',
            probes: [],
          }),
        }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { container } = renderWithProviders(<DiagPage />)
      await waitFor(() => {
        const matrix = container.querySelector('[data-dot-check="true"]')
        expect(matrix).not.toBeNull()
        expect(matrix?.getAttribute('data-variant')).toBe('full')
        expect(container.querySelectorAll('[data-check-id]').length).toBe(6)
      })
      expect(container.textContent ?? '').toContain('全模态直通')
      assertDeAiAndCurrencyHygiene(container)
    } finally {
      uninstall()
    }
  })

  it('TenantsPage formats all amounts in RMB ¥, displays natural Chinese engine badge, and passes 5D De-AI checks', async () => {
    const uninstall = installBridge((_method, path) => {
      if (path.startsWith('/api/v1/ops/tenants')) {
        return {
          status: 200,
          body: JSON.stringify({
            tenants: [
              {
                tenant_id: 'tnt_east',
                name: '华东政企服务中心',
                code: 'EAST01',
                tier: 'flagship',
                status: 'active',
                balance_micros: 1280000000,
                frozen_micros: 50000000,
                credit_limit_micros: 500000000,
                monthly_cap_micros: 3000000000,
                month_cost_micros: 420500000,
                voice_engine_mode: 'local_omni_hybrid',
                max_devices: 40,
                max_seats: 20,
                max_lines: 30,
                cps_limit: 10,
              },
            ],
          }),
        }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { container } = renderWithProviders(<TenantsPage />, true, 'cloud')
      await waitFor(() => {
        expect(screen.getAllByText('华东政企服务中心').length).toBeGreaterThan(0)
      })
      const text = container.textContent ?? ''
      expect(text).toContain('¥1,280.00')
      expect(text).toContain('音色联动')
      assertDeAiAndCurrencyHygiene(container)
    } finally {
      uninstall()
    }
  })

  it('CallsPage formats call costs in RMB ¥ and shows natural Chinese voice chain badge without raw tokens', async () => {
    const uninstall = installBridge((_method, path) => {
      if (path.startsWith('/api/v1/calls/stats')) {
        return {
          status: 200,
          body: JSON.stringify({
            total_calls: 1,
            cost_micros: 1500000,
          }),
        }
      }
      if (path === '/api/v1/calls') {
        return {
          status: 200,
          body: JSON.stringify({
            calls: [
              {
                id: 'call_omni_1',
                direction: 'inbound',
                status: 'completed',
                caller: '1000',
                callee: '13800138000',
                durationSec: 86,
                duration_sec: 86,
                cost_micros: 1500000,
                engine_mode: 'local_omni_native',
                startedAt: '2026-12-17T06:00:00Z',
                started_at: '2026-12-17T06:00:00Z',
                utterances: [],
                records: [],
              },
            ],
          }),
        }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { container } = renderWithProviders(<CallsPage />)
      await waitFor(() => {
        expect(screen.getByTestId('qa-call-cost').textContent).toContain('¥1.50')
      })
      expect(screen.getByTestId('qa-call-chain-badge').textContent).toContain('全模态直通')
      assertDeAiAndCurrencyHygiene(container)
    } finally {
      uninstall()
    }
  })

  it('App default unauthenticated connect view renders ToneMark and 6-card DotMatrixCheck with default Tone brandName', async () => {
    function BrandProbe() {
      const { meta } = useAppStore()
      return <div data-testid="brand-probe">{meta?.brandName ?? ''}</div>
    }
    const { unmount } = renderWithProviders(<BrandProbe />, false)
    expect(screen.getByTestId('brand-probe').textContent).toBe('Tone 企业语音协同工作台')
    unmount()

    const uninstall = installBridge(() => ({ status: 200, body: '{}' }))
    try {
      const { container } = render(<App />)
      await waitFor(() => {
        const mark = container.querySelector('[data-tone-mark="true"]')
        expect(mark).not.toBeNull()
        expect(mark?.getAttribute('aria-label')).toContain('Tone')
        expect(container.querySelectorAll('[data-check-id]').length).toBe(6)
      })
      assertDeAiAndCurrencyHygiene(container)
    } finally {
      uninstall()
    }
  })
})
