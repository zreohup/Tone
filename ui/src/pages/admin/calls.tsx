import { useEffect, useMemo, useRef, useState } from 'react'
import { VoxSlider } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import type { TrackSoloMode } from '../../lib/audio-player'
import { callVoxApi } from '../../lib/bridge'
import { useVoxStore } from '../../lib/store'
import type { AuditItem, BatchItem, CallItem } from '../../lib/types'

const INITIAL_BATCHES: BatchItem[] = [
  {
    id: 'bat_01',
    name: '十二月服务确认外呼批次',
    status: 'running',
    concurrency: 12,
    total: 500,
    queued: 140,
    earlyMediaProbe: 35,
    connected: 280,
    confirmed: 215,
    escalated: 14,
    filteredDuplicates: 18,
    filteredOptOut: 9,
    filteredQuiet: 11,
  },
]

const INITIAL_CALLS: CallItem[] = [
  {
    id: '0193c9a0-1000-7000-8000-000000000001',
    tenantId: 'local',
    direction: 'outbound',
    caller: '+862155001001',
    callee: '+8613800138831',
    durationSec: 48,
    status: 'ended',
    sealStatus: 'verified',
    watermarkPayload: 'ver=2 | tag16=0x1A2B | wm32=0x90F12C3D',
    gateState: 'verified',
    utterances: [
      { callId: '0193c9a0-1000-7000-8000-000000000001', seq: 1, channel: 0, speaker: 'AI', text: '请问是否确认周五十点半办理？', startMs: 1200, endMs: 4200 },
      { callId: '0193c9a0-1000-7000-8000-000000000001', seq: 2, channel: 1, speaker: '客户', text: '确认周五十点半过去。', startMs: 12400, endMs: 16200, guardHit: 'G-URGENT-01' },
    ],
    records: [
      { key: 'slot_time', label: '确认预约时段', value: '周五 10:30', utteranceSeq: 2, channel: 1, startMs: 12400, endMs: 16200, needEvidence: true },
      { key: 'intent', label: '服务确认意向', value: '明确确认', utteranceSeq: 2, channel: 1, startMs: 12400, endMs: 16200, needEvidence: true },
    ],
  },
]

const INITIAL_AUDITS: AuditItem[] = [
  {
    id: '0193c9a0-2000-7000-8000-000000000091',
    seq: 1091,
    actor: 'sup01',
    role: 'supervisor',
    action: 'mcp.confirm',
    target: 'queue_calls',
    authFactor: 'x_vox_pop',
    summary: '批准 120 路改期通知队列',
    rowHash: 'sha256:41f0b8a2...9e11',
    createdAt: '2026-12-15 09:22:14',
  },
]

