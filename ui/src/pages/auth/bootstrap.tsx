import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useState } from 'react'
import { SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassBadge } from '../../components/liquid-glass/glass-badge'
import { GlassInput, GlassInputError } from '../../components/liquid-glass/glass-input'
import { ToneLockup } from '../../components/tone-mark'
import { formatUserError } from '../../err/auth-err'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'

const BASE32_ALPHABET = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'

function generateTotpSecret(): string {
  const bytes = new Uint8Array(20)
  if (typeof window !== 'undefined' && window.crypto?.getRandomValues) {
    window.crypto.getRandomValues(bytes)
  } else {
    for (let i = 0; i < bytes.length; i += 1) {
      bytes[i] = (Date.now() + i * 37) & 0xff
    }
  }
  let bits = 0
  let value = 0
  let out = ''
  for (const byte of bytes) {
    value = (value << 8) | byte
    bits += 8
    while (bits >= 5) {
      out += BASE32_ALPHABET[(value >>> (bits - 5)) & 31]
      bits -= 5
    }
  }
  if (bits > 0) {
    out += BASE32_ALPHABET[(value << (5 - bits)) & 31]
  }
  return out
}

function extractSetupCodeFromUrl(): string {
  if (typeof window === 'undefined') return ''
  const hash = window.location.hash || ''
  const qIdx = hash.indexOf('?')
  if (qIdx >= 0) {
    const params = new URLSearchParams(hash.slice(qIdx + 1))
    const code = params.get('setup_code')?.trim() ?? ''
    if (code) {
      const cleanHash = hash.slice(0, qIdx) || '#/bootstrap'
      try {
        window.history.replaceState(null, '', `${window.location.pathname}${cleanHash}`)
      } catch {
        // ignore restricted history environments
      }
      return code
    }
  }
  if (window.location.search) {
    const params = new URLSearchParams(window.location.search)
    const code = params.get('setup_code')?.trim() ?? ''
    if (code) {
      try {
        window.history.replaceState(null, '', `${window.location.pathname}#/bootstrap`)
      } catch {
        // ignore restricted history environments
      }
      return code
    }
  }
  return ''
}

