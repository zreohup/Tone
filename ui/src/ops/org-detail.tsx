import { useCallback, useEffect, useRef, useState } from 'react'
import { formatUserError } from '../err/biz-err'
import { apiFetch } from '../lib/bridge'
import { formatRoleLabel } from '../lib/roles'

export interface OrgDetailProps {
  tenantId: string
  tenantName: string
  tenantCode: string
  sipMode?: string
  modelMode?: string
  allowGlobalFallback?: boolean
}

type StructuredTab = 'overview' | 'calls' | 'members' | 'assets'

const TABS: Array<{ key: StructuredTab; label: string }> = [
  { key: 'overview', label: '概览指标' },
  { key: 'calls', label: '通话与线索' },
  { key: 'members', label: '成员与终端' },
  { key: 'assets', label: '路由与知识库' },
]

function asRows(data: unknown, ...keys: string[]): Array<Record<string, unknown>> {
  if (!data || typeof data !== 'object') return []
  const rec = data as Record<string, unknown>
  for (const k of keys) {
    if (Array.isArray(rec[k])) {
      return rec[k] as Array<Record<string, unknown>>
    }
  }
  return []
}

function asStr(val: unknown, fallback = '—'): string {
  if (val === null || val === undefined) return fallback
  const s = String(val).trim()
  return s || fallback
}

function asNum(val: unknown): number {
  const n = Number(val)
  return Number.isFinite(n) ? n : 0
}

function formatStatusLabel(val: unknown): string {
  const s = String(val ?? '').toLowerCase()
  const map: Record<string, string> = {
    active: '正常启用',
    enabled: '已启用',
    disabled: '已停用',
    suspended: '已封停',
    revoked: '已吊销',
    pending: '待核验',
    locked: '已锁定',
    ended: '已结束',
    dialing: '拨号中',
    indexed: '已索引',
    parsing: '解析中',
    failed: '失败',
    open: '待跟进',
    resolved: '已办结',
  }
  return map[s] ?? (s ? s : '—')
}

function formatModeLabel(mode?: string): string {
  return mode === 'ops_managed' ? '平台强托管' : '机构自主配置'
}

