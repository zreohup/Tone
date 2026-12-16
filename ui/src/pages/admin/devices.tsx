import { useEffect, useMemo, useState } from 'react'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { DeviceItem } from '../../lib/types'

export function DevicesPage() {
  const { navigate, openModal, notify } = useAppStore()
  const [devices, setDevices] = useState<DeviceItem[]>([])
  const [maxDevices, setMaxDevices] = useState(64)
  const [onlineSeats, setOnlineSeats] = useState(0)
  const [maxSeats, setMaxSeats] = useState(20)
  const [kindFilter, setKindFilter] = useState('all')
  const [query, setQuery] = useState('')
  const [selectedId, setSelectedId] = useState<string>('')
  const [activationCode, setActivationCode] = useState('')
  const [loading, setLoading] = useState(false)
  const [loadError, setLoadError] = useState('')

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      setLoading(true)
      setLoadError('')
      try {
        const res = await apiFetch<{
          items?: DeviceItem[]
          devices?: DeviceItem[]
          max_devices?: number
          online_seats?: number
          max_seats?: number
        }>('GET', '/api/v1/devices/status', undefined, true)
        if (cancelled) return
        const list = res.items ?? res.devices ?? []
        setDevices(list)
        if (list.length > 0) setSelectedId((prev) => prev || list[0].id)
        if (typeof res.max_devices === 'number') setMaxDevices(res.max_devices)
        if (typeof res.online_seats === 'number') setOnlineSeats(res.online_seats)
        if (typeof res.max_seats === 'number') setMaxSeats(res.max_seats)
      } catch (err) {
        if (!cancelled) {
          setLoadError(err instanceof Error ? err.message : '设备列表加载失败')
        }
      } finally {
        if (!cancelled) setLoading(false)
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const filtered = useMemo(() => {
    return devices.filter(
      (d) =>
        (kindFilter === 'all' || d.kind === kindFilter) &&
        (!query || d.label.includes(query) || d.fpPrefix.includes(query)),
    )
  }, [devices, kindFilter, query])

  const selected = devices.find((d) => d.id === selectedId) ?? devices[0]
  const physicalCount = devices.filter((d) => d.kind === 'physical' && d.status === 'active').length
  const vdiCount = devices.filter((d) => d.kind === 'vdi_ephemeral' && d.status === 'active').length

  const issueActivation = async () => {
    try {
      const res = await apiFetch<{ code6: string; ttl_sec: number }>(
        'POST',
        '/api/v1/devices/activation-code',
        {},
        true,
      )
      setActivationCode(res.code6)
      notify('已签发 10 分钟装机激活码', '可用于新物理终端准入', 'success')
    } catch (err) {
      notify('签发激活码失败', err instanceof Error ? err.message : '需要 org_admin 权限', 'error')
    }
  }

  return (
    <div data-testid="page-p4-1-devices" className="space-y-4">
      <div className="flex h-12 items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          <h1 className="text-base font-semibold text-white">硬件设备与 VDI 槽位台账</h1>
          <button
            type="button"
            onClick={() => navigate('/admin/users')}
            className="rounded-full border border-white/15 bg-white/[0.04] px-3 py-1 text-xs text-sky-300 hover:bg-white/[0.1]"
          >
            返回成员管理
          </button>
        </div>

        <div className="flex items-center gap-3">
          <GlassSearch
            label="检索终端标签或指纹"
            hintText="检索终端标签或指纹"
            onQueryChange={setQuery}
            layers={[
              {
                value: 'devices',
                label: '终端',
                icon: <span className="text-xs">#</span>,
                items: devices.map((d) => ({ value: d.id, label: `${d.label} (${d.fpPrefix})` })),
              },
            ]}
            onAction={(item) => setSelectedId(item.value)}
            className="w-64"
          />
          <GlassSelect
            label="终端类型"
            value={kindFilter}
            onValueChange={(v) => setKindFilter(v ?? 'all')}
            options={[
              { value: 'all', label: '全部类型' },
              { value: 'physical', label: '固定物理终端' },
              { value: 'vdi_ephemeral', label: '还原型 VDI 槽位' },
            ]}
            className="w-44"
          />
          <GlassActionButton
            size="lg"
            material="tinted"
            className="bg-sky-600 text-white"
            pendingLabel="签发中"
            successLabel="已签发"
            resetAfter={1200}
            onAction={issueActivation}
          >
            签发激活码
          </GlassActionButton>
        </div>
      </div>

      <div className="flex items-center justify-between rounded-xl border border-white/10 bg-[#0d1424] px-4 py-2.5 text-xs">
        <div className="tabular-nums text-slate-200">
          设备池水位：物理机 <strong className="text-sky-300">{physicalCount}</strong> + VDI 槽{' '}
          <strong className="text-amber-300">{vdiCount}</strong> / 总上限 <strong>{maxDevices}</strong>
        </div>
        <div className="tabular-nums text-slate-300">
          当前并发在线：<strong className="text-emerald-300">{onlineSeats}</strong> / 席位上限 <strong>{maxSeats}</strong>
          {activationCode && (
            <span className="ml-4 rounded bg-sky-500/20 px-2 py-0.5 font-mono text-sky-200">
              一次性激活码：{activationCode}
            </span>
          )}
        </div>
      </div>

      <div className="grid grid-cols-12 gap-4">
        <section className="col-span-8 overflow-hidden rounded-2xl border border-white/10 bg-[#0d1424]">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
              <tr className="h-9">
                <th className="px-3">终端标签</th>
                <th className="px-3">类型</th>
                <th className="px-3">公钥指纹前缀</th>
                <th className="px-3">当前坐席</th>
                <th className="px-3">最近 IP</th>
                <th className="px-3">状态</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/5">
              {filtered.length === 0 ? (
                <tr>
                  <td colSpan={6} className="px-3 py-8 text-center text-slate-400">
                    {loading ? '正在加载终端台账...' : loadError || '暂无已入池终端'}
                  </td>
                </tr>
              ) : (
                filtered.map((d) => (
                  <tr
                    key={d.id}
                    onClick={() => setSelectedId(d.id)}
                    className={`h-9 cursor-pointer ${
                      selected?.id === d.id ? 'bg-sky-500/10' : 'hover:bg-white/[0.03]'
                    }`}
                  >
                    <td className="px-3 text-white">{d.label}</td>
                    <td className="px-3 text-slate-300">{d.kind}</td>
                    <td className="px-3 font-mono text-sky-300">{d.fpPrefix}</td>
                    <td className="px-3 text-slate-200">{d.activeUserLogin ?? '空闲'}</td>
                    <td className="px-3 font-mono text-slate-400">{d.lastIp}</td>
                    <td className="px-3">
                      <span className={d.status === 'active' ? 'text-emerald-300' : 'text-rose-300'}>
                        {d.status}
                      </span>
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </section>

        <aside className="col-span-4 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
          <h2 className="font-semibold text-white">终端详情与远程吊销</h2>
          {selected ? (
            <div className="space-y-2 rounded-xl border border-white/10 bg-slate-950/50 p-3">
              <div>标签：{selected.label}</div>
              <div>指纹：{selected.fpPrefix}</div>
              <div>VDI 槽键：{selected.slotKey ?? '物理绑定'}</div>
              <div>最近活跃：{selected.lastSeenAt}</div>
              <div className="flex gap-2 pt-2">
                <button
                  type="button"
                  onClick={() =>
                    openModal({
                      kind: 'confirm_slide',
                      title: `吊销终端 ${selected.label}`,
                      description: '吊销后立即断开该设备 WSS 与 SIP 注册并释放 1 个授权名额。',
                      confirmLabel: '向右滑动确认一键吊销',
                      danger: true,
                      onConfirm: async () => {
                        try {
                          await apiFetch('POST', `/api/v1/devices/${selected.id}/revoke`, {}, true)
                          setDevices((prev) =>
                            prev.map((item) =>
                              item.id === selected.id ? { ...item, status: 'revoked', activeUserLogin: undefined } : item,
                            ),
                          )
                          notify('终端已吊销', `${selected.fpPrefix} 密钥已作废`, 'success')
                        } catch (err) {
                          notify('吊销失败', err instanceof Error ? err.message : '操作未授权', 'error')
                          throw err
                        }
                      },
                    })
                  }
                  className="rounded-lg bg-rose-600 px-3 py-1.5 font-medium text-white hover:bg-rose-500"
                >
                  一键吊销终端
                </button>
              </div>
            </div>
          ) : (
            <div className="rounded-xl border border-white/10 bg-slate-950/50 p-3 text-slate-400">
              选中左侧终端后可查看硬件指纹与吊销操作
            </div>
          )}
        </aside>
      </div>
    </div>
  )
}
