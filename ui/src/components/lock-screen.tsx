import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useState } from 'react'
import { GlassActionButton } from './liquid-glass/glass-action-button'
import { GlassInput } from './liquid-glass/glass-input'
import { useVoxStore } from '../lib/store'

// L-Lock overlay: strictly 2 WebGL2 contexts (GlassInput + GlassActionButton), full opaque privacy backdrop
export function LockScreen() {
  const { session, unlockSession, switchShiftLogout, notify } = useVoxStore()
  const [credential, setCredential] = useState('')
  const [failures, setFailures] = useState(0)
  const [errMsg, setErrMsg] = useState('')

  const handleUnlock = async () => {
    if (!credential.trim()) {
      setErrMsg('请输入解锁口令或当班解锁码')
      return
    }
    setErrMsg('')
    try {
      await unlockSession(credential)
      setCredential('')
      setFailures(0)
    } catch {
      const nextFail = failures + 1
      setFailures(nextFail)
      if (nextFail >= 3) {
        notify('连续解锁失败 3 次', '已物理清空内存草稿并退回安全登录页', 'error')
        await switchShiftLogout()
        return
      }
      setErrMsg(`核验未通过，还可重试 ${3 - nextFail} 次`)
    }
  }

  return (
    <div
      data-testid="l-lock-overlay"
      className="fixed inset-0 z-50 flex items-center justify-center bg-[#080C14] px-6 text-slate-100"
    >
      <div className="w-full max-w-md rounded-2xl border border-white/10 bg-[#0d1424] p-7 shadow-2xl">
        <div className="mb-5 space-y-1.5">
          <div className="inline-flex items-center gap-2 rounded-full border border-amber-400/30 bg-amber-500/10 px-2.5 py-0.5 text-xs font-medium text-amber-300">
            离席隐私保护幕布
          </div>
          <h1 className="text-lg font-semibold text-white">
            {session?.displayName ?? '当前专席'} · 会话已锁定
          </h1>
          <p className="text-xs leading-relaxed text-slate-400">
            已卸载业务视图、归还并发席位并清零音频内存；未提交草稿已加密暂存，解锁后自动恢复。
          </p>
        </div>

        <Field className="mb-4 flex flex-col gap-2">
          <FieldLabel className="text-xs font-medium text-slate-300">
            账号口令或当班解锁码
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
            onAction={handleUnlock}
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
            onClick={() => void handleUnlock()}
            className="h-10 rounded-full border border-white/10 px-3 text-xs text-slate-400 hover:text-slate-200"
          >
            企业 SSO 快捷重验
          </button>
        </div>
      </div>
    </div>
  )
}
