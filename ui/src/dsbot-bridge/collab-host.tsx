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

interface Room {
  id: string
  name: string
  botCount: number
  waking?: boolean
}

interface Message {
  id: string
  roomId: string
  sender: string
  isBot: boolean
  text: string
  ts: string
  focus?: boolean
  stream?: boolean
  approval?: McpApprovalItem
}

type BotState = 'idle' | 'thinking' | 'streaming' | 'approval'

const STATE_META: Record<BotState, { label: string; dot: string; text: string }> = {
  idle: { label: '待命', dot: 'bg-[#737373]', text: 'text-[#9b9b9b]' },
  thinking: { label: '思考中', dot: 'bg-cyan-400 animate-pulse', text: 'text-cyan-300' },
  streaming: { label: '回复中', dot: 'bg-[#81ff07] animate-pulse shadow-[0_0_8px_rgba(129,255,7,0.75)]', text: 'text-[#81ff07]' },
  approval: { label: '待审批', dot: 'bg-[#f59e0b]', text: 'text-[#f59e0b]' },
}

function StreamText({
  text,
  active,
  onState,
}: {
  text: string
  active: boolean
  onState?: (streaming: boolean) => void
}) {
  const reduced =
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia('(prefers-reduced-motion: reduce)').matches

  const shouldRun = active && !reduced && text.length > 0
  const [len, setLen] = useState(shouldRun ? 0 : text.length)

  useEffect(() => {
    if (!shouldRun) {
      setLen(text.length)
      onState?.(false)
      return
    }
    onState?.(true)
    setLen(0)
    const step = Math.max(1, Math.ceil(text.length / 40))
    const id = window.setInterval(() => {
      setLen((prev) => {
        const next = prev + step
        if (next >= text.length) {
          window.clearInterval(id)
          onState?.(false)
          return text.length
        }
        return next
      })
    }, 24)
    return () => {
      window.clearInterval(id)
      onState?.(false)
    }
  }, [shouldRun, text, onState])

  const shown = shouldRun ? text.slice(0, len) : text
  const running = shouldRun && len < text.length

  return (
    <div className="leading-relaxed">
      <MarkdownText text={shown} />
      {running && <span className="caret" aria-hidden="true" />}
    </div>
  )
}

