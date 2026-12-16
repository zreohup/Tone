import { useCallback, useEffect, useState } from 'react'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { fetchDiagIncidents, runDiagProbes } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { DiagIncident, DiagProbeResult } from '../../lib/types'

const PROBE_LABELS: Record<string, string> = {
  pg: 'PostgreSQL 与分区',
  redis: 'Redis 缓存总线',
  esl: 'FreeSWITCH ESL',
  ort: '推理引擎运行池',
  disk: '录音存储与磁盘',
  outbox: 'Outbox 异步队列',
  dsbot: '协同网关与运维群',
  cloud_gw: '模型路由网关',
}

function statusPillClass(status: string): string {
  switch (status) {
    case 'ok':
    case 'resolved':
      return 'border-emerald-400/40 bg-emerald-500/15 text-emerald-300'
    case 'warn':
      return 'border-amber-400/40 bg-amber-500/15 text-amber-300'
    case 'critical':
    case 'open':
      return 'border-rose-400/40 bg-rose-500/15 text-rose-300'
    default:
      return 'border-white/15 bg-white/[0.06] text-slate-300'
  }
}

function formatUtcTimestamp(raw?: string): string {
  if (!raw) return '-'
  const d = new Date(raw)
  if (Number.isNaN(d.getTime())) return raw
  return d.toISOString().replace('T', ' ').replace(/\.\d{3}Z$/, ' UTC')
}

export function DiagPage() {
  const { navigate, notify, setTargetCollabRoomId, diagRefreshTick } = useAppStore()
  const [statusFilter, setStatusFilter] = useState<'open' | 'resolved' | 'all'>('open')
  const [probes, setProbes] = useState<DiagProbeResult[]>([])
  const [incidents, setIncidents] = useState<DiagIncident[]>([])
  const [diagGroupId, setDiagGroupId] = useState('')
  const [lastCheckedAt, setLastCheckedAt] = useState('')
  const [loading, setLoading] = useState(false)
  const [loadError, setLoadError] = useState('')
  const [expandedIds, setExpandedIds] = useState<Record<string, boolean>>({})

  const loadDiag = useCallback(
    async (status: 'open' | 'resolved' | 'all') => {
      setLoading(true)
      setLoadError('')
      try {
        const res = await fetchDiagIncidents(status)
        setIncidents(Array.isArray(res.incidents) ? res.incidents : [])
        setProbes(Array.isArray(res.probes) ? res.probes : [])
        if (res.diag_group_id) setDiagGroupId(res.diag_group_id)
        if (res.last_checked_at) setLastCheckedAt(res.last_checked_at)
      } catch (err) {
        setLoadError(err instanceof Error ? err.message : '自检故障台账加载失败')
      } finally {
        setLoading(false)
      }
    },
    [],
  )

  useEffect(() => {
    void loadDiag(statusFilter)
  }, [statusFilter, diagRefreshTick, loadDiag])

  const handleRunProbes = async () => {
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
        notify('全量自检全部通过', '8 项核心运行探针均处于健康状态', 'success')
      }
    } catch (err) {
      notify('执行全量自检失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
      throw err
    }
  }

  const toggleExpand = (id: string) => {
    setExpandedIds((prev) => ({ ...prev, [id]: !prev[id] }))
  }

  const jumpToCollabGroup = () => {
    setTargetCollabRoomId(diagGroupId || 'grp_sys_diag')
    navigate('/workspace/collab')
  }

  return (
    <div data-testid="page-p4-6-diag" className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-base font-semibold text-white">系统自检与故障运维看板</h1>
          <p className="text-xs text-slate-400">
            服务端核心探针巡检 · 终端异常静默上报 · 15 分钟防风暴聚合 · 最近巡检：{formatUtcTimestamp(lastCheckedAt)}
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-3">
          <GlassSelect
            label="故障状态筛选"
            value={statusFilter}
            onValueChange={(v) => setStatusFilter((v as 'open' | 'resolved' | 'all') ?? 'open')}
            options={[
              { value: 'open', label: '未恢复告警 (open)' },
              { value: 'resolved', label: '已自愈恢复 (resolved)' },
              { value: 'all', label: '全部故障记录 (all)' },
            ]}
            className="w-52"
          />

          <button
            type="button"
            onClick={jumpToCollabGroup}
            className="h-10 rounded-full border border-sky-400/40 bg-sky-500/15 px-4 text-xs font-medium text-sky-200 hover:bg-sky-500/25"
          >
            前往协同运维群
          </button>

          <GlassActionButton
            size="md"
            material="tinted"
            className="bg-emerald-600 text-white"
            pendingLabel="全量自检中"
            successLabel="自检已完成"
            resetAfter={1200}
            onAction={handleRunProbes}
          >
            立即执行全量自检
          </GlassActionButton>
        </div>
      </div>

      <section className="rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="mb-3 flex items-center justify-between text-xs">
          <h2 className="font-semibold text-white">核心运行探针健康度（{probes.length} 项）</h2>
          <span className="text-slate-400">每 60 秒自动巡检并触发自愈闭环</span>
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
                  <div className="font-semibold text-white">
                    {PROBE_LABELS[probe.name] ?? probe.name}
                    <span className="ml-1.5 font-mono text-[11px] text-slate-400">{probe.name}</span>
                  </div>
                  <span className={`rounded-full border px-2 py-0.5 text-[11px] font-medium ${statusPillClass(probe.status)}`}>
                    {probe.status}
                  </span>
                </div>
                <div className="mt-2 flex items-center justify-between text-[11px] text-slate-400">
                  <span className="tabular-nums font-mono">延迟 {probe.latency_ms} ms</span>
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
              return (
                <article
                  key={inc.id}
                  className="rounded-xl border border-white/10 bg-slate-950/60 p-3.5 text-xs"
                >
                  <div className="flex flex-wrap items-start justify-between gap-3">
                    <div className="space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className={`rounded-full border px-2 py-0.5 text-[11px] font-medium ${statusPillClass(inc.severity)}`}>
                          {inc.severity}
                        </span>
                        <span className={`rounded-full border px-2 py-0.5 text-[11px] font-medium ${statusPillClass(inc.status)}`}>
                          {inc.status === 'resolved' ? 'resolved 已自愈' : 'open 告警中'}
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

                    <div className="flex shrink-0 items-center gap-2">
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
                      客户端 IP：<span className="font-mono text-slate-200">{inc.client_ip || inc.node_or_host || '-'}</span>
                    </div>
                    <div>
                      设备码与指纹：
                      <span className="font-mono text-slate-200">
                        {inc.device_id || inc.node_or_host || '-'} · {inc.fp_prefix || '-'}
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
    </div>
  )
}
