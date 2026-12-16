import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useMemo, useRef, useState } from 'react'
import { SliderField, SwitchField, useGlassEnv } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassCard } from '../../components/liquid-glass/glass-card'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { BriefItem, GateState, RecordFieldItem, UtteranceItem, VoiceCallState } from '../../lib/types'
import { createSoftphoneController, type IncomingCallOffer, type SoftphoneController } from '../../rtc/softphone'

const VOICE_STATE_META: Record<VoiceCallState, { label: string; dotClass: string; pillClass: string }> = {
  standby: {
    label: '待机休眠',
    dotClass: 'bg-slate-400',
    pillClass: 'border-white/15 bg-white/[0.04] text-slate-300',
  },
  live: {
    label: '实时对话中',
    dotClass: 'bg-emerald-400',
    pillClass: 'border-emerald-400/40 bg-emerald-500/15 text-emerald-200',
  },
  task_running: {
    label: '后台处理中',
    dotClass: 'bg-sky-400',
    pillClass: 'border-sky-400/40 bg-sky-500/15 text-sky-200',
  },
  takeover: {
    label: '已转人工接管',
    dotClass: 'bg-amber-400',
    pillClass: 'border-amber-400/40 bg-amber-500/15 text-amber-200',
  },
}

export function PhonePage() {
  const {
    callState,
    setCallState,
    voiceCallState,
    setVoiceCallState,
    seatState,
    setSeatState,
    liveUtterances,
    audioLevels,
    openModal,
    notify,
    draftText,
    setDraftText,
    setActiveBriefId,
    dueReminders,
    dismissReminder,
  } = useAppStore()
  const { liteMode, setLiteMode } = useGlassEnv()

  const softphoneRef = useRef<SoftphoneController | null>(null)
  const [dialQuery, setDialQuery] = useState('')
  const [incomingCall, setIncomingCall] = useState<IncomingCallOffer | null>(null)
  const [muted, setMuted] = useState(false)
  const [held, setHeld] = useState(false)
  const [gain, setGain] = useState(72)
  const [headsets, setHeadsets] = useState<string[]>(['默认通信耳麦'])
  const [rightTab, setRightTab] = useState<'records' | 'briefs'>('records')
  const [gateState, setGateState] = useState<GateState>('locked')
  const [protectedMeta, setProtectedMeta] = useState<string>('')
  const [records, setRecords] = useState<RecordFieldItem[]>([])
  const [activeFieldKey, setActiveFieldKey] = useState<string>('')
  const [briefs, setBriefs] = useState<BriefItem[]>([])
  const [selectedBriefId, setSelectedBriefId] = useState<string>('')
  const [loadError, setLoadError] = useState<string>('')

  useEffect(() => {
    const ctrl = createSoftphoneController(
      (nextSeat) => setSeatState(nextSeat),
      (msg) => notify('音频设备变更', msg, 'info'),
      (offer) => {
        setIncomingCall(offer)
        if (offer && !offer.autoAnswered) {
          notify('新来电呼入', `主叫 ${offer.caller}`, 'info')
        }
      },
      (nextState) => setCallState(nextState),
    )
    softphoneRef.current = ctrl
    const unsub = ctrl.subscribeDevices((devs) => {
      if (devs.length > 0) {
        setHeadsets(devs.map((d, i) => d.label || `音频设备 ${i + 1}`))
      }
    })
    return () => {
      unsub()
      void ctrl.unregister().catch(() => {})
    }
  }, [setSeatState, setCallState, notify])

  useEffect(() => {
    let cancelled = false
    const loadData = async () => {
      try {
        setLoadError('')
        const [briefRes, schemaRes] = await Promise.allSettled([
          apiFetch<{ items?: BriefItem[]; briefs?: BriefItem[] }>('GET', '/api/v1/briefs', undefined, true),
          apiFetch<{ items?: Array<{ spec?: Array<{ key: string; label: string; needEvidence?: boolean }> }> }>(
            'GET',
            '/api/v1/schemas',
            undefined,
            true,
          ),
        ])
        if (cancelled) return
        if (briefRes.status === 'fulfilled') {
          const list = briefRes.value.items ?? briefRes.value.briefs ?? []
          setBriefs(list)
          if (list.length > 0) {
            setSelectedBriefId((prev) => prev || list[0].id)
          }
        } else {
          setLoadError(briefRes.reason instanceof Error ? briefRes.reason.message : '加载待办简报失败')
        }
        if (schemaRes.status === 'fulfilled') {
          const spec = schemaRes.value.items?.[0]?.spec ?? []
          if (Array.isArray(spec) && spec.length > 0) {
            setRecords(
              spec.map((f) => ({
                key: f.key,
                label: f.label,
                value: '',
                needEvidence: f.needEvidence ?? true,
              })),
            )
            setActiveFieldKey(spec[0].key)
          }
        }
      } catch (err) {
        if (!cancelled) {
          setLoadError(err instanceof Error ? err.message : '初始化数据加载失败')
        }
      }
    }
    void loadData()
    return () => {
      cancelled = true
    }
  }, [])

  const utterances = liveUtterances
  const activeCallId = utterances[0]?.callId ?? briefs.find((b) => b.id === selectedBriefId)?.callId ?? ''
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
    if (!activeFieldKey) return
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
    if (!activeCallId) {
      notify('暂无关联通话', '请在接入通话或选中简报后再提交采集记录', 'error')
      return
    }
    const missing = records.find((r) => r.needEvidence && r.channel !== 1)
    if (missing) {
      notify('缺少客户右声道证据', `请先点选右侧字幕中的客户原声为「${missing.label}」绑定证据锚点`, 'error')
      return
    }
    const primary = records.find((r) => r.channel === 1) ?? records[0]
    const matchedUtt = utterances.find((u) => u.seq === primary?.utteranceSeq) ?? utterances.find((u) => u.channel === 1)
    const payload = Object.fromEntries(records.map((r) => [r.key, r.value]))
    try {
      await apiFetch(
        'POST',
        `/api/v1/calls/${encodeURIComponent(activeCallId)}/record`,
        {
          schema_id: 'sch_01',
          schema_code: 'default_confirm',
          payload,
          data: payload,
          channel: 1,
          utterance_seq: matchedUtt?.seq ?? primary?.utteranceSeq ?? 1,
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
      await apiFetch('POST', `/api/v1/briefs/${brief.id}/claim`, {}, true)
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
      <section className="col-span-3 flex flex-col gap-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        {dueReminders.length > 0 && (
          <div data-testid="due-reminders-panel" className="space-y-1.5 rounded-xl border border-amber-400/40 bg-amber-500/15 p-2.5 text-xs">
            <div className="font-semibold text-amber-200">到点待回访提醒（{dueReminders.length}）</div>
            {dueReminders.slice(0, 3).map((r) => (
              <div key={r.brief_id} className="space-y-1 rounded-lg bg-slate-950/60 p-2">
                <div className="font-medium text-white">{r.title || r.phone || r.brief_id}</div>
                {r.latest_note && <div className="text-[11px] text-slate-300">{r.latest_note}</div>}
                <div className="flex gap-1.5 pt-1">
                  {r.phone && (
                    <button
                      type="button"
                      onClick={async () => {
                        try {
                          await softphoneRef.current?.dial(r.phone!)
                          setCallState('IN_CALL')
                          setVoiceCallState('live')
                          dismissReminder(r.brief_id)
                        } catch (err) {
                          notify('回拨失败', err instanceof Error ? err.message : '软电话未就绪', 'error')
                        }
                      }}
                      className="rounded bg-sky-600 px-2 py-0.5 text-[11px] text-white"
                    >
                      一键直拨
                    </button>
                  )}
                  <button
                    type="button"
                    onClick={async () => {
                      const nextAt = new Date(Date.now() + 15 * 60_000).toISOString()
                      try {
                        await apiFetch(
                          'POST',
                          `/api/v1/briefs/${encodeURIComponent(r.brief_id)}/followup`,
                          { note: '延后 15 分钟再回访', remind_at: nextAt, status: 'scheduled' },
                          true,
                        )
                        dismissReminder(r.brief_id)
                        notify('已延后 15 分钟', r.title || r.brief_id, 'info')
                      } catch (err) {
                        notify('延后失败', err instanceof Error ? err.message : '请求失败', 'error')
                      }
                    }}
                    className="rounded border border-white/15 px-2 py-0.5 text-[11px] text-slate-200"
                  >
                    延后 15m
                  </button>
                  <button
                    type="button"
                    onClick={() => dismissReminder(r.brief_id)}
                    className="rounded border border-white/10 px-2 py-0.5 text-[11px] text-slate-400"
                  >
                    忽略
                  </button>
                </div>
              </div>
            ))}
          </div>
        )}

        <div className="flex items-center justify-between">
          <h1 className="text-sm font-semibold text-white">通话控制</h1>
          <span className="text-[11px] text-slate-400">
            {seatState === 'standby_queued' ? '满席候补中' : '90s 动态续期'}
          </span>
        </div>

        {incomingCall && !incomingCall.autoAnswered && (
          <div className="space-y-2 rounded-xl border border-emerald-400/40 bg-emerald-500/15 p-3 text-xs">
            <div className="font-semibold text-emerald-200">呼入来电：{incomingCall.caller}</div>
            <div className="flex gap-2">
              <button
                type="button"
                onClick={async () => {
                  try {
                    await softphoneRef.current?.answerIncoming()
                    setCallState('IN_CALL')
                    setVoiceCallState('live')
                    setIncomingCall(null)
                  } catch (err) {
                    notify('接听失败', err instanceof Error ? err.message : '请重试', 'error')
                  }
                }}
                className="flex-1 rounded-lg bg-emerald-600 py-1.5 font-medium text-white hover:bg-emerald-500"
              >
                接听
              </button>
              <button
                type="button"
                onClick={async () => {
                  await softphoneRef.current?.rejectIncoming()
                  setIncomingCall(null)
                }}
                className="flex-1 rounded-lg border border-rose-400/40 bg-rose-500/20 py-1.5 font-medium text-rose-200 hover:bg-rose-500/30"
              >
                拒接
              </button>
            </div>
          </div>
        )}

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
                  setVoiceCallState('live')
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
                setVoiceCallState('standby')
              } catch (err) {
                notify('挂断失败', err instanceof Error ? err.message : '请重试', 'error')
              }
            }}
          >
            挂断
          </GlassButtonGroupItem>
        </GlassButtonGroup>

        <div className="space-y-3 rounded-xl border border-white/10 bg-slate-950/50 p-3">
          <SliderField
            label="耳麦增益"
            value={gain}
            min={0}
            max={100}
            onValueChange={(v) => {
              setGain(v)
              softphoneRef.current?.setGain(v)
            }}
          />
          <SwitchField label="轻量视图" checked={liteMode} onCheckedChange={setLiteMode} />
          <div className="text-[11px] text-slate-400">
            耳麦通道：{headsets[0]}
          </div>
        </div>

        <button
          type="button"
          disabled={!activeCallId}
          onClick={() => {
            if (!activeCallId) return
            openModal({
              kind: 'redline',
              alert: {
                callId: activeCallId,
                caller: activeBrief?.phone ?? dialQuery,
                entryLabel: activeBrief?.entryLabel ?? '重点来电',
                keyword: '立即人工处理',
                guardCode: 'G-URGENT-01',
                recentUtterances: utterances,
                receivedAtMs: Date.now(),
              },
            })
          }}
          className="rounded-xl border border-rose-500/30 bg-rose-500/10 py-2 text-xs text-rose-200 hover:bg-rose-500/20 disabled:opacity-40"
        >
          紧急来电转接
        </button>
      </section>

      <section className="col-span-5 flex flex-col gap-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="flex items-center justify-between gap-2">
          <h2 className="text-sm font-semibold text-white">通话实时声波与双轨字幕</h2>
          <div className="flex items-center gap-2">
            <span
              data-testid="voice-status-pill"
              className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-medium ${VOICE_STATE_META[voiceCallState].pillClass}`}
            >
              <span className={`size-1.5 rounded-full ${VOICE_STATE_META[voiceCallState].dotClass}`} />
              {VOICE_STATE_META[voiceCallState].label}
            </span>
            <span className="text-xs text-slate-400">
              {isCallActive ? '通话中（已冻结锁屏倒计时）' : '空闲待机'}
            </span>
          </div>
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
          {utterances.length === 0 ? (
            <div className="flex h-full items-center justify-center text-xs text-slate-400">
              等待实时通话接入后自动呈现双轨字幕
            </div>
          ) : (
            utterances.map((u) => (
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
            ))
          )}
        </div>
      </section>

      <section className="col-span-4 flex flex-col gap-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="flex items-center justify-between rounded-xl border border-white/10 bg-slate-950/70 px-3 py-2 text-xs">
          <span>
            声纹门锁：
            <strong className={gateState === 'locked' ? 'ml-1 text-amber-300' : 'ml-1 text-emerald-300'}>
              {gateState === 'locked'
                ? '锁定待声纹核验'
                : gateState === 'verified'
                  ? '声纹已核验'
                  : '人工核身已解锁'}
            </strong>
          </span>
          {gateState === 'locked' && activeCallId && (
            <button
              type="button"
              onClick={() => {
                const lastCustomerUtt = [...utterances].reverse().find((u) => u.channel === 1)
                openModal({
                  kind: 'voice_unlock',
                  callId: activeCallId,
                  utteranceSeq: lastCustomerUtt?.seq ?? 1,
                  onUnlocked: () => {
                    setGateState('manual_unlocked')
                    setProtectedMeta('已完成人工辅助核身，受保护详情已解锁')
                  },
                })
              }}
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
              {records.length === 0 ? (
                <div className="rounded-xl border border-white/10 bg-white/[0.02] p-3 text-xs text-slate-400">
                  暂无待填采集字段，可先在「表单与排期」中发布采集表单
                </div>
              ) : (
                records.map((rec) => (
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
                ))
              )}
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
              {briefs.length === 0 ? (
                <div className="rounded-xl border border-white/10 bg-white/[0.02] p-3 text-xs text-slate-400">
                  {loadError || '当前暂无待回拨的风险简报'}
                </div>
              ) : (
                briefs.map((b) => (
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
                ))
              )}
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
                disabled={!activeBrief}
                onClick={async () => {
                  if (!activeBrief) return
                  try {
                    await apiFetch('POST', `/api/v1/briefs/${activeBrief.id}/resolve`, { note: draftText }, true)
                    setBriefs((prev) =>
                      prev.map((item) => (item.id === activeBrief.id ? { ...item, resolved: true } : item)),
                    )
                    setDraftText('')
                    notify('简报已归档办结', activeBrief.entryLabel, 'success')
                  } catch (err) {
                    notify('归档办结失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
                  }
                }}
                className="h-10 rounded-full border border-white/15 bg-white/[0.04] px-3.5 text-xs text-slate-200 hover:bg-white/[0.1] disabled:opacity-40"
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
