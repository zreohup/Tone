import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useState } from 'react'
import { VoxCheckbox } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassCard } from '../../components/liquid-glass/glass-card'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { callVoxApi } from '../../lib/bridge'
import { useVoxStore } from '../../lib/store'
import type { GuardItem, VoiceItem } from '../../lib/types'

const INITIAL_VOICES: VoiceItem[] = [
  {
    id: 'vc_01',
    name: '机构标准客服女声',
    role: 'tts_clone',
    status: 'ready',
    snrDb: 24.5,
    werAccuracyPct: 96,
    authDocHash: 'sha256:7c21e0a1',
    watermarkTag: 'BCH(63,51)',
  },
]

const INITIAL_GUARDS: GuardItem[] = [
  {
    id: 'grd_01',
    code: 'G-URGENT-01',
    keyword: '立即人工处理',
    aliases: ['立刻转人工', '马上找人工'],
    action: 'flush_transfer',
    negationGuard: true,
    collisionRisk: 0.01,
    enabled: true,
  },
  {
    id: 'grd_02',
    code: 'G-COMPLAINT-02',
    keyword: '投诉到底',
    aliases: ['我要投诉'],
    action: 'flush_transfer',
    negationGuard: true,
    collisionRisk: 0.02,
    enabled: true,
  },
]

