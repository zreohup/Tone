import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useState } from 'react'
import { CheckboxField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassBadge } from '../../components/liquid-glass/glass-badge'
import { GlassInput, GlassInputError } from '../../components/liquid-glass/glass-input'
import { ToneLockup } from '../../components/tone-mark'
import { formatUserError } from '../../err/auth-err'
import {
  ApiError,
  apiFetch,
  getDevicePubKey,
  getWailsBridge,
  isDesktopTarget,
  signInSession,
} from '../../lib/bridge'
import { useAppStore } from '../../lib/store'

interface AuthProviderInfo {
  id?: string
  name?: string
  auth_url?: string
}

export function LoginPage() {
  const { meta, setSession, navigate, openModal, notify } = useAppStore()
  const [tenantCode, setTenantCode] = useState(meta?.tenantCode ?? 'local')
  const [login, setLogin] = useState('')
  const [password, setPassword] = useState('')
  const [totpCode, setTotpCode] = useState('')
  const [unlockPin, setUnlockPin] = useState('')
  const [trustDevice, setTrustDevice] = useState(true)
  const [errMsg, setErrMsg] = useState('')
  const [oidcEnabled, setOidcEnabled] = useState(false)
  const [ssoProvider, setSsoProvider] = useState<AuthProviderInfo | null>(null)

  const insecureBrowserHttp =
    typeof window !== 'undefined' && !getWailsBridge() && window.isSecureContext === false
  const httpsHintHost = typeof window !== 'undefined' ? window.location.hostname || '127.0.0.1' : '127.0.0.1'

  useEffect(() => {
    let cancelled = false
    const probeProviders = async () => {
      try {
        const res = await apiFetch<{
          oidc_enabled?: boolean
          providers?: AuthProviderInfo[]
        }>('GET', '/api/v1/auth/providers', undefined, false)
        if (cancelled) return
        const enabled = Boolean(res.oidc_enabled)
        setOidcEnabled(enabled)
        if (enabled && Array.isArray(res.providers) && res.providers.length > 0) {
          setSsoProvider(res.providers[0])
        }
      } catch {
        if (!cancelled) setOidcEnabled(false)
      }
    }
    void probeProviders()
    return () => {
      cancelled = true
    }
  }, [])

  const handleSsoLogin = () => {
    const targetUrl = ssoProvider?.auth_url?.trim() || '/api/v1/auth/oidc/start'
    if (typeof window !== 'undefined') {
      window.location.assign(targetUrl)
    }
  }

  const handleLogin = async () => {
    setErrMsg('')
    if (!login.trim() || !password) {
      setErrMsg('请输入机构工号与登录口令')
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
          setErrMsg('一线坐席与业务主管仅允许在桌面客户端登录，请切换至桌面端操作')
          return
        }
        if (
          err.status === 202 ||
          err.code === 'device_enrollment_required' ||
          err.code === 'device_not_enrolled' ||
          err.code === 'device_quota_exceeded'
        ) {
          const data = err.data ?? {}
          const enrollTicket = typeof data.enroll_ticket === 'string' ? data.enroll_ticket : ''
          const fpFromResp = typeof data.fp_prefix === 'string' ? data.fp_prefix : ''
          const fpPrefix =
            fpFromResp ||
            (await getDevicePubKey()
              .then((k) => k.fp_sha256_hex.slice(0, 12).toUpperCase())
              .catch(() => '待核验'))
          const expiresInSec = Number(data.expires_in_sec ?? data.expires_in ?? 300)
          const attemptsLeft = Number(data.attempts_left ?? 3)
          openModal({
            kind: 'enroll',
            fpPrefix,
            enrollTicket,
            tenantCode: tenantCode.trim() || 'local',
            login: login.trim(),
            expiresInSec,
            attemptsLeft,
          })
          return
        }
      }
      setErrMsg(formatUserError(err, '登录核验未通过，请确认工号、口令与动态核验码'))
    }
  }

  return (
    <div data-testid="page-p1-login" className="flex min-h-screen flex-col items-center justify-center gap-6 bg-[#0a0a0a] px-4">
      <div className="w-full max-w-md glow-frame rounded-[10px] p-7">
        <div className="mb-5 space-y-3">
          <div className="flex items-center justify-between gap-3">
            <ToneLockup size={36} variant="dark" />
            <GlassBadge tint={0.5}>加密通道</GlassBadge>
          </div>
          <div>
            <h1 className="text-lg font-semibold text-white">机构成员统一登录</h1>
            <p className="text-xs text-[#9b9b9b]">
              {meta?.brandName ?? 'Tone 企业语音协同工作台'} · {isDesktopTarget() ? '桌面客户端' : '网页管理端'}
            </p>
          </div>
        </div>

        {insecureBrowserHttp && (
          <div
            data-testid="insecure-context-warning"
            role="alert"
            className="mb-4 rounded-xl border border-amber-400/40 bg-amber-500/15 p-3 text-xs leading-relaxed text-amber-200"
          >
            当前连接未加密，请改用{' '}
            <span className="font-mono text-white">https://{httpsHintHost}:8443</span> 或使用桌面客户端登录。
          </div>
        )}

        <div className="space-y-3.5">
          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-[#c4c4c4]">机构空间码</FieldLabel>
            <input
              aria-label="机构空间码"
              value={tenantCode}
              onChange={(e) => setTenantCode(e.target.value)}
              className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 text-sm font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>

          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-[#c4c4c4]">机构工号</FieldLabel>
            <input
              aria-label="机构工号"
              autoComplete="username"
              value={login}
              onChange={(e) => setLogin(e.target.value)}
              className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>

          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-[#c4c4c4]">登录口令</FieldLabel>
            <input
              aria-label="登录口令"
              type="password"
              autoComplete="current-password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>

          <Field invalid={Boolean(errMsg)} className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-[#c4c4c4]">手机六位动态核验码（未启用可留空）</FieldLabel>
            <GlassInput
              size="md"
              inputMode="numeric"
              clearable={false}
              aria-label="手机六位动态核验码"
              value={totpCode}
              onValueChange={setTotpCode}
              className="w-full text-white"
            />
            {errMsg && <GlassInputError match>{errMsg}</GlassInputError>}
          </Field>

          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-[#c4c4c4]">当班快捷解锁码（选填 4 到 6 位）</FieldLabel>
            <input
              aria-label="当班快捷解锁码"
              type="password"
              maxLength={6}
              value={unlockPin}
              onChange={(e) => setUnlockPin(e.target.value)}
              className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>

          <div className="flex items-center justify-between pt-1">
            <CheckboxField
              label="信任本机终端设备"
              checked={trustDevice}
              onCheckedChange={setTrustDevice}
            />
            <button
              type="button"
              onClick={() => openModal({ kind: 'reset_req' })}
              className="text-xs text-[#9b9b9b] hover:text-[#81ff07]"
            >
              申请协助重置
            </button>
          </div>

          <div className="flex items-center justify-between gap-2 pt-2">
            <div className="flex gap-2">
              <button
                type="button"
                onClick={() => navigate('/connect')}
                className="h-10 rounded-full border border-white/[0.16] bg-white/[0.04] px-3.5 text-xs text-[#c4c4c4] hover:bg-white/[0.1]"
              >
                切换服务节点
              </button>
              {oidcEnabled && (
                <button
                  type="button"
                  onClick={handleSsoLogin}
                  className="h-10 rounded-full border border-white/[0.16] bg-white/[0.04] px-3.5 text-xs text-white/85 hover:bg-white/[0.1]"
                >
                  {ssoProvider?.name ? `${ssoProvider.name} 登录` : '企业单点登录'}
                </button>
              )}
            </div>

            <GlassActionButton
              size="md"
              material="tinted"
              className="bg-[#81ff07] font-semibold text-black"
              pendingLabel="核验中"
              successLabel="已进入"
              onAction={handleLogin}
            >
              安全登录
            </GlassActionButton>
          </div>
        </div>
      </div>
      <footer className="text-center text-[11px] text-[#737373]">
        版权所有 浙江星瀚云科技有限公司
      </footer>
    </div>
  )
}
