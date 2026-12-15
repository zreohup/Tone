import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useState } from 'react'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassBadge } from '../../components/liquid-glass/glass-badge'
import { GlassInput, GlassInputError } from '../../components/liquid-glass/glass-input'
import { callVoxApi } from '../../lib/bridge'
import { useVoxStore } from '../../lib/store'
import type { SessionView } from '../../lib/types'

export function BootstrapPage({ mode }: { mode: 'bootstrap' | 'force-password' }) {
  const { session, setSession, navigate, notify } = useVoxStore()
  const [token, setToken] = useState('')
  const [licContent, setLicContent] = useState('')
  const [adminLogin, setAdminLogin] = useState('orgadmin')
  const [adminName, setAdminName] = useState('机构管理员')
  const [totpSecret] = useState('JBSWY3DPEHPK3PXP')
  const [oldPassword, setOldPassword] = useState('')
  const [newPassword, setNewPassword] = useState('')
  const [confirmPassword, setConfirmPassword] = useState('')
  const [totpCode, setTotpCode] = useState('')
  const [errMsg, setErrMsg] = useState('')

  const validateStrongPwd = (pwd: string): string | null => {
    if (pwd.length < 10) return '新口令长度必须大于等于 10 位'
    let classes = 0
    if (/[A-Z]/.test(pwd)) classes += 1
    if (/[a-z]/.test(pwd)) classes += 1
    if (/[0-9]/.test(pwd)) classes += 1
    if (/[^A-Za-z0-9]/.test(pwd)) classes += 1
    if (classes < 3) return '新口令必须包含大写、小写、数字、符号中的至少三类'
    const targetLogin = mode === 'bootstrap' ? adminLogin : (session?.login ?? '')
    if (targetLogin && pwd.toLowerCase().includes(targetLogin.toLowerCase())) {
      return '新口令严禁包含员工工号'
    }
    return null
  }

  const handleSubmit = async () => {
    setErrMsg('')
    const pwdErr = validateStrongPwd(newPassword)
    if (pwdErr) {
      setErrMsg(pwdErr)
      return
    }
    if (newPassword !== confirmPassword) {
      setErrMsg('两次输入的新口令不一致')
      return
    }

    try {
      if (mode === 'bootstrap') {
        if (!token.trim()) {
          setErrMsg('请输入宿主机 bootstrap.token 引导令牌')
          return
        }
        await callVoxApi<{ bootstrapped: boolean; tenant_id: string }>(
          'POST',
          '/api/v1/auth/bootstrap',
          {
            bootstrap_token: token.trim(),
            lic_base64: licContent.trim(),
            admin_login: adminLogin.trim(),
            admin_name: adminName.trim() || adminLogin.trim(),
            admin_pwd: newPassword,
            totp_secret: totpSecret,
            totp_code: totpCode.trim(),
          },
          false,
        )
        notify('首启激活成功', '引导令牌已物理销毁并创建首任机构管理员，请登录', 'success')
        navigate('/login')
        return
      }

      await callVoxApi<{ password_changed: boolean }>(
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
      notify('口令强制更新完成', '已签发正式业务会话令牌', 'success')
    } catch (err) {
      const msg = err instanceof Error ? err.message : '操作失败，请核对输入参数'
      setErrMsg(msg)
      notify('操作失败', msg, 'error')
    }
  }

  return (
    <div data-testid="page-p1-bootstrap" className="flex min-h-screen items-center justify-center bg-[#080C14] px-4">
      <div className="w-full max-w-lg rounded-2xl border border-white/10 bg-[#0d1424] p-7 shadow-2xl">
        <div className="mb-5 flex items-center justify-between">
          <div>
            <h1 className="text-lg font-semibold text-white">
              {mode === 'bootstrap' ? '首启零口令引导激活' : '首次登录强制改密门禁'}
            </h1>
            <p className="text-xs text-slate-400">
              {mode === 'bootstrap'
                ? '单事务同步导入离线许可证、创建首任管理员并绑定 TOTP'
                : '当前持 pwd_reset_only 受限令牌，改密前阻断一切业务接口'}
            </p>
          </div>
          <GlassBadge tint={0.5}>
            TLS
          </GlassBadge>
        </div>

        <div className="space-y-3">
          {mode === 'bootstrap' ? (
            <>
              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-xs text-slate-300">宿主机引导令牌（0600 bootstrap.token）</FieldLabel>
                <input
                  aria-label="宿主机引导令牌"
                  value={token}
                  onChange={(e) => setToken(e.target.value)}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-sm font-mono text-white outline-none focus:border-sky-400"
                />
              </Field>
              <div className="grid grid-cols-2 gap-3">
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-xs text-slate-300">首任机构管理员工号</FieldLabel>
                  <input
                    aria-label="首任机构管理员工号"
                    value={adminLogin}
                    onChange={(e) => setAdminLogin(e.target.value)}
                    className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-sky-400"
                  />
                </Field>
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-xs text-slate-300">首任管理员姓名</FieldLabel>
                  <input
                    aria-label="首任管理员姓名"
                    value={adminName}
                    onChange={(e) => setAdminName(e.target.value)}
                    className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-sky-400"
                  />
                </Field>
              </div>
              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-xs text-slate-300">离线许可证内容（.lic）</FieldLabel>
                <textarea
                  aria-label="离线许可证内容"
                  rows={2}
                  value={licContent}
                  onChange={(e) => setLicContent(e.target.value)}
                  className="rounded-xl border border-white/10 bg-white/[0.04] p-3 text-xs font-mono text-white outline-none focus:border-sky-400"
                />
              </Field>
            </>
          ) : (
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-xs text-slate-300">初始临时口令</FieldLabel>
              <input
                aria-label="初始临时口令"
                type="password"
                value={oldPassword}
                onChange={(e) => setOldPassword(e.target.value)}
                className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-sky-400"
              />
            </Field>
          )}

          <div className="grid grid-cols-2 gap-3">
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-xs text-slate-300">新强口令（至少 10 位）</FieldLabel>
              <input
                aria-label="新强口令"
                type="password"
                value={newPassword}
                onChange={(e) => setNewPassword(e.target.value)}
                className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-sky-400"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-xs text-slate-300">确认新口令</FieldLabel>
              <input
                aria-label="确认新口令"
                type="password"
                value={confirmPassword}
                onChange={(e) => setConfirmPassword(e.target.value)}
                className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-sky-400"
              />
            </Field>
          </div>

          <div className="flex items-center gap-4 rounded-xl border border-white/10 bg-slate-950/60 p-3">
            <svg width="64" height="64" viewBox="0 0 64 64" role="img" aria-label="离线 TOTP 绑定矢量码" className="shrink-0 rounded bg-white p-1">
              <rect x="4" y="4" width="16" height="16" fill="#0f172a" />
              <rect x="44" y="4" width="16" height="16" fill="#0f172a" />
              <rect x="4" y="44" width="16" height="16" fill="#0f172a" />
              <rect x="26" y="26" width="12" height="12" fill="#0f172a" />
              <rect x="44" y="44" width="8" height="8" fill="#0f172a" />
            </svg>
            <Field invalid={Boolean(errMsg)} className="flex-1">
              <FieldLabel className="mb-1 block text-xs text-slate-300">离线 TOTP 六位动态核验码</FieldLabel>
              <GlassInput
                size="md"
                inputMode="numeric"
                clearable={false}
                aria-label="离线 TOTP 六位动态核验码"
                value={totpCode}
                onValueChange={setTotpCode}
                className="w-full text-white"
              />
              {errMsg && <GlassInputError match>{errMsg}</GlassInputError>}
            </Field>
          </div>

          <div className="flex items-center justify-between pt-2">
            <button
              type="button"
              onClick={() => navigate('/login')}
              className="text-xs text-slate-400 hover:text-white"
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
              {mode === 'bootstrap' ? '原子初始化系统' : '确认更新口令'}
            </GlassActionButton>
          </div>
        </div>
      </div>
    </div>
  )
}
