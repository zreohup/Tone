import { useCallback, useEffect, useRef, useState } from 'react'
import { formatUserError } from '../../err/biz-err'
import { getDiagRingSnapshot } from '../../lib/diag'
import { ackDiagIncident, fetchDiagIncidents, runDiagProbes, setDiagSilence } from '../../lib/diag-send'
import { useAppStore } from '../../lib/store'
import type { DiagIncident, DiagLogEntry, DiagProbeResult } from '../../lib/types'

const PROBE_LABELS: Record<string, string> = {
  pg: '数据库与分区存储',
  redis: '内存缓存总线',
  esl: '语音交换控制链路',
  ort: '本地语音检测引擎',
  disk: '录音存储与磁盘空间',
  outbox: '异步消息投递队列',
  dsbot: '协同网关与运维群',
  cloud_gw: '模型路由网关',
}

function statusPillClass(status: string): string {
  switch (status) {
    case 'ok':
    case 'resolved':
      return 'border-emerald-400/40 bg-emerald-500/15 text-emerald-300'
    case 'acked':
      return 'border-sky-400/40 bg-sky-500/15 text-sky-300'
    case 'warn':
      return 'border-amber-400/40 bg-amber-500/15 text-amber-300'
    case 'critical':
    case 'open':
      return 'border-rose-400/40 bg-rose-500/15 text-rose-300'
    default:
      return 'border-white/15 bg-white/[0.06] text-slate-300'
  }
}

function probeStatusText(status: string): string {
  if (status === 'ok') return '健康'
  if (status === 'warn') return '提醒'
  if (status === 'critical') return '严重异常'
  return status || '—'
}

function severityText(sev: string): string {
  if (sev === 'critical') return '严重'
  if (sev === 'warn') return '告警'
  return '提示'
}

function incidentStatusLabel(status: DiagIncident['status']): string {
  if (status === 'resolved') return '已关闭'
  if (status === 'acked') return '已确认'
  return '告警中'
}

function formatUtcTimestamp(raw?: string): string {
  if (!raw) return '—'
  const d = new Date(raw)
  if (Number.isNaN(d.getTime())) return raw
  return d.toISOString().replace('T', ' ').replace(/\.\d{3}Z$/, ' UTC')
}

