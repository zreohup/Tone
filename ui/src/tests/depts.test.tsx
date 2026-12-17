import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { type ReactNode, useEffect } from 'react'
import { afterEach, describe, expect, it } from 'vitest'
import { App } from '../App'
import { GlassEnvProvider } from '../components/controls-gate'
import { LiveWall } from '../components/live-wall'
import { AppStoreProvider, useAppStore } from '../lib/store'
import type { DeptItem, QueuesLiveSnapshot, SessionView } from '../lib/types'
import { CallsPage } from '../pages/admin/calls'
import { DeptsPage } from '../pages/admin/depts'
import { PhonePage } from '../pages/work/phone'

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
    Discover: async () => ({}),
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

class FakeWebSocket {
  static instances: FakeWebSocket[] = []
  onopen: (() => void) | null = null
  onclose: ((ev: { code?: number }) => void) | null = null
  onerror: (() => void) | null = null
  onmessage: ((ev: { data: string }) => void) | null = null
  url: string

  constructor(url: string) {
    this.url = url
    FakeWebSocket.instances.push(this)
    setTimeout(() => this.onopen?.(), 0)
  }

  close() {}

  emitJson(obj: Record<string, unknown>) {
    this.onmessage?.({ data: JSON.stringify(obj) })
  }
}

function installFakeWebSocket(): () => void {
  FakeWebSocket.instances = []
  const g = globalThis as unknown as { WebSocket?: unknown }
  const prev = g.WebSocket
  g.WebSocket = FakeWebSocket
  return () => {
    g.WebSocket = prev
    FakeWebSocket.instances = []
  }
}

const TEST_SESSION: SessionView = {
  userId: 'usr_1',
  login: 'admin',
  displayName: '系统管理员',
  role: 'org_admin',
  tenantId: 'local',
  tenantName: '测试机构',
  edition: 'onprem',
  scope: 'full',
  mustChangePwd: false,
  deviceId: 'dev_1',
  deviceKind: 'physical',
  connId: 'conn_1',
  seatState: 'active_ready',
  licenseLevel: 'L3',
  licenseDaysLeft: 365,
  flagshipCollab: true,
  allowedRooms: [],
  mfaBound: false,
}

function SessionHydrator({ children }: { children: ReactNode }) {
  const { setSession } = useAppStore()
  useEffect(() => {
    setSession(TEST_SESSION)
  }, [setSession])
  return <>{children}</>
}

function renderWithProviders(node: ReactNode, withSession = false) {
  return render(
    <GlassEnvProvider initialLite={true}>
      <AppStoreProvider>
        {withSession ? <SessionHydrator>{node}</SessionHydrator> : node}
      </AppStoreProvider>
    </GlassEnvProvider>,
  )
}

const BANNED_UI_TOKENS = [
  'AI 专员',
  '智能助理',
  '智能客服',
  '语音机器人',
  'DRR',
  'inbound_resv',
  'ambient_db',
  'dialect_mode',
  'call.escalation',
]

function assertCleanUi(container: HTMLElement) {
  const inputs = container.querySelectorAll('input, textarea')
  for (const el of inputs) {
    expect(el.hasAttribute('placeholder')).toBe(false)
  }
  const text = container.textContent ?? ''
  for (const token of BANNED_UI_TOKENS) {
    expect(text).not.toContain(token)
  }
}

