import { useState, type DragEvent } from 'react'

export interface StageItem {
  id: string
  label: string
  content: string
  enabled: boolean
}

const DEFAULT_STAGES: StageItem[] = [
  { id: 'profile', label: '客户资料', content: '姓名、机构、等级', enabled: true },
  { id: 'history', label: '历史摘要', content: '近三次通话要点', enabled: true },
  { id: 'tags', label: '客户标签', content: '意向度与回访偏好', enabled: true },
  { id: 'kb', label: '知识库', content: '收费规则与预约口径', enabled: true },
  { id: 'rules', label: '合规规则', content: '禁承诺收益，投诉转人工', enabled: true },
]

export function PipelineStrip({
  initialStages = DEFAULT_STAGES,
  onChange,
}: {
  initialStages?: StageItem[]
  onChange?: (stages: StageItem[]) => void
}) {
  const [stages, setStages] = useState<StageItem[]>(initialStages)
  const [open, setOpen] = useState(false)
  const [dragId, setDragId] = useState<string | null>(null)
  const [editId, setEditId] = useState<string | null>(null)

  const commit = (next: StageItem[]) => {
    setStages(next)
    onChange?.(next)
  }

  const move = (from: number, to: number) => {
    if (to < 0 || to >= stages.length || from === to) return
    const next = [...stages]
    const [item] = next.splice(from, 1)
    next.splice(to, 0, item)
    commit(next)
  }

  const onDragStart = (id: string) => (e: DragEvent<HTMLDivElement>) => {
    setDragId(id)
    e.dataTransfer.effectAllowed = 'move'
    e.dataTransfer.setData('text/plain', id)
  }

  const onDrop = (targetId: string) => (e: DragEvent<HTMLDivElement>) => {
    e.preventDefault()
    const sourceId = dragId || e.dataTransfer.getData('text/plain')
    setDragId(null)
    if (!sourceId || sourceId === targetId) return
    move(
      stages.findIndex((s) => s.id === sourceId),
      stages.findIndex((s) => s.id === targetId),
    )
  }

  const toggle = (id: string) => {
    commit(stages.map((s) => (s.id === id ? { ...s, enabled: !s.enabled } : s)))
  }

  const rename = (id: string, content: string) => {
    commit(stages.map((s) => (s.id === id ? { ...s, content } : s)))
  }

  const activeCount = stages.filter((s) => s.enabled).length

  return (
    <section
      aria-label="对话上下文"
      data-testid="pipeline-strip"
      className="border-b border-white/[0.09] pb-3"
    >
      <div className="flex items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-xs font-medium text-white">对话上下文</span>
          <span className="text-xs tabular-nums text-[#81ff07]">
            {activeCount} 项启用
          </span>
          {!open && (
            <div className="hidden items-center gap-2 sm:flex">
              {stages
                .filter((s) => s.enabled)
                .map((s) => (
                  <span key={s.id} className="text-xs text-[#9b9b9b]">
                    {s.label}
                  </span>
                ))}
            </div>
          )}
        </div>

        <button
          type="button"
          onClick={() => setOpen((v) => !v)}
          className="text-xs text-[#c4c4c4] transition-colors hover:text-[#81ff07]"
        >
          {open ? '收起' : '调整顺序'}
        </button>
      </div>

      {open && (
        <div className="mt-3 divide-y divide-white/[0.09] border-t border-white/[0.09]">
          {stages.map((stage, idx) => {
            const editing = editId === stage.id
            return (
              <div
                key={stage.id}
                draggable={!editing}
                onDragStart={onDragStart(stage.id)}
                onDragOver={(e) => e.preventDefault()}
                onDrop={onDrop(stage.id)}
                onDragEnd={() => setDragId(null)}
                data-stage={stage.id}
                className={`flex items-center gap-3 px-2 py-2.5 transition-colors ${
                  idx % 2 === 0 ? 'zebra' : ''
                } ${dragId === stage.id ? 'opacity-60' : ''} ${stage.enabled ? '' : 'opacity-45'}`}
              >
                <button
                  type="button"
                  aria-label={`${stage.enabled ? '停用' : '启用'}${stage.label}`}
                  onClick={() => toggle(stage.id)}
                  className={`h-2.5 w-2.5 shrink-0 rounded-full transition-colors ${
                    stage.enabled ? 'bg-[#81ff07]' : 'bg-[#3f3f3f]'
                  }`}
                />
                <span className="w-20 shrink-0 text-xs font-medium text-white">
                  {stage.label}
                </span>

                {editing ? (
                  <input
                    aria-label={`编辑${stage.label}内容`}
                    value={stage.content}
                    onChange={(e) => rename(stage.id, e.target.value)}
                    onBlur={() => setEditId(null)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter' || e.key === 'Escape') setEditId(null)
                    }}
                    autoFocus
                    className="input h-7 min-w-0 flex-1 px-2 text-xs"
                  />
                ) : (
                  <button
                    type="button"
                    onClick={() => setEditId(stage.id)}
                    className="min-w-0 flex-1 truncate text-left text-xs text-[#c4c4c4] hover:text-white"
                  >
                    {stage.content}
                  </button>
                )}

                <div className="flex shrink-0 items-center gap-1">
                  <button
                    type="button"
                    aria-label={`上移${stage.label}`}
                    disabled={idx === 0}
                    onClick={() => move(idx, idx - 1)}
                    className="rounded-[4px] px-1.5 py-0.5 text-xs text-[#9b9b9b] hover:bg-[#262626] hover:text-white disabled:opacity-30"
                  >
                    ↑
                  </button>
                  <button
                    type="button"
                    aria-label={`下移${stage.label}`}
                    disabled={idx === stages.length - 1}
                    onClick={() => move(idx, idx + 1)}
                    className="rounded-[4px] px-1.5 py-0.5 text-xs text-[#9b9b9b] hover:bg-[#262626] hover:text-white disabled:opacity-30"
                  >
                    ↓
                  </button>
                </div>
              </div>
            )
          })}
        </div>
      )}
    </section>
  )
}