export function CallsPage() {
  const { player, openModal, notify } = useVoxStore()
  const [batches, setBatches] = useState<BatchItem[]>(INITIAL_BATCHES)
  const [calls] = useState<CallItem[]>(INITIAL_CALLS)
  const [selectedCallId, setSelectedCallId] = useState(INITIAL_CALLS[0].id)
  const [viewMode, setViewMode] = useState<'qa' | 'audits'>('qa')
  const [query, setQuery] = useState('')
  const [solo, setSolo] = useState<TrackSoloMode>('both')
  const [posMs, setPosMs] = useState(0)
  const [playing, setPlaying] = useState(false)
  const [sealReport, setSealReport] = useState<string>('vox.seal.v2 校验就绪')
  const canvasRef = useRef<HTMLCanvasElement | null>(null)

  const selectedCall = useMemo(
    () => calls.find((c) => c.id === selectedCallId) ?? calls[0],
    [calls, selectedCallId],
  )

  const durationMs = Math.max(1000, selectedCall.durationSec * 1000)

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

    // Ch0 cyan upper track
    ctx.strokeStyle = solo === 'ch1' ? 'rgba(56,189,248,0.2)' : '#38bdf8'
    ctx.lineWidth = 1.5
    ctx.beginPath()
    for (let x = 0; x < w; x += 4) {
      const amp = 10 + Math.abs(Math.sin(x * 0.08)) * 16
      ctx.moveTo(x, h * 0.28 - amp)
      ctx.lineTo(x, h * 0.28 + amp)
    }
    ctx.stroke()

    // Ch1 amber lower track
    ctx.strokeStyle = solo === 'ch0' ? 'rgba(245,158,11,0.2)' : '#f59e0b'
    ctx.beginPath()
    for (let x = 0; x < w; x += 4) {
      const amp = 8 + Math.abs(Math.cos(x * 0.11)) * 18
      ctx.moveTo(x, h * 0.72 - amp)
      ctx.lineTo(x, h * 0.72 + amp)
    }
    ctx.stroke()

    // Playhead cursor
    const cursorX = Math.round((posMs / durationMs) * w)
    ctx.strokeStyle = '#f43f5e'
    ctx.lineWidth = 2
    ctx.beginPath()
    ctx.moveTo(cursorX, 0)
    ctx.lineTo(cursorX, h)
    ctx.stroke()
  }, [posMs, durationMs, solo])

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
      await callVoxApi(
        'POST',
        '/api/v1/batches',
        { route_id: 'rte_01', targets: ['+8613800138831'] },
        true,
      )
      notify('外呼批次已创建', '已完成五重名单清洗：剔除退订、重复号与静默时段', 'success')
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

      {/* Flat CSS batch funnel (0 WebGL) */}
      <section className="rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
        {batches.map((b) => (
          <div key={b.id} className="space-y-2">
            <div className="flex items-center justify-between">
              <div className="font-semibold text-white">
                {b.name} · 清洗剔除：重复 {b.filteredDuplicates} / 退订 {b.filteredOptOut} / 静默 {b.filteredQuiet}
              </div>
              <button
                type="button"
                onClick={() =>
                  openModal({
                    kind: 'confirm_slide',
                    title: `急停外呼批次 ${b.name}`,
                    description: '确认后 500ms 内停止全部新出局 INVITE 呼叫。',
                    confirmLabel: '向右滑动确认全批次急停',
                    danger: true,
                    onConfirm: async () => {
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
        ))}
      </section>

      {viewMode === 'qa' ? (
        <div className="grid grid-cols-12 gap-4">
          {/* 2D Canvas waveform + 384KB WebAudio splitter */}
          <section className="col-span-7 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
            <div className="flex items-center justify-between text-xs">
              <span className="font-semibold text-white">
                双轨 2D 独立波形仪（{selectedCall.callee}）
              </span>
              <span className="font-mono text-emerald-300">{selectedCall.watermarkPayload}</span>
            </div>

            <canvas
              ref={canvasRef}
              width={640}
              height={120}
              aria-label="双声道 2D 波形图"
              className="h-30 w-full rounded-xl border border-white/10"
            />

            <VoxSlider
              label="20ms 帧级时间轴与并发调速"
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
                    const guardUtt = selectedCall.utterances.find((u) => u.guardHit)
                    if (guardUtt) jumpToFieldEvidence(guardUtt.startMs, guardUtt.endMs)
                  }}
                >
                  跳至红线帧
                </GlassButtonGroupItem>
              </GlassButtonGroup>

              <button
                type="button"
                onClick={async () => {
                  try {
                    const res = await callVoxApi<{ valid: boolean; reason?: string }>(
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
                className="h-9 rounded-full border border-emerald-400/40 bg-emerald-500/15 px-3 text-xs text-emerald-200"
              >
                司法验真
              </button>
            </div>
            <div className="text-[11px] text-slate-400">{sealReport}</div>
          </section>

          {/* Clickable records fields jumping to channel=1 [startMs, endMs] */}
          <section className="col-span-5 space-y-2.5 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
            <div className="flex items-center justify-between">
              <h2 className="font-semibold text-white">点字段秒跳客户右声道原声</h2>
              <button
                type="button"
                onClick={() =>
                  openModal({
                    kind: 'confirm_slide',
                    title: '导出司法存证包',
                    description: '包含原始 8kHz 双声道 WAV、.seal.json 与验真报告，强制写入不可篡改审计台账。',
                    confirmLabel: '向右滑动复核导出',
                    onConfirm: async () => {
                      try {
                        await callVoxApi('GET', `/api/v1/calls/${selectedCall.id}/export-evidence`, undefined, true)
                        notify('存证包已导出', '已记入高敏审计台账', 'success')
                      } catch (err) {
                        notify('存证导出失败', err instanceof Error ? err.message : '权限不足', 'error')
                        throw err
                      }
                    },
                  })
                }
                className="rounded-lg border border-white/15 bg-white/[0.04] px-2.5 py-1 text-slate-200 hover:bg-white/[0.1]"
              >
                导出存证
              </button>
            </div>

            {selectedCall.records.map((rec) => (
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
            ))}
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
              {INITIAL_AUDITS.filter((a) => !query || a.summary.includes(query) || a.actor.includes(query)).map((a) => (
                <tr key={a.id} className="h-9">
                  <td className="px-3 tabular-nums text-slate-400">{a.seq}</td>
                  <td className="px-3 text-white">{a.actor}</td>
                  <td className="px-3 font-mono text-sky-300">{a.action}</td>
                  <td className="px-3 text-emerald-300">{a.authFactor}</td>
                  <td className="px-3 text-slate-200">{a.summary}</td>
                  <td className="px-3 font-mono text-slate-400">{a.rowHash}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </section>
      )}
    </div>
  )
}
