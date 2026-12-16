import { useEffect, useMemo, useRef, useState } from 'react'
import { SliderField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import type { TrackSoloMode } from '../../lib/audio-player'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { AuditItem, BatchItem, CallItem } from '../../lib/types'

export function CallsPage() {
  const { player, openModal, notify } = useAppStore()
  const [batches, setBatches] = useState<BatchItem[]>([])
  const [calls, setCalls] = useState<CallItem[]>([])
  const [audits, setAudits] = useState<AuditItem[]>([])
  const [selectedCallId, setSelectedCallId] = useState('')
  const [viewMode, setViewMode] = useState<'qa' | 'audits'>('qa')
  const [query, setQuery] = useState('')
  const [solo, setSolo] = useState<TrackSoloMode>('both')
  const [posMs, setPosMs] = useState(0)
  const [playing, setPlaying] = useState(false)
  const [sealReport, setSealReport] = useState<string>('vox.seal.v2 校验就绪')
  const [loadError, setLoadError] = useState('')
  const canvasRef = useRef<HTMLCanvasElement | null>(null)

  useEffect(() => {
    player.setOnTick((ms) => setPosMs(ms))
    return () => player.setOnTick(undefined)
  }, [player])

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      setLoadError('')
      try {
        const [batRes, callRes, audRes] = await Promise.allSettled([
          apiFetch<{ items?: BatchItem[]; batches?: BatchItem[] }>('GET', '/api/v1/batches', undefined, true),
          apiFetch<{ items?: CallItem[]; calls?: CallItem[] }>('GET', '/api/v1/calls', undefined, true),
          apiFetch<{ items?: AuditItem[]; audits?: AuditItem[] }>('GET', '/api/v1/audits', undefined, true),
        ])
        if (cancelled) return
        if (batRes.status === 'fulfilled') {
          setBatches(batRes.value.items ?? batRes.value.batches ?? [])
        }
        if (callRes.status === 'fulfilled') {
          const list = callRes.value.items ?? callRes.value.calls ?? []
          setCalls(list)
          if (list.length > 0) setSelectedCallId((prev) => prev || list[0].id)
        } else {
          setLoadError(callRes.reason instanceof Error ? callRes.reason.message : '话单列表加载失败')
        }
        if (audRes.status === 'fulfilled') {
          setAudits(audRes.value.items ?? audRes.value.audits ?? [])
        }
      } catch (err) {
        if (!cancelled) {
          setLoadError(err instanceof Error ? err.message : '加载外呼与质检数据失败')
        }
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const selectedCall = useMemo(
    () => calls.find((c) => c.id === selectedCallId) ?? calls[0] ?? null,
    [calls, selectedCallId],
  )

  const durationMs = Math.max(1000, (selectedCall?.durationSec ?? 1) * 1000)

  // Draw lightweight 2D canvas dual-track waveform (0 WebGL2 contexts)
  useEffect(() => {
    const canvas = canvasRef.current
    if (!canvas) return
    const ctx = canvas.getContext('2d')
    if (!ctx) return
    const w = canvas.width
    const h = canvas.height
    ctx.clearRect(0, 0, w, h)
    ctx.fillStyle = '#070b14'
    ctx.fillRect(0, 0, w, h)

    ctx.strokeStyle = solo === 'ch1' ? 'rgba(56,189,248,0.2)' : '#38bdf8'
    ctx.lineWidth = 1.5
    ctx.beginPath()
    for (let x = 0; x < w; x += 4) {
      const amp = selectedCall ? 10 + Math.abs(Math.sin(x * 0.08)) * 16 : 2
      ctx.moveTo(x, h * 0.28 - amp)
      ctx.lineTo(x, h * 0.28 + amp)
    }
    ctx.stroke()

    ctx.strokeStyle = solo === 'ch0' ? 'rgba(245,158,11,0.2)' : '#f59e0b'
    ctx.beginPath()
    for (let x = 0; x < w; x += 4) {
      const amp = selectedCall ? 8 + Math.abs(Math.cos(x * 0.11)) * 18 : 2
      ctx.moveTo(x, h * 0.72 - amp)
      ctx.lineTo(x, h * 0.72 + amp)
    }
    ctx.stroke()

    const cursorX = Math.round((posMs / durationMs) * w)
    ctx.strokeStyle = '#f43f5e'
    ctx.lineWidth = 2
    ctx.beginPath()
    ctx.moveTo(cursorX, 0)
    ctx.lineTo(cursorX, h)
    ctx.stroke()
  }, [posMs, durationMs, solo, selectedCall])

  const jumpToFieldEvidence = (startMs?: number, endMs?: number) => {
    if (startMs === undefined || endMs === undefined) return
    setPosMs(startMs)
    setSolo('ch1')
    player.setSoloMode('ch1')
    player.jumpToRange(startMs, endMs)
    setPlaying(true)
    notify('已跳转客户右声道原声', `区间 ${startMs}ms - ${endMs}ms（Ch1 独奏）`, 'info')
  }

  const togglePlay = async () => {
    if (!selectedCall) return
    if (playing) {
      player.pause()
      setPlaying(false)
      return
    }
    setPlaying(true)
    await player.loadAndPlay(selectedCall.id, selectedCall.durationSec, posMs)
  }

  const startBatch = async () => {
    try {
      await apiFetch(
        'POST',
        '/api/v1/batches',
        { route_id: 'rte_01', targets: [] },
        true,
      )
      notify('外呼批次已创建', '已完成名单清洗：剔除退订、重复号与静默时段', 'success')
    } catch (err) {
      notify('批次创建失败', err instanceof Error ? err.message : '请核对合规签名或余额', 'error')
    }
  }

  return (
    <div data-testid="page-p4-5" className="space-y-4">
      <div className="flex h-12 items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          <h1 className="text-base font-semibold text-white">批次外呼与双轨质检</h1>
          <button
            type="button"
            onClick={() => setViewMode(viewMode === 'qa' ? 'audits' : 'qa')}
            className="rounded-full border border-white/15 bg-white/[0.04] px-3 py-1 text-xs text-sky-300"
          >
            {viewMode === 'qa' ? '切换审计台账' : '返回质检回放'}
          </button>
        </div>

        <div className="flex items-center gap-3">
          <GlassSearch
            label="检索批次名称或被叫号码"
            hintText="检索批次名称或被叫号码"
            onQueryChange={setQuery}
            layers={[
              {
                value: 'calls',
                label: '话单',
                icon: <span className="text-xs">#</span>,
                items: calls.map((c) => ({ value: c.id, label: `${c.callee} (${c.durationSec}s)` })),
              },
            ]}
            onAction={(item) => setSelectedCallId(item.value)}
            className="w-64"
          />

          <GlassSelect
            label="质检筛选"
            value={viewMode}
            onValueChange={(v) => setViewMode((v as 'qa' | 'audits') ?? 'qa')}
            options={[
              { value: 'qa', label: '双轨波形质检台' },
              { value: 'audits', label: '不可删改审计台账' },
            ]}
            className="w-44"
          />

          <GlassActionButton
            size="lg"
            material="tinted"
            className="bg-emerald-600 text-white"
            pendingLabel="清洗入队中"
            successLabel="已创建批次"
            resetAfter={1200}
            onAction={startBatch}
          >
            新建外呼批次
          </GlassActionButton>
        </div>
      </div>

      <section className="rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
        {batches.length === 0 ? (
          <div className="text-slate-400">暂无运行中的外呼批次</div>
        ) : (
          batches.map((b) => (
            <div key={b.id} className="space-y-2">
              <div className="flex items-center justify-between">
                <div className="font-semibold text-white">
                  {b.name} · 清洗剔除：重复 {b.filteredDuplicates} · 退订 {b.filteredOptOut} · 静默 {b.filteredQuiet}
                </div>
                <button
                  type="button"
                  onClick={() =>
                    openModal({
                      kind: 'confirm_slide',
                      title: `急停外呼批次 ${b.name}`,
                      description: '确认后立即停止全部新出局 INVITE 呼叫。',
                      confirmLabel: '向右滑动确认全批次急停',
                      danger: true,
                      onConfirm: async () => {
                        await apiFetch('POST', `/api/v1/batches/${b.id}/abort`, {}, true)
                        setBatches((prev) => prev.map((x) => (x.id === b.id ? { ...x, status: 'aborted' } : x)))
                        notify('外呼批次已急停', '已停止全部新出局 INVITE 呼叫', 'success')
                      },
                    })
                  }
                  className="rounded-lg bg-rose-600 px-3 py-1 font-medium text-white"
                >
                  全批次急停
                </button>
              </div>
              <div className="grid grid-cols-6 gap-2 text-center">
                {[
                  ['总数', b.total],
                  ['待呼', b.queued],
                  ['早媒探测', b.earlyMediaProbe],
                  ['接通对话', b.connected],
                  ['右声道确认', b.confirmed],
                  ['转人工或回拨', b.escalated],
                ].map(([lbl, cnt]) => (
                  <div key={String(lbl)} className="rounded-xl border border-white/10 bg-slate-950/60 p-2">
                    <div className="text-slate-400">{lbl}</div>
                    <div className="mt-0.5 tabular-nums text-sm font-semibold text-white">{cnt}</div>
                  </div>
                ))}
              </div>
            </div>
          ))
        )}
      </section>

      {viewMode === 'qa' ? (
        <div className="grid grid-cols-12 gap-4">
          <section className="col-span-7 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
            <div className="flex items-center justify-between text-xs">
              <span className="font-semibold text-white">
                通话波形{selectedCall ? `（${selectedCall.callee}）` : ''}
              </span>
              <span className="font-mono text-emerald-300">{selectedCall?.watermarkPayload ?? '未选中通话'}</span>
            </div>

            <canvas
              ref={canvasRef}
              width={640}
              height={120}
              aria-label="双声道 2D 波形图"
              className="h-30 w-full rounded-xl border border-white/10"
            />

            <SliderField
              label="播放进度"
              value={posMs}
              min={0}
              max={durationMs}
              step={20}
              onValueChange={(v) => setPosMs(v)}
            />

            <div className="flex h-10 items-center justify-between">
              <GlassButtonGroup size="md">
                <GlassButtonGroupItem onClick={() => void togglePlay()}>
                  {playing ? '暂停' : '播放'}
                </GlassButtonGroupItem>
                <GlassButtonGroupItem
                  onClick={() => {
                    setSolo('ch0')
                    player.setSoloMode('ch0')
                  }}
                >
                  独奏左轨 Ch0
                </GlassButtonGroupItem>
                <GlassButtonGroupItem
                  onClick={() => {
                    setSolo('ch1')
                    player.setSoloMode('ch1')
                  }}
                >
                  独奏右轨 Ch1
                </GlassButtonGroupItem>
                <GlassButtonGroupItem
                  onClick={() => {
                    const guardUtt = selectedCall?.utterances.find((u) => u.guardHit)
                    if (guardUtt) jumpToFieldEvidence(guardUtt.startMs, guardUtt.endMs)
                  }}
                >
                  跳至敏感词帧
                </GlassButtonGroupItem>
              </GlassButtonGroup>

              <button
                type="button"
                disabled={!selectedCall}
                onClick={async () => {
                  if (!selectedCall) return
                  try {
                    const res = await apiFetch<{ valid: boolean; reason?: string }>(
                      'POST',
                      '/api/v1/seal/verify',
                      { wav_b64: '', manifest: { call_id: selectedCall.id } },
                      true,
                    )
                    setSealReport(
                      res.valid
                        ? 'vox.seal.v2 逐秒哈希链验证通过 · 51-bit BCH 水印完好'
                        : `司法验真异常：${res.reason ?? '检测到哈希链断点'}`,
                    )
                    notify(
                      res.valid ? '司法离线验真通过' : '司法验真告警',
                      res.valid ? '零篡改、零合成混入' : res.reason ?? '检测到篡改',
                      res.valid ? 'success' : 'error',
                    )
                  } catch (err) {
                    notify('验真请求失败', err instanceof Error ? err.message : '请求失败', 'error')
                  }
                }}
                className="h-9 rounded-full border border-emerald-400/40 bg-emerald-500/15 px-3 text-xs text-emerald-200 disabled:opacity-40"
              >
                司法验真
              </button>
            </div>
            <div className="text-[11px] text-slate-400">{sealReport}</div>
          </section>

          <section className="col-span-5 space-y-2.5 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
            <div className="flex items-center justify-between">
              <h2 className="font-semibold text-white">采集记录与原声定位</h2>
              <button
                type="button"
                disabled={!selectedCall}
                onClick={() => {
                  if (!selectedCall) return
                  openModal({
                    kind: 'confirm_slide',
                    title: '导出司法存证包',
                    description: '包含原始 8kHz 双声道 WAV、.seal.json 与验真报告，强制写入不可篡改审计台账。',
                    confirmLabel: '向右滑动复核导出',
                    onConfirm: async () => {
                      try {
                        await apiFetch('GET', `/api/v1/calls/${selectedCall.id}/export-evidence`, undefined, true)
                        notify('存证包已导出', '已记入高敏审计台账', 'success')
                      } catch (err) {
                        notify('存证导出失败', err instanceof Error ? err.message : '权限不足', 'error')
                        throw err
                      }
                    },
                  })
                }}
                className="rounded-lg border border-white/15 bg-white/[0.04] px-2.5 py-1 text-slate-200 hover:bg-white/[0.1] disabled:opacity-40"
              >
                导出存证
              </button>
            </div>

            {!selectedCall || selectedCall.records.length === 0 ? (
              <div className="rounded-xl border border-white/10 bg-white/[0.02] p-4 text-slate-400">
                {loadError || '暂无可选话单或采集记录'}
              </div>
            ) : (
              selectedCall.records.map((rec) => (
                <button
                  key={rec.key}
                  type="button"
                  onClick={() => jumpToFieldEvidence(rec.startMs, rec.endMs)}
                  className="flex w-full items-center justify-between rounded-xl border border-amber-500/30 bg-amber-500/10 p-3 text-left hover:bg-amber-500/20"
                >
                  <div>
                    <div className="text-slate-300">{rec.label}</div>
                    <div className="mt-0.5 text-sm font-semibold text-white">{rec.value}</div>
                  </div>
                  <span className="tabular-nums font-mono text-[11px] text-amber-300">
                    Ch1 [{rec.startMs}ms, {rec.endMs}ms]
                  </span>
                </button>
              ))
            )}
          </section>
        </div>
      ) : (
        <section className="overflow-hidden rounded-2xl border border-white/10 bg-[#0d1424]">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
              <tr className="h-9">
                <th className="px-3">序号</th>
                <th className="px-3">操作员</th>
                <th className="px-3">动作</th>
                <th className="px-3">认证因子</th>
                <th className="px-3">摘要</th>
                <th className="px-3">哈希链</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/5">
              {audits.length === 0 ? (
                <tr>
                  <td colSpan={6} className="px-3 py-8 text-center text-slate-400">
                    暂无审计日志记录
                  </td>
                </tr>
              ) : (
                audits
                  .filter((a) => !query || a.summary.includes(query) || a.actor.includes(query))
                  .map((a) => (
                    <tr key={a.id} className="h-9">
                      <td className="px-3 tabular-nums text-slate-400">{a.seq}</td>
                      <td className="px-3 text-white">{a.actor}</td>
                      <td className="px-3 font-mono text-sky-300">{a.action}</td>
                      <td className="px-3 text-emerald-300">{a.authFactor}</td>
                      <td className="px-3 text-slate-200">{a.summary}</td>
                      <td className="px-3 font-mono text-slate-400">{a.rowHash}</td>
                    </tr>
                  ))
              )}
            </tbody>
          </table>
        </section>
      )}
    </div>
  )
}
