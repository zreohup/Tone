import { useCallback, useEffect, useRef, useState } from 'react'
import { ApiError, apiFetch, getWailsBridge } from '../lib/bridge'
import { useAppStore } from '../lib/store'
import type { SessionView } from '../lib/types'
import { ToneLockup } from './tone-mark'

export type StepId = 'link' | 'call' | 'audio' | 'auth' | 'collab'
export type StepStatus = 'checking' | 'ok' | 'warn' | 'fail'

export interface StepResult {
  status: Exclude<StepStatus, 'checking'>
  detail: string
  blocking?: boolean
}

export interface BootProps {
  onComplete: () => void
  liteMode?: boolean
  autoEnterMs?: number
  showDevToggle?: boolean
}

interface CheckStep {
  id: StepId
  label: string
  accent: string
  dim: string
}

const STEPS: readonly CheckStep[] = [
  { id: 'link', label: '连接', accent: '#81ff07', dim: 'rgba(129, 255, 7, 0.16)' },
  { id: 'call', label: '通话', accent: '#22d3ee', dim: 'rgba(34, 211, 238, 0.16)' },
  { id: 'audio', label: '音频', accent: '#f59e0b', dim: 'rgba(245, 158, 11, 0.16)' },
  { id: 'auth', label: '权限', accent: '#f43f5e', dim: 'rgba(244, 63, 94, 0.16)' },
  { id: 'collab', label: '协作', accent: '#ffffff', dim: 'rgba(255, 255, 255, 0.16)' },
] as const

const PROBE_TIMEOUT_MS = 800
const OVERALL_TIMEOUT_MS = 1800
const MIN_CHECK_MS = 280
const CHORD_HZ = [293.66, 369.99, 440.0, 554.37, 659.25] as const

function raceTimeout<T>(task: Promise<T>, ms: number, controller?: AbortController): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    const timer = window.setTimeout(() => {
      controller?.abort()
      reject(new Error('timeout'))
    }, ms)
    task.then(
      (val) => {
        window.clearTimeout(timer)
        resolve(val)
      },
      (err) => {
        window.clearTimeout(timer)
        reject(err)
      },
    )
  })
}

function nowMs(): number {
  return typeof performance !== 'undefined' && typeof performance.now === 'function'
    ? performance.now()
    : Date.now()
}

async function probeLink(): Promise<StepResult> {
  const start = nowMs()
  const ctrl = new AbortController()
  try {
    if (getWailsBridge()) {
      await raceTimeout(apiFetch<Record<string, unknown>>('GET', '/api/v1/meta', undefined, false), PROBE_TIMEOUT_MS)
    } else {
      const res = await raceTimeout(
        fetch('/api/v1/meta', {
          method: 'GET',
          credentials: 'same-origin',
          cache: 'no-store',
          signal: ctrl.signal,
        }),
        PROBE_TIMEOUT_MS,
        ctrl,
      )
      if (!res.ok) {
        return { status: 'fail', detail: `HTTP ${res.status}`, blocking: true }
      }
      await res.json()
    }
    const rtt = Math.max(1, Math.round(nowMs() - start))
    return { status: 'ok', detail: `${rtt} ms` }
  } catch (err) {
    const isTimeout = err instanceof Error && (err.message === 'timeout' || err.name === 'AbortError')
    return { status: 'fail', detail: isTimeout ? '超时' : '不可达', blocking: true }
  }
}

async function probeCall(session: SessionView | null, wsConnected: boolean): Promise<StepResult> {
  if (!session) {
    return { status: 'warn', detail: '待登录' }
  }
  if (session.scope === 'pwd_reset_only') {
    return { status: 'warn', detail: '待改密' }
  }
  if (wsConnected) {
    return { status: 'ok', detail: '长连接在线' }
  }
  try {
    await raceTimeout(apiFetch<unknown>('GET', '/api/v1/calls/stats', undefined, true), PROBE_TIMEOUT_MS)
    return { status: 'ok', detail: '话务可用' }
  } catch {
    return { status: 'warn', detail: '待重连' }
  }
}

