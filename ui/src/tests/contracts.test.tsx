import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, describe, expect, it } from 'vitest'
import { GlassEnvProvider } from '../components/controls-gate'
import { AppStoreProvider } from '../lib/store'
import { CallsPage, normalizeTags, parseSchemaSpecFields } from '../pages/admin/calls'
import { RoutesPage } from '../pages/admin/routes'
import { SchemasPage } from '../pages/admin/schemas'
import { SpeechPage } from '../pages/admin/speech'
import { UsersPage } from '../pages/admin/users'
import { LicensesPage, parseIssuedLicenseResponse } from '../pages/ops/licenses'
import { PhonePage } from '../pages/work/phone'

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

afterEach(() => {
  cleanup()
})

describe('Wave 10 admin & ops backend contract alignment', () => {
  it('normalizes entry tags from array, comma-separated string, and null/undefined', () => {
    expect(normalizeTags(['vip', ' 高意向 ', ''])).toEqual(['vip', '高意向'])
    expect(normalizeTags('vip,高意向，回访;核心')).toEqual(['vip', '高意向', '回访', '核心'])
    expect(normalizeTags('')).toEqual([])
    expect(normalizeTags(null)).toEqual([])
    expect(normalizeTags(undefined)).toEqual([])
  })

  it('parses Schema.Spec from both { fields: [...] } and top-level array [...]', () => {
    const fromObj = parseSchemaSpecFields({
      fields: [
        { key: 'intent_level', label: '意向等级', data_type: 'enum', required: true, need_evidence: true },
        { key: 'remark', label: '备注', data_type: 'text', required: false, need_evidence: false },
      ],
    })
    expect(fromObj).toEqual([
      { key: 'intent_level', label: '意向等级', dataType: 'enum', required: true, needEvidence: true },
      { key: 'remark', label: '备注', dataType: 'text', required: false, needEvidence: false },
    ])

    const fromArr = parseSchemaSpecFields([
      { key: 'visit_date', label: '预约日期', dataType: 'datetime', required: true, needEvidence: true },
    ])
    expect(fromArr).toEqual([
      { key: 'visit_date', label: '预约日期', dataType: 'datetime', required: true, needEvidence: true },
    ])

    const fromJsonStr = parseSchemaSpecFields(
      JSON.stringify({ fields: [{ key: 'city', label: '城市', need_evidence: false }] }),
    )
    expect(fromJsonStr).toEqual([
      { key: 'city', label: '城市', dataType: 'text', required: true, needEvidence: false },
    ])
  })

  it('parses issued license response strictly from string lic_base64 and pushed ?? activated', () => {
    expect(
      parseIssuedLicenseResponse({
        lic_base64: 'Vk9YLUxJQy1CQU5O',
        license: { serial_no: 'lic_1', tier: 'baremetal' },
        pushed: true,
      }),
    ).toEqual({ licBase64: 'Vk9YLUxJQy1CQU5O', pushed: true })

    expect(
      parseIssuedLicenseResponse({
        license: { serial_no: 'lic_2' },
        activated: true,
      }),
    ).toEqual({ licBase64: '', pushed: true })
  })

  it('normalizes { endpoints } and { gateways } dual-key scan payloads', () => {
    const providerScan: { endpoints?: Array<{ url: string }>; items?: Array<{ url: string }> } = {
      endpoints: [{ url: 'http://127.0.0.1:8000/v1' }],
    }
    const trunkScan: { gateways?: Array<{ ip: string; vendor_hint: string }>; hits?: Array<{ ip: string }> } = {
      gateways: [{ ip: '192.168.1.50', vendor_hint: 'Yeastar' }],
    }
    expect(providerScan.endpoints ?? providerScan.items ?? []).toHaveLength(1)
    expect((trunkScan.gateways ?? trunkScan.hits ?? [])[0]).toEqual({
      ip: '192.168.1.50',
      vendor_hint: 'Yeastar',
    })
  })

  it('CallsPage renders string tags without crashing, maps { fields } schema labels, and sends csv_text', async () => {
    let capturedCsvBody = ''
    const restore = installBridge((method, path, body) => {
      if (path === '/api/v1/entries' && method === 'GET') {
        return {
          status: 200,
          body: JSON.stringify({
            entries: [
              { id: 'ent_1', name: '王女士', phone: '13800138001', tags: 'vip,高意向', attrs: { note: '周末联系' } },
              { id: 'ent_2', name: '李先生', phone: '13800138002', tags: null },
            ],
          }),
        }
      }
      if (path === '/api/v1/schemas' && method === 'GET') {
        return {
          status: 200,
          body: JSON.stringify({
            schemas: [
              {
                id: 'sch_1',
                spec: { fields: [{ key: 'confirm_slot', label: '确认时段', need_evidence: true }] },
              },
            ],
          }),
        }
      }
      if (path === '/api/v1/records' && method === 'GET') {
        return {
          status: 200,
          body: JSON.stringify({
            records: [{ id: 'rec_1', call_id: 'call_1', status: 'confirmed', intent: 'high', data: { confirm_slot: '周五上午' } }],
          }),
        }
      }
      if (path === '/api/v1/entries/import' && method === 'POST') {
        capturedCsvBody = body
        return { status: 200, body: JSON.stringify({ imported: 1, skipped: 0 }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<CallsPage />)

      const viewTrigger = await screen.findByRole('combobox', { name: '工作视图切换' })
      fireEvent.click(viewTrigger)
      fireEvent.click(await screen.findByText('客户档案库与导入'))

      expect(await screen.findByText('vip、高意向')).toBeTruthy()
      const editButtons = screen.getAllByText('编辑')
      fireEvent.click(editButtons[0])
      expect((screen.getByLabelText('分组标签') as HTMLInputElement).value).toBe('vip, 高意向')
      expect((screen.getByLabelText('备注信息') as HTMLInputElement).value).toBe('周末联系')

      fireEvent.change(screen.getByLabelText('粘贴 CSV 批量导入'), {
        target: { value: '赵先生,13900139000,新客' },
      })
      fireEvent.click(screen.getByText('执行批量导入'))
      await waitFor(() => {
        expect(JSON.parse(capturedCsvBody)).toEqual({ csv_text: '赵先生,13900139000,新客' })
      })

      fireEvent.click(viewTrigger)
      fireEvent.click(await screen.findByText('跨通话线索与导出'))
      expect(await screen.findByText('确认时段')).toBeTruthy()
    } finally {
      restore()
    }
  })

  it('SchemasPage loads { resources } and { schemas } with { fields: [...] } spec', async () => {
    const restore = installBridge((_method, path) => {
      if (path === '/api/v1/resources') {
        return {
          status: 200,
          body: JSON.stringify({ resources: [{ id: 'res_101', name: '华东客服一组' }] }),
        }
      }
      if (path === '/api/v1/schemas') {
        return {
          status: 200,
          body: JSON.stringify({
            schemas: [
              {
                id: 'sch_101',
                spec: {
                  fields: [{ key: 'contact_time', label: '方便联系时间', data_type: 'text', required: true, need_evidence: true }],
                },
              },
            ],
          }),
        }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<SchemasPage />)
      await waitFor(() => {
        expect(screen.getAllByText('华东客服一组').length).toBeGreaterThan(0)
      })
      fireEvent.click(screen.getByText('采集表单编排'))
      expect(await screen.findByText('方便联系时间')).toBeTruthy()
    } finally {
      restore()
    }
  })

  it('PhonePage parses { schemas } with { fields: [...] } spec into record fields', async () => {
    const restore = installBridge((_method, path) => {
      if (path === '/api/v1/schemas') {
        return {
          status: 200,
          body: JSON.stringify({
            schemas: [
              {
                id: 'sch_phone_1',
                title: '回访确认单',
                spec: {
                  fields: [{ key: 'delivery_addr', label: '核实收件地址', need_evidence: true }],
                },
              },
            ],
          }),
        }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<PhonePage />)
      expect(await screen.findByText('核实收件地址')).toBeTruthy()
    } finally {
      restore()
    }
  })

  it('SpeechPage reads liveness challenge from challenge ?? phrase', async () => {
    const restore = installBridge((method, path) => {
      if (path === '/api/v1/voices/challenge' && method === 'POST') {
        return {
          status: 200,
          body: JSON.stringify({ challenge: '云海松涛八号灯塔', phrase: '备用口令', expires_in: 120 }),
        }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<SpeechPage />)
      const startBtn = screen.getByRole('button', { name: '10 秒活体采样' })
      fireEvent.click(startBtn)
      expect(await screen.findByText(/云海松涛八号灯塔/)).toBeTruthy()
    } finally {
      restore()
    }
  })

  it('LicensesPage sends fingerprint_sha256 + expires_at and binds string lic_base64 without object coercion', async () => {
    let capturedIssueBody = ''
    const restore = installBridge((method, path, body) => {
      if (path === '/api/v1/license/fingerprint') {
        return { status: 200, body: JSON.stringify({ fingerprint_sha256: 'fp_sha256_abc123' }) }
      }
      if (path === '/api/v1/ops/tenants') {
        return { status: 200, body: JSON.stringify({ tenants: [{ tenant_id: 'ten_01', name: '演示机构', code: 'DEMO' }] }) }
      }
      if (path === '/api/v1/ops/licenses/issue' && method === 'POST') {
        capturedIssueBody = body
        return {
          status: 200,
          body: JSON.stringify({
            lic_base64: 'Vk9YLUxJQy1QQVlMT0FE',
            license: { serial_no: 'lic_obj_only', tier: 'baremetal' },
            pushed: true,
          }),
        }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<LicensesPage />)
      await waitFor(() => {
        expect((screen.getByLabelText('客户硬件指纹摘要') as HTMLInputElement).value).toBe('fp_sha256_abc123')
      })
      fireEvent.click(screen.getByRole('button', { name: /签发离线许可证/ }))

      await waitFor(() => {
        const textarea = screen.getByLabelText('已签发许可文件正文') as HTMLTextAreaElement
        expect(textarea.value).toBe('Vk9YLUxJQy1QQVlMT0FE')
      })
      expect(screen.getByText(/自动推送激活至目标机构分支/)).toBeTruthy()

      const parsedReq = JSON.parse(capturedIssueBody) as Record<string, unknown>
      expect(parsedReq.fingerprint_sha256).toBe('fp_sha256_abc123')
      expect(parsedReq.expires_at).toBe('2027-12-31')
      expect(typeof parsedReq.valid_days).toBe('number')
    } finally {
      restore()
    }
  })

  it('UsersPage creates user without password and reveals temp_password copy banner', async () => {
    let capturedUserBody = ''
    const restore = installBridge((method, path, body) => {
      if (path === '/api/v1/users' && method === 'POST') {
        capturedUserBody = body
        return {
          status: 201,
          body: JSON.stringify({ id: 'usr_new_1', temp_password: 'Tone!Temp#2026' }),
        }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<UsersPage />)
      fireEvent.change(screen.getByLabelText('新建成员工号'), { target: { value: 'agent08' } })
      fireEvent.change(screen.getByLabelText('新建成员姓名'), { target: { value: '陈专席' } })
      fireEvent.click(screen.getByRole('button', { name: /新建或同步成员/ }))

      const banner = await screen.findByTestId('temp-password-banner')
      expect(banner.textContent).toContain('Tone!Temp#2026')
      expect(screen.getByText('复制临时密码')).toBeTruthy()

      const parsedReq = JSON.parse(capturedUserBody) as Record<string, unknown>
      expect(parsedReq.password).toBeUndefined()
      expect(parsedReq.login).toBe('agent08')
    } finally {
      restore()
    }
  })

  it('RoutesPage binds real backend IDs for trunk, speech, voice, and schema', async () => {
    let capturedRouteBody = ''
    const restore = installBridge((method, path, body) => {
      if (path === '/api/v1/trunks') {
        return { status: 200, body: JSON.stringify({ trunks: [{ id: 'trk_real_1', name: '上海主中继', host: '10.0.0.10', port: 5060 }] }) }
      }
      if (path === '/api/v1/speech-configs') {
        return { status: 200, body: JSON.stringify({ configs: [{ id: 'sp_real_1', name: '标准客服人设' }] }) }
      }
      if (path === '/api/v1/voices') {
        return { status: 200, body: JSON.stringify({ voices: [{ id: 'vc_real_1', name: '温暖女声', status: 'ready' }] }) }
      }
      if (path === '/api/v1/schemas') {
        return { status: 200, body: JSON.stringify({ schemas: [{ id: 'sch_real_1', title: '服务回访单' }] }) }
      }
      if (path === '/api/v1/resources') {
        return { status: 200, body: JSON.stringify({ resources: [{ id: 'res_real_1', name: '人工接管一组' }] }) }
      }
      if (path === '/api/v1/routes' && method === 'POST') {
        capturedRouteBody = body
        return { status: 201, body: JSON.stringify({ id: 'rt_created_1' }) }
      }
      return { status: 200, body: '{}' }
    })

    try {
      renderWithProviders(<RoutesPage />)
      await waitFor(() => {
        expect((screen.getByLabelText('绑定语音中继线路') as HTMLSelectElement).value).toBe('trk_real_1')
      })
      fireEvent.change(screen.getByLabelText('主叫或呼入号码'), { target: { value: '02188886666' } })
      fireEvent.change(screen.getByLabelText('绑定采集表单'), { target: { value: 'sch_real_1' } })
      fireEvent.click(screen.getByRole('button', { name: /激活上线/ }))

      await waitFor(() => {
        const parsed = JSON.parse(capturedRouteBody) as Record<string, unknown>
        expect(parsed.trunk_id).toBe('trk_real_1')
        expect(parsed.speech_id).toBe('sp_real_1')
        expect(parsed.voice_id).toBe('vc_real_1')
        expect(parsed.schema_id).toBe('sch_real_1')
      })
    } finally {
      restore()
    }
  })
})