export function DiagPage() {
  const { navigate, notify, setTargetCollabRoomId, diagRefreshTick } = useAppStore()
  const [statusFilter, setStatusFilter] = useState<'open' | 'acked' | 'resolved' | 'all'>('open')
  const [probes, setProbes] = useState<DiagProbeResult[]>([])
  const [incidents, setIncidents] = useState<DiagIncident[]>([])
  const [ringLogs, setRingLogs] = useState<DiagLogEntry[]>([])
  const [ringQuery, setRingQuery] = useState('')
  const [diagGroupId, setDiagGroupId] = useState('')
  const [lastCheckedAt, setLastCheckedAt] = useState('')
  const [silencedUntil, setSilencedUntil] = useState('')
  const [loading, setLoading] = useState(false)
  const [runningProbes, setRunningProbes] = useState(false)
  const [busySilence, setBusySilence] = useState(false)
  const [busyIncidentId, setBusyIncidentId] = useState('')
  const [loadError, setLoadError] = useState('')
  const [expandedIds, setExpandedIds] = useState<Record<string, boolean>>({})
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const loadDiag = useCallback(async (status: 'open' | 'acked' | 'resolved' | 'all') => {
    if (!mountedRef.current) return
    setLoading(true)
    setLoadError('')
    setRingLogs(getDiagRingSnapshot())
    try {
      const res = await fetchDiagIncidents(status)
      if (!mountedRef.current) return
      setIncidents(Array.isArray(res.incidents) ? res.incidents : [])
      setProbes(Array.isArray(res.probes) ? res.probes : [])
      if (res.diag_group_id) setDiagGroupId(res.diag_group_id)
      if (res.last_checked_at) setLastCheckedAt(res.last_checked_at)
      setSilencedUntil(res.silenced_until ?? '')
    } catch (err) {
      if (mountedRef.current) {
        setLoadError(formatUserError(err, '自检故障台账加载失败，请稍后重试'))
      }
    } finally {
      if (mountedRef.current) {
        setLoading(false)
      }
    }
  }, [])

  useEffect(() => {
    void loadDiag(statusFilter)
  }, [statusFilter, diagRefreshTick, loadDiag])

  const handleRunProbes = async () => {
    setRunningProbes(true)
    try {
      const res = await runDiagProbes()
      if (Array.isArray(res.probes)) {
        setProbes(res.probes)
      }
      if (res.checked_at) setLastCheckedAt(res.checked_at)
      if (res.diag_group_id) setDiagGroupId(res.diag_group_id)
      await loadDiag(statusFilter)
      const criticalCount = (res.probes ?? []).filter((p) => p.status === 'critical').length
      const warnCount = (res.probes ?? []).filter((p) => p.status === 'warn').length
      if (criticalCount > 0) {
        notify('全量自检发现严重异常', `发现 ${criticalCount} 项严重故障与 ${warnCount} 项告警`, 'error')
      } else if (warnCount > 0) {
        notify('全量自检完成', `发现 ${warnCount} 项提醒，已同步归档`, 'info')
      } else {
        notify('全量自检全部通过', '核心运行探针均处于健康状态', 'success')
      }
    } catch (err) {
      notify('执行全量自检失败', formatUserError(err, '全量自检请求未通过，请稍后重试'), 'error')
    } finally {
      setRunningProbes(false)
    }
  }

  const handleSilence = async (minutes: number) => {
    setBusySilence(true)
    try {
      const res = await setDiagSilence(minutes)
      setSilencedUntil(res.silenced ? res.silenced_until : '')
      notify(
        res.silenced ? '维护静默已生效' : '维护静默已解除',
        res.silenced ? `静默至 ${formatUtcTimestamp(res.silenced_until)}` : '已恢复实时弹窗与协同群推送',
        'success',
      )
    } catch (err) {
      notify('维护静默设置失败', formatUserError(err, '需要管理员权限方可调整维护静默'), 'error')
    } finally {
      setBusySilence(false)
    }
  }

  const handleAck = async (incidentId: string, action: 'ack' | 'resolve') => {
    setBusyIncidentId(incidentId)
    try {
      const res = await ackDiagIncident(incidentId, action)
      setIncidents((prev) =>
        prev.map((item) => (item.id === incidentId ? { ...item, ...res.incident, status: res.status } : item)),
      )
      notify(
        action === 'ack' ? '故障已确认静默' : '故障已标记关闭',
        `记录 ${incidentId} 状态已更新为${incidentStatusLabel(res.status)}`,
        'success',
      )
    } catch (err) {
      notify('更新故障状态失败', formatUserError(err, '无法更新故障处理状态，请稍后重试'), 'error')
    } finally {
      setBusyIncidentId('')
    }
  }

  const toggleExpand = (id: string) => {
    setExpandedIds((prev) => ({ ...prev, [id]: !prev[id] }))
  }

  const jumpToCollabGroup = () => {
    if (diagGroupId) {
      setTargetCollabRoomId(diagGroupId)
    }
    navigate('/workspace/collab')
  }

  const silenceActive = Boolean(silencedUntil && new Date(silencedUntil).getTime() > Date.now())
  const filteredRingLogs = ringLogs.filter(
    (entry) =>
      !ringQuery.trim() ||
      entry.message.toLowerCase().includes(ringQuery.trim().toLowerCase()) ||
      (entry.source ?? '').toLowerCase().includes(ringQuery.trim().toLowerCase()) ||
      Object.values(entry.attrs ?? {}).some((v) => v.toLowerCase().includes(ringQuery.trim().toLowerCase())),
  )

  return (
    <div data-testid="page-p4-6-diag" className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-base font-semibold text-white">系统自检与故障运维看板</h1>
          <p className="text-xs text-slate-400">
            服务端核心探针巡检 · 终端异常静默上报 · 防风暴聚合 · 最近巡检：{formatUtcTimestamp(lastCheckedAt)}
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2.5">
          <select
            aria-label="故障状态筛选"
            value={statusFilter}
            onChange={(e) => setStatusFilter(e.target.value as 'open' | 'acked' | 'resolved' | 'all')}
            className="h-10 rounded-full border border-white/15 bg-white/[0.06] px-4 text-xs text-slate-100 backdrop-blur-md outline-none focus:border-sky-400"
          >
            <option value="open" className="bg-[#0d1424]">未恢复告警</option>
            <option value="acked" className="bg-[#0d1424]">已确认告警</option>
            <option value="resolved" className="bg-[#0d1424]">已关闭恢复</option>
            <option value="all" className="bg-[#0d1424]">全部故障记录</option>
          </select>

          <button
            type="button"
            onClick={jumpToCollabGroup}
            className="h-10 rounded-full border border-sky-400/40 bg-sky-500/15 px-4 text-xs font-medium text-sky-200 backdrop-blur-md transition-colors hover:bg-sky-500/25"
          >
            前往协同运维群
          </button>

          <button
            type="button"
            disabled={runningProbes}
            onClick={() => void handleRunProbes()}
            className="h-10 rounded-full border border-emerald-400/40 bg-emerald-600/90 px-4 text-xs font-medium text-white backdrop-blur-md transition-colors hover:bg-emerald-500 disabled:opacity-50"
          >
            {runningProbes ? '全量自检中' : '立即执行全量自检'}
          </button>
        </div>
      </div>

      <section className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-white/10 bg-[#0d1424] px-4 py-3 text-xs">
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-semibold text-white">维护静默</span>
          <span className="text-slate-400">静默期间故障照常入库，但暂停弹窗告警与运维群推送</span>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {[15, 60, 240].map((mins) => (
            <button
              key={mins}
              type="button"
              disabled={busySilence}
              onClick={() => void handleSilence(mins)}
              className="rounded-full border border-white/15 bg-white/[0.05] px-3 py-1 text-slate-200 transition-colors hover:bg-white/[0.12] disabled:opacity-50"
            >
              {mins}分钟
            </button>
          ))}
          <button
            type="button"
            disabled={busySilence || !silenceActive}
            onClick={() => void handleSilence(0)}
            className="rounded-full border border-amber-400/40 bg-amber-500/15 px-3 py-1 text-amber-200 transition-colors hover:bg-amber-500/25 disabled:opacity-40"
          >
            解除静默
          </button>
        </div>
      </section>

      {silenceActive && (
        <div
          data-testid="diag-silence-banner"
          role="status"
          className="flex items-center justify-between rounded-xl border border-amber-400/40 bg-amber-500/15 px-4 py-2 text-xs text-amber-200"
        >
          <span>当前处于维护静默窗口，截止时间：{formatUtcTimestamp(silencedUntil)}</span>
          <button
            type="button"
            disabled={busySilence}
            onClick={() => void handleSilence(0)}
            className="rounded-full border border-amber-300/40 px-2.5 py-0.5 text-[11px] hover:bg-amber-500/25"
          >
            立即解除
          </button>
        </div>
      )}

      <section className="rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="mb-3 flex items-center justify-between text-xs">
          <h2 className="font-semibold text-white">核心运行探针健康度（{probes.length} 项）</h2>
          <span className="text-slate-400">每分钟自动巡检并触发自愈闭环</span>
        </div>

        {probes.length === 0 ? (
          <div className="rounded-xl border border-white/10 bg-white/[0.02] p-4 text-xs text-slate-400">
            {loading ? '正在获取探针状态...' : '暂无探针快照，请点击右上角「立即执行全量自检」'}
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4">
            {probes.map((probe) => (
              <div
                key={probe.name}
                className="flex flex-col justify-between rounded-xl border border-white/10 bg-slate-950/60 p-3 text-xs"
              >
                <div className="flex items-center justify-between gap-2">
                  <div className="font-semibold text-white">{PROBE_LABELS[probe.name] ?? probe.name}</div>
                  <span className={`rounded-full border px-2 py-0.5 text-[11px] font-medium ${statusPillClass(probe.status)}`}>
                    {probeStatusText(probe.status)}
                  </span>
                </div>
                <div className="mt-2 flex items-center justify-between text-[11px] text-slate-400">
                  <span className="tabular-nums font-mono">延迟 {probe.latency_ms} 毫秒</span>
                  {probe.error_code && <span className="font-mono text-amber-300">{probe.error_code}</span>}
                </div>
                <div className="mt-1.5 truncate text-[11px] text-slate-300" title={probe.detail}>
                  {probe.detail || '运行正常'}
                </div>
              </div>
            ))}
          </div>
        )}
      </section>

      <section className="rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="mb-3 flex items-center justify-between text-xs">
          <h2 className="font-semibold text-white">故障事件与终端上报台账（{incidents.length} 条）</h2>
          {loadError && <span className="text-rose-300">{loadError}</span>}
        </div>

        {incidents.length === 0 ? (
          <div className="rounded-xl border border-white/10 bg-white/[0.02] p-6 text-center text-xs text-slate-400">
            {loading ? '正在加载故障记录...' : '当前筛选条件下暂无故障事件'}
          </div>
        ) : (
          <div className="space-y-3">
            {incidents.map((inc) => {
              const isOpen = Boolean(expandedIds[inc.id])
              const logs = Array.isArray(inc.logs) ? inc.logs : []
              const busy = busyIncidentId === inc.id
              return (
                <article
                  key={inc.id}
                  className="rounded-xl border border-white/10 bg-slate-950/60 p-3.5 text-xs"
                >
                  <div className="flex flex-wrap items-start justify-between gap-3">
                    <div className="space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className={`rounded-full border px-2 py-0.5 text-[11px] font-medium ${statusPillClass(inc.severity)}`}>
                          {severityText(inc.severity)}
                        </span>
                        <span
                          data-testid={`incident-status-${inc.id}`}
                          className={`rounded-full border px-2 py-0.5 text-[11px] font-medium ${statusPillClass(inc.status)}`}
                        >
                          {incidentStatusLabel(inc.status)}
                        </span>
                        <span className="font-mono font-semibold text-sky-300">
                          {inc.component} · {inc.error_code}
                        </span>
                        <span className="rounded bg-white/[0.06] px-2 py-0.5 tabular-nums font-mono text-[11px] text-amber-200">
                          累计 {inc.occurrences} 次
                        </span>
                      </div>

                      <div className="text-sm font-medium text-white">{inc.summary}</div>
                      {inc.detail && <div className="text-slate-300">{inc.detail}</div>}
                    </div>

                    <div className="flex shrink-0 flex-wrap items-center gap-2">
                      {inc.status === 'open' && (
                        <button
                          type="button"
                          disabled={busy}
                          onClick={() => void handleAck(inc.id, 'ack')}
                          className="rounded-lg border border-sky-400/40 bg-sky-500/15 px-2.5 py-1 text-[11px] text-sky-200 hover:bg-sky-500/25 disabled:opacity-50"
                        >
                          确认静默
                        </button>
                      )}
                      {inc.status !== 'resolved' && (
                        <button
                          type="button"
                          disabled={busy}
                          onClick={() => void handleAck(inc.id, 'resolve')}
                          className="rounded-lg border border-emerald-400/40 bg-emerald-500/15 px-2.5 py-1 text-[11px] text-emerald-200 hover:bg-emerald-500/25 disabled:opacity-50"
                        >
                          标记关闭
                        </button>
                      )}
                      <button
                        type="button"
                        onClick={() => toggleExpand(inc.id)}
                        className="rounded-lg border border-white/15 bg-white/[0.04] px-2.5 py-1 text-[11px] text-slate-200 hover:bg-white/[0.1]"
                      >
                        {isOpen ? `收起脱敏日志 (${logs.length})` : `展开脱敏日志 (${logs.length})`}
                      </button>
                      <button
                        type="button"
                        onClick={jumpToCollabGroup}
                        className="rounded-lg border border-sky-400/40 bg-sky-500/15 px-2.5 py-1 text-[11px] text-sky-200 hover:bg-sky-500/25"
                      >
                        前往协同运维群
                      </button>
                    </div>
                  </div>

                  <div className="mt-2.5 grid grid-cols-1 gap-2 border-t border-white/10 pt-2 text-[11px] text-slate-400 sm:grid-cols-4">
                    <div>
                      最近时间：<span className="font-mono text-slate-200">{formatUtcTimestamp(inc.last_seen_at)}</span>
                    </div>
                    <div>
                      客户端地址：<span className="font-mono text-slate-200">{inc.client_ip || inc.node_or_host || '—'}</span>
                    </div>
                    <div>
                      设备码与指纹：
                      <span className="font-mono text-slate-200">
                        {inc.device_id || inc.node_or_host || '—'} · {inc.fp_prefix || '—'}
                      </span>
                    </div>
                    <div>
                      首次时间：<span className="font-mono text-slate-200">{formatUtcTimestamp(inc.first_seen_at)}</span>
                    </div>
                  </div>

                  {isOpen && (
                    <div className="mt-3 space-y-1.5 rounded-lg border border-white/10 bg-[#070b14] p-3 font-mono text-[11px]">
                      {logs.length === 0 ? (
                        <div className="text-slate-400">暂无附加脱敏日志条目</div>
                      ) : (
                        logs.map((log, idx) => (
                          <div key={`${inc.id}-log-${idx}`} className="leading-relaxed text-slate-300">
                            <span className="text-slate-500">{log.time_utc}</span>{' '}
                            <span className={log.level === 'error' ? 'text-rose-300' : 'text-amber-300'}>
                              [{log.level}]
                            </span>{' '}
                            {log.source && <span className="text-sky-300">{log.source} </span>}
                            <span>{log.message}</span>
                          </div>
                        ))
                      )}
                    </div>
                  )}
                </article>
              )
            })}
          </div>
        )}
      </section>

      <section className="space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 className="font-semibold text-white">本机脱敏诊断环形缓冲（{filteredRingLogs.length} 条）</h2>
            <p className="text-[11px] text-slate-400">仅管理员可见，自动脱敏凭据与口令，便于按参考编号快速排查</p>
          </div>
          <div className="flex items-center gap-2">
            <input
              aria-label="按参考编号或关键字检索本机诊断日志"
              value={ringQuery}
              onChange={(e) => setRingQuery(e.target.value)}
              className="h-8 w-56 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 text-white outline-none focus:border-sky-400"
            />
            <button
              type="button"
              onClick={() => setRingLogs(getDiagRingSnapshot())}
              className="rounded-lg border border-white/15 bg-white/[0.05] px-2.5 py-1 text-slate-200 hover:bg-white/[0.1]"
            >
              刷新缓冲
            </button>
          </div>
        </div>

        {filteredRingLogs.length === 0 ? (
          <div className="rounded-xl border border-white/10 bg-white/[0.02] p-4 text-center text-slate-400">
            当前终端暂无异常诊断日志
          </div>
        ) : (
          <div className="max-h-56 space-y-1.5 overflow-y-auto rounded-xl border border-white/10 bg-[#070b14] p-3 font-mono text-[11px]">
            {filteredRingLogs.slice().reverse().map((entry, idx) => {
              const reqId = entry.attrs?.request_id || ''
              return (
                <div key={`ring-${idx}`} className="flex items-start justify-between gap-2 border-b border-white/5 pb-1.5 last:border-0">
                  <div className="min-w-0 flex-1 text-slate-300">
                    <span className="text-slate-500">{entry.time_utc}</span>{' '}
                    <span className={entry.level === 'error' ? 'text-rose-300' : 'text-amber-300'}>[{entry.level}]</span>{' '}
                    {entry.source && <span className="text-sky-300">{entry.source} </span>}
                    <span>{entry.message}</span>
                    {reqId && <span className="ml-2 text-emerald-300">参考号 {reqId}</span>}
                  </div>
                  <button
                    type="button"
                    onClick={() => {
                      const summary = `${entry.time_utc} [${entry.level}] ${entry.source || ''} ${entry.message}${reqId ? ` (ref=${reqId})` : ''}`
                      void navigator.clipboard?.writeText(summary)
                      notify('已复制诊断摘要', reqId ? `参考编号 ${reqId}` : '可粘贴提交技术支持', 'info')
                    }}
                    className="shrink-0 rounded border border-white/10 px-2 py-0.5 text-[10px] text-slate-300 hover:bg-white/[0.08]"
                  >
                    复制
                  </button>
                </div>
              )
            })}
          </div>
        )}
      </section>
    </div>
  )
}
