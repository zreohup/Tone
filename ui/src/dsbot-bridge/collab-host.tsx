import { useEffect, useMemo, useState } from 'react'
import { GlassActionButton } from '../components/liquid-glass/glass-action-button'
import { GlassCard } from '../components/liquid-glass/glass-card'
import { GlassInput } from '../components/liquid-glass/glass-input'
import { GlassSearch } from '../components/liquid-glass/glass-search'
import { useVoxStore } from '../lib/store'
import type { McpApprovalItem } from '../lib/types'
import { call as botCall } from './api'
import { BlueprintCard } from './widget-card'
import { ConnectionIndicator, MarkdownText } from './primitives'
import { StaticAvatar } from './static-avatar'

interface RoomSummary {
  id: string
  name: string
  botCount: number
  waking?: boolean
}

interface CollabMessage {
  id: string
  roomId: string
  sender: string
  isBot: boolean
  text: string
  ts: string
  focus?: boolean
  approval?: McpApprovalItem
}

export function CollabHost() {
  const { session, openModal, notify } = useVoxStore()
  const [rooms, setRooms] = useState<RoomSummary[]>([
    { id: 'room-ops', name: '应急协同总群', botCount: 4 },
    { id: 'room-qa', name: '质检与排期联动群', botCount: 3 },
  ])
  const [activeRoom, setActiveRoom] = useState('room-ops')
  const [query, setQuery] = useState('')
  const [promptText, setPromptText] = useState('')
  const [waking, setWaking] = useState(false)
  const [messages, setMessages] = useState<CollabMessage[]>([
    {
      id: 'm1',
      roomId: 'room-ops',
      sender: '协同主控智能体',
      isBot: true,
      text: '已接入单源统一会话网关，发言将自动前置实名身份戳并按房间权限隔离。',
      ts: '09:30:00',
      focus: true,
    },
  ])

  const allowedRooms = useMemo(() => {
    const allowed = session?.allowedRooms ?? []
    if (allowed.length === 0) return rooms
    return rooms.filter((r) => allowed.includes(r.id))
  }, [rooms, session?.allowedRooms])

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      try {
        setWaking(true)
        const state = await botCall<{ rooms?: RoomSummary[] }>('state', {})
        if (!cancelled && Array.isArray(state?.rooms) && state.rooms.length > 0) {
          setRooms(state.rooms)
          setActiveRoom(state.rooms[0].id)
        }
      } catch {
        // standby or offline renders initial workspace view gracefully
      } finally {
        if (!cancelled) setWaking(false)
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const visibleMessages = useMemo(() => {
    return messages.filter(
      (m) =>
        m.roomId === activeRoom &&
        (!query || m.text.includes(query) || m.sender.includes(query)),
    )
  }, [messages, activeRoom, query])

  const focusIndex = useMemo(() => {
    for (let i = visibleMessages.length - 1; i >= 0; i -= 1) {
      if (visibleMessages[i].isBot) return i
    }
    return -1
  }, [visibleMessages])

  const sendDirective = async () => {
    const text = promptText.trim()
    if (!text) return
    const stamp = `[${session?.displayName ?? '坐席'} (${session?.login ?? 'user'}) · ${session?.role ?? 'agent'}]`
    const userMsg: CollabMessage = {
      id: `u-${Date.now()}`,
      roomId: activeRoom,
      sender: stamp,
      isBot: false,
      text,
      ts: new Date().toTimeString().slice(0, 8),
    }
    setMessages((prev) => [...prev, userMsg])
    setPromptText('')
    try {
      const reply = await botCall<{ text?: string; approval?: McpApprovalItem }>('send', {
        roomId: activeRoom,
        text,
      })
      setMessages((prev) => [
        ...prev,
        {
          id: `b-${Date.now()}`,
          roomId: activeRoom,
          sender: '协同智能体',
          isBot: true,
          text: reply?.text ?? `已接收指令并完成同步评估：${text}`,
          ts: new Date().toTimeString().slice(0, 8),
          focus: true,
          approval: reply?.approval,
        },
      ])
    } catch (err) {
      const msg = err instanceof Error ? err.message : '协同发送失败'
      notify('协同指令未送达', msg, 'error')
    }
  }

  return (
    <div data-testid="page-p3" className="grid h-[calc(100vh-6.5rem)] grid-cols-12 gap-4">
      <aside className="col-span-3 flex flex-col gap-3 rounded-2xl border border-white/10 bg-[#0d1424] p-3">
        <GlassSearch
          label="检索历史协同会话"
          hintText="检索历史协同会话"
          onQueryChange={setQuery}
          layers={[
            {
              value: 'rooms',
              label: '协同群',
              icon: <span className="text-xs font-mono">#</span>,
              items: allowedRooms.map((r) => ({ value: r.id, label: r.name })),
            },
          ]}
          onAction={(item) => setActiveRoom(item.value)}
          className="w-full"
        />

        <div className="flex items-center justify-between px-1 text-xs text-slate-400">
          <span>授权协同群（{allowedRooms.length}）</span>
          <ConnectionIndicator connected={!waking} />
        </div>

        <div className="flex-1 space-y-1.5 overflow-y-auto">
          {allowedRooms.map((room) => (
            <button
              key={room.id}
              type="button"
              onClick={() => setActiveRoom(room.id)}
              className={`flex w-full items-center gap-2.5 rounded-xl border px-3 py-2.5 text-left text-xs transition-colors ${
                activeRoom === room.id
                  ? 'border-sky-400/50 bg-sky-500/15 text-white'
                  : 'border-white/5 bg-white/[0.02] text-slate-300 hover:bg-white/[0.06]'
              }`}
            >
              <StaticAvatar name={room.name} size={28} active={activeRoom === room.id} />
              <div className="min-w-0 flex-1">
                <div className="truncate font-medium">{room.name}</div>
                <div className="text-[11px] text-slate-400">{room.botCount} 个成员</div>
              </div>
            </button>
          ))}
        </div>
      </aside>

      <section className="col-span-9 flex flex-col rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="mb-3 flex items-center justify-between border-b border-white/10 pb-2.5">
          <div>
            <h1 className="text-sm font-semibold text-white">多智能体协同工作台</h1>
            <p className="text-[11px] text-slate-400">
              同源单会话免二次登录 · 出向房间物理裁剪 · 高危 MCP 动作强制主管滑轨审批
            </p>
          </div>
          <button
            type="button"
            onClick={() =>
              openModal({
                kind: 'mcp_approval',
                item: {
                  id: 'apr-demo-1',
                  roomId: activeRoom,
                  toolName: 'queue_calls',
                  targetCount: 120,
                  routeLabel: '默认合规通知线路',
                  estimatedMicros: 3_600_000,
                  expiresAt: new Date(Date.now() + 30 * 60_000).toISOString(),
                  status: 'pending',
                  summary: '批量通知已关闭排期的预约对象改约时段',
                },
              })
            }
            className="rounded-full border border-amber-400/40 bg-amber-500/15 px-3 py-1 text-xs font-medium text-amber-200 hover:bg-amber-500/25"
          >
            待审批 MCP 动作
          </button>
        </div>

        <div className="flex-1 space-y-3 overflow-y-auto pr-1">
          {visibleMessages.map((msg, idx) => {
            const isFocusCard = idx === focusIndex
            if (isFocusCard) {
              return (
                <GlassCard key={msg.id} live={waking} blur={2} tint={0.38} className="rounded-2xl p-4">
                  <div className="flex items-start gap-3">
                    <StaticAvatar name={msg.sender} active={waking} size={34} />
                    <div className="min-w-0 flex-1 space-y-2">
                      <div className="flex items-center justify-between text-xs">
                        <span className="font-semibold text-sky-300">{msg.sender}</span>
                        <span className="tabular-nums text-slate-400">{msg.ts}</span>
                      </div>
                      <MarkdownText text={msg.text} />
                      {msg.approval && (
                        <BlueprintCard title={`待审批工具：${msg.approval.toolName}`}>
                          <div className="flex items-center justify-between gap-3">
                            <span>目标数 {msg.approval.targetCount} · 预估微元 {msg.approval.estimatedMicros}</span>
                            <button
                              type="button"
                              onClick={() => openModal({ kind: 'mcp_approval', item: msg.approval! })}
                              className="rounded-full bg-amber-600 px-3 py-1 text-xs font-medium text-white"
                            >
                              打开滑轨复核
                            </button>
                          </div>
                        </BlueprintCard>
                      )}
                    </div>
                  </div>
                </GlassCard>
              )
            }
            return (
              <div
                key={msg.id}
                className="flex items-start gap-3 rounded-xl border border-white/10 bg-white/[0.03] p-3"
              >
                <StaticAvatar name={msg.sender} size={30} />
                <div className="min-w-0 flex-1 space-y-1">
                  <div className="flex items-center justify-between text-xs">
                    <span className={msg.isBot ? 'font-medium text-sky-300' : 'font-medium text-emerald-300'}>
                      {msg.sender}
                    </span>
                    <span className="tabular-nums text-slate-500">{msg.ts}</span>
                  </div>
                  <MarkdownText text={msg.text} />
                </div>
              </div>
            )
          })}
        </div>

        <div className="mt-3 flex h-12 items-center gap-3 border-t border-white/10 pt-3">
          <span className="shrink-0 rounded-full border border-white/15 bg-white/[0.04] px-3 py-1.5 text-xs text-slate-300">
            受控沙盒
          </span>
          <GlassInput
            size="lg"
            clearable
            clearLabel="清空指令"
            aria-label="输入多智能体协同指令"
            value={promptText}
            onValueChange={setPromptText}
            className="min-w-0 flex-1 text-white"
          />
          <GlassActionButton
            size="lg"
            material="tinted"
            className="bg-indigo-600 text-white"
            pendingLabel="发送中"
            successLabel="已发送"
            resetAfter={800}
            onAction={sendDirective}
          >
            发送指令
          </GlassActionButton>
        </div>
      </section>
    </div>
  )
}
