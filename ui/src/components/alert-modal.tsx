import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useState } from 'react'
import {
  GlassDialog,
  GlassDialogClose,
  GlassDialogContent,
  GlassDialogDescription,
  GlassDialogFooter,
  GlassDialogTitle,
} from './liquid-glass/glass-dialog'
import { GlassSlideToConfirm } from './liquid-glass/glass-slide'
import { apiFetch, formatYuan, getDevicePubKey, setUrgentTopWindow } from '../lib/bridge'
import { useAppStore } from '../lib/store'
import { claimRedlineCall } from '../rtc/offhook'

// Global single top modal slot (caps modal WebGL2 overhead at +2 contexts)
export function ModalHost() {
  const { topModal, closeModal, session, notify, setCallState } = useAppStore()
  const [code, setCode] = useState('')
  const [note, setNote] = useState('')
  const [loginInput, setLoginInput] = useState('')

  if (!topModal) return null

  const onOpenChange = (open: boolean) => {
    if (!open) closeModal()
  }

  if (topModal.kind === 'redline') {
    const { alert } = topModal
    return (
      <GlassDialog alert open onOpenChange={onOpenChange}>
        <GlassDialogContent className="max-w-lg text-slate-100">
          <GlassDialogTitle className="flex items-center gap-2 text-rose-300">
            <span className="inline-flex rounded-full bg-rose-600/20 px-2.5 py-0.5 text-xs font-semibold text-rose-300">
              紧急来电待接管
            </span>
            <span>来电人 {alert.caller}</span>
          </GlassDialogTitle>
          <GlassDialogDescription className="space-y-2 text-xs text-slate-300">
            <div className="flex flex-wrap items-center gap-2">
              <span className="rounded bg-white/10 px-2 py-0.5 font-mono text-amber-300">
                触发规则：{alert.guardCode}
              </span>
              <span className="rounded bg-rose-500/20 px-2 py-0.5 font-semibold text-rose-200">
                命中词：{alert.keyword}
              </span>
              <span className="text-slate-400">对象：{alert.entryLabel}</span>
            </div>
            <div className="max-h-44 space-y-1.5 overflow-y-auto rounded-xl border border-white/10 bg-slate-950/70 p-3">
              {alert.recentUtterances.map((u) => (
                <div key={u.seq} className="text-xs leading-relaxed">
                  <span className={u.channel === 1 ? 'font-semibold text-amber-300' : 'text-sky-300'}>
                    {u.channel === 1 ? '客户原声' : 'AI 语音'}：
                  </span>
                  <span className="text-slate-200">{u.text}</span>
                </div>
              ))}
            </div>
          </GlassDialogDescription>
          <div className="mt-4">
            <GlassSlideToConfirm
              size="md"
              fillClassName="bg-rose-600 text-white"
              pendingLabel="正在桥接通话"
              successLabel="已接管通话"
              onConfirm={async () => {
                await claimRedlineCall(alert.callId)
                setCallState('IN_CALL')
                await setUrgentTopWindow(false)
                notify('紧急来电接管成功', `已接入通话 ${alert.callId}`, 'success')
                closeModal()
              }}
            >
              向右滑动立即接管当前通话
            </GlassSlideToConfirm>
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
        <GlassDialogContent className="max-w-lg text-slate-100">
          <GlassDialogTitle>协同群高危 MCP 动作复核</GlassDialogTitle>
          <GlassDialogDescription className="space-y-2 text-xs text-slate-300">
            <div className="grid grid-cols-2 gap-2 rounded-xl border border-white/10 bg-slate-950/60 p-3">
              <div>工具名称：<span className="font-mono text-sky-300">{item.toolName}</span></div>
              <div>目标数量：<span className="tabular-nums font-semibold text-white">{item.targetCount}</span></div>
              <div>外显路由：<span className="text-slate-200">{item.routeLabel}</span></div>
              <div>预估费用：<span className="tabular-nums text-amber-300">{formatYuan(item.estimatedMicros)}</span></div>
            </div>
            <p className="text-slate-300">{item.summary}</p>
            {!canApprove && (
              <p className="rounded bg-amber-500/10 px-2.5 py-1.5 text-amber-200">
                仅主管或机构管理员可执行硬件签名放行，当前角色为只读视图。
              </p>
            )}
          </GlassDialogDescription>
          <div className="mt-4">
            <GlassSlideToConfirm
              size="md"
              disabled={!canApprove}
              fillClassName="bg-emerald-600 text-white"
              pendingLabel="签发执行中"
              successLabel="已批准执行"
              onConfirm={async () => {
                await apiFetch('POST', `/api/v1/mcp/approvals/${item.id}/confirm`, {}, true)
                notify('高危 MCP 动作已批准', `${item.toolName} 已推入执行队列`, 'success')
                closeModal()
              }}
            >
              主管向右滑动签名放行
            </GlassSlideToConfirm>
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
        <GlassDialogContent className="max-w-md text-slate-100">
          <GlassDialogTitle>人工辅助核身解锁受保护信息</GlassDialogTitle>
          <GlassDialogDescription className="space-y-2 text-xs text-slate-300">
            <p>
              当前绑定客户右声道证据句序号：<span className="font-mono text-amber-300">#{topModal.utteranceSeq}</span>
            </p>
            <p>确认服务对象已亲口核对辅助身份要素后，滑动滑轨写入审计并解锁敏感详情。</p>
          </GlassDialogDescription>
          <div className="mt-4">
            <GlassSlideToConfirm
              size="md"
              fillClassName="bg-sky-600 text-white"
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
                notify('受保护信息已解锁', '已绑定右声道核身证据', 'success')
                closeModal()
              }}
            >
              向右滑动确认人工核身解锁
            </GlassSlideToConfirm>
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
        <GlassDialogContent className="max-w-md text-slate-100">
          <GlassDialogTitle>{topModal.title}</GlassDialogTitle>
          <GlassDialogDescription className="text-xs text-slate-300">
            {topModal.description}
          </GlassDialogDescription>
          <div className="mt-4">
            <GlassSlideToConfirm
              size="md"
              fillClassName={topModal.danger ? 'bg-rose-600 text-white' : 'bg-sky-600 text-white'}
              pendingLabel="提交执行中"
              successLabel="操作已完成"
              onConfirm={async () => {
                await topModal.onConfirm()
                closeModal()
              }}
            >
              {topModal.confirmLabel}
            </GlassSlideToConfirm>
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
    return (
      <GlassDialog open onOpenChange={onOpenChange}>
        <GlassDialogContent className="max-w-md text-slate-100">
          <GlassDialogTitle>终端硬件密钥准入</GlassDialogTitle>
          <GlassDialogDescription className="space-y-3 text-xs text-slate-300">
            <div>设备指纹前缀：<span className="font-mono text-sky-300">{topModal.fpPrefix}</span></div>
            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-xs text-slate-300">6 位一次性装机激活码</FieldLabel>
              <input
                aria-label="6 位一次性装机激活码"
                value={code}
                onChange={(e) => setCode(e.target.value)}
                className="h-10 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-sky-400"
              />
            </Field>
            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-xs text-slate-300">工位标签备注</FieldLabel>
              <input
                aria-label="工位标签备注"
                value={note}
                onChange={(e) => setNote(e.target.value)}
                className="h-10 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-sky-400"
              />
            </Field>
          </GlassDialogDescription>
          <GlassDialogFooter>
            <GlassDialogClose variant="quiet" onClick={closeModal}>
              取消
            </GlassDialogClose>
            <button
              type="button"
              onClick={async () => {
                try {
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
                  notify('终端准入申请已提交', '设备公钥已完成绑定', 'success')
                  closeModal()
                } catch (err) {
                  notify('终端准入失败', err instanceof Error ? err.message : '激活码无效', 'error')
                }
              }}
              className="h-10 rounded-full bg-amber-600 px-5 text-xs font-semibold text-white hover:bg-amber-500"
            >
              提交硬件准入
            </button>
          </GlassDialogFooter>
        </GlassDialogContent>
      </GlassDialog>
    )
  }

  return (
    <GlassDialog open onOpenChange={onOpenChange}>
      <GlassDialogContent className="max-w-md text-slate-100">
        <GlassDialogTitle>内网受控口令与 MFA 应急重置申请</GlassDialogTitle>
        <GlassDialogDescription className="space-y-3 text-xs text-slate-300">
          <p>提交后将附带本机硬件签名推送至机构管理员核实签发 15 分钟一次性临时码。</p>
          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs text-slate-300">求助员工工号</FieldLabel>
            <input
              aria-label="求助员工工号"
              value={loginInput}
              onChange={(e) => setLoginInput(e.target.value)}
              className="h-10 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-sky-400"
            />
          </Field>
        </GlassDialogDescription>
        <GlassDialogFooter>
          <GlassDialogClose variant="quiet" onClick={closeModal}>
            取消
          </GlassDialogClose>
          <button
            type="button"
            onClick={async () => {
              try {
                await apiFetch(
                  'POST',
                  '/api/v1/auth/reset-request',
                  { tenant_code: 'local', login: loginInput.trim(), reason: 'emergency_reset' },
                  false,
                )
                notify('应急重置申请已推送', '请联系本机构管理员当面核实', 'success')
                closeModal()
              } catch (err) {
                notify('应急申请提交失败', err instanceof Error ? err.message : '请核对工号', 'error')
              }
            }}
            className="h-10 rounded-full bg-sky-600 px-5 text-xs font-semibold text-white hover:bg-sky-500"
          >
            发送申请
          </button>
        </GlassDialogFooter>
      </GlassDialogContent>
    </GlassDialog>
  )
}
