import { useEffect, useState } from 'react'

export type DotCheckStatus = 'idle' | 'checking' | 'ok' | 'warn' | 'err'

export interface DotCheckItem {
  id: string
  label: string
  detail: string
  status: DotCheckStatus
  latencyMs?: number
}

export interface DotMatrixCheckProps {
  items: DotCheckItem[]
  variant?: 'compact' | 'full'
  liteMode?: boolean
  className?: string
}

const STATUS_STYLE: Record<
  DotCheckStatus,
  {
    text: string
    dotColor: string
    badgeClass: string
    glowColor: string
  }
> = {
  idle: {
    text: '待检测',
    dotColor: '#64748B',
    badgeClass: 'border-white/[0.09] bg-white/5 text-[#9b9b9b]',
    glowColor: 'none',
  },
  checking: {
    text: '检测中',
    dotColor: '#38BDF8',
    badgeClass: 'border-[#81ff07]/40 bg-[#81ff07]/10 text-[#c4c4c4]',
    glowColor: 'rgba(56, 189, 248, 0.55)',
  },
  ok: {
    text: '正常',
    dotColor: '#C4F82A',
    badgeClass: 'border-[#C4F82A]/35 bg-[#C4F82A]/12 text-[#D9FB73]',
    glowColor: 'rgba(196, 248, 42, 0.55)',
  },
  warn: {
    text: '注意',
    dotColor: '#FF5A1F',
    badgeClass: 'border-amber-400/35 bg-amber-500/15 text-amber-200',
    glowColor: 'rgba(255, 90, 31, 0.55)',
  },
  err: {
    text: '异常',
    dotColor: '#F43F5E',
    badgeClass: 'border-rose-400/35 bg-rose-500/15 text-rose-200',
    glowColor: 'rgba(244, 63, 94, 0.58)',
  },
}

const MATRIX_PATTERNS: Record<DotCheckStatus, readonly number[]> = {
  idle: [
    0, 0, 0, 0, 0,
    0, 0, 0, 0, 0,
    0, 0, 1, 0, 0,
    0, 0, 0, 0, 0,
    0, 0, 0, 0, 0,
  ],
  checking: [
    1, 1, 1, 1, 1,
    0, 1, 1, 1, 0,
    1, 1, 1, 1, 1,
    0, 1, 1, 1, 0,
    1, 1, 1, 1, 1,
  ],
  ok: [
    0, 0, 0, 0, 1,
    0, 0, 0, 1, 0,
    1, 0, 1, 0, 0,
    0, 1, 0, 0, 0,
    0, 0, 0, 0, 0,
  ],
  warn: [
    0, 0, 1, 0, 0,
    0, 0, 1, 0, 0,
    0, 0, 1, 0, 0,
    0, 0, 0, 0, 0,
    0, 1, 0, 1, 0,
  ],
  err: [
    1, 0, 0, 0, 1,
    0, 1, 0, 1, 0,
    0, 0, 1, 0, 0,
    0, 1, 0, 1, 0,
    1, 0, 0, 0, 1,
  ],
}

const DOT_KEYFRAMES = `
@keyframes tone-dot-scan {
  0%, 100% { opacity: 0.22; }
  45% { opacity: 1; }
}
@keyframes tone-dot-warn {
  0%, 100% { opacity: 0.48; }
  50% { opacity: 1; }
}
`

function usePrefersReducedMotion(): boolean {
  const [reduced, setReduced] = useState(false)

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
      return
    }
    const mq = window.matchMedia('(prefers-reduced-motion: reduce)')
    setReduced(mq.matches)
    const onChange = (event: MediaQueryListEvent) => setReduced(event.matches)
    if (typeof mq.addEventListener === 'function') {
      mq.addEventListener('change', onChange)
      return () => mq.removeEventListener('change', onChange)
    }
    return undefined
  }, [])

  return reduced
}

