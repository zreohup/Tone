import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useState } from 'react'
import { GlassActionButton } from './liquid-glass/glass-action-button'
import { GlassInput } from './liquid-glass/glass-input'
import { ToneLockup } from './tone-mark'
import { formatUserError } from '../err/auth-err'
import { useAppStore } from '../lib/store'

// L-Lock overlay: strictly 2 WebGL2 contexts (GlassInput + GlassActionButton), full opaque privacy backdrop
export function LockScreen() {
  const { session, unlockSession, switchShiftLogout, notify } = useAppStore()
  const [credKind, setCredKind] = useState<'password' | 'shift_pin' | 'sso_ticket'>('password')
  const [credential, setCredential] = useState('')
  const [ssoPromptOpen, setSsoPromptOpen] = useState(false)
  const [ssoTicket, setSsoTicket] = useState('')
  const [failures, setFailures] = useState(0)
  const [errMsg, setErrMsg] = useState('')

  const submitUnlock = async (kind: 'password' | 'shift_pin' | 'sso_ticket', secret: string) => {
    if (!secret.trim()) {
      setErrMsg(kind === 'sso_ticket' ? '请输入企业 SSO 重验票据' : '请输入解锁口令或当班解锁码')
      return
    }
    setErrMsg('')
    try {
      await unlockSession(kind, secret.trim())
      setCredential('')
      setSsoTicket('')
      setSsoPromptOpen(false)
      setFailures(0)
    } catch (err) {
      const nextFail = failures + 1
      setFailures(nextFail)
      if (nextFail >= 3) {
        notify('连续解锁失败 3 次', '已物理清空内存草稿并退回安全登录页', 'error')
        await switchShiftLogout()
        return
      }
      const msg = formatUserError(err, '身份核验未通过，请核对口令后重试。')
      setErrMsg(`${msg}（还可重试 ${3 - nextFail} 次）`)
    }
  }

  return (
    <div
      data-testid="l-lock-overlay"
      className="fixed inset-0 z-50 flex items-center justify-center bg-[#080C14] px-6 text-slate-100"
    >
      <div className="w-full max-w-md rounded-2xl border border-white/10 bg-[#0d1424] p-7 shadow-2xl">
        <div className="mb-5 space-y-3">
          <div className="flex items-center justify-between gap-3">
            <ToneLockup size={36} variant="dark" />
            <div className="inline-flex items-center gap-2 rounded-full border border-amber-400/30 bg-amber-500/10 px-2.5 py-0.5 text-xs font-medium text-amber-300">
              会话已锁定
            </div>
          </div>
          <div className="space-y-1">
            <h1 className="text-lg font-semibold text-white">
              {session?.displayName ?? '当前专席'} · 会话已锁定
            </h1>
            <p className="text-xs leading-relaxed text-slate-400">
              Tone 企业语音协同工作台 · 已卸载业务视图、归还并发席位并清零音频内存；未提交草稿已加密暂存，解锁后自动恢复。
            </p>
          </div>
        </div>

        <div className="mb-3 flex gap-2 text-xs">
          <button
            type="button"
            onClick={() => {
              setCredKind('password')
              setSsoPromptOpen(false)
            }}
            className={`rounded-full px-3 py-1 ${
              credKind === 'password' && !ssoPromptOpen ? 'bg-sky-600 text-white' : 'bg-white/[0.06] text-slate-300'
            }`}
          >
            账号口令
          </button>
          <button
            type="button"
            onClick={() => {
              setCredKind('shift_pin')
              setSsoPromptOpen(false)
            }}
            className={`rounded-full px-3 py-1 ${
              credKind === 'shift_pin' && !ssoPromptOpen ? 'bg-sky-600 text-white' : 'bg-white/[0.06] text-slate-300'
            }`}
          >
            当班解锁码
          </button>
        </div>

        <Field className="mb-4 flex flex-col gap-2">
          <FieldLabel className="text-xs font-medium text-slate-300">
            {credKind === 'shift_pin' ? '4 到 6 位当班解锁码' : '账号口令'}
          </FieldLabel>
          <GlassInput
            size="md"
            type="password"
            aria-label="账号口令或当班解锁码"
            clearable={false}
            value={credential}
            onValueChange={(val) => setCredential(val)}
            className="w-full text-white"
          />
        </Field>

        {ssoPromptOpen && (
          <Field className="mb-4 flex flex-col gap-1.5 rounded-xl border border-sky-500/30 bg-sky-500/10 p-3">
            <FieldLabel className="text-xs font-medium text-sky-200">
              企业 SSO 快捷重验票据（OIDC Ticket）
            </FieldLabel>
            <div className="flex gap-2">
              <input
                aria-label="企业 SSO 重验票据"
                value={ssoTicket}
                onChange={(e) => setSsoTicket(e.target.value)}
                className="h-9 min-w-0 flex-1 rounded-lg border border-white/15 bg-slate-950/70 px-3 text-xs text-white outline-none focus:border-sky-400"
              />
              <button
                type="button"
                onClick={() => void submitUnlock('sso_ticket', ssoTicket)}
                className="h-9 rounded-lg bg-sky-600 px-3 text-xs font-medium text-white hover:bg-sky-500"
              >
                确认重验
              </button>
            </div>
          </Field>
        )}

        {errMsg && (
          <div role="alert" className="mb-4 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
            {errMsg}
          </div>
        )}

        <div className="flex flex-wrap items-center gap-3">
          <GlassActionButton
            size="md"
            material="tinted"
            className="bg-sky-600 text-white"
            pendingLabel="核验中"
            successLabel="已解锁"
            onAction={() => submitUnlock(credKind, credential)}
          >
            解锁工位
          </GlassActionButton>

          <button
            type="button"
            onClick={() => void switchShiftLogout()}
            className="h-10 rounded-full border border-white/15 bg-white/[0.04] px-4 text-xs font-medium text-slate-200 hover:bg-white/[0.1]"
          >
            接班切换账号
          </button>

          <button
            type="button"
            onClick={() => {
              setCredKind('sso_ticket')
              setSsoPromptOpen((v) => !v)
              setErrMsg('')
            }}
            className="h-10 rounded-full border border-white/10 px-3 text-xs text-slate-300 hover:text-white"
          >
            企业 SSO 快捷重验
          </button>
        </div>
      </div>
    </div>
  )
}
