import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { type ReactNode, useEffect } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { GlassEnvProvider } from '../components/controls-gate'
import { CustomerTagsDrawer } from '../components/live-wall'
import { ToneLockup, ToneMark } from '../components/tone-mark'
import { AppStoreProvider, useAppStore } from '../lib/store'
import type { SessionView, TagDefItem, TagEventItem } from '../lib/types'
import { CallsPage } from '../pages/admin/calls'
import { DeptsPage } from '../pages/admin/depts'

type BridgeReply = { status: number; body: string }
type BridgeHandler = (method: string, path: string, body: string) => BridgeReply

function installBridge(handler: BridgeHandler): () => void {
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
  userId: 'usr_tags_1',
  login: 'admin',
  displayName: '系统管理员',
  role: 'org_admin',
  tenantId: 'local',
  tenantName: '测试机构',
  edition: 'onprem',
  scope: 'full',
  mustChangePwd: false,
  deviceId: 'dev_tags_1',
  deviceKind: 'physical',
  connId: 'conn_tags_1',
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

function renderWithProviders(node: ReactNode) {
  return render(
    <GlassEnvProvider initialLite={true}>
      <AppStoreProvider>
        <SessionHydrator>{node}</SessionHydrator>
      </AppStoreProvider>
    </GlassEnvProvider>,
  )
}

const FORBIDDEN_RAW_DOM_TOKENS = [
  'tag_defs',
  'tag_events',
  'postcall_auto',
  'rule_signal',
  'dsbot_im',
  'candidate',
  'auto_opt_out',
  'escalate_im',
  'group_code',
]

function assertFiveDimensionalHygiene(container: HTMLElement) {
  const inputs = container.querySelectorAll('input, textarea')
  for (const el of inputs) {
    expect(el.hasAttribute('placeholder')).toBe(false)
  }
  const headings = container.querySelectorAll('h1, h2, h3')
  for (const h of headings) {
    expect((h.textContent ?? '').includes('/')).toBe(false)
  }
  const text = container.textContent ?? ''
  for (const token of FORBIDDEN_RAW_DOM_TOKENS) {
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

describe('Wave 16 official Tone acid-lime logo & customer auto-tags UI', () => {
  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('ToneMark renders official #141518 + #C4F82A 11-polygon wave array, RGB LEDs, and 0 WebGL2', () => {
    const gl = spyWebGL2Creation()
    try {
      const { rerender, container } = render(<ToneMark size={36} status="ready" />)
      const mark = container.querySelector('[data-tone-mark="true"]') as HTMLElement
      expect(mark).not.toBeNull()
      expect(mark.getAttribute('data-status')).toBe('ready')
      expect(mark.getAttribute('aria-label')).toContain('Tone')

      const bgRect = mark.querySelector('svg rect')
      expect(bgRect?.getAttribute('fill')).toBe('#141518')
      const waveGroup = mark.querySelector('svg g')
      expect(waveGroup?.getAttribute('fill')).toBe('#C4F82A')
      const polygons = mark.querySelectorAll('svg g polygon')
      expect(polygons.length).toBe(11)

      const ledReady = mark.querySelector('[data-tone-led="ready"]') as HTMLElement
      expect(ledReady).not.toBeNull()
      expect(ledReady.style.backgroundColor).toBe('rgb(16, 185, 129)')

      rerender(<ToneMark size={36} status="active" variant="black-on-lime" />)
      const ledActive = container.querySelector('[data-tone-led="active"]') as HTMLElement
      expect(ledActive.style.backgroundColor).toBe('rgb(255, 90, 31)')
      expect(container.querySelector('svg rect')?.getAttribute('fill')).toBe('#C4F82A')

      rerender(<ToneMark size={36} status="offline" variant="transparent-lime" />)
      const ledOffline = container.querySelector('[data-tone-led="offline"]') as HTMLElement
      expect(ledOffline.style.backgroundColor).toBe('rgb(100, 116, 139)')
      expect(container.querySelector('svg rect')).toBeNull()

      expect(gl.count).toBe(0)
    } finally {
      gl.restore()
    }
  })

  it('ToneLockup renders official 540x160 lockup with 11 wave polygons, #C4F82A crossbar, and 0 WebGL2', () => {
    const gl = spyWebGL2Creation()
    try {
      const { rerender, container } = render(<ToneLockup size={48} variant="dark" />)
      const svg = container.querySelector('[data-tone-lockup="true"]') as SVGSVGElement
      expect(svg).not.toBeNull()
      expect(svg.getAttribute('viewBox')).toBe('0 0 540 160')
      expect(svg.querySelector('rect')?.getAttribute('fill')).toBe('#141518')

      const groups = svg.querySelectorAll('g')
      expect(groups.length).toBe(2)
      expect(groups[0].getAttribute('fill')).toBe('#C4F82A')
      expect(groups[0].querySelectorAll('polygon').length).toBe(11)

      const crossbar = groups[1].querySelector('polygon[fill="#C4F82A"]')
      expect(crossbar).not.toBeNull()

      rerender(<ToneLockup size={48} variant="light" />)
      const lightSvg = container.querySelector('[data-tone-lockup="true"]') as SVGSVGElement
      expect(lightSvg.querySelector('rect')?.getAttribute('fill')).toBe('#FFFFFF')
      expect(lightSvg.querySelectorAll('g')[1].querySelector('polygon[fill="#C4F82A"]')).not.toBeNull()

      expect(gl.count).toBe(0)
    } finally {
      gl.restore()
    }
  })

  it('DeptsPage switches global vs department tag scopes and displays hit counts', async () => {
    const tags: TagDefItem[] = [
      {
        id: 'tag_global_hi',
        dept_id: '',
        code: 'high_intent',
        name: '高意向',
        group_code: 'intent',
        exclusive: true,
        kind: 'preset',
        color: 'lime',
        criteria: '明确表达合作意向',
        auto_opt_out: false,
        escalate_im: true,
        hit_count: 14,
        enabled: true,
      },
      {
        id: 'tag_sales_vip',
        dept_id: 'dpt_sales',
        code: 'vip_enterprise',
        name: '政企大单',
        group_code: '',
        exclusive: false,
        kind: 'preset',
        color: 'amber',
        criteria: '年度采购预算超过五十万',
        auto_opt_out: false,
        escalate_im: true,
        hit_count: 6,
        enabled: true,
      },
    ]

    const restore = installBridge((method, path) => {
      if (method === 'GET' && path === '/api/v1/depts') {
        return {
          status: 200,
          body: JSON.stringify({
            depts: [
              {
                id: 'dpt_sales',
                name: '政企销售部',
                role_name: '专属客户经理',
                max_concurrent: 4,
                inbound_reserve: 1,
                im_policy: 'escalate_only',
              },
            ],
          }),
        }
      }
      if (method === 'GET' && path.startsWith('/api/v1/tags')) {
        return { status: 200, body: JSON.stringify({ tags }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { container } = renderWithProviders(<DeptsPage />)
      await waitFor(() => {
        expect(screen.getByTestId('preset-tag-tag_global_hi')).toBeTruthy()
      })
      expect(screen.queryByTestId('preset-tag-tag_sales_vip')).toBeNull()
      expect(screen.getByTestId('preset-tag-tag_global_hi').textContent).toContain('命中 14 次')

      fireEvent.click(screen.getByTestId('tag-scope-dpt_sales'))
      await waitFor(() => {
        expect(screen.getByTestId('preset-tag-tag_sales_vip')).toBeTruthy()
      })
      expect(screen.queryByTestId('preset-tag-tag_global_hi')).toBeNull()

      fireEvent.click(screen.getByTestId('tag-scope-global'))
      await waitFor(() => {
        expect(screen.getByTestId('preset-tag-tag_global_hi')).toBeTruthy()
      })
      assertFiveDimensionalHygiene(container)
    } finally {
      restore()
    }
  })

  it('DeptsPage creates a tag with exclusive, auto opt-out, and IM escalation toggles', async () => {
    const createdPayloads: Array<Record<string, unknown>> = []
    let tagList: TagDefItem[] = []

    const restore = installBridge((method, path, body) => {
      if (method === 'GET' && path === '/api/v1/depts') {
        return {
          status: 200,
          body: JSON.stringify({
            depts: [{ id: 'dpt_sales', name: '政企销售部', max_concurrent: 3, inbound_reserve: 1 }],
          }),
        }
      }
      if (method === 'GET' && path.startsWith('/api/v1/tags')) {
        return { status: 200, body: JSON.stringify({ tags: tagList }) }
      }
      if (method === 'POST' && path === '/api/v1/tags') {
        const parsed = JSON.parse(body || '{}') as Record<string, unknown>
        createdPayloads.push(parsed)
        const created: TagDefItem = {
          id: 'tag_created_1',
          dept_id: String(parsed.dept_id ?? ''),
          code: 'no_disturb_strict',
          name: String(parsed.name ?? ''),
          group_code: String(parsed.group_code ?? ''),
          exclusive: Boolean(parsed.exclusive),
          kind: 'preset',
          color: 'lime',
          criteria: String(parsed.criteria ?? ''),
          auto_opt_out: Boolean(parsed.auto_opt_out),
          escalate_im: Boolean(parsed.escalate_im),
          hit_count: 0,
          enabled: true,
        }
        tagList = [created]
        return { status: 201, body: JSON.stringify({ tag: created }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<DeptsPage />)
      await waitFor(() => {
        expect(screen.getByTestId('section-tags-dict')).toBeTruthy()
      })

      fireEvent.change(screen.getByLabelText('标签名称'), { target: { value: '严格拒访投诉' } })
      fireEvent.change(screen.getByLabelText('互斥组名称'), { target: { value: '合规触达' } })
      fireEvent.change(screen.getByLabelText('判定口径'), {
        target: { value: '客户明确要求永久停止致电并提及投诉' },
      })

      const section = screen.getByTestId('section-tags-dict')
      const optOutSwitch = within(section).getByRole('switch', { name: '命中自动免打扰' })
      const escalateSwitch = within(section).getByRole('switch', { name: '命中推送负责人消息' })
      fireEvent.click(optOutSwitch)
      fireEvent.click(escalateSwitch)

      fireEvent.click(within(section).getByRole('button', { name: '创建客户标签' }))

      await waitFor(() => {
        expect(createdPayloads.length).toBe(1)
      })
      expect(createdPayloads[0]).toMatchObject({
        dept_id: '',
        name: '严格拒访投诉',
        group_code: '合规触达',
        exclusive: true,
        auto_opt_out: true,
        escalate_im: true,
        criteria: '客户明确要求永久停止致电并提及投诉',
      })
      await waitFor(() => {
        expect(screen.getByTestId('preset-tag-tag_created_1')).toBeTruthy()
      })
    } finally {
      restore()
    }
  })

  it('DeptsPage promotes and merges candidate tags cleanly', async () => {
    const promoteCalls: Array<{ path: string; body: Record<string, unknown> }> = []
    const mergeCalls: Array<{ path: string; body: Record<string, unknown> }> = []

    let tags: TagDefItem[] = [
      {
        id: 'tag_preset_1',
        dept_id: '',
        code: 'high_intent',
        name: '高意向',
        group_code: 'intent',
        exclusive: true,
        kind: 'preset',
        color: 'lime',
        criteria: '客户要求报价签约',
        auto_opt_out: false,
        escalate_im: false,
        hit_count: 9,
        enabled: true,
      },
      {
        id: 'tag_cand_promote',
        dept_id: '',
        code: 'cross_region',
        name: '异地转入',
        group_code: '',
        exclusive: false,
        kind: 'candidate',
        color: 'lime',
        criteria: '外地转来办理',
        auto_opt_out: false,
        escalate_im: false,
        hit_count: 7,
        enabled: true,
      },
      {
        id: 'tag_cand_merge',
        dept_id: '',
        code: 'want_quote',
        name: '急需报价',
        group_code: '',
        exclusive: false,
        kind: 'candidate',
        color: 'lime',
        criteria: '催促今日发报价单',
        auto_opt_out: false,
        escalate_im: false,
        hit_count: 5,
        enabled: true,
      },
    ]

    const restore = installBridge((method, path, body) => {
      if (method === 'GET' && path === '/api/v1/depts') {
        return { status: 200, body: JSON.stringify({ depts: [] }) }
      }
      if (method === 'GET' && path.startsWith('/api/v1/tags')) {
        return { status: 200, body: JSON.stringify({ tags }) }
      }
      if (method === 'POST' && path === '/api/v1/tags/tag_cand_promote/promote') {
        promoteCalls.push({ path, body: JSON.parse(body || '{}') as Record<string, unknown> })
        tags = tags.map((t) => (t.id === 'tag_cand_promote' ? { ...t, kind: 'preset' } : t))
        return { status: 200, body: JSON.stringify({ tag: tags.find((t) => t.id === 'tag_cand_promote') }) }
      }
      if (method === 'POST' && path === '/api/v1/tags/tag_cand_merge/merge') {
        mergeCalls.push({ path, body: JSON.parse(body || '{}') as Record<string, unknown> })
        tags = tags.filter((t) => t.id !== 'tag_cand_merge')
        return { status: 200, body: JSON.stringify({ merged: true, updated_entries: 4 }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { container } = renderWithProviders(<DeptsPage />)
      await waitFor(() => {
        expect(screen.getByTestId('candidate-tag-tag_cand_promote')).toBeTruthy()
        expect(screen.getByTestId('candidate-tag-tag_cand_merge')).toBeTruthy()
      })

      const promoteCard = screen.getByTestId('candidate-tag-tag_cand_promote')
      fireEvent.click(within(promoteCard).getByRole('button', { name: '转正入库' }))
      await waitFor(() => {
        expect(promoteCalls.length).toBe(1)
        expect(screen.getByTestId('preset-tag-tag_cand_promote')).toBeTruthy()
      })

      const mergeCard = screen.getByTestId('candidate-tag-tag_cand_merge')
      fireEvent.change(within(mergeCard).getByLabelText('合并目标正式标签 急需报价'), {
        target: { value: 'tag_preset_1' },
      })
      fireEvent.click(within(mergeCard).getByRole('button', { name: '合并至已有标签' }))
      await waitFor(() => {
        expect(mergeCalls.length).toBe(1)
        expect(mergeCalls[0].body).toEqual({ target_tag_id: 'tag_preset_1' })
        expect(screen.queryByTestId('candidate-tag-tag_cand_merge')).toBeNull()
      })

      assertFiveDimensionalHygiene(container)
    } finally {
      restore()
    }
  })

  it('CustomerTagsDrawer manages lock/unlock, manual add/remove, and disables removal when locked', async () => {
    const mutations: Array<Record<string, unknown>> = []
    let currentTags = ['高意向', '政企大单']
    let lockedTags = ['高意向']

    const restore = installBridge((method, path, body) => {
      if (method === 'GET' && path === '/api/v1/entries/ent_100/tags') {
        return {
          status: 200,
          body: JSON.stringify({
            entry_id: 'ent_100',
            entry_name: '林女士',
            phone: '13800138000',
            tags: currentTags,
            locked_tags: lockedTags,
            opt_out: false,
            events: [],
          }),
        }
      }
      if (method === 'POST' && path === '/api/v1/entries/ent_100/tags') {
        const parsed = JSON.parse(body || '{}') as {
          add_tags?: string[]
          remove_tags?: string[]
          lock_tags?: string[]
          unlock_tags?: string[]
        }
        mutations.push(parsed)
        if (parsed.add_tags) {
          currentTags = Array.from(new Set([...currentTags, ...parsed.add_tags]))
        }
        if (parsed.remove_tags) {
          currentTags = currentTags.filter((t) => !parsed.remove_tags!.includes(t))
        }
        if (parsed.lock_tags) {
          lockedTags = Array.from(new Set([...lockedTags, ...parsed.lock_tags]))
        }
        if (parsed.unlock_tags) {
          lockedTags = lockedTags.filter((t) => !parsed.unlock_tags!.includes(t))
        }
        return {
          status: 200,
          body: JSON.stringify({
            entry_id: 'ent_100',
            entry_name: '林女士',
            phone: '13800138000',
            tags: currentTags,
            locked_tags: lockedTags,
            opt_out: false,
            events: [],
          }),
        }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(
        <CustomerTagsDrawer
          entryId="ent_100"
          customerName="林女士"
          phone="13800138000"
          onClose={() => {}}
        />,
      )

      await waitFor(() => {
        expect(screen.getByTestId('drawer-current-tag-高意向')).toBeTruthy()
        expect(screen.getByTestId('drawer-current-tag-政企大单')).toBeTruthy()
      })

      const lockedRemoveBtn = screen.getByLabelText('移除标签 高意向') as HTMLButtonElement
      expect(lockedRemoveBtn.disabled).toBe(true)

      fireEvent.click(screen.getByLabelText('解锁标签 高意向'))
      await waitFor(() => {
        expect(mutations[0]).toMatchObject({ unlock_tags: ['高意向'] })
      })

      fireEvent.click(screen.getByLabelText('锁定保护标签 政企大单'))
      await waitFor(() => {
        expect(mutations[1]).toMatchObject({ lock_tags: ['政企大单'] })
      })

      fireEvent.change(screen.getByLabelText('新增客户标签'), { target: { value: '下周签约' } })
      fireEvent.click(screen.getByRole('button', { name: '添加标签' }))
      await waitFor(() => {
        expect(mutations[2]).toMatchObject({ add_tags: ['下周签约'] })
        expect(screen.getByTestId('drawer-current-tag-下周签约')).toBeTruthy()
      })

      fireEvent.click(screen.getByLabelText('移除标签 高意向'))
      await waitFor(() => {
        expect(mutations[3]).toMatchObject({ remove_tags: ['高意向'] })
        expect(screen.queryByTestId('drawer-current-tag-高意向')).toBeNull()
      })
    } finally {
      restore()
    }
  })

  it('CustomerTagsDrawer renders reverse-chronological timeline with 5 Chinese actor labels, right-channel quote, and jump callback', async () => {
    const events: TagEventItem[] = [
      {
        id: 'tev_1',
        entry_id: 'ent_200',
        actor_kind: 'rule_signal',
        added_tags: ['未接通'],
        replaced_tags: [],
        removed_tags: [],
        after_tags: ['未接通'],
        created_at: '2026-12-17T08:00:00Z',
      },
      {
        id: 'tev_2',
        entry_id: 'ent_200',
        call_id: 'call_200_hi',
        actor_kind: 'postcall_auto',
        added_tags: [],
        replaced_tags: [{ old: '考虑中', new: '高意向', group_code: 'intent' }],
        removed_tags: [],
        after_tags: ['高意向'],
        utterance_seq: 6,
        quote: '请今天下午把正式合同发过来，我们下周直接签。',
        created_at: '2026-12-17T10:00:00Z',
      },
      {
        id: 'tev_3',
        entry_id: 'ent_200',
        actor_kind: 'dsbot_im',
        actor_name: '值班主管',
        added_tags: ['政企大单'],
        replaced_tags: [],
        removed_tags: [],
        after_tags: ['高意向', '政企大单'],
        created_at: '2026-12-17T11:00:00Z',
      },
      {
        id: 'tev_4',
        entry_id: 'ent_200',
        actor_kind: 'manual',
        added_tags: ['优先回访'],
        replaced_tags: [],
        removed_tags: [],
        after_tags: ['高意向', '政企大单', '优先回访'],
        created_at: '2026-12-17T12:00:00Z',
      },
      {
        id: 'tev_5',
        entry_id: 'ent_200',
        actor_kind: 'tag_merge',
        added_tags: ['高意向'],
        replaced_tags: [],
        removed_tags: ['急需报价'],
        after_tags: ['高意向', '政企大单', '优先回访'],
        created_at: '2026-12-17T13:00:00Z',
      },
    ]

    const onJumpCall = vi.fn()
    const restore = installBridge((method, path) => {
      if (method === 'GET' && path === '/api/v1/entries/ent_200/tags') {
        return {
          status: 200,
          body: JSON.stringify({
            entry_id: 'ent_200',
            entry_name: '陈总',
            phone: '13900139000',
            tags: ['高意向', '政企大单', '优先回访'],
            locked_tags: [],
            opt_out: false,
            events,
          }),
        }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { container } = renderWithProviders(
        <CustomerTagsDrawer
          entryId="ent_200"
          customerName="陈总"
          phone="13900139000"
          onClose={() => {}}
          onJumpCall={onJumpCall}
        />,
      )

      await waitFor(() => {
        expect(screen.getByTestId('customer-tags-timeline')).toBeTruthy()
      })

      const timeline = screen.getByTestId('customer-tags-timeline')
      const items = within(timeline).getAllByRole('listitem')
      expect(items.map((el) => el.getAttribute('data-testid'))).toEqual([
        'tag-event-tev_5',
        'tag-event-tev_4',
        'tag-event-tev_3',
        'tag-event-tev_2',
        'tag-event-tev_1',
      ])

      const timelineText = timeline.textContent ?? ''
      expect(timelineText).toContain('通话自动识别')
      expect(timelineText).toContain('未接通规则')
      expect(timelineText).toContain('协同批示')
      expect(timelineText).toContain('人工调整')
      expect(timelineText).toContain('标签合并')
      expect(timelineText).toContain('客户原话 · 第 6 句')
      expect(timelineText).toContain('请今天下午把正式合同发过来，我们下周直接签。')
      expect(timelineText).toContain('替换：考虑中')

      fireEvent.click(within(timeline).getByRole('button', { name: '跳听原声与通话记录' }))
      expect(onJumpCall).toHaveBeenCalledWith('call_200_hi', 6)

      assertFiveDimensionalHygiene(container)
    } finally {
      restore()
    }
  })

  it('CallsPage outbound batch builder supports tags mode with live non-opted-out preview and clean POST /api/v1/batches', async () => {
    const previewRequests: string[] = []
    const batchPayloads: Array<Record<string, unknown>> = []

    const restore = installBridge((method, path, body) => {
      if (method === 'GET' && path === '/api/v1/calls') {
        return { status: 200, body: JSON.stringify({ calls: [] }) }
      }
      if (method === 'GET' && path === '/api/v1/batches') {
        return { status: 200, body: JSON.stringify({ batches: [] }) }
      }
      if (method === 'GET' && path === '/api/v1/stats') {
        return { status: 200, body: JSON.stringify({ total_calls: 0 }) }
      }
      if (method === 'GET' && path === '/api/v1/routes') {
        return {
          status: 200,
          body: JSON.stringify({
            routes: [{ id: 'rt_outbound_1', name: '销售外呼线', did_or_prefix: '0108888', active: true }],
          }),
        }
      }
      if (method === 'GET' && path === '/api/v1/briefs') {
        return { status: 200, body: JSON.stringify({ briefs: [] }) }
      }
      if (method === 'GET' && path === '/api/v1/records') {
        return { status: 200, body: JSON.stringify({ records: [] }) }
      }
      if (method === 'GET' && path === '/api/v1/live/calls') {
        return { status: 200, body: JSON.stringify({ calls: [] }) }
      }
      if (method === 'GET' && path === '/api/v1/live/queues') {
        return { status: 200, body: JSON.stringify({ queues: [] }) }
      }
      if (method === 'GET' && path.startsWith('/api/v1/tags')) {
        return {
          status: 200,
          body: JSON.stringify({
            tags: [
              { id: 'tag_1', dept_id: '', code: 'hi', name: '高意向', kind: 'preset', hit_count: 10, enabled: true },
              {
                id: 'tag_2',
                dept_id: '',
                code: 'optout',
                name: '要求免打扰',
                kind: 'preset',
                auto_opt_out: true,
                hit_count: 3,
                enabled: true,
              },
            ],
          }),
        }
      }
      if (method === 'GET' && path.startsWith('/api/v1/entries')) {
        if (path.includes('include_tags=')) {
          previewRequests.push(path)
          return {
            status: 200,
            body: JSON.stringify({
              total: 2,
              items: [
                { id: 'ent_1', name: '周先生', phone: '13800000001', tags: ['高意向'], opt_out: false },
                { id: 'ent_2', name: '吴女士', phone: '13800000002', tags: ['高意向'], opt_out: false },
              ],
            }),
          }
        }
        return { status: 200, body: JSON.stringify({ entries: [] }) }
      }
      if (method === 'POST' && path === '/api/v1/batches') {
        batchPayloads.push(JSON.parse(body || '{}') as Record<string, unknown>)
        return { status: 201, body: JSON.stringify({ id: 'bat_tags_1', total_count: 2, skipped_opt_out: 1 }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<CallsPage />)

      await waitFor(() => {
        expect(screen.getByLabelText('目标名单来源')).toBeTruthy()
      })

      fireEvent.change(screen.getByLabelText('外呼批次名称'), { target: { value: '高意向回访批次' } })
      fireEvent.change(screen.getByLabelText('绑定激活路由'), { target: { value: 'rt_outbound_1' } })
      fireEvent.change(screen.getByLabelText('目标名单来源'), { target: { value: 'tags' } })

      await waitFor(() => {
        expect(screen.getByTestId('batch-tags-builder')).toBeTruthy()
      })

      const includeGroup = screen.getByRole('group', { name: '包含标签' })
      const excludeGroup = screen.getByRole('group', { name: '排除标签' })

      fireEvent.click(within(includeGroup).getByRole('button', { name: '高意向' }))
      fireEvent.click(within(excludeGroup).getByRole('button', { name: '要求免打扰' }))

      await waitFor(() => {
        expect(screen.getByTestId('batch-tag-preview-count').textContent).toContain('预计命中可外呼客户 2 人')
      })
      expect(
        previewRequests.some(
          (req) =>
            req.includes('include_tags=') && req.includes('exclude_tags=') && req.includes('opt_out=false'),
        ),
      ).toBe(true)

      fireEvent.click(screen.getByRole('button', { name: '新建外呼批次' }))

      await waitFor(() => {
        expect(batchPayloads.length).toBe(1)
      })
      expect(batchPayloads[0]).toMatchObject({
        name: '高意向回访批次',
        route_id: 'rt_outbound_1',
        source: 'tags',
        include_tags: ['高意向'],
        exclude_tags: ['要求免打扰'],
      })
      expect(batchPayloads[0]).not.toHaveProperty('targets')
      expect(batchPayloads[0]).not.toHaveProperty('entry_tag')
      expect(batchPayloads[0]).not.toHaveProperty('brief_ids')
    } finally {
      restore()
    }
  })

  it('Wave 16 tag surfaces enforce 5D De-AI copy hygiene and create zero new WebGL2 contexts', async () => {
    const gl = spyWebGL2Creation()
    const restore = installBridge((method, path) => {
      if (method === 'GET' && path === '/api/v1/calls') return { status: 200, body: '{"calls":[]}' }
      if (method === 'GET' && path === '/api/v1/batches') return { status: 200, body: '{"batches":[]}' }
      if (method === 'GET' && path === '/api/v1/stats') return { status: 200, body: '{"total_calls":0}' }
      if (method === 'GET' && path === '/api/v1/routes') return { status: 200, body: '{"routes":[]}' }
      if (method === 'GET' && path === '/api/v1/briefs') return { status: 200, body: '{"briefs":[]}' }
      if (method === 'GET' && path === '/api/v1/records') return { status: 200, body: '{"records":[]}' }
      if (method === 'GET' && path === '/api/v1/live/calls') return { status: 200, body: '{"calls":[]}' }
      if (method === 'GET' && path === '/api/v1/live/queues') return { status: 200, body: '{"queues":[]}' }
      if (method === 'GET' && path === '/api/v1/depts') return { status: 200, body: '{"depts":[]}' }
      if (method === 'GET' && path.startsWith('/api/v1/tags')) {
        return {
          status: 200,
          body: JSON.stringify({
            tags: [
              {
                id: 'tag_c1',
                dept_id: '',
                code: 'cand_1',
                name: '预算充足',
                group_code: 'intent',
                exclusive: true,
                kind: 'candidate',
                auto_opt_out: false,
                escalate_im: true,
                hit_count: 3,
                enabled: true,
              },
            ],
          }),
        }
      }
      if (method === 'GET' && path.startsWith('/api/v1/entries')) {
        return { status: 200, body: JSON.stringify({ entries: [] }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const { container } = renderWithProviders(<CallsPage />)
      await waitFor(() => {
        expect(screen.getByLabelText('目标名单来源')).toBeTruthy()
      })
      const baselineGL = gl.count
      fireEvent.change(screen.getByLabelText('目标名单来源'), { target: { value: 'tags' } })
      await waitFor(() => {
        expect(screen.getByTestId('batch-tags-builder')).toBeTruthy()
      })
      assertFiveDimensionalHygiene(container)
      expect(gl.count).toBe(baselineGL)
    } finally {
      restore()
      gl.restore()
    }
  })
})