function DotMatrixGlyph({
  status,
  isLite,
}: {
  status: DotCheckStatus
  isLite: boolean
}) {
  const pattern = MATRIX_PATTERNS[status] ?? MATRIX_PATTERNS.idle
  const style = STATUS_STYLE[status] ?? STATUS_STYLE.idle
  const inactiveFill = isLite ? '#23262E' : '#1E2128'

  return (
    <div
      aria-hidden="true"
      data-dot-matrix={status}
      data-lite={isLite ? 'true' : 'false'}
      className="flex shrink-0 items-center justify-center rounded-lg border border-white/[0.09] bg-[#0D0E11] p-1.5"
      style={{
        boxShadow: 'inset 0 1px 0 rgba(196, 248, 42, 0.08)',
      }}
    >
      <svg
        width={34}
        height={34}
        viewBox="0 0 34 34"
        fill="none"
        style={{
          transform: isLite ? 'none' : 'perspective(240px) rotateX(18deg)',
          transformOrigin: 'center center',
        }}
      >
        {pattern.map((lit, idx) => {
          const col = idx % 5
          const row = Math.floor(idx / 5)
          const cx = 5 + col * 6
          const cy = 5 + row * 6
          const active = lit === 1
          const animateChecking = !isLite && status === 'checking' && active
          const animateWarn = !isLite && status === 'warn' && active
          return (
            <circle
              key={idx}
              cx={cx}
              cy={cy}
              r={active ? 1.85 : 1.35}
              fill={active ? style.dotColor : inactiveFill}
              style={{
                filter:
                  active && !isLite && style.glowColor !== 'none'
                    ? `drop-shadow(0 0 2px ${style.glowColor})`
                    : undefined,
                animation: animateChecking
                  ? `tone-dot-scan 1.2s ease-in-out ${col * 110}ms infinite`
                  : animateWarn
                    ? 'tone-dot-warn 1.4s ease-in-out infinite'
                    : undefined,
              }}
            />
          )
        })}
      </svg>
    </div>
  )
}

export function DotMatrixCheck({
  items,
  variant = 'compact',
  liteMode = false,
  className = '',
}: DotMatrixCheckProps) {
  const prefersReduced = usePrefersReducedMotion()
  const isLite = liteMode || prefersReduced
  const isFull = variant === 'full'

  const gridClass = isFull
    ? 'grid-cols-2 md:grid-cols-3 xl:grid-cols-6 gap-3'
    : 'grid-cols-2 sm:grid-cols-3 gap-2.5'

  return (
    <section
      aria-label="声学节点自检阵列"
      data-dot-check="true"
      data-variant={variant}
      data-lite={isLite ? 'true' : 'false'}
      className={`grid ${gridClass} ${className}`}
    >
      {!isLite && <style>{DOT_KEYFRAMES}</style>}
      {items.map((item) => {
        const meta = STATUS_STYLE[item.status] ?? STATUS_STYLE.idle
        return (
          <article
            key={item.id}
            data-check-id={item.id}
            data-check-status={item.status}
            className={`flex rounded-xl border border-white/[0.09] bg-[#141518]/95 ${
              isFull ? 'flex-col gap-2.5 p-3.5' : 'items-center gap-2.5 p-2.5'
            }`}
            style={{
              boxShadow: 'inset 0 1px 0 rgba(196, 248, 42, 0.08)',
            }}
          >
            <div className={isFull ? 'flex items-center justify-between gap-2' : 'shrink-0'}>
              <DotMatrixGlyph status={item.status} isLite={isLite} />
              {isFull && (
                <span
                  className={`inline-flex items-center rounded-md border px-1.5 py-0.5 text-[11px] font-medium ${meta.badgeClass}`}
                >
                  {meta.text}
                </span>
              )}
            </div>

            <div className="min-w-0 flex-1">
              <div className="flex items-center justify-between gap-1.5">
                <h3 className="truncate text-xs font-semibold text-white">
                  {item.label}
                </h3>
                {!isFull && (
                  <span
                    className={`shrink-0 rounded border px-1.5 py-0.5 text-[10px] font-medium ${meta.badgeClass}`}
                  >
                    {meta.text}
                  </span>
                )}
              </div>

              <p className="mt-1 truncate text-[11px] text-[#9b9b9b]" title={item.detail}>
                {item.detail}
              </p>

              {typeof item.latencyMs === 'number' && Number.isFinite(item.latencyMs) && (
                <div className="mt-1 font-mono text-[10px] tabular-nums text-[#737373]">
                  {Math.max(0, Math.round(item.latencyMs))} ms
                </div>
              )}
            </div>
          </article>
        )
      })}
    </section>
  )
}