async function probeAudio(): Promise<StepResult> {
  if (typeof window === 'undefined') {
    return { status: 'warn', detail: '不可用' }
  }
  const AudioCtx =
    window.AudioContext ||
    (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
  if (!AudioCtx) {
    return { status: 'warn', detail: '无音频接口' }
  }
  const enumerate = navigator.mediaDevices?.enumerateDevices
  if (typeof enumerate !== 'function') {
    return { status: 'warn', detail: '待检测设备' }
  }
  try {
    const devices = await raceTimeout(enumerate.call(navigator.mediaDevices), PROBE_TIMEOUT_MS)
    let inputs = 0
    let outputs = 0
    for (const d of devices) {
      if (d.kind === 'audioinput') inputs += 1
      if (d.kind === 'audiooutput') outputs += 1
    }
    if (inputs === 0 && outputs === 0) {
      return { status: 'warn', detail: '未检测到设备' }
    }
    if (inputs === 0) {
      return { status: 'warn', detail: `仅输出 ${outputs}` }
    }
    return { status: 'ok', detail: `输入 ${inputs} · 输出 ${outputs}` }
  } catch {
    return { status: 'warn', detail: '设备未就绪' }
  }
}

async function queryMicPermission(): Promise<'granted' | 'denied' | 'prompt' | 'unknown'> {
  if (typeof navigator === 'undefined' || !navigator.permissions?.query) return 'unknown'
  try {
    const res = await raceTimeout(
      navigator.permissions.query({ name: 'microphone' as PermissionName }),
      PROBE_TIMEOUT_MS,
    )
    return res.state
  } catch {
    return 'unknown'
  }
}

async function probeAuth(session: SessionView | null): Promise<StepResult> {
  if (!session) {
    return { status: 'warn', detail: '未登录' }
  }
  const [devSettled, micState] = await Promise.all([
    raceTimeout(apiFetch<unknown>('GET', '/api/v1/devices/status', undefined, true), PROBE_TIMEOUT_MS)
      .then(() => ({ ok: true as const, status: 200 }))
      .catch((err: unknown) => ({
        ok: false as const,
        status: err instanceof ApiError ? err.status : 0,
      })),
    queryMicPermission(),
  ])

  if (!devSettled.ok) {
    if (devSettled.status === 401 || devSettled.status === 403) {
      return { status: 'fail', detail: '会话失效', blocking: true }
    }
    return { status: 'warn', detail: '待校验' }
  }

  if (micState === 'granted') {
    return { status: 'ok', detail: '会话有效' }
  }
  if (micState === 'denied') {
    return { status: 'warn', detail: '麦克风已拒' }
  }
  if (micState === 'prompt') {
    return { status: 'warn', detail: '待授麦' }
  }
  return { status: 'ok', detail: '会话有效' }
}

async function probeCollab(session: SessionView | null): Promise<StepResult> {
  if (!session) {
    return { status: 'warn', detail: '待登录' }
  }
  if (session.scope === 'pwd_reset_only') {
    return { status: 'warn', detail: '待改密' }
  }
  if (session.edition === 'cloud' && !session.flagshipCollab) {
    return { status: 'warn', detail: '未开启' }
  }
  try {
    await raceTimeout(
      apiFetch<unknown>('POST', '/api/bot', { endpoint: 'hello', payload: null }, true),
      PROBE_TIMEOUT_MS,
    )
    return { status: 'ok', detail: '已接入' }
  } catch {
    return { status: 'warn', detail: '未接入' }
  }
}

function playChime(): void {
  if (typeof window === 'undefined') return
  const AudioCtx =
    window.AudioContext ||
    (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
  if (!AudioCtx) return
  try {
    const ctx = new AudioCtx()
    if (ctx.state === 'suspended') void ctx.resume().catch(() => {})
    const now = ctx.currentTime
    const master = ctx.createGain()
    master.gain.setValueAtTime(0.0001, now)
    master.gain.exponentialRampToValueAtTime(0.055, now + 0.08)
    master.gain.exponentialRampToValueAtTime(0.0001, now + 1.4)
    master.connect(ctx.destination)

    CHORD_HZ.forEach((hz, idx) => {
      const osc = ctx.createOscillator()
      const gain = ctx.createGain()
      osc.type = idx % 2 === 0 ? 'sine' : 'triangle'
      osc.frequency.setValueAtTime(hz, now + idx * 0.04)
      gain.gain.setValueAtTime(0.18 / (idx * 0.2 + 1), now + idx * 0.04)
      osc.connect(gain)
      gain.connect(master)
      osc.start(now + idx * 0.04)
      osc.stop(now + 1.45)
    })

    window.setTimeout(() => {
      void ctx.close().catch(() => {})
    }, 1600)
  } catch {
    // Headless or blocked audio context
  }
}

function Dots({
  accent,
  dim,
  status,
  lite,
  offset,
}: {
  accent: string
  dim: string
  status: StepStatus
  lite: boolean
  offset: number
}) {
  const color =
    status === 'fail' ? '#f43f5e' : status === 'warn' ? '#f59e0b' : status === 'ok' ? accent : dim
  return (
    <div aria-hidden="true" className="flex items-center gap-1">
      {Array.from({ length: 10 }).map((_, idx) => (
        <span
          key={idx}
          className="h-1.5 w-1.5 rounded-full transition-colors duration-200"
          style={{
            backgroundColor: color,
            opacity:
              status === 'fail'
                ? idx % 2 === 0
                  ? 1
                  : 0.24
                : status === 'checking'
                  ? 0.45
                  : status === 'warn'
                    ? 0.72
                    : 0.95,
            animation:
              status === 'checking' && !lite
                ? `dot-wave 1.1s ease-in-out ${(idx + offset * 2) * 50}ms infinite`
                : undefined,
          }}
        />
      ))}
    </div>
  )
}

function Particles({ active, lite }: { active: boolean; lite: boolean }) {
  const ref = useRef<HTMLCanvasElement | null>(null)

  useEffect(() => {
    if (!active || lite) return
    const canvas = ref.current
    if (!canvas) return
    const ctx = canvas.getContext('2d')
    if (!ctx) return

    let raf = 0
    let frame = 0
    const resize = () => {
      canvas.width = window.innerWidth
      canvas.height = window.innerHeight
    }
    resize()
    window.addEventListener('resize', resize)

    const dots = Array.from({ length: 100 }).map((_, i) => ({
      x: (i / 100) * window.innerWidth,
      r: 1 + (i % 3) * 0.45,
      speed: 0.8 + (i % 4) * 0.25,
      phase: i * 0.25,
      brand: i % 5 === 0,
    }))

    const draw = () => {
      frame += 1
      ctx.clearRect(0, 0, canvas.width, canvas.height)
      const cx = canvas.width * 0.5
      const cy = canvas.height * 0.5
      for (const d of dots) {
        const y =
          cy +
          Math.sin(d.phase + frame * 0.03 * d.speed) * 72 +
          Math.cos(d.phase * 0.5 - frame * 0.016) * 24
        const x = (d.x + frame * d.speed) % canvas.width
        const alpha = Math.max(0.06, 1 - Math.hypot(x - cx, y - cy) / (canvas.width * 0.58))
        ctx.beginPath()
        ctx.arc(x, y, d.r, 0, Math.PI * 2)
        ctx.fillStyle = d.brand
          ? `rgba(129, 255, 7, ${alpha * 0.72})`
          : `rgba(255, 255, 255, ${alpha * 0.22})`
        ctx.fill()
      }
      if (frame < 120) raf = window.requestAnimationFrame(draw)
    }

    raf = window.requestAnimationFrame(draw)
    return () => {
      window.removeEventListener('resize', resize)
      window.cancelAnimationFrame(raf)
    }
  }, [active, lite])

  if (!active || lite) return null
  return <canvas ref={ref} aria-hidden="true" className="pointer-events-none fixed inset-0 z-0 opacity-85" />
}

const INITIAL_RESULTS: Record<StepId, StepResult | null> = {
  link: null,
  call: null,
  audio: null,
  auth: null,
  collab: null,
}

export function BootScreen({
  onComplete,
  liteMode = false,
  autoEnterMs = 950,
  showDevToggle = false,
}: BootProps) {
  const { session, wsConnected } = useAppStore()
  const [phase, setPhase] = useState<'check' | 'reveal' | 'failed'>('check')
  const [results, setResults] = useState<Record<StepId, StepResult | null>>(INITIAL_RESULTS)
  const [forceFail, setForceFail] = useState(false)
  const runIdRef = useRef(0)
  const timerRef = useRef<number | null>(null)
  const sessionRef = useRef(session)
  const wsRef = useRef(wsConnected)
  sessionRef.current = session
  wsRef.current = wsConnected

  const prefersReduced =
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia('(prefers-reduced-motion: reduce)').matches
  const lite = liteMode || prefersReduced

  const runChecks = useCallback(
    (simulateFailure: boolean) => {
      const runId = ++runIdRef.current
      if (timerRef.current !== null) window.clearTimeout(timerRef.current)
      setPhase('check')
      setResults(INITIAL_RESULTS)

      const started = nowMs()
      const settled = new Map<StepId, StepResult>()
      let finalized = false

      const finish = () => {
        if (finalized || runId !== runIdRef.current) return
        finalized = true
        if (timerRef.current !== null) window.clearTimeout(timerRef.current)

        const finalMap: Record<StepId, StepResult> = {
          link: settled.get('link') ?? { status: 'fail', detail: '超时', blocking: true },
          call: settled.get('call') ?? { status: 'warn', detail: '超时' },
          audio: settled.get('audio') ?? { status: 'warn', detail: '超时' },
          auth: settled.get('auth') ?? { status: 'warn', detail: '超时' },
          collab: settled.get('collab') ?? { status: 'warn', detail: '超时' },
        }
        setResults(finalMap)

        const hasBlocking = Object.values(finalMap).some((r) => r.status === 'fail' && r.blocking !== false)
        if (hasBlocking) {
          setPhase('failed')
          return
        }

        const waitReveal = () => {
          if (runId !== runIdRef.current) return
          setPhase('reveal')
          if (!lite) playChime()
          timerRef.current = window.setTimeout(onComplete, lite ? 300 : Math.min(1200, autoEnterMs))
        }

        const minMs = lite ? 80 : MIN_CHECK_MS
        const elapsed = nowMs() - started
        if (elapsed < minMs) {
          timerRef.current = window.setTimeout(waitReveal, minMs - elapsed)
        } else {
          waitReveal()
        }
      }

      const hardTimer = window.setTimeout(finish, OVERALL_TIMEOUT_MS)
      timerRef.current = hardTimer

      const snapSession = sessionRef.current
      const snapWs = wsRef.current

      const tasks: Array<[StepId, Promise<StepResult>]> = [
        [
          'link',
          simulateFailure
            ? Promise.resolve<StepResult>({ status: 'fail', detail: '模拟不可达', blocking: true })
            : probeLink(),
        ],
        ['call', probeCall(snapSession, snapWs)],
        ['audio', probeAudio()],
        ['auth', probeAuth(snapSession)],
        ['collab', probeCollab(snapSession)],
      ]

      const wrapped = tasks.map(([id, p]) =>
        p
          .catch<StepResult>(() => ({
            status: id === 'link' ? 'fail' : 'warn',
            detail: '检测异常',
            blocking: id === 'link',
          }))
          .then((res) => {
            if (runId !== runIdRef.current || finalized) return
            settled.set(id, res)
            setResults((prev) => ({ ...prev, [id]: res }))
          }),
      )

      void Promise.allSettled(wrapped).then(() => {
        if (runId !== runIdRef.current) return
        window.clearTimeout(hardTimer)
        finish()
      })
    },
    [autoEnterMs, lite, onComplete],
  )

  useEffect(() => {
    runChecks(forceFail)
    return () => {
      runIdRef.current += 1
      if (timerRef.current !== null) window.clearTimeout(timerRef.current)
    }
  }, [forceFail, runChecks])

  const hasWarn = Object.values(results).some((r) => r?.status === 'warn')
  const headerText =
    phase === 'failed'
      ? '连接异常'
      : phase === 'reveal'
        ? hasWarn
          ? '已就绪（部分降级）'
          : '已就绪'
        : '正在检测'

  return (
    <div
      data-testid="boot-screen"
      className="fixed inset-0 z-50 flex flex-col items-center justify-between bg-[#0a0a0a] px-6 py-8 text-white"
    >
      <Particles active={phase === 'reveal'} lite={lite} />

      <div className="relative z-10 flex w-full max-w-xl items-center justify-between">
        <span className="text-xs text-[#9b9b9b]">{headerText}</span>
        <div className="flex items-center gap-2">
          {showDevToggle && import.meta.env.DEV && (
            <button
              type="button"
              onClick={() => setForceFail((v) => !v)}
              className="btn-ghost px-3 py-1 text-xs"
            >
              {forceFail ? '恢复正常' : '模拟异常'}
            </button>
          )}
          <button
            type="button"
            onClick={onComplete}
            className="btn-ghost px-3 py-1 text-xs"
          >
            先进入
          </button>
        </div>
      </div>

      <div className="relative z-10 w-full max-w-md">
        {phase === 'reveal' ? (
          <div className="glow-frame flex items-center justify-center rounded-[10px] px-8 py-7">
            <ToneLockup size={54} variant="dark" />
          </div>
        ) : (
          <div className="divide-y divide-white/[0.09] border-y border-white/[0.09]">
            {STEPS.map((step, idx) => {
              const res = results[step.id]
              const status: StepStatus = res ? res.status : 'checking'
              const dotColor =
                status === 'fail'
                  ? '#f43f5e'
                  : status === 'warn'
                    ? '#f59e0b'
                    : status === 'ok'
                      ? step.accent
                      : step.accent
              return (
                <div
                  key={step.id}
                  data-boot-stage={step.id}
                  data-boot-status={status}
                  className={`flex items-center justify-between px-3 py-3.5 transition-opacity duration-200 ${
                    idx % 2 === 0 ? 'zebra' : ''
                  } ${status === 'checking' ? 'opacity-80' : 'opacity-100'}`}
                >
                  <div className="flex min-w-0 items-center gap-2.5">
                    <span
                      className="h-2 w-2 shrink-0 rounded-full"
                      style={{
                        backgroundColor: dotColor,
                        boxShadow: status === 'checking' ? `0 0 8px ${step.accent}` : 'none',
                      }}
                    />
                    <span className="text-sm font-medium text-white">{step.label}</span>
                    {res?.detail && (
                      <span
                        className={`truncate text-xs ${
                          status === 'fail'
                            ? 'text-rose-400'
                            : status === 'warn'
                              ? 'text-amber-400'
                              : 'text-[#9b9b9b]'
                        }`}
                      >
                        {res.detail}
                      </span>
                    )}
                  </div>
                  <Dots
                    accent={step.accent}
                    dim={step.dim}
                    status={status}
                    lite={lite}
                    offset={idx}
                  />
                </div>
              )
            })}
          </div>
        )}

        {phase === 'failed' && (
          <div className="mt-4 flex items-center justify-end gap-2">
            <button
              type="button"
              onClick={onComplete}
              className="btn-ghost px-3.5 py-1.5 text-xs"
            >
              先进入
            </button>
            <button
              type="button"
              onClick={() => {
                setForceFail(false)
                runChecks(false)
              }}
              className="btn-primary px-4 py-1.5 text-xs"
            >
              重试
            </button>
          </div>
        )}
      </div>

      <footer className="relative z-10 text-center text-[11px] text-[#737373]">
        版权所有 浙江星瀚云科技有限公司
      </footer>
    </div>
  )
}