export function BootstrapPage({ mode }: { mode: 'bootstrap' | 'force-password' }) {
  const { session, setSession, navigate, notify } = useAppStore()
  const [token, setToken] = useState('')
  const [setupAutoFilled, setSetupAutoFilled] = useState(false)
  const [licenseMode, setLicenseMode] = useState<'eval' | 'commercial'>('eval')
  const [licContent, setLicContent] = useState('')
  const [adminLogin, setAdminLogin] = useState('orgadmin')
  const [adminName, setAdminName] = useState('机构管理员')
  const [enableTotp, setEnableTotp] = useState(false)
  const [totpSecret, setTotpSecret] = useState('')
  const [qrSvg, setQrSvg] = useState<{ viewBox: string; pathD: string } | null>(null)
  const [clockSkewSec, setClockSkewSec] = useState<number | null>(null)
  const [oldPassword, setOldPassword] = useState('')
  const [newPassword, setNewPassword] = useState('')
  const [confirmPassword, setConfirmPassword] = useState('')
  const [totpCode, setTotpCode] = useState('')
  const [errMsg, setErrMsg] = useState('')

  useEffect(() => {
    if (mode !== 'bootstrap') return
    const code = extractSetupCodeFromUrl()
    if (code) {
      setToken(code)
      setSetupAutoFilled(true)
    }

    let cancelled = false
    const checkClock = async () => {
      try {
        const res = await apiFetch<{ server_unix_ms?: number }>('GET', '/api/v1/meta', undefined, false)
        if (cancelled) return
        if (typeof res.server_unix_ms === 'number' && res.server_unix_ms > 0) {
          const diffSec = Math.round(Math.abs(Date.now() - res.server_unix_ms) / 1000)
          if (diffSec > 30) {
            setClockSkewSec(diffSec)
          }
        }
      } catch {
        // non-blocking clock probe
      }
    }
    void checkClock()
    return () => {
      cancelled = true
    }
  }, [mode])

  useEffect(() => {
    if (!enableTotp) {
      setQrSvg(null)
      return
    }
    const secret = totpSecret || generateTotpSecret()
    if (!totpSecret) {
      setTotpSecret(secret)
    }
    let cancelled = false
    const account = encodeURIComponent((adminLogin.trim() || 'orgadmin').slice(0, 32))
    const uri = `otpauth://totp/Tone:${account}?secret=${secret}&issuer=Tone&digits=6&period=30`
    void import('../../lib/qr-svg')
      .then((mod) => {
        if (cancelled) return
        const rendered = mod.renderQrSvgData(uri, { ecc: 'M', quietZone: 2 })
        setQrSvg({ viewBox: rendered.viewBox, pathD: rendered.pathD })
      })
      .catch(() => {
        if (!cancelled) setQrSvg(null)
      })
    return () => {
      cancelled = true
    }
  }, [enableTotp, totpSecret, adminLogin])

  const validateStrongPwd = (pwd: string): string | null => {
    if (pwd.length < 10) return '新口令长度至少需要 10 位字符'
    let classes = 0
    if (/[A-Z]/.test(pwd)) classes += 1
    if (/[a-z]/.test(pwd)) classes += 1
    if (/[0-9]/.test(pwd)) classes += 1
    if (/[^A-Za-z0-9]/.test(pwd)) classes += 1
    if (classes < 3) return '新口令需同时包含大写字母、小写字母、数字和符号中的至少三类'
    const targetLogin = mode === 'bootstrap' ? adminLogin : (session?.login ?? '')
    if (targetLogin && pwd.toLowerCase().includes(targetLogin.toLowerCase())) {
      return '新口令不能包含员工工号'
    }
    return null
  }

  const handleLicFile = (file: File | null) => {
    if (!file) return
    const reader = new FileReader()
    reader.onload = () => {
      const text = typeof reader.result === 'string' ? reader.result.trim() : ''
      if (text) setLicContent(text)
    }
    reader.readAsText(file)
  }

  const handleSubmit = async () => {
    setErrMsg('')
    const pwdErr = validateStrongPwd(newPassword)
    if (pwdErr) {
      setErrMsg(pwdErr)
      return
    }
    if (newPassword !== confirmPassword) {
      setErrMsg('两次输入的新口令不一致，请重新核对')
      return
    }

    try {
      if (mode === 'bootstrap') {
        if (!token.trim()) {
          setErrMsg('请输入安装脚本输出的一次性引导码')
          return
        }
        if (licenseMode === 'commercial' && !licContent.trim()) {
          setErrMsg('请粘贴商业许可文件内容，或切换为 30 天标准评估许可')
          return
        }
        if (enableTotp && totpCode.trim().length < 6) {
          setErrMsg('请使用手机验证器扫码并输入 6 位动态核验码')
          return
        }
        await apiFetch<{ bootstrapped: boolean; tenant_id: string }>(
          'POST',
          '/api/v1/auth/bootstrap',
          {
            bootstrap_token: token.trim(),
            eval_license: licenseMode === 'eval',
            lic_base64: licenseMode === 'commercial' ? licContent.trim() : '',
            admin_login: adminLogin.trim(),
            admin_name: adminName.trim() || adminLogin.trim(),
            admin_pwd: newPassword,
            enable_totp: enableTotp,
            totp_secret: enableTotp ? totpSecret : '',
            totp_code: enableTotp ? totpCode.trim() : '',
          },
          false,
        )
        notify('系统首次激活成功', '引导码已自动作废并创建首位机构管理员，请使用新口令登录', 'success')
        navigate('/login')
        return
      }

      await apiFetch<{ password_changed: boolean }>(
        'POST',
        '/api/v1/auth/password/change',
        {
          old_password: oldPassword,
          new_password: newPassword,
          totp_code: totpCode.trim() || undefined,
        },
        true,
      )
      if (session) {
        setSession({ ...session, scope: 'full', mustChangePwd: false })
      }
      notify('登录口令更新完成', '已切换为正式业务会话', 'success')
    } catch (err) {
      const msg = formatUserError(err, '初始化未能完成，请核对输入信息后重试')
      setErrMsg(msg)
      notify('操作未能完成', msg, 'error')
    }
  }

  return (
    <div data-testid="page-p1-bootstrap" className="flex min-h-screen items-center justify-center bg-[#0a0a0a] px-4 py-6">
      <div className="w-full max-w-lg rounded-2xl border border-white/[0.09] bg-[#171717] p-7 shadow-2xl">
        <div className="mb-5 space-y-3">
          <div className="flex items-center justify-between gap-3">
            <ToneLockup size={36} variant="dark" />
            <GlassBadge tint={0.5}>加密通道</GlassBadge>
          </div>
          <div>
            <h1 className="text-lg font-semibold text-white">
              {mode === 'bootstrap' ? '系统首次启用引导' : '首次登录口令更新'}
            </h1>
            <p className="text-xs text-[#9b9b9b]">
              Tone 企业语音协同工作台 ·{' '}
              {mode === 'bootstrap'
                ? '一次性完成授权导入、首位管理员创建与安全校验配置'
                : '当前使用初始临时口令，完成新口令设置后即可进入工作台'}
            </p>
          </div>
        </div>

        {clockSkewSec !== null && (
          <div
            role="alert"
            className="mb-4 rounded-xl border border-amber-400/40 bg-amber-500/15 p-3 text-xs leading-relaxed text-amber-200"
          >
            检测到本机与服务器时间相差约 {clockSkewSec} 秒。若计划启用手机动态验证码或导入离线许可，请先同步系统时间。
          </div>
        )}

        <div className="space-y-3.5">
          {mode === 'bootstrap' ? (
            <>
              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-xs text-[#c4c4c4]">一次性安装引导码</FieldLabel>
                <input
                  aria-label="一次性安装引导码"
                  value={token}
                  onChange={(e) => {
                    setToken(e.target.value)
                    setSetupAutoFilled(false)
                  }}
                  className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 text-sm font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                />
                <span className="text-[11px] text-[#9b9b9b]">
                  {setupAutoFilled
                    ? '已从激活链接自动载入引导码并清理地址栏记录，提交后即刻失效。'
                    : '请粘贴安装完成界面输出的 64 位一次性引导码。'}
                </span>
              </Field>

              <div className="grid grid-cols-2 gap-3">
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-xs text-[#c4c4c4]">首位机构管理员工号</FieldLabel>
                  <input
                    aria-label="首位机构管理员工号"
                    value={adminLogin}
                    onChange={(e) => setAdminLogin(e.target.value)}
                    className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-xs text-[#c4c4c4]">管理员姓名</FieldLabel>
                  <input
                    aria-label="管理员姓名"
                    value={adminName}
                    onChange={(e) => setAdminName(e.target.value)}
                    className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>
              </div>

              <div className="space-y-2 rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-3">
                <div className="flex items-center justify-between">
                  <span className="text-xs font-medium text-white/85">系统授权许可方式</span>
                  <div className="flex gap-1.5 text-[11px]">
                    <button
                      type="button"
                      onClick={() => setLicenseMode('eval')}
                      className={`rounded-full px-2.5 py-1 ${
                        licenseMode === 'eval' ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/[0.06] text-[#c4c4c4]'
                      }`}
                    >
                      30 天评估许可
                    </button>
                    <button
                      type="button"
                      onClick={() => setLicenseMode('commercial')}
                      className={`rounded-full px-2.5 py-1 ${
                        licenseMode === 'commercial' ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/[0.06] text-[#c4c4c4]'
                      }`}
                    >
                      导入商业许可
                    </button>
                  </div>
                </div>

                {licenseMode === 'eval' ? (
                  <p className="text-[11px] leading-relaxed text-[#9b9b9b]">
                    一键签发绑定本机硬件特征的 30 天标准评估许可，开通后可立即开展试拨与业务配置，后续随时升级正式商业许可。
                  </p>
                ) : (
                  <Field className="flex flex-col gap-1.5">
                    <div className="flex items-center justify-between">
                      <FieldLabel className="text-xs text-[#c4c4c4]">正式商业许可内容</FieldLabel>
                      <label className="cursor-pointer text-[11px] text-[#81ff07] hover:underline">
                        从本地读取许可文件
                        <input
                          type="file"
                          accept=".lic,.txt"
                          className="sr-only"
                          onChange={(e) => handleLicFile(e.target.files?.[0] ?? null)}
                        />
                      </label>
                    </div>
                    <textarea
                      aria-label="正式商业许可内容"
                      rows={2}
                      value={licContent}
                      onChange={(e) => setLicContent(e.target.value)}
                      className="rounded-xl border border-white/[0.09] bg-white/[0.04] p-2.5 text-xs font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                )}
              </div>
            </>
          ) : (
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-xs text-[#c4c4c4]">当前初始临时口令</FieldLabel>
              <input
                aria-label="当前初始临时口令"
                type="password"
                value={oldPassword}
                onChange={(e) => setOldPassword(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
          )}

          <div className="grid grid-cols-2 gap-3">
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-xs text-[#c4c4c4]">设置新强口令（不少于 10 位）</FieldLabel>
              <input
                aria-label="设置新强口令"
                type="password"
                value={newPassword}
                onChange={(e) => setNewPassword(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-xs text-[#c4c4c4]">再次确认新口令</FieldLabel>
              <input
                aria-label="再次确认新口令"
                type="password"
                value={confirmPassword}
                onChange={(e) => setConfirmPassword(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
          </div>

          {mode === 'bootstrap' ? (
            <div className="space-y-3 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
              <SwitchField
                label="启用手机动态验证码（可选，默认关闭）"
                checked={enableTotp}
                onCheckedChange={setEnableTotp}
              />

              {enableTotp && (
                <div className="flex items-start gap-4 border-t border-white/[0.09] pt-3">
                  <div className="shrink-0 rounded-lg bg-white p-1.5">
                    {qrSvg ? (
                      <svg
                        width="88"
                        height="88"
                        viewBox={qrSvg.viewBox}
                        role="img"
                        aria-label="手机验证器扫码绑定二维码"
                        shapeRendering="crispEdges"
                      >
                        <rect width="100%" height="100%" fill="#ffffff" />
                        <path d={qrSvg.pathD} fill="#0f172a" />
                      </svg>
                    ) : (
                      <div className="flex h-[88px] w-[88px] items-center justify-center text-[11px] text-slate-600">
                        生成中
                      </div>
                    )}
                  </div>
                  <div className="min-w-0 flex-1 space-y-2">
                    <div className="text-[11px] text-[#9b9b9b]">
                      使用手机验证器扫描左侧二维码，或手工录入密钥：
                    </div>
                    <div className="flex items-center gap-2">
                      <code className="truncate rounded bg-white/[0.06] px-2 py-1 font-mono text-[11px] text-[#c4c4c4]">
                        {totpSecret}
                      </code>
                      <button
                        type="button"
                        onClick={() => {
                          void navigator.clipboard?.writeText(totpSecret)
                          notify('已复制验证器密钥', '可粘贴至手机验证器完成绑定', 'info')
                        }}
                        className="shrink-0 text-[11px] text-[#81ff07] hover:underline"
                      >
                        复制
                      </button>
                    </div>
                    <Field invalid={Boolean(errMsg)} className="flex flex-col gap-1">
                      <FieldLabel className="text-xs text-[#c4c4c4]">手机六位动态核验码</FieldLabel>
                      <GlassInput
                        size="md"
                        inputMode="numeric"
                        clearable={false}
                        aria-label="手机六位动态核验码"
                        value={totpCode}
                        onValueChange={setTotpCode}
                        className="w-full text-white"
                      />
                    </Field>
                  </div>
                </div>
              )}
            </div>
          ) : (
            <Field invalid={Boolean(errMsg)} className="flex flex-col gap-1">
              <FieldLabel className="text-xs text-[#c4c4c4]">手机六位动态核验码（如已绑定）</FieldLabel>
              <GlassInput
                size="md"
                inputMode="numeric"
                clearable={false}
                aria-label="手机六位动态核验码"
                value={totpCode}
                onValueChange={setTotpCode}
                className="w-full text-white"
              />
            </Field>
          )}

          {errMsg && (
            <div role="alert" className="rounded-xl border border-rose-500/30 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
              {errMsg}
            </div>
          )}

          <div className="flex items-center justify-between pt-2">
            <button
              type="button"
              onClick={() => navigate('/login')}
              className="text-xs text-[#9b9b9b] hover:text-white"
            >
              返回登录页
            </button>
            <GlassActionButton
              size="md"
              material="tinted"
              className="bg-emerald-600 text-white"
              pendingLabel="激活中"
              successLabel="已完成"
              onAction={handleSubmit}
            >
              {mode === 'bootstrap' ? '完成首次激活' : '确认更新口令'}
            </GlassActionButton>
          </div>
        </div>
      </div>
    </div>
  )
}
