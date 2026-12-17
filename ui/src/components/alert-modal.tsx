import { Field, FieldLabel } from '@ui-sdk/react/field'
import { lazy, Suspense, useState } from 'react'
import {
  GlassDialog,
  GlassDialogClose,
  GlassDialogContent,
  GlassDialogDescription,
  GlassDialogFooter,
  GlassDialogTitle,
} from './liquid-glass/glass-dialog'
import {
  apiFetch,
  enrollDeviceByCode,
  formatYuan,
  getDevicePubKey,
  setUrgentTopWindow,
} from '../lib/bridge'
import { formatUserError } from '../err/auth-err'
import { useAppStore } from '../lib/store'

const GlassSlideToConfirm = lazy(() =>
  import('./liquid-glass/glass-slide').then((m) => ({ default: m.GlassSlideToConfirm })),
)

// Global single top modal slot (caps modal WebGL2 overhead at +2 contexts)
export function ModalHost() {
  const { topModal, closeModal, session, setSession, notify, setCallState } = useAppStore()
  const [code, setCode] = useState('')
  const [note, setNote] = useState('')
  const [loginInput, setLoginInput] = useState('')
  const [busy, setBusy] = useState(false)

  if (!topModal) return null

  const onOpenChange = (open: boolean) => {
    if (!open) closeModal()
  }

  if (topModal.kind === 'redline') {
    const { alert } = topModal
    return (
      <GlassDialog alert open onOpenChange={onOpenChange}>
        <GlassDialogContent className="max-w-lg text-white">
          <GlassDialogTitle className="flex items-center gap-2 text-rose-300">
            <span className="inline-flex rounded-full bg-rose-600/20 px-2.5 py-0.5 text-xs font-semibold text-rose-300">
              紧急来电待接管
            </span>
            <span>来电人 {alert.caller}</span>
          </GlassDialogTitle>
          <GlassDialogDescription className="space-y-2 text-xs text-[#c4c4c4]">
            <div className="flex flex-wrap items-center gap-2">
              <span className="rounded bg-white/10 px-2 py-0.5 font-mono text-amber-300">
                触发规则：{alert.guardCode}
              </span>
              <span className="rounded bg-rose-500/20 px-2 py-0.5 font-semibold text-rose-200">
                命中词：{alert.keyword}
              </span>
              <span className="text-[#9b9b9b]">对象：{alert.entryLabel}</span>
            </div>
            <div className="max-h-44 space-y-1.5 overflow-y-auto rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
              {alert.recentUtterances.map((u) => (
                <div key={u.seq} className="text-xs leading-relaxed">
                  <span className={u.channel === 1 ? 'font-semibold text-amber-300' : 'text-[#81ff07]'}>
                    {u.channel === 1 ? '客户原声' : 'AI 语音'}：
                  </span>
                  <span className="text-white/85">{u.text}</span>
                </div>
              ))}
            </div>
          </GlassDialogDescription>
          <div className="mt-4">
            <Suspense fallback={null}>
              <GlassSlideToConfirm
                size="md"
                fillClassName="bg-rose-600 text-white"
                pendingLabel="正在桥接通话"
                successLabel="已接管通话"
                onConfirm={async () => {
                  const { claimRedlineCall } = await import('../rtc/offhook')
                  await claimRedlineCall(alert.callId)
                  setCallState('IN_CALL')
                  await setUrgentTopWindow(false)
                  notify('紧急来电接管成功', `已接入通话 ${alert.callId}`, 'success')
                  closeModal()
                }}
              >
                向右滑动立即接管当前通话
              </GlassSlideToConfirm>
            </Suspense>
          </div>
          <GlassDialogFooter>
            <GlassDialogClose variant="quiet" onClick={closeModal}>
              暂不接管
            </GlassDialogClose>
          </GlassDialogFooter>
        </GlassDialogContent>
      </GlassDialog>
    )
  }

  if (topModal.kind === 'mcp_approval') {
    const { item } = topModal
    const canApprove = session?.role === 'supervisor' || session?.role === 'org_admin'
    return (
      <GlassDialog alert open onOpenChange={onOpenChange}>
        <GlassDialogContent className="max-w-lg text-white">
          <GlassDialogTitle>协同群敏感动作复核</GlassDialogTitle>
          <GlassDialogDescription className="space-y-2 text-xs text-[#c4c4c4]">
            <div className="grid grid-cols-2 gap-2 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
              <div>操作类型：<span className="font-mono text-[#81ff07]">{item.toolName}</span></div>
              <div>目标数量：<span className="tabular-nums font-semibold text-white">{item.targetCount}</span></div>
              <div>外显路由：<span className="text-white/85">{item.routeLabel}</span></div>
              <div>预估费用：<span className="tabular-nums text-amber-300">{formatYuan(item.estimatedMicros)}</span></div>
            </div>
            <p className="text-[#c4c4c4]">{item.summary}</p>
            {!canApprove && (
              <p className="rounded bg-amber-500/10 px-2.5 py-1.5 text-amber-200">
                仅业务主管或机构管理员可签名放行，当前角色为只读视图。
              </p>
            )}
          </GlassDialogDescription>
          <div className="mt-4">
            <Suspense fallback={null}>
              <GlassSlideToConfirm
                size="md"
                disabled={!canApprove}
                fillClassName="bg-emerald-600 text-white"
                pendingLabel="签发执行中"
                successLabel="已批准执行"
                onConfirm={async () => {
                  await apiFetch('POST', `/api/v1/mcp/approvals/${item.id}/confirm`, {}, true)
                  notify('协同动作已批准', '已推入执行队列', 'success')
                  closeModal()
                }}
              >
                主管向右滑动签名放行
              </GlassSlideToConfirm>
            </Suspense>
          </div>
          <GlassDialogFooter>
            <GlassDialogClose variant="quiet" onClick={closeModal}>
              关闭
            </GlassDialogClose>
          </GlassDialogFooter>
        </GlassDialogContent>
      </GlassDialog>
    )
  }

  if (topModal.kind === 'voice_unlock') {
    return (
      <GlassDialog alert open onOpenChange={onOpenChange}>
        <GlassDialogContent className="max-w-md text-white">
          <GlassDialogTitle>人工辅助核身解锁受保护信息</GlassDialogTitle>
          <GlassDialogDescription className="space-y-2 text-xs text-[#c4c4c4]">
            <p>
              当前绑定客户核身对话序号：<span className="font-mono text-amber-300">#{topModal.utteranceSeq}</span>
            </p>
            <p>确认服务对象已亲口核对辅助身份要素后，滑动滑轨写入审计并解锁敏感详情。</p>
          </GlassDialogDescription>
          <div className="mt-4">
            <Suspense fallback={null}>
              <GlassSlideToConfirm
                size="md"
                fillClassName="bg-[#81ff07] font-semibold text-black"
                pendingLabel="写入审计中"
                successLabel="已解锁详情"
                onConfirm={async () => {
                  await apiFetch(
                    'POST',
                    `/api/v1/calls/${encodeURIComponent(topModal.callId)}/unlock-gate`,
                    { utterance_seq: topModal.utteranceSeq },
                    true,
                  )
                  topModal.onUnlocked()
                  notify('受保护信息已解锁', '已绑定客户语音核身记录', 'success')
                  closeModal()
                }}
              >
                向右滑动确认人工核身解锁
              </GlassSlideToConfirm>
            </Suspense>
          </div>
          <GlassDialogFooter>
            <GlassDialogClose variant="quiet" onClick={closeModal}>
              取消
            </GlassDialogClose>
          </GlassDialogFooter>
        </GlassDialogContent>
      </GlassDialog>
    )
  }

  if (topModal.kind === 'confirm_slide') {
    return (
      <GlassDialog alert open onOpenChange={onOpenChange}>
        <GlassDialogContent className="max-w-md text-white">
          <GlassDialogTitle>{topModal.title}</GlassDialogTitle>
          <GlassDialogDescription className="text-xs text-[#c4c4c4]">
            {topModal.description}
          </GlassDialogDescription>
          <div className="mt-4">
            <Suspense fallback={null}>
              <GlassSlideToConfirm
                size="md"
                fillClassName={topModal.danger ? 'bg-rose-600 text-white' : 'bg-[#81ff07] font-semibold text-black'}
                pendingLabel="提交执行中"
                successLabel="操作已完成"
                onConfirm={async () => {
                  await topModal.onConfirm()
                  closeModal()
                }}
              >
                {topModal.confirmLabel}
              </GlassSlideToConfirm>
            </Suspense>
          </div>
          <GlassDialogFooter>
            <GlassDialogClose variant="quiet" onClick={closeModal}>
              取消
            </GlassDialogClose>
          </GlassDialogFooter>
        </GlassDialogContent>
      </GlassDialog>
    )
  }

  if (topModal.kind === 'enroll') {
    const hasTicket = Boolean(topModal.enrollTicket)
    return (
      <GlassDialog open onOpenChange={onOpenChange}>
        <GlassDialogContent className="max-w-md text-white">
          <GlassDialogTitle>终端设备 6 位短码配对</GlassDialogTitle>
          <GlassDialogDescription className="space-y-3 text-xs text-[#c4c4c4]">
            <p>
              {hasTicket
                ? '账号验证已通过，请输入管理员提供的 6 位一次性装机激活码，完成后将直接进入工作台。'
                : '请输入管理员签发的 6 位一次性装机激活码完成当前终端绑定。'}
            </p>
            <div>
              设备指纹前缀：<span className="font-mono text-[#81ff07]">{topModal.fpPrefix || '—'}</span>
            </div>
            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-xs text-[#c4c4c4]">6 位一次性装机激活码</FieldLabel>
              <input
                aria-label="6 位一次性装机激活码"
                inputMode="numeric"
                maxLength={6}
                value={code}
                onChange={(e) => setCode(e.target.value.replace(/\D+/g, '').slice(0, 6))}
                className="h-10 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-sm tracking-[0.25em] text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
              <span className="text-[11px] text-[#9b9b9b]">向机构管理员在「成员与终端」页面获取 6 位数字码</span>
            </Field>
            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-xs text-[#c4c4c4]">工位标签备注</FieldLabel>
              <input
                aria-label="工位标签备注"
                value={note}
                onChange={(e) => setNote(e.target.value)}
                className="h-10 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
              <span className="text-[11px] text-[#9b9b9b]">选填，便于管理员识别工位位置</span>
            </Field>
          </GlassDialogDescription>
          <GlassDialogFooter>
            <GlassDialogClose variant="quiet" onClick={closeModal}>
              取消
            </GlassDialogClose>
            <button
              type="button"
              disabled={busy || code.trim().length < 6}
              onClick={async () => {
                setBusy(true)
                try {
                  if (topModal.enrollTicket) {
                    const nextSession = await enrollDeviceByCode({
                      enrollTicket: topModal.enrollTicket,
                      code6: code.trim(),
                      label: note.trim(),
                      tenantCode: topModal.tenantCode,
                      login: topModal.login,
                    })
                    setCode('')
                    setNote('')
                    closeModal()
                    setSession(nextSession)
                    notify('终端配对成功', '已自动登录并进入工作台', 'success')
                  } else {
                    const keyInfo = await getDevicePubKey()
                    await apiFetch(
                      'POST',
                      '/api/v1/devices/enroll',
                      {
                        mode: 'code6',
                        code6: code.trim(),
                        slot_key: `slot-${keyInfo.fp_sha256_hex.slice(0, 12) || topModal.fpPrefix}`,
                        label: note.trim(),
                        pub_der_b64: keyInfo.pub_der_b64,
                        fp_sha256_hex: keyInfo.fp_sha256_hex,
                      },
                      true,
                    )
                    setCode('')
                    setNote('')
                    notify('终端准入已完成', '当前设备已成功入池绑定', 'success')
                    closeModal()
                  }
                } catch (err) {
                  notify('终端配对失败', formatUserError(err, '激活码无效或已过期，请向管理员重新获取。'), 'error')
                } finally {
                  setBusy(false)
                }
              }}
              className="h-10 rounded-full bg-amber-600 px-5 text-xs font-semibold text-white hover:bg-amber-500 disabled:opacity-50"
            >
              {busy ? '配对校验中...' : '确认配对并登录'}
            </button>
          </GlassDialogFooter>
        </GlassDialogContent>
      </GlassDialog>
    )
  }

  return (
    <GlassDialog open onOpenChange={onOpenChange}>
      <GlassDialogContent className="max-w-md text-white">
        <GlassDialogTitle>内网口令与双因素认证应急重置申请</GlassDialogTitle>
        <GlassDialogDescription className="space-y-3 text-xs text-[#c4c4c4]">
          <p>提交后将推送至机构管理员，核实身份后可为您签发临时重置口令。</p>
          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs text-[#c4c4c4]">求助员工工号</FieldLabel>
            <input
              aria-label="求助员工工号"
              value={loginInput}
              onChange={(e) => setLoginInput(e.target.value)}
              className="h-10 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>
        </GlassDialogDescription>
        <GlassDialogFooter>
          <GlassDialogClose variant="quiet" onClick={closeModal}>
            取消
          </GlassDialogClose>
          <button
            type="button"
            disabled={busy || !loginInput.trim()}
            onClick={async () => {
              setBusy(true)
              try {
                await apiFetch(
                  'POST',
                  '/api/v1/auth/reset-request',
                  { tenant_code: 'local', login: loginInput.trim(), reason: 'emergency_reset' },
                  false,
                )
                setLoginInput('')
                notify('应急重置申请已推送', '请联系本机构管理员当面核实', 'success')
                closeModal()
              } catch (err) {
                notify('应急申请提交失败', formatUserError(err, '请核对工号后重试。'), 'error')
              } finally {
                setBusy(false)
              }
            }}
            className="h-10 rounded-full bg-[#81ff07] px-5 text-xs font-semibold text-black font-semibold hover:brightness-105 disabled:opacity-50"
          >
            {busy ? '发送中...' : '发送申请'}
          </button>
        </GlassDialogFooter>
      </GlassDialogContent>
    </GlassDialog>
  )
}
