import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useMemo, useRef, useState } from 'react'
import { useGlassEnv, VoxSlider, VoxSwitch } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassCard } from '../../components/liquid-glass/glass-card'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { callVoxApi } from '../../lib/bridge'
import { useVoxStore } from '../../lib/store'
import type { BriefItem, GateState, RecordFieldItem, UtteranceItem } from '../../lib/types'
import { createSoftphoneController, type SoftphoneController } from '../../rtc/softphone'

const INITIAL_UTTERANCES: UtteranceItem[] = [
  {
    callId: '0193c9a0-1000-7000-8000-000000000001',
    seq: 1,
    channel: 0,
    speaker: 'AI 语音专席',
    text: '您好，这里是机构客户服务专线，请问需要确认哪一项预约安排？',
    startMs: 800,
    endMs: 4200,
  },
  {
    callId: '0193c9a0-1000-7000-8000-000000000001',
    seq: 2,
    channel: 1,
    speaker: '客户原声',
    text: '我确认改到本周五上午十点半的窗口办理，手机号尾号 8831。',
    startMs: 4600,
    endMs: 8900,
  },
]

const INITIAL_RECORDS: RecordFieldItem[] = [
  { key: 'slot_time', label: '确认预约时段', value: '周五 10:30', needEvidence: true, utteranceSeq: 2, channel: 1, startMs: 4600, endMs: 8900 },
  { key: 'contact_tail', label: '核对尾号', value: '8831', needEvidence: true },
]

const INITIAL_BRIEFS: BriefItem[] = [
  {
    id: 'brief-1',
    callId: '0193c9a0-1000-7000-8000-000000000001',
    entryId: 'ent-101',
    entryLabel: '张先生 · 服务回访',
    phone: '+8613800138831',
    risk: 'critical',
    summary: '声纹首次未达阈值且对方要求人工复核改约详情，需 5 分钟内领单回拨确认。',
    utteranceSeq: 2,
    startMs: 4600,
    endMs: 8900,
    resolved: false,
    createdAt: '2026-12-15 09:20:00',
  },
  {
    id: 'brief-2',
    callId: '0193c9a0-1000-7000-8000-000000000002',
    entryId: 'ent-102',
    entryLabel: '李女士 · 时段变更',
    phone: '+8613900139022',
    risk: 'high',
    summary: '排期关闭自动通知后对方提出改至下周一上午。',
    utteranceSeq: 1,
    startMs: 1200,
    endMs: 5400,
    resolved: false,
    createdAt: '2026-12-15 09:15:00',
  },
]

