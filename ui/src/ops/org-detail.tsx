import { useCallback, useEffect, useRef, useState } from 'react'
import { engineKindLabel, sourceBadgeClass, sourceKindLabel } from '../components/voice_picker'
import { formatUserError } from '../err/biz-err'
import { apiFetch, fetchBlobWithPoP } from '../lib/bridge'
import { formatRoleLabel } from '../lib/roles'

export interface OrgDetailProps {
  tenantId: string
  tenantName: string
  tenantCode: string
  sipMode?: string
  modelMode?: string
  allowGlobalFallback?: boolean
}

type StructuredTab = 'overview' | 'calls' | 'members' | 'assets' | 'voices'

const TABS: Array<{ key: StructuredTab; label: string }> = [
  { key: 'overview', label: '概览指标' },
  { key: 'calls', label: '通话与线索' },
  { key: 'members', label: '成员与终端' },
  { key: 'assets', label: '路由与知识库' },
  { key: 'voices', label: '音色与模型' },
]

const POOL_PROTOCOL_LABELS: Record<string, string> = {
  openai_compat: '标准兼容接口',
  anthropic_compat: '对话扩展接口',
  strata_local: '本地推理引擎',
  doubao_rt: '豆包实时语音',
  bailian_rt: '百炼实时语音',
  moss_live: 'MOSS 实时语音',
  minimax_tts: 'MiniMax 云端语音',
  local_asr: '本地语音识别',
  local_tts: '本地级联合成',
  local_qwen3: '本地千问语音',
  local_moss: '本地开源语音',
  local_ming: '蚂蚁百灵本地轻量语音',
  local_voxcpm: 'VoxCPM2 本地高保真语音',
  openai_tts: '标准兼容语音服务',
}

const POOL_CATEGORY_LABELS: Record<string, string> = {
  chat: '对话模型',
  realtime: '实时语音',
  asr: '语音识别',
  tts: '语音合成',
}

function formatPoolSource(row: Record<string, unknown>): string {
  const src = String(row.managed_by ?? row.source ?? '').toLowerCase()
  if (src === 'ops' || src === 'ops_managed' || src === 'platform') return '平台托管'
  if (src === 'global' || src === 'fallback') return '全局托底'
  return '机构自配'
}

