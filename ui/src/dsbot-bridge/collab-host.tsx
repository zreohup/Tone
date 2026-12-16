import { useEffect, useMemo, useState } from 'react'
import { GlassActionButton } from '../components/liquid-glass/glass-action-button'
import { GlassCard } from '../components/liquid-glass/glass-card'
import { GlassInput } from '../components/liquid-glass/glass-input'
import { GlassSearch } from '../components/liquid-glass/glass-search'
import { formatUserError } from '../err/biz-err'
import { formatYuan } from '../lib/bridge'
import { formatRoleLabel } from '../lib/roles'
import { useAppStore } from '../lib/store'
import type { McpApprovalItem } from '../lib/types'
import { call as botCall } from './api'
import { ConnectionIndicator, MarkdownText } from './primitives'
import { StaticAvatar } from './static-avatar'
import { BlueprintCard } from './widget-card'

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
  const { session, openModal, notify, targetCollabRoomId, setTargetCollabRoomId } = useAppStore()
  const [rooms, setRooms] = useState<RoomSummary[]>([])
  const [activeRoom, setActiveRoom] = useState('')
  const [query, setQuery] = useState('')
  const [promptText, setPromptText] = useState('')
  const [waking, setWaking] = useState(false)
  const [loadError, setLoadError] = useState('')
  const [messages, setMessages] = useState<CollabMessage[]>([])

  const allowedRooms = useMemo(() => {
    if (session?.role === 'org_admin') return rooms
    const allowed = session?.allowedRooms ?? []
    if (allowed.length === 0) return rooms
    return rooms.filter((r) => allowed.includes(r.id))
  }, [rooms, session?.allowedRooms, session?.role])

  useEffect(() => {
    if (!targetCollabRoomId || rooms.length === 0) return
    const match = rooms.find((r) => r.id === targetCollabRoomId)
    setActiveRoom(match ? match.id : targetCollabRoomId)
    setTargetCollabRoomId('')
  }, [targetCollabRoomId, rooms, setTargetCollabRoomId])

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      try {
        setWaking(true)
        setLoadError('')
        const state = await botCall<{ rooms?: RoomSummary[]; messages?: CollabMessage[] }>('state', {})
        if (cancelled) return
        if (Array.isArray(state?.rooms)) {
          setRooms(state.rooms)
          if (state.rooms.length > 0) {
            if (targetCollabRoomId) {
              const match = state.rooms.find((r) => r.id === targetCollabRoomId)
              setActiveRoom(match ? match.id : targetCollabRoomId)
              setTargetCollabRoomId('')
            } else {
              setActiveRoom((prev) => prev || state.rooms![0].id)
            }
          }
        }
        if (Array.isArray(state?.messages)) {
          setMessages(state.messages)
        }
      } catch (err) {
        if (!cancelled) {
          setLoadError(formatUserError(err, '协同通道暂未连接，请稍后重试。'))
        }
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
        (!activeRoom || m.roomId === activeRoom) &&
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
    if (!text || !activeRoom) return
    const stamp = `[${session?.displayName ?? '坐席'} (${session?.login ?? 'user'}) · ${formatRoleLabel(session?.role)}]`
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
      notify('协同指令未送达', formatUserError(err, '协同发送失败，请稍后重试。'), 'error')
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
          <ConnectionIndicator connected={!waking && !loadError} />
        </div>

        <div className="flex-1 space-y-1.5 overflow-y-auto">
          {allowedRooms.length === 0 ? (
            <div className="rounded-xl border border-white/5 bg-white/[0.02] p-3 text-xs text-slate-400">
              {waking ? '正在同步协同群列表...' : loadError || '暂无已授权的协同群'}
            </div>
          ) : (
            allowedRooms.map((room) => (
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
            ))
          )}
        </div>
      </aside>

      <section className="col-span-9 flex flex-col rounded-2xl border border-white/10 bg-[#0d1424] p-4">
        <div className="mb-3 flex items-center justify-between border-b border-white/10 pb-2.5">
          <div>
            <h1 className="text-sm font-semibold text-white">多智能体协同工作台</h1>
            <p className="text-[11px] text-slate-400">
              同源单会话免二次登录 · 群组权限隔离 · 敏感协同动作主管审批
            </p>
          </div>
        </div>

        <div className="flex-1 space-y-3 overflow-y-auto pr-1">
          {visibleMessages.length === 0 ? (
            <div className="flex h-full items-center justify-center text-xs text-slate-400">
              {waking ? '正在加载会话记录...' : loadError || '当前群聊暂无消息，输入指令即可发起协同'}
            </div>
          ) : (
            visibleMessages.map((msg, idx) => {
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
                              <span>
                                目标数 {msg.approval.targetCount} · 预估费用 {formatYuan(msg.approval.estimatedMicros)}
                              </span>
                              <button
                                type="button"
                                onClick={() => openModal({ kind: 'mcp_approval', item: msg.approval! })}
                                className="rounded-full bg-amber-600 px-3 py-1 text-xs font-medium text-white"
                              >
                                打开复核审批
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
            })
          )}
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