export function SpeechPage() {
  const { openModal, notify } = useVoxStore()
  const [voices, setVoices] = useState<VoiceItem[]>(INITIAL_VOICES)
  const [guards, setGuards] = useState<GuardItem[]>(INITIAL_GUARDS)
  const [challengePhrase, setChallengePhrase] = useState('蓝鲸跃过静谧海湾九号浮标')
  const [isRecording10s, setIsRecording10s] = useState(false)
  const [authorized, setAuthorized] = useState(false)
  const [query, setQuery] = useState('')
  const [newKeyword, setNewKeyword] = useState('')
  const [sandboxText, setSandboxText] = useState('我现在不难受，不需要转人工')
  const [sandboxResult, setSandboxResult] = useState('命中否定前缀豁免：0.4ms（未误触发转接）')

  const toggleSample = async () => {
    if (!isRecording10s) {
      setChallengePhrase('青松映照晨雾驿站七号灯塔')
      setIsRecording10s(true)
      notify('10s 活体采样开始', '请清晰朗读随机动态口令', 'info')
      return
    }
    setIsRecording10s(false)
    if (!authorized) {
      notify('请先勾选书面授权声明', '克隆音色必须绑定书面授权哈希', 'error')
      return
    }
    try {
      await callVoxApi(
        'POST',
        '/api/v1/voices/enroll',
        {
          name: '新注册活体音色',
          phrase: challengePhrase,
          role: 'tts_clone',
          snr_db: 22.8,
          auth_doc_hash: 'sha256:b910d3f2',
          enabled: true,
        },
        true,
      )
      setVoices((prev) => [
        {
          id: `vc_${Date.now()}`,
          name: '新注册活体音色',
          role: 'tts_clone',
          status: 'ready',
          snrDb: 22.8,
          werAccuracyPct: 94,
          authDocHash: 'sha256:b910d3f2',
          watermarkTag: 'BCH(63,51)',
        },
        ...prev,
      ])
      notify('活体声纹建档完成', '已通过 SNR>=18dB 与字准率>=90% 双核验', 'success')
    } catch (err) {
      notify('活体建档失败', err instanceof Error ? err.message : '声纹核验未通过', 'error')
    }
  }

  const testSandbox = async () => {
    try {
      const res = await callVoxApi<{ matched_codes: string[] }>(
        'POST',
        '/api/v1/guards/test',
        { text: sandboxText },
        true,
      )
      const codes = res.matched_codes ?? []
      setSandboxResult(
        codes.length > 0
          ? `命中规则 ${codes.join(', ')}（触发 <=15ms 冲刷）`
          : '安全放行（否定前缀豁免或未命中红线词条）',
      )
    } catch (err) {
      notify('红线拨测失败', err instanceof Error ? err.message : '请求失败', 'error')
    }
  }

  const publishGuards = async () => {
    try {
      if (newKeyword.trim()) {
        const kw = newKeyword.trim()
        const code = `G-CUST-${guards.length + 1}`
        await callVoxApi(
          'POST',
          '/api/v1/guards',
          {
            code,
            phrases: [kw],
            action: 'flush_transfer',
            aliases: [],
            enabled: true,
          },
          true,
        )
        const item: GuardItem = {
          id: `grd_${Date.now()}`,
          code,
          keyword: kw,
          aliases: [],
          action: 'flush_transfer',
          negationGuard: true,
          collisionRisk: 0.01,
          enabled: true,
        }
        setGuards((prev) => [item, ...prev])
        setNewKeyword('')
      }
      notify('红线词库热更新成功', '双数组自动机已在 100ms 内生效', 'success')
    } catch (err) {
      notify('红线规则发布失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
    }
  }

  const visibleGuards = guards.filter((g) => !query || g.keyword.includes(query) || g.code.includes(query))

  return (
    <div data-testid="page-p4-3" className="grid grid-cols-12 gap-4">
      {/* Left pane: 10s liveness voice enrollment */}
      <section className="col-span-5 flex flex-col gap-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="flex items-center justify-between">
          <h1 className="text-base font-semibold text-white">活体音色与声纹建档</h1>
          <span className="text-xs text-slate-400">{isRecording10s ? '采样中' : '就绪'}</span>
        </div>

        <div className="rounded-xl border border-sky-400/30 bg-sky-500/10 p-3 text-xs">
          <div className="text-slate-400">10s 一次性随机活体口令（120s 有效）：</div>
          <div className="mt-1 text-sm font-semibold text-sky-200">{challengePhrase}</div>
        </div>

        <GlassCard live={isRecording10s} blur={2} tint={0.45} className="h-32 rounded-2xl p-3">
          <div className="flex items-center justify-between text-xs text-slate-300">
            <span>麦克风实时 SNR 频谱折射窗</span>
            <span className="tabular-nums text-emerald-300">{isRecording10s ? '23.4 dB' : '待采样'}</span>
          </div>
          <div className="mt-4 flex h-14 items-end gap-1.5">
            {[28, 45, 70, 52, 85, 63, 40, 76, 58, 44, 68, 50].map((h, i) => (
              <span
                key={i}
                style={{ height: `${isRecording10s ? h : 18}%` }}
                className="flex-1 rounded-t bg-sky-400/70 transition-all"
              />
            ))}
          </div>
        </GlassCard>

        <GlassButtonGroup size="md">
          <GlassButtonGroupItem onClick={() => void toggleSample()}>
            {isRecording10s ? '结束并建档' : '10s 活体采样'}
          </GlassButtonGroupItem>
          <GlassButtonGroupItem onClick={() => notify('原声复听', '仅内存缓冲回放')}>
            原声复听
          </GlassButtonGroupItem>
          <GlassButtonGroupItem onClick={() => notify('带水印试听', 'Ch0 已嵌入 51-bit BCH 水印')}>
            带水印试听
          </GlassButtonGroupItem>
        </GlassButtonGroup>

        <VoxCheckbox
          label="已签署书面声音授权声明"
          checked={authorized}
          onCheckedChange={setAuthorized}
        />

        <div className="space-y-2 border-t border-white/10 pt-2 text-xs">
          {voices.map((v) => (
            <div key={v.id} className="flex items-center justify-between rounded-xl border border-white/10 bg-white/[0.03] px-3 py-2">
              <div>
                <div className="font-medium text-white">{v.name}</div>
                <div className="text-[11px] text-slate-400">
                  SNR {v.snrDb}dB · 字准率 {v.werAccuracyPct}% · {v.watermarkTag}
                </div>
              </div>
              <button
                type="button"
                onClick={() => {
                  setVoices((prev) => prev.map((x) => (x.id === v.id ? { ...x, status: 'revoked' } : x)))
                  notify('音色已撤权', '相关路由已无感回退至机构默认标准音色', 'success')
                }}
                className="rounded border border-rose-500/30 px-2 py-1 text-rose-300 hover:bg-rose-500/15"
              >
                撤权
              </button>
            </div>
          ))}
        </div>
      </section>

      {/* Right pane: 0.1s redline guard词库 & sandbox */}
      <section className="col-span-7 flex flex-col justify-between gap-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="space-y-3">
          <div className="flex h-12 items-center justify-between gap-3">
            <h2 className="text-base font-semibold text-white">红线词库与否定前缀沙盒</h2>
            <GlassSearch
              label="检索红线拦截词条"
              hintText="检索红线拦截词条"
              onQueryChange={setQuery}
              layers={[
                {
                  value: 'guards',
                  label: '规则',
                  icon: <span className="text-xs">!</span>,
                  items: guards.map((g) => ({ value: g.id, label: `${g.code} ${g.keyword}` })),
                },
              ]}
              className="w-64"
            />
          </div>

          <div className="max-h-52 overflow-y-auto rounded-xl border border-white/10">
            <table className="w-full text-left text-xs">
              <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
                <tr className="h-9">
                  <th className="px-3">规则编码</th>
                  <th className="px-3">拦截词条</th>
                  <th className="px-3">否定豁免</th>
                  <th className="px-3">动作</th>
                  <th className="px-3">操作</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-white/5">
                {visibleGuards.map((g) => (
                  <tr key={g.id} className="h-9">
                    <td className="px-3 font-mono text-sky-300">{g.code}</td>
                    <td className="px-3 text-white">{g.keyword}</td>
                    <td className="px-3 text-emerald-300">{g.negationGuard ? '前4字保护' : '关闭'}</td>
                    <td className="px-3 text-amber-300">{g.action}</td>
                    <td className="px-3">
                      <button
                        type="button"
                        onClick={() =>
                          openModal({
                            kind: 'confirm_slide',
                            title: `删除红线词条 ${g.keyword}`,
                            description: '删除后自动机立即热重编，可能影响高敏来电秒级转人工策略。',
                            confirmLabel: '向右滑动确认删除',
                            danger: true,
                            onConfirm: async () => {
                              try {
                                await callVoxApi(
                                  'POST',
                                  '/api/v1/guards',
                                  {
                                    id: g.id,
                                    code: g.code,
                                    phrases: [g.keyword],
                                    action: g.action,
                                    enabled: false,
                                  },
                                  true,
                                )
                                setGuards((prev) => prev.filter((item) => item.id !== g.id))
                                notify('红线词条已停用', g.code, 'success')
                              } catch (err) {
                                notify('停用失败', err instanceof Error ? err.message : '请求失败', 'error')
                                throw err
                              }
                            },
                          })
                        }
                        className="text-rose-300 hover:underline"
                      >
                        删除
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>

          <div className="grid grid-cols-2 gap-3 text-xs">
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-slate-300">新增红线词条</FieldLabel>
              <input
                aria-label="新增红线词条"
                value={newKeyword}
                onChange={(e) => setNewKeyword(e.target.value)}
                className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-white outline-none focus:border-rose-400"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-slate-300">口音与否定前缀拨测语句</FieldLabel>
              <div className="flex gap-2">
                <input
                  aria-label="口音与否定前缀拨测语句"
                  value={sandboxText}
                  onChange={(e) => setSandboxText(e.target.value)}
                  className="h-10 min-w-0 flex-1 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-white outline-none focus:border-sky-400"
                />
                <button
                  type="button"
                  onClick={() => void testSandbox()}
                  className="h-10 rounded-xl border border-white/15 bg-white/[0.06] px-3 text-white hover:bg-white/[0.12]"
                >
                  拨测
                </button>
              </div>
            </Field>
          </div>

          <div className="rounded-xl border border-white/10 bg-slate-950/60 px-3 py-2 text-xs text-emerald-300">
            {sandboxResult}
          </div>
        </div>

        <div className="flex h-10 items-center justify-between border-t border-white/10 pt-3">
          <span className="text-xs text-slate-400">值班应急手机溢出强制校验 DTMF 1 防语音信箱吞单</span>
          <GlassActionButton
            size="md"
            material="tinted"
            className="bg-rose-600 text-white"
            pendingLabel="热编译中"
            successLabel="已发布"
            resetAfter={1000}
            onAction={publishGuards}
          >
            热更新发布规则
          </GlassActionButton>
        </div>
      </section>
    </div>
  )
}