export function OrgDetailPanel({
  tenantId,
  tenantName,
  tenantCode,
  sipMode,
  modelMode,
  allowGlobalFallback,
}: OrgDetailProps) {
  const [tab, setTab] = useState<StructuredTab>('overview')
  const [supportGrant, setSupportGrant] = useState('')
  const [grantActive, setGrantActive] = useState(false)
  const [loading, setLoading] = useState(false)
  const [errMsg, setErrMsg] = useState('')

  const [overview, setOverview] = useState<Record<string, unknown>>({})
  const [stats, setStats] = useState<Record<string, unknown>>({})
  const [calls, setCalls] = useState<Array<Record<string, unknown>>>([])
  const [records, setRecords] = useState<Array<Record<string, unknown>>>([])
  const [briefs, setBriefs] = useState<Array<Record<string, unknown>>>([])
  const [users, setUsers] = useState<Array<Record<string, unknown>>>([])
  const [devices, setDevices] = useState<Array<Record<string, unknown>>>([])
  const [routes, setRoutes] = useState<Array<Record<string, unknown>>>([])
  const [kbDocs, setKbDocs] = useState<Array<Record<string, unknown>>>([])
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const fetchTab = useCallback(
    async (tid: string, activeTab: StructuredTab, grant: string) => {
      if (!tid) return
      setLoading(true)
      setErrMsg('')
      const headers = grant.trim() ? { 'X-Vox-Support-Grant': grant.trim() } : undefined
      const base = `/api/v1/ops/tenants/${encodeURIComponent(tid)}`
      try {
        if (activeTab === 'overview') {
          const [ov, st] = await Promise.all([
            apiFetch<Record<string, unknown>>('GET', `${base}/overview`, undefined, true, undefined, headers),
            apiFetch<Record<string, unknown>>('GET', `${base}/stats`, undefined, true, undefined, headers),
          ])
          if (!mountedRef.current) return
          setOverview(ov ?? {})
          setStats(st ?? {})
          setGrantActive(Boolean(ov?.grant_active || st?.grant_active))
        } else if (activeTab === 'calls') {
          const [cRes, rRes, bRes] = await Promise.all([
            apiFetch<Record<string, unknown>>('GET', `${base}/calls`, undefined, true, undefined, headers),
            apiFetch<Record<string, unknown>>('GET', `${base}/records`, undefined, true, undefined, headers),
            apiFetch<Record<string, unknown>>('GET', `${base}/briefs`, undefined, true, undefined, headers),
          ])
          if (!mountedRef.current) return
          setCalls(asRows(cRes, 'calls', 'items'))
          setRecords(asRows(rRes, 'records', 'items'))
          setBriefs(asRows(bRes, 'briefs', 'items'))
          setGrantActive(Boolean(cRes?.grant_active || rRes?.grant_active))
        } else if (activeTab === 'members') {
          const [uRes, dRes] = await Promise.all([
            apiFetch<Record<string, unknown>>('GET', `${base}/users`, undefined, true, undefined, headers),
            apiFetch<Record<string, unknown>>('GET', `${base}/devices`, undefined, true, undefined, headers),
          ])
          if (!mountedRef.current) return
          setUsers(asRows(uRes, 'users', 'items'))
          setDevices(asRows(dRes, 'devices', 'items'))
          setGrantActive(Boolean(uRes?.grant_active || dRes?.grant_active))
        } else {
          const [rtRes, kbRes] = await Promise.all([
            apiFetch<Record<string, unknown>>('GET', `${base}/routes`, undefined, true, undefined, headers),
            apiFetch<Record<string, unknown>>('GET', `${base}/kb`, undefined, true, undefined, headers),
          ])
          if (!mountedRef.current) return
          setRoutes(asRows(rtRes, 'routes', 'items'))
          setKbDocs(asRows(kbRes, 'docs', 'kb_docs', 'items'))
          setGrantActive(Boolean(rtRes?.grant_active || kbRes?.grant_active))
        }
      } catch (err) {
        if (mountedRef.current) {
          setErrMsg(formatUserError(err, '读取组织穿透数据失败，请核对权限或授权码后重试'))
        }
      } finally {
        if (mountedRef.current) setLoading(false)
      }
    },
    [],
  )

  useEffect(() => {
    void fetchTab(tenantId, tab, supportGrant)
  }, [tenantId, tab, fetchTab])

  const summarySource = (overview.summary as Record<string, unknown> | undefined) ?? overview

  return (
    <section
      data-testid="ops-org-detail"
      className="space-y-4 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs"
    >
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-white/10 pb-3">
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-semibold text-white">
            组织结构化穿透视图：{tenantName}（{tenantCode || '—'}）
          </span>
          <span
            className={`rounded-full border px-2.5 py-0.5 text-[11px] ${
              grantActive
                ? 'border-emerald-400/40 bg-emerald-500/15 text-emerald-200'
                : 'border-amber-400/40 bg-amber-500/15 text-amber-200'
            }`}
          >
            {grantActive ? '已持 4 小时排障授权' : '默认脱敏只读视图'}
          </span>
        </div>

        <div className="flex items-center gap-2">
          <input
            aria-label="4 小时排障授权码"
            value={supportGrant}
            onChange={(e) => setSupportGrant(e.target.value)}
            className="h-8 w-52 rounded-lg border border-white/15 bg-white/[0.04] px-2.5 font-mono text-xs text-white outline-none focus:border-sky-400"
          />
          <button
            type="button"
            disabled={loading}
            onClick={() => void fetchTab(tenantId, tab, supportGrant)}
            className="h-8 rounded-lg bg-sky-600 px-3 font-medium text-white hover:bg-sky-500 disabled:opacity-40"
          >
            {supportGrant.trim() ? '核验授权码并刷新' : '刷新数据'}
          </button>
        </div>
      </div>

      <div className="flex flex-wrap gap-1.5">
        {TABS.map((t) => (
          <button
            key={t.key}
            type="button"
            onClick={() => setTab(t.key)}
            className={`rounded-full px-3.5 py-1.5 font-medium ${
              tab === t.key ? 'bg-sky-600 text-white' : 'bg-white/[0.05] text-slate-300 hover:bg-white/[0.1]'
            }`}
          >
            {t.label}
          </button>
        ))}
      </div>

      {errMsg ? (
        <div role="alert" className="rounded-xl border border-rose-500/30 bg-rose-500/10 p-3 text-rose-200">
          {errMsg}
        </div>
      ) : loading ? (
        <div className="rounded-xl border border-white/10 bg-slate-950/60 p-6 text-center text-slate-400">
          正在读取组织结构化视图并记录跨租户访问审计...
        </div>
      ) : tab === 'overview' ? (
        <div className="space-y-4">
          <div className="grid grid-cols-4 gap-3">
            {[
              ['累计呼入通话', asNum(stats.inbound_calls ?? summarySource.inbound_call_count)],
              ['累计主动外呼', asNum(stats.outbound_calls ?? summarySource.outbound_call_count)],
              ['结构化提取线索', asNum(stats.record_count ?? summarySource.record_count)],
              ['待跟进工单', asNum(stats.open_brief_count ?? summarySource.open_brief_count)],
              ['注册成员数', asNum(summarySource.user_count)],
              ['在线终端数', asNum(summarySource.active_device_count)],
              ['激活路由数', asNum(summarySource.route_count)],
              ['知识库文档数', asNum(summarySource.kb_doc_count)],
            ].map(([label, val]) => (
              <div key={String(label)} className="rounded-xl border border-white/10 bg-slate-950/60 p-3">
                <div className="text-slate-400">{label}</div>
                <div className="mt-1 tabular-nums text-lg font-semibold text-white">{val}</div>
              </div>
            ))}
          </div>

          <div className="grid grid-cols-3 gap-3 rounded-xl border border-white/10 bg-slate-950/60 p-3.5">
            <div>
              <div className="text-slate-400">语音线路托管模式</div>
              <div className="mt-1 font-medium text-sky-200">
                {formatModeLabel(String(summarySource.sip_mode ?? sipMode ?? 'tenant_self'))}
              </div>
            </div>
            <div>
              <div className="text-slate-400">模型与语音托管模式</div>
              <div className="mt-1 font-medium text-sky-200">
                {formatModeLabel(String(summarySource.model_mode ?? modelMode ?? 'tenant_self'))}
              </div>
            </div>
            <div>
              <div className="text-slate-400">全局托底回退策略</div>
              <div className="mt-1 font-medium text-emerald-200">
                {(summarySource.allow_global_fallback ?? allowGlobalFallback ?? true) ? '允许回退全局池' : '仅限租户专属池'}
              </div>
            </div>
          </div>
        </div>
      ) : tab === 'calls' ? (
        <div className="space-y-4">
          <div>
            <div className="mb-2 font-semibold text-white">近期通话记录（{calls.length} 条）</div>
            <div className="overflow-x-auto rounded-xl border border-white/10">
              <table className="w-full text-left">
                <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
                  <tr className="h-8">
                    <th className="px-3">方向</th>
                    <th className="px-3">主叫号码</th>
                    <th className="px-3">被叫号码</th>
                    <th className="px-3">通话时长</th>
                    <th className="px-3">状态</th>
                    <th className="px-3">时间</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-white/5">
                  {calls.length === 0 ? (
                    <tr>
                      <td colSpan={6} className="px-3 py-4 text-center text-slate-400">
                        暂无通话记录
                      </td>
                    </tr>
                  ) : (
                    calls.slice(0, 20).map((c, idx) => (
                      <tr key={asStr(c.id, String(idx))} className="h-8 hover:bg-white/[0.02]">
                        <td className="px-3 text-slate-200">
                          {c.direction === 'outbound' ? '主动外呼' : c.direction === 'loopback_test' ? '回环试拨' : '呼入接待'}
                        </td>
                        <td className="px-3 font-mono text-slate-300">{asStr(c.caller)}</td>
                        <td className="px-3 font-mono text-slate-300">{asStr(c.callee)}</td>
                        <td className="px-3 tabular-nums text-slate-300">{asNum(c.duration_sec)} 秒</td>
                        <td className="px-3 text-emerald-300">{formatStatusLabel(c.status)}</td>
                        <td className="px-3 font-mono text-slate-400">{asStr(c.started_at ?? c.created_at)}</td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </div>

          <div className="grid grid-cols-2 gap-4">
            <div className="space-y-2">
              <div className="font-semibold text-white">结构化提取线索（{records.length} 条）</div>
              <div className="max-h-56 space-y-2 overflow-y-auto rounded-xl border border-white/10 bg-slate-950/50 p-3">
                {records.length === 0 ? (
                  <div className="text-slate-400">暂无线索记录</div>
                ) : (
                  records.slice(0, 15).map((r, idx) => {
                    const dataObj =
                      r.data && typeof r.data === 'object' ? (r.data as Record<string, unknown>) : {}
                    const entries = Object.entries(dataObj)
                    return (
                      <div key={asStr(r.id, String(idx))} className="rounded-lg border border-white/10 bg-white/[0.03] p-2.5">
                        <div className="mb-1 flex items-center justify-between text-[11px] text-slate-400">
                          <span>记录编号 {asStr(r.id).slice(0, 14)}</span>
                          <span>{asStr(r.created_at)}</span>
                        </div>
                        <div className="flex flex-wrap gap-1.5">
                          {entries.length === 0 ? (
                            <span className="text-slate-400">无结构化字段</span>
                          ) : (
                            entries.map(([k, v]) => (
                              <span
                                key={k}
                                className="rounded-full border border-sky-400/30 bg-sky-500/10 px-2 py-0.5 text-[11px] text-sky-100"
                              >
                                {k}：{asStr(v)}
                              </span>
                            ))
                          )}
                        </div>
                      </div>
                    )
                  })
                )}
              </div>
            </div>

            <div className="space-y-2">
              <div className="font-semibold text-white">待跟进工单（{briefs.length} 条）</div>
              <div className="max-h-56 space-y-2 overflow-y-auto rounded-xl border border-white/10 bg-slate-950/50 p-3">
                {briefs.length === 0 ? (
                  <div className="text-slate-400">暂无跟进工单</div>
                ) : (
                  briefs.slice(0, 15).map((b, idx) => (
                    <div key={asStr(b.id, String(idx))} className="rounded-lg border border-white/10 bg-white/[0.03] p-2.5">
                      <div className="flex items-center justify-between">
                        <span className="font-medium text-white">{asStr(b.entry_label ?? b.phone)}</span>
                        <span className="text-[11px] text-amber-200">{b.resolved ? '已办结' : '待跟进'}</span>
                      </div>
                      <div className="mt-1 text-[11px] text-slate-300">{asStr(b.summary)}</div>
                    </div>
                  ))
                )}
              </div>
            </div>
          </div>
        </div>
      ) : tab === 'members' ? (
        <div className="grid grid-cols-2 gap-4">
          <div className="space-y-2">
            <div className="font-semibold text-white">机构成员清单（{users.length} 人）</div>
            <div className="overflow-x-auto rounded-xl border border-white/10">
              <table className="w-full text-left">
                <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
                  <tr className="h-8">
                    <th className="px-3">姓名</th>
                    <th className="px-3">工号</th>
                    <th className="px-3">职务</th>
                    <th className="px-3">状态</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-white/5">
                  {users.length === 0 ? (
                    <tr>
                      <td colSpan={4} className="px-3 py-4 text-center text-slate-400">
                        暂无成员记录
                      </td>
                    </tr>
                  ) : (
                    users.map((u, idx) => (
                      <tr key={asStr(u.id, String(idx))} className="h-8">
                        <td className="px-3 text-white">{asStr(u.display_name ?? u.name)}</td>
                        <td className="px-3 font-mono text-slate-300">{asStr(u.login)}</td>
                        <td className="px-3 text-sky-200">{formatRoleLabel(String(u.role ?? ''))}</td>
                        <td className="px-3 text-emerald-300">{formatStatusLabel(u.status)}</td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </div>

          <div className="space-y-2">
            <div className="font-semibold text-white">已登记终端（{devices.length} 台）</div>
            <div className="overflow-x-auto rounded-xl border border-white/10">
              <table className="w-full text-left">
                <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
                  <tr className="h-8">
                    <th className="px-3">设备标签</th>
                    <th className="px-3">类型</th>
                    <th className="px-3">状态</th>
                    <th className="px-3">最近活跃</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-white/5">
                  {devices.length === 0 ? (
                    <tr>
                      <td colSpan={4} className="px-3 py-4 text-center text-slate-400">
                        暂无登记终端
                      </td>
                    </tr>
                  ) : (
                    devices.map((d, idx) => (
                      <tr key={asStr(d.id, String(idx))} className="h-8">
                        <td className="px-3 text-white">{asStr(d.label ?? d.fp_prefix)}</td>
                        <td className="px-3 text-slate-300">{d.kind === 'vdi_ephemeral' ? '云桌面浮动终端' : '固定物理终端'}</td>
                        <td className="px-3 text-emerald-300">{formatStatusLabel(d.status)}</td>
                        <td className="px-3 font-mono text-slate-400">{asStr(d.last_seen_at)}</td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </div>
        </div>
      ) : (
        <div className="grid grid-cols-2 gap-4">
          <div className="space-y-2">
            <div className="font-semibold text-white">语音路由配置（{routes.length} 条）</div>
            <div className="overflow-x-auto rounded-xl border border-white/10">
              <table className="w-full text-left">
                <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
                  <tr className="h-8">
                    <th className="px-3">路由名称</th>
                    <th className="px-3">方向</th>
                    <th className="px-3">绑定号码</th>
                    <th className="px-3">状态</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-white/5">
                  {routes.length === 0 ? (
                    <tr>
                      <td colSpan={4} className="px-3 py-4 text-center text-slate-400">
                        暂无路由配置
                      </td>
                    </tr>
                  ) : (
                    routes.map((rt, idx) => (
                      <tr key={asStr(rt.id, String(idx))} className="h-8">
                        <td className="px-3 text-white">{asStr(rt.name)}</td>
                        <td className="px-3 text-slate-300">{rt.direction === 'outbound' ? '主动外呼' : '呼入接待'}</td>
                        <td className="px-3 font-mono text-sky-200">{asStr(rt.did ?? rt.did_or_prefix)}</td>
                        <td className="px-3 text-emerald-300">{rt.enabled === false ? '已停用' : '已启用'}</td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </div>

          <div className="space-y-2">
            <div className="font-semibold text-white">知识库文档（{kbDocs.length} 篇）</div>
            <div className="overflow-x-auto rounded-xl border border-white/10">
              <table className="w-full text-left">
                <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
                  <tr className="h-8">
                    <th className="px-3">文档标题</th>
                    <th className="px-3">分块数</th>
                    <th className="px-3">索引状态</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-white/5">
                  {kbDocs.length === 0 ? (
                    <tr>
                      <td colSpan={3} className="px-3 py-4 text-center text-slate-400">
                        暂无知识库文档
                      </td>
                    </tr>
                  ) : (
                    kbDocs.map((doc, idx) => (
                      <tr key={asStr(doc.id, String(idx))} className="h-8">
                        <td className="px-3 text-white">{asStr(doc.title)}</td>
                        <td className="px-3 tabular-nums text-slate-300">{asNum(doc.chunks ?? doc.chunk_count)}</td>
                        <td className="px-3 text-emerald-300">{formatStatusLabel(doc.status)}</td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </div>
        </div>
      )}
    </section>
  )
}