export function CollabHost() {
  const { session, openModal, notify, targetCollabRoomId, setTargetCollabRoomId } = useAppStore()
  const [rooms, setRooms] = useState<Room[]>([])
  const [activeRoom, setActiveRoom] = useState('')
  const [query, setQuery] = useState('')
  const [prompt, setPrompt] = useState('')
  const [waking, setWaking] = useState(false)
  const [sending, setSending] = useState(false)
  const [streaming, setStreaming] = useState(false)
  const [loadError, setLoadError] = useState('')
  const [messages, setMessages] = useState<Message[]>([])

  const allowedRooms = useMemo(() => {
    if (session?.role === 'org_admin') return rooms
    const allowed = session?.allowedRooms ?? []
    if (allowed.length === 0) return rooms
    return rooms.filter((r) => allowed.includes(r.id))
  }, [rooms, session?.allowedRooms, session?.role])

  useEffect(() => {
    if (!targetCollabRoomId || rooms.length === 0) return
    const hit = rooms.find((r) => r.id === targetCollabRoomId)
    setActiveRoom(hit ? hit.id : targetCollabRoomId)
    setTargetCollabRoomId('')
  }, [targetCollabRoomId, rooms, setTargetCollabRoomId])

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      try {
        setWaking(true)
        setLoadError('')
        const state = await botCall<{ rooms?: Room[]; messages?: Message[] }>('state', {})
        if (cancelled) return
        if (Array.isArray(state?.rooms)) {
          setRooms(state.rooms)
          if (state.rooms.length > 0) {
            if (targetCollabRoomId) {
              const hit = state.rooms.find((r) => r.id === targetCollabRoomId)
              setActiveRoom(hit ? hit.id : targetCollabRoomId)
              setTargetCollabRoomId('')
            } else {
              setActiveRoom((prev) => prev || state.rooms![0].id)
            }
          }
        }
        if (Array.isArray(state?.messages)) setMessages(state.messages)
      } catch (err) {
        if (!cancelled) setLoadError(formatUserError(err, '暂未连接，请稍后重试'))
      } finally {
        if (!cancelled) setWaking(false)
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const visible = useMemo(
    () =>
      messages.filter(
        (m) =>
          (!activeRoom || m.roomId === activeRoom) &&
          (!query || m.text.includes(query) || m.sender.includes(query)),
      ),
    [messages, activeRoom, query],
  )

  const focusIdx = useMemo(() => {
    for (let i = visible.length - 1; i >= 0; i -= 1) {
      if (visible[i].isBot) return i
    }
    return -1
  }, [visible])

  const hasApproval = useMemo(() => visible.some((m) => Boolean(m.approval)), [visible])
  const botState: BotState = sending || waking
    ? 'thinking'
    : streaming
      ? 'streaming'
      : hasApproval
        ? 'approval'
        : 'idle'
  const meta = STATE_META[botState]

  const send = async () => {
    const text = prompt.trim()
    if (!text || !activeRoom) return
    const stamp = `[${session?.displayName ?? '坐席'} (${session?.login ?? 'user'}) · ${formatRoleLabel(session?.role)}]`
    setMessages((prev) => [
      ...prev,
      {
        id: `u-${Date.now()}`,
        roomId: activeRoom,
        sender: stamp,
        isBot: false,
        text,
        ts: new Date().toTimeString().slice(0, 8),
      },
    ])
    setPrompt('')
    setSending(true)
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
          sender: '助手',
          isBot: true,
          text: reply?.text ?? `已处理：${text}`,
          ts: new Date().toTimeString().slice(0, 8),
          focus: true,
          stream: true,
          approval: reply?.approval,
        },
      ])
    } catch (err) {
      notify('发送失败', formatUserError(err, '请稍后重试'), 'error')
    } finally {
      setSending(false)
    }
  }

  return (
    <div data-testid="page-p3" className="grid h-[calc(100vh-5.5rem)] grid-cols-12 gap-0">
      <aside className="col-span-12 flex flex-col gap-3 border-b border-white/[0.09] pb-4 lg:col-span-3 lg:border-b-0 lg:border-r lg:pb-0 lg:pr-4">
        <GlassSearch
          label="搜索会话"
          hintText="搜索会话"
          onQueryChange={setQuery}
          layers={[
            {
              value: 'rooms',
              label: '群组',
              icon: <span className="font-mono text-xs">#</span>,
              items: allowedRooms.map((r) => ({ value: r.id, label: r.name })),
            },
          ]}
          onAction={(item) => setActiveRoom(item.value)}
          className="w-full"
        />

        <div className="flex items-center justify-between px-1 text-xs text-[#737373]">
          <span>群组（{allowedRooms.length}）</span>
          <ConnectionIndicator connected={!waking && !loadError} />
        </div>

        <div className="flex-1 space-y-0.5 overflow-y-auto">
          {allowedRooms.length === 0 ? (
            <div className="px-2 py-3 text-xs text-[#737373]">
              {waking ? '加载中' : loadError || '暂无群组'}
            </div>
          ) : (
            allowedRooms.map((room) => (
              <button
                key={room.id}
                type="button"
                onClick={() => setActiveRoom(room.id)}
                className={`flex w-full items-center gap-2.5 rounded-[6px] px-2.5 py-2 text-left text-xs transition-colors ${
                  activeRoom === room.id
                    ? 'tab-active'
                    : 'text-[#c4c4c4] hover:bg-white/[0.04] hover:text-white'
                }`}
              >
                <StaticAvatar name={room.name} size={26} active={activeRoom === room.id} />
                <div className="min-w-0 flex-1">
                  <div className="truncate">{room.name}</div>
                  <div className="text-[11px] text-[#737373]">{room.botCount} 人</div>
                </div>
                {activeRoom === room.id && (
                  <span className="h-1.5 w-1.5 shrink-0 rounded-full bg-[#81ff07] shadow-[0_0_8px_rgba(129,255,7,0.75)]" />
                )}
              </button>
            ))
          )}
        </div>
      </aside>

      <section className="col-span-12 flex flex-col pt-4 lg:col-span-9 lg:pl-5 lg:pt-0">
        <div className="mb-3 flex items-center justify-between border-b border-white/[0.09] pb-2.5">
          <h1 className="text-sm font-semibold text-white">协同</h1>
          <div data-bot-state={botState} className={`inline-flex items-center gap-1.5 text-xs ${meta.text}`}>
            <span className={`h-1.5 w-1.5 rounded-full ${meta.dot}`} />
            <span>{meta.label}</span>
          </div>
        </div>

        <div className="flex-1 divide-y divide-white/[0.09] overflow-y-auto pr-1">
          {visible.length === 0 ? (
            <div className="flex h-full items-center justify-center text-xs text-[#737373]">
              {waking ? '加载中' : loadError || '输入内容开始对话'}
            </div>
          ) : (
            visible.map((msg, idx) => {
              if (idx === focusIdx) {
                return (
                  <div key={msg.id} className="py-3">
                    <GlassCard live={waking || sending || streaming} blur={2} tint={0.35} className="rounded-[8px] p-4">
                      <div className="flex items-start gap-3">
                        <StaticAvatar name={msg.sender} active={waking || sending || streaming} size={32} />
                        <div className="min-w-0 flex-1 space-y-2">
                          <div className="flex items-center justify-between text-xs">
                            <span className="font-semibold text-[#81ff07]">{msg.sender}</span>
                            <span className="tabular-nums text-[#737373]">{msg.ts}</span>
                          </div>
                          <StreamText text={msg.text} active={Boolean(msg.stream)} onState={setStreaming} />
                          {msg.approval && (
                            <BlueprintCard title={`待审批：${msg.approval.toolName}`}>
                              <div className="flex items-center justify-between gap-3">
                                <span>
                                  {msg.approval.targetCount} 项 · {formatYuan(msg.approval.estimatedMicros)}
                                </span>
                                <button
                                  type="button"
                                  onClick={() => openModal({ kind: 'mcp_approval', item: msg.approval! })}
                                  className="rounded-[4px] bg-[#fbbf24] px-3 py-1 text-xs font-semibold text-black hover:opacity-90"
                                >
                                  去审批
                                </button>
                              </div>
                            </BlueprintCard>
                          )}
                        </div>
                      </div>
                    </GlassCard>
                  </div>
                )
              }
              return (
                <div key={msg.id} className="flex items-start gap-3 py-3">
                  <StaticAvatar name={msg.sender} size={28} />
                  <div className="min-w-0 flex-1 space-y-1">
                    <div className="flex items-center justify-between text-xs">
                      <span className={msg.isBot ? 'font-medium text-[#81ff07]' : 'font-medium text-white'}>
                        {msg.sender}
                      </span>
                      <span className="tabular-nums text-[#737373]">{msg.ts}</span>
                    </div>
                    <MarkdownText text={msg.text} />
                  </div>
                </div>
              )
            })
          )}
        </div>

        <div className="mt-3 flex h-12 items-center gap-3 border-t border-white/[0.09] pt-3">
          <GlassInput
            size="lg"
            clearable
            clearLabel="清空"
            aria-label="输入多智能体协同指令"
            value={prompt}
            onValueChange={setPrompt}
            className="min-w-0 flex-1 text-white"
          />
          <GlassActionButton
            size="lg"
            material="tinted"
            className="btn-primary px-5 text-sm"
            pendingLabel="发送中"
            successLabel="已发送"
            resetAfter={800}
            onAction={send}
          >
            发送
          </GlassActionButton>
        </div>
      </section>
    </div>
  )
}
