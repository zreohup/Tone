import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useGlassEnv } from '../../components/controls-gate'
import { CapacityBand } from '../../components/capacity'
import { DotMatrixCheck, type DotCheckItem, type DotCheckStatus } from '../../components/dot-check'
import { formatUserError } from '../../err/biz-err'
import { apiFetch } from '../../lib/bridge'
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
  voice_engine: '语音引擎链路',
  speech: '语音引擎链路',
  local_omni: '本地原生全模态语音',
  trunk: '中继线路探测',
  sip: '中继信令链路',
}

function voiceEngineModeLabel(raw?: string): string {
  switch ((raw ?? '').trim().toLowerCase()) {
    case 'local_omni_native':
    case 'local_omni':
    case 'native_audio':
      return '全模态直通'
    case 'local_omni_hybrid':
    case 'hybrid_tts':
      return '音色联动'
    case 'local_cascade':
    case 'cascade':
      return '级联保底'
    case 'cloud_realtime':
    case 'cloud_rt':
      return '云端实时'
    default:
      return ''
  }
}

function sanitizeProbeDetail(raw?: string): string {
  if (!raw) return '运行正常'
  return raw
    .replace(/\blocal_omni_native\b/gi, '全模态直通')
    .replace(/\blocal_omni_hybrid\b/gi, '音色联动')
    .replace(/\blocal_omni\b/gi, '本地原生全模态语音')
    .replace(/\blocal_cascade\b/gi, '级联保底')
    .replace(/\bcloud_realtime\b/gi, '云端实时')
    .replace(/\bws_realtime\b/gi, '实时双向流')
    .replace(/\bhttp_audio\b/gi, '音频分段直入')
    .replace(/\bhybrid_tts\b/gi, '音色联动')
    .replace(/\bnative_audio\b/gi, '原生音频直出')
}

function mapProbeToDotStatus(status?: string): DotCheckStatus {
  if (status === 'ok') return 'ok'
  if (status === 'warn') return 'warn'
  if (status === 'critical' || status === 'error' || status === 'err') return 'err'
  return 'idle'
}

