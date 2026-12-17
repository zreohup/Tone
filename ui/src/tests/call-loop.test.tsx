import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, describe, expect, it } from 'vitest'
import { GlassEnvProvider } from '../components/controls-gate'
import { AppStoreProvider } from '../lib/store'
import { CallsPage } from '../pages/admin/calls'
import { RoutesPage } from '../pages/admin/routes'

type BridgeReply = { status: number; body: string }
type BridgeHandler = (method: string, path: string, body: string) => BridgeReply

function installBridge(handler: BridgeHandler): () => void {
  const g = globalThis as unknown as {
    window?: Window & { go?: Record<string, unknown> }
  }
  const prevGo = g.window?.go
  const bridge = {
    Discover: async () => ({}),
    SignIn: async () => ({ authenticated: false }),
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

function renderWithProviders(node: ReactNode) {
  return render(
    <GlassEnvProvider initialLite={true}>
      <AppStoreProvider>{node}</AppStoreProvider>
    </GlassEnvProvider>,
  )
}

const SAMPLE_OUTBOUND_ROUTE = {
  id: 'rte_out_1',
  code: 'rte_outbound_main',
  name: '外呼回访主线',
  direction: 'outbound',
  did: '02166668888',
  didOrPrefix: '02166668888',
  trunk_id: 'trk_1',
  max_retries: 4,
  retry_delay_sec: 2700,
}

const SAMPLE_TRUNKS = [
  {
    id: 'trk_1',
    name: '华东主干中继',
    mode: 'pbx_onprem',
    host: '10.10.0.18',
    port: 5060,
    status: 'online',
    probe_status: 'ok',
    probe_rtt_ms: 14,
    cpsLimit: 12,
  },
]

const SAMPLE_BRIEFS = [
  {
    id: 'brf_1',
    call_id: 'call_1',
    customer_name: '陈女士',
    phone: '13900001111',
    status: 'open',
    title: '报价二次确认',
  },
  {
    id: 'brf_2',
    call_id: 'call_2',
    customer_name: '周先生',
    phone: '13900002222',
    status: 'scheduled',
    title: '方案复核回访',
  },
  {
    id: 'brf_3',
    call_id: 'call_3',
    customer_name: '林女士',
    phone: '13900003333',
    status: 'resolved',
    title: '已办结记录',
  },
  {
    id: 'brf_4',
    call_id: 'call_4',
    customer_name: '赵先生',
    phone: '13900004444',
    status: 'in_progress',
    title: '续约提醒',
  },
]

const BANNED_RAW_IDENTIFIERS = [
  'max_retries',
  'retry_delay_sec',
  'entry_tag',
  'brief_ids',
  'call_queue',
  'auto_callback',
  'unanswered',
]

function assertNoPlaceholderAttributes(container: HTMLElement) {
  const fields = container.querySelectorAll('input, textarea')
  expect(fields.length).toBeGreaterThan(0)
  for (const el of fields) {
    expect(el.hasAttribute('placeholder')).toBe(false)
  }
}

function assertNoRawProtocolIdentifiers(container: HTMLElement) {
  const text = container.textContent ?? ''
  for (const token of BANNED_RAW_IDENTIFIERS) {
    expect(text).not.toContain(token)
  }
}

afterEach(() => {
  cleanup()
})

describe('Wave 13.1 call-loop UI contracts', () => {
  it('CallsPage submits manual batch with targets only (no entry_tag, no brief_ids)', async () => {
    let capturedBody = ''
    const restore = installBridge((method, path, body) => {
      if (method === 'GET' && path === '/api/v1/routes') {
        return { status: 200, body: JSON.stringify({ routes: [SAMPLE_OUTBOUND_ROUTE] }) }
      }
      if (method === 'GET' && path === '/api/v1/briefs') {
        return { status: 200, body: JSON.stringify({ briefs: SAMPLE_BRIEFS }) }
      }
      if (method === 'POST' && path === '/api/v1/batches') {
        capturedBody = body
        return { status: 200, body: JSON.stringify({ batch_id: 'bat_manual_1', total_count: 3, queued_count: 3 }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<CallsPage />)

      await waitFor(() => {
        expect((screen.getByLabelText('绑定激活路由') as HTMLSelectElement).value).toBe('rte_out_1')
      })

      fireEvent.change(screen.getByLabelText('外呼批次名称'), { target: { value: '手动粘贴批次' } })
      fireEvent.change(screen.getByLabelText('目标名单来源'), { target: { value: 'manual' } })
      fireEvent.change(screen.getByLabelText('粘贴号码列表'), {
        target: { value: '13800138001\n13800138002, 13800138003' },
      })
      fireEvent.change(screen.getByLabelText('回访事由与背景说明'), { target: { value: '季度回访确认' } })

      fireEvent.click(screen.getByRole('button', { name: '新建外呼批次' }))

      await waitFor(() => {
        expect(capturedBody).not.toBe('')
      })
      const payload = JSON.parse(capturedBody) as Record<string, unknown>
      expect(payload.name).toBe('手动粘贴批次')
      expect(payload.route_id).toBe('rte_out_1')
      expect(payload.source).toBe('manual')
      expect(payload.targets).toEqual(['13800138001', '13800138002', '13800138003'])
      expect(payload.callback_reason).toBe('季度回访确认')
      expect(payload.entry_tag).toBeUndefined()
      expect(payload.brief_ids).toBeUndefined()
    } finally {
      restore()
    }
  })

  it('CallsPage submits entries batch with entry_tag and never leaks tag into targets', async () => {
    let capturedBody = ''
    const restore = installBridge((method, path, body) => {
      if (method === 'GET' && path === '/api/v1/routes') {
        return { status: 200, body: JSON.stringify({ routes: [SAMPLE_OUTBOUND_ROUTE] }) }
      }
      if (method === 'POST' && path === '/api/v1/batches') {
        capturedBody = body
        return { status: 200, body: JSON.stringify({ batch_id: 'bat_entries_1', total_count: 5, queued_count: 5 }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<CallsPage />)

      await waitFor(() => {
        expect((screen.getByLabelText('绑定激活路由') as HTMLSelectElement).value).toBe('rte_out_1')
      })

      fireEvent.change(screen.getByLabelText('外呼批次名称'), { target: { value: '档案标签批次' } })
      fireEvent.change(screen.getByLabelText('目标名单来源'), { target: { value: 'entries' } })
      fireEvent.change(screen.getByLabelText('客户档案标签或关键词'), { target: { value: 'vip复购' } })

      fireEvent.click(screen.getByRole('button', { name: '新建外呼批次' }))

      await waitFor(() => {
        expect(capturedBody).not.toBe('')
      })
      const payload = JSON.parse(capturedBody) as Record<string, unknown>
      expect(payload.name).toBe('档案标签批次')
      expect(payload.route_id).toBe('rte_out_1')
      expect(payload.source).toBe('entries')
      expect(payload.entry_tag).toBe('vip复购')
      expect(payload.targets).toBeUndefined()
      expect(payload.brief_ids).toBeUndefined()
    } finally {
      restore()
    }
  })

  it('CallsPage renders pending briefs queue and submits exact ticked brief_ids without targets', async () => {
    let capturedBody = ''
    const restore = installBridge((method, path, body) => {
      if (method === 'GET' && path === '/api/v1/routes') {
        return { status: 200, body: JSON.stringify({ routes: [SAMPLE_OUTBOUND_ROUTE] }) }
      }
      if (method === 'GET' && path === '/api/v1/briefs') {
        return { status: 200, body: JSON.stringify({ briefs: SAMPLE_BRIEFS }) }
      }
      if (method === 'POST' && path === '/api/v1/batches') {
        capturedBody = body
        return { status: 200, body: JSON.stringify({ batch_id: 'bat_briefs_1', total_count: 2, queued_count: 2 }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<CallsPage />)

      await waitFor(() => {
        expect((screen.getByLabelText('绑定激活路由') as HTMLSelectElement).value).toBe('rte_out_1')
      })

      fireEvent.change(screen.getByLabelText('外呼批次名称'), { target: { value: '待回访简报批次' } })
      fireEvent.change(screen.getByLabelText('目标名单来源'), { target: { value: 'briefs' } })

      const cbChen = await screen.findByLabelText('选择回访简报 陈女士')
      const cbZhou = await screen.findByLabelText('选择回访简报 周先生')
      const cbZhao = await screen.findByLabelText('选择回访简报 赵先生')
      expect(cbChen).toBeTruthy()
      expect(cbZhou).toBeTruthy()
      expect(cbZhao).toBeTruthy()
      expect(screen.queryByLabelText('选择回访简报 林女士')).toBeNull()

      fireEvent.click(cbChen)
      fireEvent.click(cbZhao)
      fireEvent.click(screen.getByRole('button', { name: '新建外呼批次' }))

      await waitFor(() => {
        expect(capturedBody).not.toBe('')
      })
      const payload = JSON.parse(capturedBody) as Record<string, unknown>
      expect(payload.name).toBe('待回访简报批次')
      expect(payload.route_id).toBe('rte_out_1')
      expect(payload.source).toBe('briefs')
      expect(payload.brief_ids).toEqual(['brf_1', 'brf_4'])
      expect(payload.targets).toBeUndefined()
      expect(payload.entry_tag).toBeUndefined()
    } finally {
      restore()
    }
  })

  it('RoutesPage persists outbound retry policy (max_retries & retry_delay_sec) and hydrates existing routes', async () => {
    const submittedPayloads: Array<Record<string, unknown>> = []
    const restore = installBridge((method, path, body) => {
      if (method === 'GET' && path === '/api/v1/trunks') {
        return { status: 200, body: JSON.stringify({ trunks: SAMPLE_TRUNKS, sip_mode: 'tenant_self' }) }
      }
      if (method === 'GET' && path === '/api/v1/routes') {
        return { status: 200, body: JSON.stringify({ routes: [SAMPLE_OUTBOUND_ROUTE] }) }
      }
      if (method === 'POST' && path === '/api/v1/routes') {
        submittedPayloads.push(JSON.parse(body) as Record<string, unknown>)
        return { status: 200, body: JSON.stringify({ id: 'rte_saved_1' }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<RoutesPage />)

      await waitFor(() => {
        expect((screen.getByLabelText('绑定语音中继线路') as HTMLSelectElement).value).toBe('trk_1')
      })

      // Existing outbound route card displays retry policy summary
      expect(await screen.findByText(/未接自动重拨 4 次 · 间隔 45 分钟/)).toBeTruthy()

      // Inbound direction by default hides outbound retry inputs
      expect(screen.queryByLabelText('未接通自动重拨次数')).toBeNull()
      expect(screen.queryByLabelText('重拨间隔（分钟）')).toBeNull()

      // Switch to outbound direction
      const dirTrigger = await screen.findByRole('combobox', { name: '路由方向' })
      fireEvent.click(dirTrigger)
      fireEvent.click(await screen.findByText('外呼业务路由'))

      const retriesInput = (await screen.findByLabelText('未接通自动重拨次数')) as HTMLInputElement
      const delayMinInput = (await screen.findByLabelText('重拨间隔（分钟）')) as HTMLInputElement

      fireEvent.change(screen.getByLabelText('主叫或呼入号码'), { target: { value: '01099990000' } })
      fireEvent.change(retriesInput, { target: { value: '3' } })
      fireEvent.change(delayMinInput, { target: { value: '30' } })

      fireEvent.click(screen.getByRole('button', { name: '激活上线' }))

      await waitFor(() => {
        expect(submittedPayloads.length).toBe(1)
      })
      expect(submittedPayloads[0]).toMatchObject({
        direction: 'outbound',
        did: '01099990000',
        trunk_id: 'trk_1',
        max_retries: 3,
        retry_delay_sec: 1800,
      })

      // Clicking existing outbound route card hydrates retry policy inputs accurately
      fireEvent.click(screen.getByText('外呼回访主线'))

      await waitFor(() => {
        expect((screen.getByLabelText('未接通自动重拨次数') as HTMLInputElement).value).toBe('4')
        expect((screen.getByLabelText('重拨间隔（分钟）') as HTMLInputElement).value).toBe('45')
      })
    } finally {
      restore()
    }
  })

  it('5D De-AI copy hygiene: CallsPage and RoutesPage expose zero raw identifiers and zero placeholder attributes', async () => {
    const restore = installBridge((method, path) => {
      if (method === 'GET' && path === '/api/v1/trunks') {
        return { status: 200, body: JSON.stringify({ trunks: SAMPLE_TRUNKS, sip_mode: 'tenant_self' }) }
      }
      if (method === 'GET' && path === '/api/v1/routes') {
        return { status: 200, body: JSON.stringify({ routes: [SAMPLE_OUTBOUND_ROUTE] }) }
      }
      if (method === 'GET' && path === '/api/v1/briefs') {
        return { status: 200, body: JSON.stringify({ briefs: SAMPLE_BRIEFS }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      const callsView = renderWithProviders(<CallsPage />)
      await waitFor(() => {
        expect((screen.getByLabelText('绑定激活路由') as HTMLSelectElement).value).toBe('rte_out_1')
      })

      for (const src of ['manual', 'entries', 'briefs'] as const) {
        fireEvent.change(screen.getByLabelText('目标名单来源'), { target: { value: src } })
        assertNoRawProtocolIdentifiers(callsView.container)
        assertNoPlaceholderAttributes(callsView.container)
      }
      callsView.unmount()

      const routesView = renderWithProviders(<RoutesPage />)
      await waitFor(() => {
        expect((screen.getByLabelText('绑定语音中继线路') as HTMLSelectElement).value).toBe('trk_1')
      })

      const dirTrigger = await screen.findByRole('combobox', { name: '路由方向' })
      fireEvent.click(dirTrigger)
      fireEvent.click(await screen.findByText('外呼业务路由'))
      await screen.findByLabelText('未接通自动重拨次数')

      assertNoRawProtocolIdentifiers(routesView.container)
      assertNoPlaceholderAttributes(routesView.container)
    } finally {
      restore()
    }
  })
})
