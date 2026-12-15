import type { ReactNode } from 'react'

export const WIDGET_CSS = ''

export function BlueprintCard({ title, children }: { title?: string; children?: ReactNode }) {
  return (
    <div className="rounded-xl border border-white/10 bg-white/[0.04] p-3 text-xs text-slate-200">
      {title && <div className="mb-1.5 font-semibold text-slate-100">{title}</div>}
      {children}
    </div>
  )
}

export function ViewMenuList({ items = [] }: { items?: Array<{ label: string }> }) {
  return (
    <ul className="space-y-1 text-xs text-slate-300">
      {items.map((it, idx) => (
        <li key={idx} className="rounded bg-white/[0.04] px-2 py-1">
          {it.label}
        </li>
      ))}
    </ul>
  )
}

export function WidgetView({ title, summary }: { title?: string; summary?: string }) {
  return (
    <BlueprintCard title={title ?? '协同沙盒卡片'}>
      <p className="text-slate-400">{summary ?? '静态沙盒视图已就绪'}</p>
    </BlueprintCard>
  )
}

export function SettledView({ title }: { title?: string }) {
  return <WidgetView title={title} summary="已完成渲染" />
}

export function PendingView({ title }: { title?: string }) {
  return <WidgetView title={title} summary="等待处理" />
}

export function WidgetCell({ callId }: { callId?: string }) {
  return <WidgetView title="工具视图" summary={callId ? `调用编号 ${callId}` : '静态卡片'} />
}

export function ClosedView({ title }: { title?: string }) {
  return <WidgetView title={title} summary="已关闭" />
}

export function ViewTail() {
  return null
}

export function AnsweredView() {
  return <WidgetView title="已确认" summary="响应已记录" />
}

export function AnsweredReply() {
  return <WidgetView title="已答复" summary="回复已保存" />
}