export function PhonePage() {
  const {
    callState,
    setCallState,
    seatState,
    setSeatState,
    liveUtterances,
    audioLevels,
    openModal,
    notify,
    draftText,
    setDraftText,
    setActiveBriefId,
  } = useVoxStore()
  const { liteMode, setLiteMode } = useGlassEnv()

  const softphoneRef = useRef<SoftphoneController | null>(null)
  const [dialQuery, setDialQuery] = useState('')
  const [muted, setMuted] = useState(false)
  const [held, setHeld] = useState(false)
  const [gain, setGain] = useState(72)
  const [headsets, setHeadsets] = useState<string[]>(['默认通信耳麦'])
  const [rightTab, setRightTab] = useState<'records' | 'briefs'>('records')
  const [gateState, setGateState] = useState<GateState>('locked')
  const [protectedMeta, setProtectedMeta] = useState<string>('')
  const [records, setRecords] = useState<RecordFieldItem[]>(INITIAL_RECORDS)
  const [activeFieldKey, setActiveFieldKey] = useState<string>('contact_tail')
  const [briefs, setBriefs] = useState<BriefItem[]>(INITIAL_BRIEFS)
  const [selectedBriefId, setSelectedBriefId] = useState<string>(INITIAL_BRIEFS[0].id)

  useEffect(() => {
    const ctrl = createSoftphoneController(
      (nextSeat) => setSeatState(nextSeat),
      (msg) => notify('音频设备变更', msg, 'info'),
    )
    softphoneRef.current = ctrl
    const unsub = ctrl.subscribeDevices((devs) => {
      if (devs.length > 0) {
        setHeadsets(devs.map((d, i) => d.label || `音频设备 ${i + 1}`))
      }
    })
    return () => {
      unsub()
      void ctrl.unregister().catch((err) => {
        notify('下线状态同步提示', err instanceof Error ? err.message : '连接已断开', 'info')
      })
    }
  }, [setSeatState, notify])

  const utterances = liveUtterances.length > 0 ? liveUtterances : INITIAL_UTTERANCES
  const isCallActive = callState === 'IN_CALL' || callState === 'RINGING'

  const ch0Path = useMemo(() => {
    const amp = isCallActive ? 14 + audioLevels.ch0 * 18 : 3
    return `M0 32 Q 40 ${32 - amp}, 80 32 T 160 32 T 240 32 T 320 32 T 400 32`
  }, [isCallActive, audioLevels.ch0])

  const ch1Path = useMemo(() => {
    const amp = isCallActive ? 12 + audioLevels.ch1 * 20 : 3
    return `M0 78 Q 40 ${78 + amp}, 80 78 T 160 78 T 240 78 T 320 78 T 400 78`
  }, [isCallActive, audioLevels.ch1])

  const handlePresenceSelect = async (next: string | null) => {
    if (!next) return
    try {
      if (next === 'active_ready') {
        await softphoneRef.current?.register()
        notify('席位状态更新', '已完成 90s 动态 SIP 凭证注册', 'success')
      } else if (next === 'offline') {
        await softphoneRef.current?.unregister()
      } else {
        setSeatState('offline')
      }
    } catch (err) {
      notify('席位切换失败', err instanceof Error ? err.message : '无法获取软电话凭证', 'error')
    }
  }

  const bindEvidenceFromUtterance = (u: UtteranceItem) => {
    if (u.channel !== 1) {
      notify('证据绑定受限', '右声道证据锁仅允许绑定 channel=1 客户原声', 'error')
      return
    }
    setRecords((prev) =>
      prev.map((f) =>
        f.key === activeFieldKey
          ? { ...f, utteranceSeq: u.seq, channel: 1, startMs: u.startMs, endMs: u.endMs }
          : f,
      ),
    )
    notify('已绑定右声道证据', `字段 ${activeFieldKey} 已锚定至语句 #${u.seq}`, 'success')
  }

  const saveRecordAction = async () => {
    const missing = records.find((r) => r.needEvidence && r.channel !== 1)
    if (missing) {
      notify('缺少客户右声道证据', `请先点选右侧字幕中的客户原声为「${missing.label}」绑定证据锚点`, 'error')
      return
    }
    const primary = records.find((r) => r.channel === 1) ?? records[0]
    const matchedUtt = utterances.find((u) => u.seq === primary?.utteranceSeq) ?? utterances.find((u) => u.channel === 1)
    const payload = Object.fromEntries(records.map((r) => [r.key, r.value]))
    try {
      await callVoxApi(
        'POST',
        `/api/v1/calls/${INITIAL_UTTERANCES[0].callId}/record`,
        {
          schema_id: 'sch_01',
          schema_code: 'default_confirm',
          payload,
          data: payload,
          channel: 1,
          utterance_seq: matchedUtt?.seq ?? primary?.utteranceSeq ?? 2,
          start_ms: matchedUtt?.startMs ?? primary?.startMs ?? 0,
          end_ms: matchedUtt?.endMs ?? primary?.endMs ?? 0,
          quote: matchedUtt?.text ?? '',
          evidence: records
            .filter((r) => r.utteranceSeq !== undefined)
            .map((r) => ({
              field: r.key,
              utterance_seq: r.utteranceSeq,
              quote: utterances.find((u) => u.seq === r.utteranceSeq)?.text ?? r.value,
            })),
        },
        true,
      )
      notify('采集记录已入库', '已通过右声道证据锁核验', 'success')
    } catch (err) {
      notify('采集记录保存失败', err instanceof Error ? err.message : '右声道证据校验未通过', 'error')
    }
  }

  const claimAndDialBrief = async () => {
    const brief = briefs.find((b) => b.id === selectedBriefId)
    if (!brief) return
    setActiveBriefId(brief.id)
    try {
      await callVoxApi('POST', `/api/v1/briefs/${brief.id}/claim`, {}, true)
      await softphoneRef.current?.dial(brief.phone)
      setCallState('IN_CALL')
      setBriefs((prev) =>
        prev.map((b) =>
          b.id === brief.id ? { ...b, claimedBy: '当前专席', claimedUntil: '5 分钟锁' } : b,
        ),
      )
      notify('简报领单并已发起回拨', `正在连接 ${brief.entryLabel}`, 'success')
    } catch (err) {
      notify('领单失败', err instanceof Error ? err.message : '已被其他专席认领', 'error')
    }
  }

  const activeBrief = briefs.find((b) => b.id === selectedBriefId) ?? briefs[0]

  return (
    <div data-testid="page-p2" className="grid grid-cols-12 gap-4">
      {/* Left pane: Softphone status cabin & controls */}
      <section className="col-span-3 flex flex-col gap-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="flex items-center justify-between">
          <h1 className="text-sm font-semibold text-white">软电话状态舱</h1>
          <span className="text-[11px] text-slate-400">
            {seatState === 'standby_queued' ? '满席候补中' : '90s 动态续期'}
          </span>
        </div>

        <GlassSelect
          label="坐席工作状态"
          value={seatState === 'active_ready' ? 'active_ready' : 'offline'}
          onValueChange={handlePresenceSelect}
          options={[
            { value: 'active_ready', label: '示闲接单（占并发席位）' },
            { value: 'offline', label: '示忙或离线' },
          ]}
          className="w-full"
        />

        <Field className="flex flex-col gap-1.5">
          <FieldLabel className="text-xs text-slate-300">排队检索或直拨号码</FieldLabel>
          <div className="flex gap-2">
            <input
              aria-label="排队检索或直拨号码"
              value={dialQuery}
              onChange={(e) => setDialQuery(e.target.value)}
              className="h-10 min-w-0 flex-1 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-sky-400"
            />
            <button
              type="button"
              disabled={seatState === 'standby_queued'}
              onClick={async () => {
                if (!dialQuery.trim()) return
                try {
                  await softphoneRef.current?.dial(dialQuery.trim())
                  setCallState('IN_CALL')
                } catch (err) {
                  notify('发起外呼失败', err instanceof Error ? err.message : '软电话未就绪', 'error')
                }
              }}
              className="h-10 rounded-xl bg-sky-600 px-3 text-xs font-medium text-white hover:bg-sky-500 disabled:opacity-40"
            >
              呼出
            </button>
          </div>
        </Field>

        <GlassButtonGroup size="md" className="w-full justify-between">
          <GlassButtonGroupItem
            onClick={() => {
              const next = softphoneRef.current?.toggleMute() ?? !muted
              setMuted(next)
            }}
          >
            {muted ? '取消静音' : '静音'}
          </GlassButtonGroupItem>
          <GlassButtonGroupItem
            onClick={() => {
              const next = softphoneRef.current?.toggleHold() ?? !held
              setHeld(next)
            }}
          >
            {held ? '恢复' : '保持'}
          </GlassButtonGroupItem>
          <GlassButtonGroupItem onClick={() => softphoneRef.current?.sendDtmf('1')}>
            拨号 1
          </GlassButtonGroupItem>
          <GlassButtonGroupItem
            onClick={async () => {
              try {
                await softphoneRef.current?.hangup()
                setCallState('IDLE')
              } catch (err) {
                notify('挂断失败', err instanceof Error ? err.message : '请重试', 'error')
              }
            }}
          >
            挂断
          </GlassButtonGroupItem>
        </GlassButtonGroup>

        <div className="space-y-3 rounded-xl border border-white/10 bg-slate-950/50 p-3">
          <VoxSlider label="耳麦增益" value={gain} min={0} max={100} onValueChange={setGain} />
          <VoxSwitch label="轻量视图" checked={liteMode} onCheckedChange={setLiteMode} />
          <div className="text-[11px] text-slate-400">
            耳麦通道：{headsets[0]}
          </div>
        </div>

        <button
          type="button"
          onClick={() =>
            openModal({
              kind: 'redline',
              alert: {
                callId: INITIAL_UTTERANCES[0].callId,
                caller: '+8613800138831',
                entryLabel: '重点服务对象',
                keyword: '立即人工处理',
                guardCode: 'G-URGENT-01',
                recentUtterances: utterances,
                receivedAtMs: Date.now(),
              },
            })
          }
          className="rounded-xl border border-rose-500/30 bg-rose-500/10 py-2 text-xs text-rose-200 hover:bg-rose-500/20"
        >
          演练红线强置顶弹屏
        </button>
      </section>

      {/* Center pane: 128px GlassCard live dual-track SVG waveform + utterances */}
      <section className="col-span-5 flex flex-col gap-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="flex items-center justify-between">
          <h2 className="text-sm font-semibold text-white">通话实时声波与双轨字幕</h2>
          <span className="text-xs text-slate-400">
            {isCallActive ? '通话中（已冻结锁屏倒计时）' : '空闲待机'}
          </span>
        </div>

        <GlassCard live={isCallActive} blur={2} tint={0.45} className="h-32 rounded-2xl p-3">
          <div className="flex items-center justify-between text-[11px] text-slate-300">
            <span className="text-sky-300">Ch0 己方语音</span>
            <span className="text-amber-300">Ch1 客户右声道原声</span>
          </div>
          <svg viewBox="0 0 400 96" className="h-24 w-full" role="img" aria-label="双轨实时声波">
            <path d={ch0Path} fill="none" stroke="#38bdf8" strokeWidth="2.2" />
            <path d={ch1Path} fill="none" stroke="#f59e0b" strokeWidth="2.2" />
          </svg>
        </GlassCard>

        <div className="flex-1 space-y-2 overflow-y-auto rounded-xl border border-white/10 bg-slate-950/60 p-3">
          {utterances.map((u) => (
            <button
              key={`${u.callId}-${u.seq}`}
              type="button"
              onClick={() => bindEvidenceFromUtterance(u)}
              className={`w-full rounded-xl border p-2.5 text-left text-xs transition-colors ${
                u.channel === 1
                  ? 'border-amber-500/30 bg-amber-500/10 hover:bg-amber-500/20'
                  : 'border-white/10 bg-white/[0.03]'
              }`}
            >
              <div className="mb-1 flex items-center justify-between text-[11px]">
                <span className={u.channel === 1 ? 'font-semibold text-amber-300' : 'text-sky-300'}>
                  #{u.seq} {u.speaker}（channel={u.channel}）
                </span>
                <span className="tabular-nums text-slate-400">
                  {u.startMs}ms - {u.endMs}ms
                </span>
              </div>
              <div className="text-slate-100">{u.text}</div>
            </button>
          ))}
        </div>
      </section>

      {/* Right pane: Voiceprint gate + dynamic record evidence + briefs callback */}
      <section className="col-span-4 flex flex-col gap-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="flex items-center justify-between rounded-xl border border-white/10 bg-slate-950/70 px-3 py-2 text-xs">
          <span>
            声纹门锁：
            <strong className={gateState === 'locked' ? 'ml-1 text-amber-300' : 'ml-1 text-emerald-300'}>
              {gateState === 'locked'
                ? '锁定待 10s 声纹核验'
                : gateState === 'verified'
                  ? '声纹已核验 0.86'
                  : '人工核身已解锁'}
            </strong>
          </span>
          {gateState === 'locked' && (
            <button
              type="button"
              onClick={() =>
                openModal({
                  kind: 'voice_unlock',
                  callId: INITIAL_UTTERANCES[0].callId,
                  utteranceSeq: 2,
                  onUnlocked: () => {
                    setGateState('manual_unlocked')
                    setProtectedMeta('已解锁受保护档案摘要：VIP 优先级 A，历史工单 #4092')
                  },
                })
              }
              className="rounded-full bg-amber-600 px-2.5 py-1 text-[11px] font-medium text-white"
            >
              人工核身解锁
            </button>
          )}
        </div>

        {gateState !== 'locked' && protectedMeta && (
          <div className="rounded-xl border border-emerald-500/30 bg-emerald-500/10 p-2.5 text-xs text-emerald-200">
            {protectedMeta}
          </div>
        )}

        <div className="flex gap-2">
          <button
            type="button"
            onClick={() => setRightTab('records')}
            className={`flex-1 rounded-lg py-1.5 text-xs font-medium ${
              rightTab === 'records' ? 'bg-sky-600 text-white' : 'bg-white/[0.04] text-slate-300'
            }`}
          >
            结构化伴随补证
          </button>
          <button
            type="button"
            onClick={() => setRightTab('briefs')}
            className={`flex-1 rounded-lg py-1.5 text-xs font-medium ${
              rightTab === 'briefs' ? 'bg-sky-600 text-white' : 'bg-white/[0.04] text-slate-300'
            }`}
          >
            风险简报待办（{briefs.filter((b) => !b.resolved).length}）
          </button>
        </div>

        {rightTab === 'records' ? (
          <div className="flex flex-1 flex-col justify-between gap-3">
            <div className="space-y-2.5">
              {records.map((rec) => (
                <div
                  key={rec.key}
                  onClick={() => setActiveFieldKey(rec.key)}
                  className={`rounded-xl border p-3 text-xs ${
                    activeFieldKey === rec.key
                      ? 'border-sky-400/60 bg-sky-500/10'
                      : 'border-white/10 bg-white/[0.03]'
                  }`}
                >
                  <div className="mb-1.5 flex items-center justify-between">
                    <span className="font-medium text-slate-200">{rec.label}</span>
                    <span className={rec.channel === 1 ? 'text-emerald-300' : 'text-amber-300'}>
                      {rec.channel === 1 ? `右声道 #${rec.utteranceSeq}` : '点击左侧客户语句绑定证据'}
                    </span>
                  </div>
                  <input
                    aria-label={rec.label}
                    value={rec.value}
                    onChange={(e) =>
                      setRecords((prev) =>
                        prev.map((item) =>
                          item.key === rec.key ? { ...item, value: e.target.value } : item,
                        ),
                      )
                    }
                    className="h-9 w-full rounded-lg border border-white/10 bg-slate-950/80 px-2.5 text-xs text-white outline-none focus:border-sky-400"
                  />
                </div>
              ))}
            </div>

            <div className="flex justify-end">
              <GlassActionButton
                size="md"
                material="tinted"
                className="bg-emerald-600 text-white"
                pendingLabel="核验入库中"
                successLabel="已保存"
                resetAfter={1200}
                onAction={saveRecordAction}
              >
                保存采集记录
              </GlassActionButton>
            </div>
          </div>
        ) : (
          <div className="flex flex-1 flex-col justify-between gap-3">
            <div className="space-y-2 overflow-y-auto">
              {briefs.map((b) => (
                <button
                  key={b.id}
                  type="button"
                  onClick={() => {
                    setSelectedBriefId(b.id)
                    setActiveBriefId(b.id)
                  }}
                  className={`flex w-full gap-2.5 rounded-xl border p-2.5 text-left text-xs ${
                    selectedBriefId === b.id
                      ? 'border-sky-400/60 bg-sky-500/10'
                      : 'border-white/10 bg-white/[0.03]'
                  }`}
                >
                  <span
                    className={`w-1 shrink-0 rounded-full ${
                      b.risk === 'critical'
                        ? 'bg-rose-500'
                        : b.risk === 'high'
                          ? 'bg-amber-400'
                          : 'bg-sky-400'
                    }`}
                  />
                  <div className="min-w-0 flex-1 space-y-1">
                    <div className="flex items-center justify-between font-medium text-white">
                      <span>{b.entryLabel}</span>
                      <span className="text-[11px] text-slate-400">{b.claimedUntil ?? b.risk}</span>
                    </div>
                    <p className="line-clamp-2 text-[11px] text-slate-300">{b.summary}</p>
                  </div>
                </button>
              ))}
            </div>

            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-xs text-slate-300">回拨跟进备注（锁屏自动密存，小于 2KB）</FieldLabel>
              <textarea
                aria-label="回拨跟进备注"
                rows={2}
                maxLength={2048}
                value={draftText}
                onChange={(e) => setDraftText(e.target.value)}
                className="rounded-xl border border-white/10 bg-white/[0.04] p-2.5 text-xs text-white outline-none focus:border-sky-400"
              />
            </Field>

            <div className="flex items-center justify-between gap-2">
              <button
                type="button"
                onClick={async () => {
                  if (!activeBrief) return
                  try {
                    await callVoxApi('POST', `/api/v1/briefs/${activeBrief.id}/resolve`, { note: draftText }, true)
                    setBriefs((prev) =>
                      prev.map((item) => (item.id === activeBrief.id ? { ...item, resolved: true } : item)),
                    )
                    setDraftText('')
                    notify('简报已归档办结', activeBrief.entryLabel, 'success')
                  } catch (err) {
                    notify('归档办结失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
                  }
                }}
                className="h-10 rounded-full border border-white/15 bg-white/[0.04] px-3.5 text-xs text-slate-200 hover:bg-white/[0.1]"
              >
                归档办结
              </button>
              <GlassActionButton
                size="md"
                material="tinted"
                className="bg-sky-600 text-white"
                pendingLabel="领单呼出中"
                successLabel="已呼出"
                resetAfter={1200}
                onAction={claimAndDialBrief}
              >
                领单回拨
              </GlassActionButton>
            </div>
          </div>
        )}
      </section>
    </div>
  )
}