const SAMPLE_LIVE_SNAPSHOT: QueuesLiveSnapshot = {
  trunks: [
    {
      trunk_id: 'trk_main',
      name: '华东主干中继',
      max_lines: 30,
      inbound_resv: 6,
      inbound_active: 2,
      outbound_active: 2,
    },
  ],
  queues: [
    {
      queue_key: 'dept:dpt_front',
      dept_id: 'dpt_front',
      dept_name: '总台接待部',
      inbound_active: 2,
      outbound_active: 0,
      outbound_queued: 0,
      paused: false,
      priority: 30,
    },
    {
      queue_key: 'dept:dpt_cb',
      dept_id: 'dpt_cb',
      dept_name: '客户回访部',
      inbound_active: 0,
      outbound_active: 1,
      outbound_queued: 14,
      paused: false,
      priority: 20,
    },
    {
      queue_key: 'dept:dpt_after',
      dept_id: 'dpt_after',
      dept_name: '售后保障部',
      inbound_active: 0,
      outbound_active: 1,
      outbound_queued: 8,
      paused: true,
      priority: 15,
    },
  ],
  active_calls: [
    {
      call_id: 'call_in_1',
      direction: 'inbound',
      dept_id: 'dpt_front',
      dept_name: '总台接待部',
      seat_name: '林悦',
      customer_name: '陈女士',
      phone: '13900001001',
      purpose: '服务进度咨询',
      duration_sec: 42,
      needs_attention: false,
    },
    {
      call_id: 'call_in_2',
      direction: 'inbound',
      dept_id: 'dpt_front',
      dept_name: '总台接待部',
      seat_name: '苏明',
      customer_name: '周先生',
      phone: '13900001002',
      purpose: '加急变更诉求',
      duration_sec: 85,
      needs_attention: true,
    },
    {
      call_id: 'call_out_1',
      direction: 'outbound',
      dept_id: 'dpt_cb',
      dept_name: '客户回访部',
      seat_name: '顾清',
      customer_name: '赵女士',
      phone: '13900002001',
      purpose: '季度满意度回访',
      duration_sec: 31,
      needs_attention: false,
    },
    {
      call_id: 'call_out_2',
      direction: 'outbound',
      dept_id: 'dpt_after',
      dept_name: '售后保障部',
      seat_name: '陆远',
      customer_name: '孙先生',
      phone: '13900002002',
      purpose: '设备巡检预约',
      duration_sec: 64,
      needs_attention: false,
    },
  ],
}

afterEach(() => {
  cleanup()
})