function formatRefNames(val: unknown): string[] {
  if (!Array.isArray(val)) return []
  return val
    .map((item) => {
      if (typeof item === 'string') return item.trim()
      if (item && typeof item === 'object') {
        const rec = item as Record<string, unknown>
        return String(rec.name ?? rec.did ?? rec.id ?? '').trim()
      }
      return ''
    })
    .filter(Boolean)
}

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
    ok: '连通正常',
    online: '连通正常',
    registered: '已在线注册',
    auth_required: '待鉴权',
    warn: '延迟偏高',
    degraded: '延迟偏高',
    error: '连接异常',
    offline: '连接异常',
  }
  return map[s] ?? (s ? '未知状态' : '—')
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
  const [modelPool, setModelPool] = useState<Array<Record<string, unknown>>>([])
  const [orgVoices, setOrgVoices] = useState<Array<Record<string, unknown>>>([])
  const [voicesSummary, setVoicesSummary] = useState<Record<string, unknown>>({})
  const [previewingVoiceId, setPreviewingVoiceId] = useState('')
  const [previewErr, setPreviewErr] = useState('')
  const previewAudioRef = useRef<HTMLAudioElement | null>(null)
  const previewUrlRef = useRef('')
  const mountedRef = useRef(true)

  const stopVoicePreview = useCallback(() => {
    if (previewAudioRef.current) {
      previewAudioRef.current.onended = null
      previewAudioRef.current.onerror = null
      previewAudioRef.current.pause()
      previewAudioRef.current = null
    }
    if (previewUrlRef.current) {
      URL.revokeObjectURL(previewUrlRef.current)
      previewUrlRef.current = ''
    }
    setPreviewingVoiceId('')
  }, [])

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      stopVoicePreview()
    }
  }, [stopVoicePreview])

  const fetchTab = useCallback(
    async (tid: string, activeTab: StructuredTab, grant: string) => {
      if (!tid) return
      setLoading(true)
      setErrMsg('')
      const headers = grant.trim() ? { 'X-Tone-Support-Grant': grant.trim() } : undefined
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
          if (ov?.voices_summary && typeof ov.voices_summary === 'object') {
            setVoicesSummary(ov.voices_summary as Record<string, unknown>)
          }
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
        } else if (activeTab === 'assets') {
          const [rtRes, kbRes] = await Promise.all([
            apiFetch<Record<string, unknown>>('GET', `${base}/routes`, undefined, true, undefined, headers),
            apiFetch<Record<string, unknown>>('GET', `${base}/kb`, undefined, true, undefined, headers),
          ])
          if (!mountedRef.current) return
          setRoutes(asRows(rtRes, 'routes', 'items'))
          setKbDocs(asRows(kbRes, 'docs', 'kb_docs', 'items'))
          setGrantActive(Boolean(rtRes?.grant_active || kbRes?.grant_active))
        } else {
          const vRes = await apiFetch<Record<string, unknown>>(
            'GET',
            `${base}/voices`,
            undefined,
            true,
            undefined,
            headers,
          )
          if (!mountedRef.current) return
          setModelPool(asRows(vRes, 'model_pool', 'models', 'creds'))
          setOrgVoices(asRows(vRes, 'voices', 'items'))
          if (vRes?.voices_summary && typeof vRes.voices_summary === 'object') {
            setVoicesSummary(vRes.voices_summary as Record<string, unknown>)
          }
          setGrantActive(Boolean(vRes?.grant_active))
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

  const handleOpsVoicePreview = async (voiceRow: Record<string, unknown>) => {
    const vid = asStr(voiceRow.id, '')
    if (!vid) return
    if (previewingVoiceId === vid) {
      stopVoicePreview()
      return
    }
    const grant = supportGrant.trim()
    if (!grantActive || !grant) {
      setPreviewErr('请先输入 4 小时排障授权码并刷新解锁，再试听带水印排障音频')
      return
    }
    stopVoicePreview()
    setPreviewErr('')
    setPreviewingVoiceId(`loading:${vid}`)
    try {
      const text = asStr(voiceRow.preview_text, '您好，这是平台总后台合规授权下的带水印排障试听音频。')
      const path = `/api/v1/ops/tenants/${encodeURIComponent(tenantId)}/voices/${encodeURIComponent(vid)}/preview?support_grant=${encodeURIComponent(grant)}`
      const { blob } = await fetchBlobWithPoP('POST', path, {
        text,
        support_grant: grant,
      })
      if (!mountedRef.current) return
      const url = URL.createObjectURL(blob)
      previewUrlRef.current = url
      const audio = new Audio(url)
      previewAudioRef.current = audio
      setPreviewingVoiceId(vid)
      audio.onended = () => {
        if (mountedRef.current) stopVoicePreview()
      }
      audio.onerror = () => {
        if (mountedRef.current) {
          stopVoicePreview()
          setPreviewErr('浏览器未能播放带水印排障音频，请检查扬声器设置')
        }
      }
      await audio.play()
    } catch (err) {
      if (mountedRef.current) {
        stopVoicePreview()
        setPreviewErr(formatUserError(err, '带水印排障试听失败，请核对 4 小时排障授权码或语音引擎状态'))
      }
    }
  }

  const summarySource = (overview.summary as Record<string, unknown> | undefined) ?? overview
  const ovVoiceSummary =
    (overview.voices_summary as Record<string, unknown> | undefined) ?? voicesSummary

  return (
    <section
      data-testid="ops-org-detail"
      className="space-y-4 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs"
    >
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-white/[0.09] pb-3">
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
            className="h-8 w-52 rounded-lg border border-white/[0.16] bg-white/[0.04] px-2.5 font-mono text-xs text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
          />
          <button
            type="button"
            disabled={loading}
            onClick={() => void fetchTab(tenantId, tab, supportGrant)}
            className="h-8 rounded-lg bg-[#81ff07] px-3 font-medium text-black font-semibold hover:brightness-105 disabled:opacity-40"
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
              tab === t.key ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/[0.05] text-[#c4c4c4] hover:bg-white/[0.1]'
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
        <div className="rounded-xl border border-white/[0.09] bg-white/[0.04] p-6 text-center text-[#9b9b9b]">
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
              ['生效音色总数', asNum(ovVoiceSummary.total ?? ovVoiceSummary.total_voices ?? ovVoiceSummary.voice_count)],
              ['官方预置音色', asNum(ovVoiceSummary.preset ?? ovVoiceSummary.preset_count)],
              ['一句话设计音色', asNum(ovVoiceSummary.designed ?? ovVoiceSummary.designed_count)],
              ['真人授权克隆', asNum(ovVoiceSummary.cloned ?? ovVoiceSummary.cloned_count)],
            ].map(([label, val]) => (
              <div key={String(label)} className="rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
                <div className="text-[#9b9b9b]">{label}</div>
                <div className="mt-1 tabular-nums text-lg font-semibold text-white">{val}</div>
              </div>
            ))}
          </div>

          <div className="grid grid-cols-3 gap-3 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3.5">
            <div>
              <div className="text-[#9b9b9b]">语音线路托管模式</div>
              <div className="mt-1 font-medium text-[#c4c4c4]">
                {formatModeLabel(String(summarySource.sip_mode ?? sipMode ?? 'tenant_self'))}
              </div>
            </div>
            <div>
              <div className="text-[#9b9b9b]">模型与语音托管模式</div>
              <div className="mt-1 font-medium text-[#c4c4c4]">
                {formatModeLabel(String(summarySource.model_mode ?? modelMode ?? 'tenant_self'))}
              </div>
            </div>
            <div>
              <div className="text-[#9b9b9b]">全局托底回退策略</div>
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
            <div className="overflow-x-auto rounded-xl border border-white/[0.09]">
              <table className="w-full text-left">
                <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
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
                      <td colSpan={6} className="px-3 py-4 text-center text-[#9b9b9b]">
                        暂无通话记录
                      </td>
                    </tr>
                  ) : (
                    calls.slice(0, 20).map((c, idx) => (
                      <tr key={asStr(c.id, String(idx))} className="h-8 hover:bg-white/[0.02]">
                        <td className="px-3 text-white/85">
                          {c.direction === 'outbound' ? '主动外呼' : c.direction === 'loopback_test' ? '回环试拨' : '呼入接待'}
                        </td>
                        <td className="px-3 font-mono text-[#c4c4c4]">{asStr(c.caller)}</td>
                        <td className="px-3 font-mono text-[#c4c4c4]">{asStr(c.callee)}</td>
                        <td className="px-3 tabular-nums text-[#c4c4c4]">{asNum(c.duration_sec)} 秒</td>
                        <td className="px-3 text-emerald-300">{formatStatusLabel(c.status)}</td>
                        <td className="px-3 font-mono text-[#9b9b9b]">{asStr(c.started_at ?? c.created_at)}</td>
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
              <div className="max-h-56 space-y-2 overflow-y-auto rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-3">
                {records.length === 0 ? (
                  <div className="text-[#9b9b9b]">暂无线索记录</div>
                ) : (
                  records.slice(0, 15).map((r, idx) => {
                    const dataObj =
                      r.data && typeof r.data === 'object' ? (r.data as Record<string, unknown>) : {}
                    const entries = Object.entries(dataObj)
                    return (
                      <div key={asStr(r.id, String(idx))} className="rounded-lg border border-white/[0.09] bg-white/[0.03] p-2.5">
                        <div className="mb-1 flex items-center justify-between text-[11px] text-[#9b9b9b]">
                          <span>记录编号 {asStr(r.id).slice(0, 14)}</span>
                          <span>{asStr(r.created_at)}</span>
                        </div>
                        <div className="flex flex-wrap gap-1.5">
                          {entries.length === 0 ? (
                            <span className="text-[#9b9b9b]">无结构化字段</span>
                          ) : (
                            entries.map(([k, v]) => (
                              <span
                                key={k}
                                className="rounded-full border border-[#81ff07]/40 bg-[#81ff07]/10 px-2 py-0.5 text-[11px] text-black font-semibold"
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
              <div className="max-h-56 space-y-2 overflow-y-auto rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-3">
                {briefs.length === 0 ? (
                  <div className="text-[#9b9b9b]">暂无跟进工单</div>
                ) : (
                  briefs.slice(0, 15).map((b, idx) => (
                    <div key={asStr(b.id, String(idx))} className="rounded-lg border border-white/[0.09] bg-white/[0.03] p-2.5">
                      <div className="flex items-center justify-between">
                        <span className="font-medium text-white">{asStr(b.entry_label ?? b.phone)}</span>
                        <span className="text-[11px] text-amber-200">{b.resolved ? '已办结' : '待跟进'}</span>
                      </div>
                      <div className="mt-1 text-[11px] text-[#c4c4c4]">{asStr(b.summary)}</div>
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
            <div className="overflow-x-auto rounded-xl border border-white/[0.09]">
              <table className="w-full text-left">
                <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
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
                      <td colSpan={4} className="px-3 py-4 text-center text-[#9b9b9b]">
                        暂无成员记录
                      </td>
                    </tr>
                  ) : (
                    users.map((u, idx) => (
                      <tr key={asStr(u.id, String(idx))} className="h-8">
                        <td className="px-3 text-white">{asStr(u.display_name ?? u.name)}</td>
                        <td className="px-3 font-mono text-[#c4c4c4]">{asStr(u.login)}</td>
                        <td className="px-3 text-[#c4c4c4]">{formatRoleLabel(String(u.role ?? ''))}</td>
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
            <div className="overflow-x-auto rounded-xl border border-white/[0.09]">
              <table className="w-full text-left">
                <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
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
                      <td colSpan={4} className="px-3 py-4 text-center text-[#9b9b9b]">
                        暂无登记终端
                      </td>
                    </tr>
                  ) : (
                    devices.map((d, idx) => (
                      <tr key={asStr(d.id, String(idx))} className="h-8">
                        <td className="px-3 text-white">{asStr(d.label ?? d.fp_prefix)}</td>
                        <td className="px-3 text-[#c4c4c4]">{d.kind === 'vdi_ephemeral' ? '云桌面浮动终端' : '固定物理终端'}</td>
                        <td className="px-3 text-emerald-300">{formatStatusLabel(d.status)}</td>
                        <td className="px-3 font-mono text-[#9b9b9b]">{asStr(d.last_seen_at)}</td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </div>
        </div>
      ) : tab === 'assets' ? (
        <div className="grid grid-cols-2 gap-4">
          <div className="space-y-2">
            <div className="font-semibold text-white">语音路由配置（{routes.length} 条）</div>
            <div className="overflow-x-auto rounded-xl border border-white/[0.09]">
              <table className="w-full text-left">
                <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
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
                      <td colSpan={4} className="px-3 py-4 text-center text-[#9b9b9b]">
                        暂无路由配置
                      </td>
                    </tr>
                  ) : (
                    routes.map((rt, idx) => (
                      <tr key={asStr(rt.id, String(idx))} className="h-8">
                        <td className="px-3 text-white">{asStr(rt.name)}</td>
                        <td className="px-3 text-[#c4c4c4]">{rt.direction === 'outbound' ? '主动外呼' : '呼入接待'}</td>
                        <td className="px-3 font-mono text-[#c4c4c4]">{asStr(rt.did ?? rt.did_or_prefix)}</td>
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
            <div className="overflow-x-auto rounded-xl border border-white/[0.09]">
              <table className="w-full text-left">
                <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
                  <tr className="h-8">
                    <th className="px-3">文档标题</th>
                    <th className="px-3">分块数</th>
                    <th className="px-3">索引状态</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-white/5">
                  {kbDocs.length === 0 ? (
                    <tr>
                      <td colSpan={3} className="px-3 py-4 text-center text-[#9b9b9b]">
                        暂无知识库文档
                      </td>
                    </tr>
                  ) : (
                    kbDocs.map((doc, idx) => (
                      <tr key={asStr(doc.id, String(idx))} className="h-8">
                        <td className="px-3 text-white">{asStr(doc.title)}</td>
                        <td className="px-3 tabular-nums text-[#c4c4c4]">{asNum(doc.chunks ?? doc.chunk_count)}</td>
                        <td className="px-3 text-emerald-300">{formatStatusLabel(doc.status)}</td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </div>
        </div>
      ) : (
        <div className="space-y-4">
          {!grantActive && (
            <div
              role="status"
              className="rounded-xl border border-amber-400/35 bg-amber-500/10 px-3.5 py-2.5 text-amber-100"
            >
              当前处于默认脱敏只读视图：租户自配内网地址与私密音色描述已自动脱敏。如需在线试听带水印排障音频，请先输入 4 小时排障授权码并点击刷新。
            </div>
          )}

          {previewErr && (
            <div role="alert" className="rounded-xl border border-rose-500/30 bg-rose-500/10 p-3 text-rose-200">
              {previewErr}
            </div>
          )}

          <div className="space-y-2">
            <div className="font-semibold text-white">当前生效语音与模型池（{modelPool.length} 项）</div>
            <div className="overflow-x-auto rounded-xl border border-white/[0.09]">
              <table className="w-full text-left">
                <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
                  <tr className="h-8">
                    <th className="px-3">通道名称</th>
                    <th className="px-3">归属来源</th>
                    <th className="px-3">类型与协议</th>
                    <th className="px-3">生效端点</th>
                    <th className="px-3">健康状态</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-white/5">
                  {modelPool.length === 0 ? (
                    <tr>
                      <td colSpan={5} className="px-3 py-4 text-center text-[#9b9b9b]">
                        当前沿用平台全局托底模型池
                      </td>
                    </tr>
                  ) : (
                    modelPool.map((m, idx) => {
                      const proto = String(m.protocol ?? '')
                      const cat = String(m.category ?? '')
                      const sourceText = formatPoolSource(m)
                      const rtt = typeof m.probe_rtt_ms === 'number' && m.probe_rtt_ms > 0 ? ` · ${m.probe_rtt_ms} 毫秒` : ''
                      return (
                        <tr key={asStr(m.id, String(idx))} className="h-9 hover:bg-white/[0.02]">
                          <td className="px-3 font-medium text-white">
                            {asStr(m.name)}
                            {m.is_default ? (
                              <span className="ml-1.5 rounded bg-emerald-500/20 px-1.5 py-0.5 text-[10px] text-emerald-300">
                                默认
                              </span>
                            ) : null}
                          </td>
                          <td className="px-3">
                            <span
                              className={`rounded-full border px-2 py-0.5 text-[10px] ${
                                sourceText === '平台托管'
                                  ? 'border-sky-400/35 bg-[#81ff07]/10 text-[#c4c4c4]'
                                  : sourceText === '全局托底'
                                    ? 'border-white/[0.16] bg-white/[0.06] text-[#c4c4c4]'
                                    : 'border-emerald-400/35 bg-emerald-500/15 text-emerald-200'
                              }`}
                            >
                              {sourceText}
                            </span>
                          </td>
                          <td className="px-3 text-[#c4c4c4]">
                            {(POOL_CATEGORY_LABELS[cat] ?? '语音服务') + ' · ' + (POOL_PROTOCOL_LABELS[proto] ?? '语音服务')}
                          </td>
                          <td className="px-3 font-mono text-[#c4c4c4]">
                            {asStr(m.base_url ?? m.endpoint, '已脱敏隐藏')}
                          </td>
                          <td className="px-3 text-emerald-300">
                            {formatStatusLabel(m.probe_status)}
                            {rtt}
                          </td>
                        </tr>
                      )
                    })
                  )}
                </tbody>
              </table>
            </div>
          </div>

          <div className="space-y-2">
            <div className="font-semibold text-white">三模态音色资产台账（{orgVoices.length} 个）</div>
            <div className="overflow-x-auto rounded-xl border border-white/[0.09]">
              <table className="w-full text-left">
                <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
                  <tr className="h-8">
                    <th className="px-3">音色名称</th>
                    <th className="px-3">来源与引擎</th>
                    <th className="px-3">路由与话术引用</th>
                    <th className="px-3">断网兜底与状态</th>
                    <th className="px-3 text-right">合规排障试听</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-white/5">
                  {orgVoices.length === 0 ? (
                    <tr>
                      <td colSpan={5} className="px-3 py-4 text-center text-[#9b9b9b]">
                        该组织暂无已纳管音色
                      </td>
                    </tr>
                  ) : (
                    orgVoices.map((v, idx) => {
                      const vid = asStr(v.id, String(idx))
                      const sk = String(v.source_kind ?? 'cloned')
                      const ek = String(v.engine_kind ?? 'local_cosy')
                      const routeRefs = formatRefNames(v.route_names ?? v.route_refs ?? v.routes)
                      const speechRefs = formatRefNames(v.speech_names ?? v.speech_refs ?? v.speech_cfgs)
                      const hasAnchor = Boolean(v.has_local_anchor)
                      const isLoadingPreview = previewingVoiceId === `loading:${vid}`
                      const isPlayingPreview = previewingVoiceId === vid
                      return (
                        <tr key={vid} className="hover:bg-white/[0.02]">
                          <td className="px-3 py-2.5">
                            <div className="font-medium text-white">{asStr(v.name)}</div>
                            {v.voice_prompt ? (
                              <div className="mt-0.5 max-w-xs truncate text-[11px] text-[#9b9b9b]">
                                {asStr(v.voice_prompt)}
                              </div>
                            ) : null}
                          </td>
                          <td className="px-3 py-2.5">
                            <div className="flex flex-wrap items-center gap-1.5">
                              <span className={`rounded-full border px-2 py-0.5 text-[10px] ${sourceBadgeClass(sk)}`}>
                                {sourceKindLabel(sk)}
                              </span>
                              <span className="text-[#c4c4c4]">{engineKindLabel(ek)}</span>
                            </div>
                          </td>
                          <td className="px-3 py-2.5 text-[11px] text-[#c4c4c4]">
                            {routeRefs.length === 0 && speechRefs.length === 0 ? (
                              <span className="text-[#737373]">未被路由引用</span>
                            ) : (
                              <div className="flex flex-wrap gap-1">
                                {routeRefs.map((r) => (
                                  <span key={`rt-${r}`} className="rounded bg-[#81ff07]/10 px-1.5 py-0.5 text-[#c4c4c4]">
                                    路由：{r}
                                  </span>
                                ))}
                                {speechRefs.map((s) => (
                                  <span key={`sc-${s}`} className="rounded bg-violet-500/15 px-1.5 py-0.5 text-violet-200">
                                    话术：{s}
                                  </span>
                                ))}
                              </div>
                            )}
                          </td>
                          <td className="px-3 py-2.5">
                            <div className="flex flex-wrap items-center gap-1.5">
                              <span className="text-emerald-300">
                                {v.enabled === false ? '已停用' : formatStatusLabel(v.status ?? 'enabled')}
                              </span>
                              {hasAnchor && (
                                <span className="rounded-full border border-teal-400/35 bg-teal-500/15 px-2 py-0.5 text-[10px] text-teal-200">
                                  已备本地断网兜底
                                </span>
                              )}
                            </div>
                          </td>
                          <td className="px-3 py-2.5 text-right">
                            {grantActive ? (
                              <button
                                type="button"
                                disabled={isLoadingPreview}
                                onClick={() => void handleOpsVoicePreview(v)}
                                className={`rounded-lg border px-2.5 py-1 text-[11px] font-medium disabled:opacity-50 ${
                                  isPlayingPreview
                                    ? 'border-amber-400/40 bg-amber-500/20 text-amber-100'
                                    : 'border-[#81ff07]/40 bg-[#81ff07]/10 text-[#c4c4c4] hover:brightness-105/25'
                                }`}
                              >
                                {isLoadingPreview ? '合成中...' : isPlayingPreview ? '停止试听' : '带水印试听'}
                              </button>
                            ) : (
                              <div className="inline-flex flex-col items-end gap-0.5">
                                <button
                                  type="button"
                                  disabled
                                  className="cursor-not-allowed rounded-lg border border-white/[0.09] bg-white/[0.04] px-2.5 py-1 text-[11px] text-[#737373]"
                                >
                                  带水印试听
                                </button>
                                <span className="text-[10px] text-amber-300/80">请先输入 4 小时排障授权码</span>
                              </div>
                            )}
                          </td>
                        </tr>
                      )
                    })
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