function statusPillClass(status: string): string {
  switch (status) {
    case 'ok':
    case 'resolved':
      return 'border-emerald-400/40 bg-emerald-500/15 text-emerald-300'
    case 'acked':
      return 'border-[#81ff07]/40 bg-[#81ff07]/10 text-[#81ff07]'
    case 'warn':
      return 'border-amber-400/40 bg-amber-500/15 text-amber-300'
    case 'critical':
    case 'open':
      return 'border-rose-400/40 bg-rose-500/15 text-rose-300'
    default:
      return 'border-white/[0.16] bg-white/[0.06] text-[#c4c4c4]'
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
  const { meta, session, wsConnected, seatState, navigate, notify, setTargetCollabRoomId, diagRefreshTick } = useAppStore()
  const { fallbackActive } = useGlassEnv()
  const [statusFilter, setStatusFilter] = useState<'open' | 'acked' | 'resolved' | 'all'>('open')
  const [probes, setProbes] = useState<DiagProbeResult[]>([])
  const [voiceEngineMode, setVoiceEngineMode] = useState('')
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
      const resExt = res as typeof res & {
        voice_engine_mode?: string
        engine_mode?: string
        speech_mode?: string
      }
      setIncidents(Array.isArray(res.incidents) ? res.incidents : [])
      setProbes(Array.isArray(res.probes) ? res.probes : [])
      const directMode = resExt.voice_engine_mode ?? resExt.engine_mode ?? resExt.speech_mode ?? ''
      if (directMode) setVoiceEngineMode(directMode)
      if (res.diag_group_id) setDiagGroupId(res.diag_group_id)
      if (res.last_checked_at) setLastCheckedAt(res.last_checked_at)
      setSilencedUntil(res.silenced_until ?? '')
      try {
        const adminDiag = await apiFetch<{
          probes?: DiagProbeResult[]
          voice_engine_mode?: string
          engine_mode?: string
          speech_mode?: string
          checked_at?: string
        }>('GET', '/api/v1/admin/diag', undefined, true)
        if (!mountedRef.current || !adminDiag) return
        const mode = adminDiag.voice_engine_mode ?? adminDiag.engine_mode ?? adminDiag.speech_mode ?? ''
        if (mode) setVoiceEngineMode(mode)
        if (Array.isArray(adminDiag.probes) && adminDiag.probes.length > 0 && (!res.probes || res.probes.length === 0)) {
          setProbes(adminDiag.probes)
        }
        if (adminDiag.checked_at && !res.last_checked_at) {
          setLastCheckedAt(adminDiag.checked_at)
        }
      } catch {
        // /api/v1/admin/diag is optional when served solely by /api/v1/diag/incidents
      }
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
      const resExt = res as typeof res & {
        voice_engine_mode?: string
        engine_mode?: string
        speech_mode?: string
      }
      if (Array.isArray(res.probes)) {
        setProbes(res.probes)
      }
      const runMode = resExt.voice_engine_mode ?? resExt.engine_mode ?? resExt.speech_mode ?? ''
      if (runMode) setVoiceEngineMode(runMode)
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

  const dotItems = useMemo<DotCheckItem[]>(() => {
    const byName = new Map<string, DiagProbeResult>()
    for (const p of probes) {
      byName.set(p.name, p)
    }
    const signalProbe = byName.get('esl') ?? byName.get('pg') ?? byName.get('redis')
    const speechProbe = byName.get('voice_engine') ?? byName.get('speech') ?? byName.get('local_omni') ?? byName.get('ort') ?? byName.get('cloud_gw')
    const trunkProbe = byName.get('trunk') ?? byName.get('sip') ?? byName.get('esl')
    const seatProbe = byName.get('dsbot') ?? byName.get('outbox')

    const inferredModeLabel =
      voiceEngineModeLabel(voiceEngineMode) ||
      voiceEngineModeLabel(speechProbe?.detail) ||
      (speechProbe?.name === 'local_omni'
        ? '全模态直通'
        : speechProbe?.name === 'cloud_gw'
          ? '云端实时'
          : speechProbe?.name === 'ort'
            ? '级联保底'
            : session?.edition === 'cloud'
              ? '云端实时'
              : '级联保底')

    const seatLabel =
      seatState === 'active_ready'
        ? '当班就绪'
        : seatState === 'standby_queued'
          ? '值守待命'
          : seatState === 'away_locked'
            ? '暂离锁定'
            : '离线未签入'

    const checkOr = (st: DotCheckStatus): DotCheckStatus => (runningProbes ? 'checking' : st)

    return [
      {
        id: 'cert',
        label: '节点证书',
        detail: meta?.certPinned ? '节点指纹已固定' : '等待核验节点证书',
        status: checkOr(meta?.certPinned ? 'ok' : 'warn'),
      },
      {
        id: 'signal',
        label: '信令通道',
        detail: signalProbe
          ? sanitizeProbeDetail(signalProbe.detail)
          : wsConnected
            ? '实时通道已连通'
            : '等待建立信令连接',
        status: checkOr(signalProbe ? mapProbeToDotStatus(signalProbe.status) : wsConnected ? 'ok' : 'warn'),
        latencyMs: signalProbe?.latency_ms,
      },
      {
        id: 'key',
        label: '本机密钥',
        detail: session?.deviceId
          ? session.deviceKind === 'vdi_ephemeral'
            ? '临时会话保护中'
            : '终端签名密钥就绪'
          : '等待终端密钥校验',
        status: checkOr(session?.deviceId ? 'ok' : 'idle'),
      },
      {
        id: 'speech',
        label: '语音引擎',
        detail: speechProbe
          ? `${inferredModeLabel} · ${sanitizeProbeDetail(speechProbe.detail)}`
          : inferredModeLabel,
        status: checkOr(speechProbe ? mapProbeToDotStatus(speechProbe.status) : loading ? 'checking' : 'idle'),
        latencyMs: speechProbe?.latency_ms,
      },
      {
        id: 'trunk',
        label: '中继线路',
        detail: trunkProbe ? sanitizeProbeDetail(trunkProbe.detail) : '待探测外线网关',
        status: checkOr(trunkProbe ? mapProbeToDotStatus(trunkProbe.status) : loading ? 'checking' : 'idle'),
        latencyMs: trunkProbe?.latency_ms,
      },
      {
        id: 'seat',
        label: '当班席位',
        detail: seatProbe ? `${seatLabel} · ${sanitizeProbeDetail(seatProbe.detail)}` : seatLabel,
        status: checkOr(
          seatProbe
            ? mapProbeToDotStatus(seatProbe.status)
            : seatState === 'active_ready' || seatState === 'standby_queued'
              ? 'ok'
              : 'warn',
        ),
        latencyMs: seatProbe?.latency_ms,
      },
    ]
  }, [probes, voiceEngineMode, meta?.certPinned, wsConnected, session?.deviceId, session?.deviceKind, session?.edition, seatState, runningProbes, loading])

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
          <p className="text-xs text-[#9b9b9b]">
            服务端核心探针巡检 · 终端异常静默上报 · 防风暴聚合 · 最近巡检：{formatUtcTimestamp(lastCheckedAt)}
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2.5">
          <select
            aria-label="故障状态筛选"
            value={statusFilter}
            onChange={(e) => setStatusFilter(e.target.value as 'open' | 'acked' | 'resolved' | 'all')}
            className="h-10 rounded-full border border-white/[0.16] bg-white/[0.06] px-4 text-xs text-white backdrop-blur-md outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
          >
            <option value="open" className="bg-[#171717]">未恢复告警</option>
            <option value="acked" className="bg-[#171717]">已确认告警</option>
            <option value="resolved" className="bg-[#171717]">已关闭恢复</option>
            <option value="all" className="bg-[#171717]">全部故障记录</option>
          </select>

          <button
            type="button"
            onClick={jumpToCollabGroup}
            className="h-10 rounded-full border border-[#81ff07]/40 bg-[#81ff07]/10 px-4 text-xs font-medium text-[#c4c4c4] backdrop-blur-md transition-colors hover:brightness-105/25"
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

      <DotMatrixCheck variant="full" liteMode={fallbackActive} items={dotItems} />

      <CapacityBand liteMode={fallbackActive} />

      <section className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-white/[0.09] bg-[#171717] px-4 py-3 text-xs">
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-semibold text-white">维护静默</span>
          <span className="text-[#9b9b9b]">静默期间故障照常入库，但暂停弹窗告警与运维群推送</span>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {[15, 60, 240].map((mins) => (
            <button
              key={mins}
              type="button"
              disabled={busySilence}
              onClick={() => void handleSilence(mins)}
              className="rounded-full border border-white/[0.16] bg-white/[0.05] px-3 py-1 text-white/85 transition-colors hover:bg-white/[0.12] disabled:opacity-50"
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

      <section className="rounded-2xl border border-white/[0.09] bg-[#171717] p-4">
        <div className="mb-3 flex items-center justify-between text-xs">
          <h2 className="font-semibold text-white">核心运行探针健康度（{probes.length} 项）</h2>
          <span className="text-[#9b9b9b]">每分钟自动巡检并触发自愈闭环</span>
        </div>

        {probes.length === 0 ? (
          <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-4 text-xs text-[#9b9b9b]">
            {loading ? '正在获取探针状态...' : '暂无探针快照，请点击右上角「立即执行全量自检」'}
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4">
            {probes.map((probe) => (
              <div
                key={probe.name}
                className="flex flex-col justify-between rounded-xl border border-white/[0.09] bg-white/[0.04] p-3 text-xs"
              >
                <div className="flex items-center justify-between gap-2">
                  <div className="font-semibold text-white">{PROBE_LABELS[probe.name] ?? probe.name}</div>
                  <span className={`rounded-full border px-2 py-0.5 text-[11px] font-medium ${statusPillClass(probe.status)}`}>
                    {probeStatusText(probe.status)}
                  </span>
                </div>
                <div className="mt-2 flex items-center justify-between text-[11px] text-[#9b9b9b]">
                  <span className="tabular-nums font-mono">延迟 {probe.latency_ms} 毫秒</span>
                  {probe.error_code && <span className="font-mono text-amber-300">{probe.error_code}</span>}
                </div>
                <div className="mt-1.5 truncate text-[11px] text-[#c4c4c4]" title={sanitizeProbeDetail(probe.detail)}>
                  {sanitizeProbeDetail(probe.detail)}
                </div>
              </div>
            ))}
          </div>
        )}
      </section>

      <section className="rounded-2xl border border-white/[0.09] bg-[#171717] p-4">
        <div className="mb-3 flex items-center justify-between text-xs">
          <h2 className="font-semibold text-white">故障事件与终端上报台账（{incidents.length} 条）</h2>
          {loadError && <span className="text-rose-300">{loadError}</span>}
        </div>

        {incidents.length === 0 ? (
          <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-6 text-center text-xs text-[#9b9b9b]">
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
                  className="rounded-xl border border-white/[0.09] bg-white/[0.04] p-3.5 text-xs"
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
                        <span className="font-mono font-semibold text-[#81ff07]">
                          {inc.component} · {inc.error_code}
                        </span>
                        <span className="rounded bg-white/[0.06] px-2 py-0.5 tabular-nums font-mono text-[11px] text-amber-200">
                          累计 {inc.occurrences} 次
                        </span>
                      </div>

                      <div className="text-sm font-medium text-white">{inc.summary}</div>
                      {inc.detail && <div className="text-[#c4c4c4]">{inc.detail}</div>}
                    </div>

                    <div className="flex shrink-0 flex-wrap items-center gap-2">
                      {inc.status === 'open' && (
                        <button
                          type="button"
                          disabled={busy}
                          onClick={() => void handleAck(inc.id, 'ack')}
                          className="rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 px-2.5 py-1 text-[11px] text-[#c4c4c4] hover:brightness-105/25 disabled:opacity-50"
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
                        className="rounded-lg border border-white/[0.16] bg-white/[0.04] px-2.5 py-1 text-[11px] text-white/85 hover:bg-white/[0.1]"
                      >
                        {isOpen ? `收起脱敏日志 (${logs.length})` : `展开脱敏日志 (${logs.length})`}
                      </button>
                      <button
                        type="button"
                        onClick={jumpToCollabGroup}
                        className="rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 px-2.5 py-1 text-[11px] text-[#c4c4c4] hover:brightness-105/25"
                      >
                        前往协同运维群
                      </button>
                    </div>
                  </div>

                  <div className="mt-2.5 grid grid-cols-1 gap-2 border-t border-white/[0.09] pt-2 text-[11px] text-[#9b9b9b] sm:grid-cols-4">
                    <div>
                      最近时间：<span className="font-mono text-white/85">{formatUtcTimestamp(inc.last_seen_at)}</span>
                    </div>
                    <div>
                      客户端地址：<span className="font-mono text-white/85">{inc.client_ip || inc.node_or_host || '—'}</span>
                    </div>
                    <div>
                      设备码与指纹：
                      <span className="font-mono text-white/85">
                        {inc.device_id || inc.node_or_host || '—'} · {inc.fp_prefix || '—'}
                      </span>
                    </div>
                    <div>
                      首次时间：<span className="font-mono text-white/85">{formatUtcTimestamp(inc.first_seen_at)}</span>
                    </div>
                  </div>

                  {isOpen && (
                    <div className="mt-3 space-y-1.5 rounded-lg border border-white/[0.09] bg-[#070b14] p-3 font-mono text-[11px]">
                      {logs.length === 0 ? (
                        <div className="text-[#9b9b9b]">暂无附加脱敏日志条目</div>
                      ) : (
                        logs.map((log, idx) => (
                          <div key={`${inc.id}-log-${idx}`} className="leading-relaxed text-[#c4c4c4]">
                            <span className="text-[#737373]">{log.time_utc}</span>{' '}
                            <span className={log.level === 'error' ? 'text-rose-300' : 'text-amber-300'}>
                              [{log.level}]
                            </span>{' '}
                            {log.source && <span className="text-[#81ff07]">{log.source} </span>}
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

      <section className="space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 className="font-semibold text-white">本机脱敏诊断环形缓冲（{filteredRingLogs.length} 条）</h2>
            <p className="text-[11px] text-[#9b9b9b]">仅管理员可见，自动脱敏凭据与口令，便于按参考编号快速排查</p>
          </div>
          <div className="flex items-center gap-2">
            <input
              aria-label="按参考编号或关键字检索本机诊断日志"
              value={ringQuery}
              onChange={(e) => setRingQuery(e.target.value)}
              className="h-8 w-56 rounded-lg border border-white/[0.09] bg-white/[0.04] px-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
            <button
              type="button"
              onClick={() => setRingLogs(getDiagRingSnapshot())}
              className="rounded-lg border border-white/[0.16] bg-white/[0.05] px-2.5 py-1 text-white/85 hover:bg-white/[0.1]"
            >
              刷新缓冲
            </button>
          </div>
        </div>

        {filteredRingLogs.length === 0 ? (
          <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-4 text-center text-[#9b9b9b]">
            当前终端暂无异常诊断日志
          </div>
        ) : (
          <div className="max-h-56 space-y-1.5 overflow-y-auto rounded-xl border border-white/[0.09] bg-[#070b14] p-3 font-mono text-[11px]">
            {filteredRingLogs.slice().reverse().map((entry, idx) => {
              const reqId = entry.attrs?.request_id || ''
              return (
                <div key={`ring-${idx}`} className="flex items-start justify-between gap-2 border-b border-white/5 pb-1.5 last:border-0">
                  <div className="min-w-0 flex-1 text-[#c4c4c4]">
                    <span className="text-[#737373]">{entry.time_utc}</span>{' '}
                    <span className={entry.level === 'error' ? 'text-rose-300' : 'text-amber-300'}>[{entry.level}]</span>{' '}
                    {entry.source && <span className="text-[#81ff07]">{entry.source} </span>}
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
                    className="shrink-0 rounded border border-white/[0.09] px-2 py-0.5 text-[10px] text-[#c4c4c4] hover:bg-white/[0.08]"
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