describe('Wave 14 Gate 20 Check 9: LiveWall isolation, queue controls & DeptsPage', () => {
  it('isolates high-frequency interleaved utterances across 3 depts (2 inbound + 2 outbound) with zero cross-talk', async () => {
    const restoreWs = installFakeWebSocket()
    const restoreBridge = installBridge((method, path) => {
      if (method === 'GET' && path === '/api/v1/queues/live') {
        return { status: 200, body: JSON.stringify(SAMPLE_LIVE_SNAPSHOT) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { container } = renderWithProviders(<LiveWall pollMs={0} />, true)

      await waitFor(() => {
        expect(screen.getByTestId('live-call-card-call_in_1')).toBeTruthy()
        expect(screen.getByTestId('live-call-card-call_in_2')).toBeTruthy()
        expect(screen.getByTestId('live-call-card-call_out_1')).toBeTruthy()
        expect(screen.getByTestId('live-call-card-call_out_2')).toBeTruthy()
      })

      await waitFor(() => {
        expect(FakeWebSocket.instances.length).toBeGreaterThan(0)
      })
      const ws = FakeWebSocket.instances[FakeWebSocket.instances.length - 1]

      const callIds = ['call_in_1', 'call_in_2', 'call_out_1', 'call_out_2'] as const
      const markers: Record<string, string> = {
        call_in_1: 'TAG_FRONT_IN1',
        call_in_2: 'TAG_FRONT_IN2',
        call_out_1: 'TAG_CALLBACK_OUT1',
        call_out_2: 'TAG_AFTER_OUT2',
      }

      // Interleave 16 rapid call.utterance frames across all 4 concurrent calls
      await act(async () => {
        for (let round = 1; round <= 4; round += 1) {
          for (const cid of callIds) {
            ws.emitJson({
              type: 'call.utterance',
              call_id: cid,
              seq: round,
              channel: round % 2 === 1 ? 1 : 0,
              speaker: round % 2 === 1 ? '客户' : '当班专员',
              text: `${markers[cid]}_第${round}轮对话`,
              start_ms: round * 1000,
              end_ms: round * 1000 + 800,
            })
          }
        }
      })

      // Verify every single card only shows its own utterances (0 cross-talk)
      for (const cid of callIds) {
        const uttBox = screen.getByTestId(`live-call-utts-${cid}`)
        const text = uttBox.textContent ?? ''
        expect(text).toContain(`${markers[cid]}_第3轮对话`)
        expect(text).toContain(`${markers[cid]}_第4轮对话`)
        for (const otherId of callIds) {
          if (otherId === cid) continue
          expect(text).not.toContain(markers[otherId])
        }
      }

      // Click each card and verify the side detail drawer keeps all 4 turns strictly isolated
      for (const cid of callIds) {
        fireEvent.click(screen.getByTestId(`live-call-card-${cid}`))
        const drawerTranscript = screen.getByTestId('live-wall-drawer-transcript')
        const drawerText = drawerTranscript.textContent ?? ''
        for (let round = 1; round <= 4; round += 1) {
          expect(drawerText).toContain(`${markers[cid]}_第${round}轮对话`)
        }
        for (const otherId of callIds) {
          if (otherId === cid) continue
          expect(drawerText).not.toContain(markers[otherId])
        }
      }

      // Verify filter tabs narrow cards accurately
      fireEvent.click(screen.getByRole('button', { name: '呼入接听中（2）' }))
      expect(screen.queryByTestId('live-call-card-call_in_1')).toBeTruthy()
      expect(screen.queryByTestId('live-call-card-call_in_2')).toBeTruthy()
      expect(screen.queryByTestId('live-call-card-call_out_1')).toBeNull()
      expect(screen.queryByTestId('live-call-card-call_out_2')).toBeNull()

      fireEvent.click(screen.getByRole('button', { name: '需关注（1）' }))
      expect(screen.queryByTestId('live-call-card-call_in_2')).toBeTruthy()
      expect(screen.queryByTestId('live-call-card-call_in_1')).toBeNull()

      assertCleanUi(container)
    } finally {
      restoreBridge()
      restoreWs()
    }
  })

  it('calls pause and resume queue endpoints cleanly and supports live steer & transfer', async () => {
    const called: Array<{ method: string; path: string; body: string }> = []
    const restoreBridge = installBridge((method, path, body) => {
      called.push({ method, path, body })
      if (method === 'GET' && path === '/api/v1/queues/live') {
        return { status: 200, body: JSON.stringify(SAMPLE_LIVE_SNAPSHOT) }
      }
      if (method === 'POST' && path.endsWith('/pause')) {
        return { status: 200, body: JSON.stringify({ paused: true }) }
      }
      if (method === 'POST' && path.endsWith('/resume')) {
        return { status: 200, body: JSON.stringify({ paused: false }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { container } = renderWithProviders(<LiveWall pollMs={0} />)

      await waitFor(() => {
        expect(screen.getByTestId('queue-pill-dept:dpt_cb')).toBeTruthy()
        expect(screen.getByTestId('queue-pill-dept:dpt_after')).toBeTruthy()
      })

      // Pause active queue dept:dpt_cb
      const cbPill = screen.getByTestId('queue-pill-dept:dpt_cb')
      fireEvent.click(within(cbPill).getByRole('button', { name: '暂停队列' }))
      await waitFor(() => {
        expect(called.some((c) => c.method === 'POST' && c.path === '/api/v1/queues/dept%3Adpt_cb/pause')).toBe(true)
      })

      // Resume paused queue dept:dpt_after
      const afterPill = screen.getByTestId('queue-pill-dept:dpt_after')
      fireEvent.click(within(afterPill).getByRole('button', { name: '恢复队列' }))
      await waitFor(() => {
        expect(called.some((c) => c.method === 'POST' && c.path === '/api/v1/queues/dept%3Adpt_after/resume')).toBe(
          true,
        )
      })

      // Open card drawer and send steer + transfer
      fireEvent.click(screen.getByTestId('live-call-card-call_in_1'))
      fireEvent.change(screen.getByLabelText('实时话术指引'), {
        target: { value: '请告知客户明早九点前完成复核' },
      })
      fireEvent.click(screen.getByRole('button', { name: '发送指引' }))
      await waitFor(() => {
        expect(called.some((c) => c.method === 'POST' && c.path === '/api/v1/calls/call_in_1/steer')).toBe(true)
      })

      fireEvent.change(screen.getByLabelText('转接原因说明'), {
        target: { value: '客户申请值班主管介入' },
      })
      fireEvent.click(screen.getByRole('button', { name: '发起转接' }))
      await waitFor(() => {
        expect(called.some((c) => c.method === 'POST' && c.path === '/api/v1/calls/call_in_1/transfer')).toBe(true)
      })

      assertCleanUi(container)
    } finally {
      restoreBridge()
    }
  })

  it('embeds LiveWall in both CallsPage (web+desktop) and PhonePage (desktop takeover)', async () => {
    const restoreBridge = installBridge((method, path) => {
      if (method === 'GET' && path === '/api/v1/queues/live') {
        return { status: 200, body: JSON.stringify(SAMPLE_LIVE_SNAPSHOT) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { unmount } = renderWithProviders(<CallsPage />)
      await waitFor(() => {
        expect(screen.getByTestId('live-wall')).toBeTruthy()
        expect(screen.getByTestId('live-call-card-call_in_1')).toBeTruthy()
      })
      fireEvent.click(screen.getByTestId('live-call-card-call_in_1'))
      expect(screen.queryByRole('button', { name: '耳麦抢单接管' })).toBeNull()
      unmount()

      renderWithProviders(<PhonePage />)
      await waitFor(() => {
        expect(screen.getByTestId('live-wall')).toBeTruthy()
        expect(screen.getByTestId('live-call-card-call_in_1')).toBeTruthy()
      })
      fireEvent.click(screen.getByTestId('live-call-card-call_in_1'))
      expect(screen.getByRole('button', { name: '耳麦抢单接管' })).toBeTruthy()
    } finally {
      restoreBridge()
    }
  })

  it('DeptsPage creates, displays, and edits department persona, dialect, ambient, concurrency & IM policy cleanly', async () => {
    const storeDepts: DeptItem[] = [
      {
        id: 'dpt_default',
        code: 'default',
        name: '总台接待部',
        seat_name: '林悦',
        seat_role: '接待专员',
        persona: '负责接待客户常规问询与登记',
        greeting: '您好，这里是总台接待部，请问有什么可以帮您',
        dialect_mode: 'mandarin_clear',
        hotwords: ['加急', '复核'],
        voice_id: '',
        ambient_kind: 'office_desk',
        ambient_db: -40,
        kb_id: 'kb_front',
        group_id: 'grp_front',
        im_policy: 'actionable',
        max_inbound: 0,
        max_outbound: 8,
        priority: 20,
        enabled: true,
      },
    ]
    let lastPostBody = ''
    let lastPutBody = ''

    const restoreBridge = installBridge((method, path, body) => {
      if (method === 'GET' && path === '/api/v1/depts') {
        return { status: 200, body: JSON.stringify({ depts: storeDepts }) }
      }
      if (method === 'GET' && path === '/api/v1/voices') {
        return { status: 200, body: JSON.stringify({ voices: [] }) }
      }
      if (method === 'POST' && path === '/api/v1/depts') {
        lastPostBody = body
        const parsed = JSON.parse(body) as Partial<DeptItem>
        const created: DeptItem = {
          id: 'dpt_created_1',
          code: parsed.code ?? 'vip_care',
          name: parsed.name ?? '重点回访部',
          seat_name: parsed.seat_name ?? '顾清',
          seat_role: parsed.seat_role ?? '回访专员',
          persona: parsed.persona ?? '',
          greeting: parsed.greeting ?? '',
          dialect_mode: parsed.dialect_mode ?? 'match_dialect',
          hotwords: parsed.hotwords ?? [],
          voice_id: parsed.voice_id ?? '',
          ambient_kind: parsed.ambient_kind ?? 'hall_soft',
          ambient_db: parsed.ambient_db ?? -38,
          kb_id: parsed.kb_id ?? '',
          group_id: parsed.group_id ?? '',
          im_policy: parsed.im_policy ?? 'urgent_only',
          max_inbound: parsed.max_inbound ?? 4,
          max_outbound: parsed.max_outbound ?? 12,
          priority: parsed.priority ?? 25,
          enabled: parsed.enabled ?? true,
        }
        storeDepts.push(created)
        return { status: 200, body: JSON.stringify({ dept: created }) }
      }
      if (method === 'PUT' && path.startsWith('/api/v1/depts/')) {
        lastPutBody = body
        const id = decodeURIComponent(path.slice('/api/v1/depts/'.length))
        const parsed = JSON.parse(body) as Partial<DeptItem>
        const idx = storeDepts.findIndex((d) => d.id === id)
        if (idx >= 0) {
          storeDepts[idx] = { ...storeDepts[idx], ...parsed, id }
          return { status: 200, body: JSON.stringify({ dept: storeDepts[idx] }) }
        }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { container } = renderWithProviders(<DeptsPage />)

      await waitFor(() => {
        expect(screen.getByText('总台接待部')).toBeTruthy()
      })

      // Create a new department
      fireEvent.change(screen.getByLabelText('部门编码'), { target: { value: 'vip_care' } })
      fireEvent.change(screen.getByLabelText('部门名称'), { target: { value: '重点回访部' } })
      fireEvent.change(screen.getByLabelText('当班专员姓名'), { target: { value: '顾清' } })
      fireEvent.change(screen.getByLabelText('岗位角色'), { target: { value: '回访专员' } })
      fireEvent.change(screen.getByLabelText('岗位职责与人设边界'), {
        target: { value: '专注老客户回访与服务质量核实，语气诚恳克制' },
      })
      fireEvent.change(screen.getByLabelText('方言应答方式'), { target: { value: 'match_dialect' } })
      fireEvent.change(screen.getByLabelText('环境背景底噪'), { target: { value: 'hall_soft' } })
      fireEvent.change(screen.getByLabelText('背景音量'), { target: { value: '-38' } })
      fireEvent.change(screen.getByLabelText('呼入并发上限'), { target: { value: '4' } })
      fireEvent.change(screen.getByLabelText('外呼并发上限'), { target: { value: '12' } })
      fireEvent.change(screen.getByLabelText('队列优先级'), { target: { value: '25' } })
      fireEvent.change(screen.getByLabelText('外部即时消息推送策略'), { target: { value: 'urgent_only' } })

      fireEvent.click(screen.getByRole('button', { name: '创建部门岗位' }))

      await waitFor(() => {
        expect(lastPostBody).not.toBe('')
        expect(screen.getByText('重点回访部')).toBeTruthy()
      })

      const postPayload = JSON.parse(lastPostBody) as Record<string, unknown>
      expect(postPayload.code).toBe('vip_care')
      expect(postPayload.dialect_mode).toBe('match_dialect')
      expect(postPayload.ambient_kind).toBe('hall_soft')
      expect(postPayload.ambient_db).toBe(-38)
      expect(postPayload.max_inbound).toBe(4)
      expect(postPayload.max_outbound).toBe(12)
      expect(postPayload.priority).toBe(25)
      expect(postPayload.im_policy).toBe('urgent_only')

      // Verify Chinese labels are rendered in the department list
      expect(container.textContent).toContain('匹配方言音色回复')
      expect(container.textContent).toContain('服务大厅柔和背景')
      expect(container.textContent).toContain('仅紧急告警')

      // Edit the newly created department (wait for GlassActionButton 1200ms success state reset)
      fireEvent.change(screen.getByLabelText('外部即时消息推送策略'), { target: { value: 'actionable' } })
      const saveBtn = await screen.findByRole('button', { name: '保存部门配置' }, { timeout: 2500 })
      fireEvent.click(saveBtn)

      await waitFor(() => {
        expect(lastPutBody).not.toBe('')
      })
      const putPayload = JSON.parse(lastPutBody) as Record<string, unknown>
      expect(putPayload.im_policy).toBe('actionable')

      assertCleanUi(container)
    } finally {
      restoreBridge()
    }
  })

  it('delivers Wails desktop call.active and call.ended events to store and LiveWall', async () => {
    const listeners = new Map<string, (raw: unknown) => void>()
    const g = globalThis as unknown as {
      window?: Window & { runtime?: { EventsOn?: (name: string, cb: (raw: unknown) => void) => () => void } }
    }
    const prevRuntime = g.window?.runtime
    if (g.window) {
      g.window.runtime = {
        EventsOn: (name, cb) => {
          listeners.set(name, cb)
          return () => {
            listeners.delete(name)
          }
        },
      }
    }
    const restoreBridge = installBridge((method, path) => {
      if (method === 'GET' && path === '/api/v1/queues/live') {
        return { status: 200, body: JSON.stringify({ trunks: [], queues: [], active_calls: [] }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<LiveWall pollMs={0} />)
      await waitFor(() => {
        expect(listeners.has('call.active')).toBe(true)
        expect(listeners.has('call.ended')).toBe(true)
      })

      await act(async () => {
        listeners.get('call.active')?.({
          call_id: 'call_wails_1',
          direction: 'inbound',
          dept_id: 'dpt_front',
          dept_name: '总台接待部',
          seat_name: '林悦',
          customer_name: '马女士',
          phone: '13900009999',
          purpose: '桌面端实时呼入测试',
          duration_sec: 12,
        })
      })
      await waitFor(() => {
        expect(screen.getByTestId('live-call-card-call_wails_1')).toBeTruthy()
      })

      await act(async () => {
        listeners.get('call.ended')?.({ call_id: 'call_wails_1' })
      })
      await waitFor(() => {
        expect(screen.queryByTestId('live-call-card-call_wails_1')).toBeNull()
      })
    } finally {
      restoreBridge()
      if (g.window) {
        g.window.runtime = prevRuntime
      }
    }
  })

  it('renders unauthenticated App views with neutral default brandName before session exists', async () => {
    const prevHash = window.location.hash
    const restoreBridge = installBridge(() => ({ status: 200, body: '{}' }))

    try {
      window.location.hash = ''
      const first = render(<App />)
      await waitFor(() => {
        expect(screen.getByTestId('page-p1-connect')).toBeTruthy()
      })
      expect(screen.queryByLabelText('主工作区导航')).toBeNull()
      expect(screen.queryByTestId('l-lock-overlay')).toBeNull()
      first.unmount()

      window.location.hash = '#/login'
      const { container } = render(<App />)
      await waitFor(() => {
        expect(screen.getByTestId('page-p1-login')).toBeTruthy()
      })
      expect(container.textContent).toContain('企业语音协同工作台')
      expect(screen.queryByLabelText('主工作区导航')).toBeNull()
      expect(screen.queryByTestId('l-lock-overlay')).toBeNull()
      assertCleanUi(container)
    } finally {
      window.location.hash = prevHash
      restoreBridge()
    }
  })

  it('lazily loads auth-routes (AppShell + pages) on sign-in and transitions cleanly through LockScreen', async () => {
    const prevHash = window.location.hash
    const restoreWs = installFakeWebSocket()
    const restoreBridge = installBridge(
      (method, path) => {
        if (method === 'GET' && path === '/api/v1/auth/providers') {
          return { status: 200, body: JSON.stringify({ oidc_enabled: false, providers: [] }) }
        }
        if (method === 'GET' && path === '/api/v1/onboarding/readiness') {
          return { status: 200, body: JSON.stringify({ ready: true, has_route: true, has_cred: true }) }
        }
        if (method === 'GET' && path === '/api/v1/users') {
          return { status: 200, body: JSON.stringify({ users: [] }) }
        }
        if (method === 'GET' && path === '/api/v1/depts') {
          return { status: 200, body: JSON.stringify({ depts: [] }) }
        }
        if (method === 'GET' && path === '/api/v1/voices') {
          return { status: 200, body: JSON.stringify({ voices: [] }) }
        }
        return { status: 200, body: '{}' }
      },
      {
        SignIn: async () => ({
          authenticated: true,
          user: {
            id: TEST_SESSION.userId,
            login: TEST_SESSION.login,
            display_name: TEST_SESSION.displayName,
            role: TEST_SESSION.role,
            tenant_id: TEST_SESSION.tenantId,
            must_change_pwd: false,
          },
          tenant_name: TEST_SESSION.tenantName,
          edition: TEST_SESSION.edition,
          scope: 'full',
          device_id: TEST_SESSION.deviceId,
          device_kind: TEST_SESSION.deviceKind,
          conn_id: TEST_SESSION.connId,
          seat_state: TEST_SESSION.seatState,
          licenseLevel: 'L0',
          licenseDaysLeft: 365,
          flagshipCollab: true,
          mfaBound: false,
        }),
        UnlockSession: async () => ({ unlocked: true, seat_state: 'active_ready' as const }),
      },
    )

    try {
      window.location.hash = '#/login'
      const { container } = render(<App />)

      await waitFor(() => {
        expect(screen.getByTestId('page-p1-login')).toBeTruthy()
      })
      expect(container.textContent).toContain('企业语音协同工作台')

      fireEvent.change(screen.getByLabelText('机构工号'), { target: { value: 'admin' } })
      fireEvent.change(screen.getByLabelText('登录口令'), { target: { value: 'Secret#123456' } })
      fireEvent.click(screen.getByRole('button', { name: '安全登录' }))

      await waitFor(() => {
        expect(screen.getByLabelText('主工作区导航')).toBeTruthy()
        expect(screen.getByRole('button', { name: '离席锁屏' })).toBeTruthy()
      })
      expect(container.textContent).toContain('测试机构')

      // Lock session -> LockScreen unmounts AppShell business DOM
      fireEvent.click(screen.getByRole('button', { name: '离席锁屏' }))
      await waitFor(() => {
        expect(screen.getByTestId('l-lock-overlay')).toBeTruthy()
      })
      expect(screen.queryByLabelText('主工作区导航')).toBeNull()

      // Unlock session -> restores AppShell cleanly
      const lockInput = screen.getByLabelText('账号口令或当班解锁码')
      fireEvent.input(lockInput, { target: { value: 'Secret#123456' } })
      fireEvent.change(lockInput, { target: { value: 'Secret#123456' } })
      fireEvent.click(screen.getByRole('button', { name: '解锁工位' }))
      await waitFor(() => {
        expect(screen.queryByTestId('l-lock-overlay')).toBeNull()
        expect(screen.getByLabelText('主工作区导航')).toBeTruthy()
      })

      assertCleanUi(container)
    } finally {
      window.location.hash = prevHash
      restoreBridge()
      restoreWs()
    }
  })
})
