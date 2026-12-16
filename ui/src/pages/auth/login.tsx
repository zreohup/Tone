import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useState } from 'react'
import { CheckboxField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassBadge } from '../../components/liquid-glass/glass-badge'
import { GlassInput, GlassInputError } from '../../components/liquid-glass/glass-input'
import { ApiError, getDevicePubKey, getWailsBridge, isDesktopTarget, signInSession } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'

export function LoginPage() {
  const { meta, setSession, navigate, openModal, notify } = useAppStore()
  const [tenantCode, setTenantCode] = useState(meta?.tenantCode ?? 'local')
  const [login, setLogin] = useState('')
  const [password, setPassword] = useState('')
  const [totpCode, setTotpCode] = useState('')
  const [unlockPin, setUnlockPin] = useState('')
  const [trustDevice, setTrustDevice] = useState(true)
  const [errMsg, setErrMsg] = useState('')
  const insecureBrowserHttp =
    typeof window !== 'undefined' && !getWailsBridge() && window.isSecureContext === false
  const httpsHintHost = typeof window !== 'undefined' ? window.location.hostname || '127.0.0.1' : '127.0.0.1'

  const handleLogin = async () => {
    setErrMsg('')
    if (!login.trim() || !password) {
      setErrMsg('请输入机构工号与口令')
      return
    }
    try {
      const view = await signInSession({
        tenantCode: tenantCode.trim() || 'local',
        login: login.trim(),
        password,
        totpCode: totpCode.trim() || undefined,
        unlockPin: unlockPin.trim() || undefined,
        endpoint: meta?.serverUrl,
      })
      setSession(view)
      notify('身份核验通过', `${view.displayName} 已安全接入`, 'success')
    } catch (err) {
      if (err instanceof ApiError) {
        if (err.code === 'desktop_client_required') {
          setErrMsg('一线专席与主管仅允许在桌面端登录，Web 端已物理拦截')
          return
        }
        if (err.code === 'device_enrollment_required' || err.code === 'device_not_enrolled' || err.code === 'device_quota_exceeded') {
          const fpPrefix = await getDevicePubKey()
            .then((k) => k.fp_sha256_hex.slice(0, 12).toUpperCase())
            .catch(() => 'PENDING')
          openModal({ kind: 'enroll', fpPrefix })
          return
        }
        setErrMsg(err.message)
        return
      }
      setErrMsg('登录核验未通过，请确认工号、口令与动态核验码')
    }
  }

  return (
    <div data-testid="page-p1-login" className="flex min-h-screen items-center justify-center bg-[#080C14] px-4">
      <div className="w-full max-w-md rounded-2xl border border-white/10 bg-[#0d1424] p-7 shadow-2xl">
        <div className="mb-5 flex items-center justify-between">
          <div>
            <h1 className="text-lg font-semibold text-white">机构成员统一登录</h1>
            <p className="text-xs text-slate-400">
              {meta?.brandName ?? 'Vox'} · {isDesktopTarget() ? '桌面安全终端' : 'Web 受控管理口'}
            </p>
          </div>
          <GlassBadge tint={0.5}>
            TLS
          </GlassBadge>
        </div>

        {insecureBrowserHttp && (
          <div
            data-testid="insecure-context-warning"
            role="alert"
            className="mb-4 rounded-xl border border-amber-400/40 bg-amber-500/15 p-3 text-xs leading-relaxed text-amber-200"
          >
            当前处于非安全 HTTP 上下文，浏览器不支持原生 P-256 会话签名。请访问{' '}
            <span className="font-mono text-white">https://{httpsHintHost}:8443</span> 或改用桌面端登录。
          </div>
        )}

        <div className="space-y-3.5">
          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-slate-300">机构空间码</FieldLabel>
            <input
              aria-label="机构空间码"
              value={tenantCode}
              onChange={(e) => setTenantCode(e.target.value)}
              className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm font-mono text-white outline-none focus:border-sky-400"
            />
          </Field>

          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-slate-300">机构工号</FieldLabel>
            <input
              aria-label="机构工号"
              autoComplete="username"
              value={login}
              onChange={(e) => setLogin(e.target.value)}
              className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-sky-400"
            />
          </Field>

          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-slate-300">登录口令</FieldLabel>
            <input
              aria-label="登录口令"
              type="password"
              autoComplete="current-password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-sky-400"
            />
          </Field>

          <Field invalid={Boolean(errMsg)} className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-slate-300">六位动态核验码</FieldLabel>
            <GlassInput
              size="md"
              inputMode="numeric"
              clearable={false}
              aria-label="六位动态核验码"
              value={totpCode}
              onValueChange={setTotpCode}
              className="w-full text-white"
            />
            {errMsg && <GlassInputError match>{errMsg}</GlassInputError>}
          </Field>

          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-slate-300">当班快捷解锁码（选填 4 到 6 位）</FieldLabel>
            <input
              aria-label="当班快捷解锁码"
              type="password"
              maxLength={6}
              value={unlockPin}
              onChange={(e) => setUnlockPin(e.target.value)}
              className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-sky-400"
            />
          </Field>

          <div className="flex items-center justify-between pt-1">
            <CheckboxField
              label="信任本机硬件密钥"
              checked={trustDevice}
              onCheckedChange={setTrustDevice}
            />
            <button
              type="button"
              onClick={() => openModal({ kind: 'reset_req' })}
              className="text-xs text-slate-400 hover:text-sky-300"
            >
              申请协助重置
            </button>
          </div>

          <div className="flex items-center justify-between gap-2 pt-2">
            <div className="flex gap-2">
              <button
                type="button"
                onClick={() => navigate('/connect')}
                className="h-10 rounded-full border border-white/15 bg-white/[0.04] px-3.5 text-xs text-slate-300 hover:bg-white/[0.1]"
              >
                切换端点
              </button>
              <button
                type="button"
                onClick={() => notify('企业 SSO 通道', '已就绪 OIDC PKCE 与目录单点登录')}
                className="h-10 rounded-full border border-white/15 bg-white/[0.04] px-3.5 text-xs text-slate-200 hover:bg-white/[0.1]"
              >
                企业 SSO
              </button>
            </div>

            <GlassActionButton
              size="md"
              material="tinted"
              className="bg-sky-600 text-white"
              pendingLabel="核验中"
              successLabel="已进入"
              onAction={handleLogin}
            >
              安全登录
            </GlassActionButton>
          </div>
        </div>
      </div>
    </div>
  )
}
