export type ToneMarkStatus = 'ready' | 'active' | 'offline'

export interface ToneMarkProps {
  size?: number
  status?: ToneMarkStatus
  className?: string
}

const STATUS_META: Record<
  ToneMarkStatus,
  { color: string; glow: string; label: string }
> = {
  ready: {
    color: '#10B981',
    glow: '0 0 6px rgba(16, 185, 129, 0.65)',
    label: '就绪',
  },
  active: {
    color: '#FF5A1F',
    glow: '0 0 6px rgba(255, 90, 31, 0.72)',
    label: '通话活跃',
  },
  offline: {
    color: '#64748B',
    glow: 'none',
    label: '离线',
  },
}

export function ToneMark({
  size = 32,
  status = 'ready',
  className = '',
}: ToneMarkProps) {
  const safeSize = Math.max(20, Math.round(size))
  const radius = Math.max(6, Math.round(safeSize * 0.25))
  const meta = STATUS_META[status] ?? STATUS_META.ready
  const glyphSize = Math.round(safeSize * 0.68)

  return (
    <span
      role="img"
      aria-label={`Tone 声学徽标（${meta.label}）`}
      data-tone-mark="true"
      data-status={status}
      className={`relative inline-flex shrink-0 select-none items-center justify-center ${className}`}
      style={{
        width: safeSize,
        height: safeSize,
        borderRadius: radius,
        backgroundColor: '#121722',
        backgroundImage:
          'linear-gradient(160deg, #1d2434 0%, #121722 56%, #0c1018 100%)',
        boxShadow:
          'inset 0 1px 0 rgba(255, 255, 255, 0.16), inset 0 0 0 1px rgba(255, 255, 255, 0.08), 0 2px 6px rgba(0, 0, 0, 0.42)',
      }}
    >
      <svg
        width={glyphSize}
        height={glyphSize}
        viewBox="0 0 32 32"
        fill="none"
        aria-hidden="true"
      >
        <rect
          x="5"
          y="6"
          width="22"
          height="2.75"
          rx="1.375"
          fill="#F1F5F9"
        />
        <path
          d="M11.25 10.5V15.4C11.25 18.02 13.38 20.15 16 20.15C18.62 20.15 20.75 18.02 20.75 15.4V10.5"
          stroke="#CBD5E1"
          strokeWidth="2.4"
          strokeLinecap="round"
        />
        <path
          d="M16 20.15V26.25"
          stroke="#F8FAFC"
          strokeWidth="2.5"
          strokeLinecap="round"
        />
        <circle cx="16" cy="14.2" r="1.2" fill="#94A3B8" />
      </svg>

      <span
        aria-hidden="true"
        data-tone-led={status}
        style={{
          position: 'absolute',
          top: Math.max(3, Math.round(safeSize * 0.11)),
          right: Math.max(3, Math.round(safeSize * 0.11)),
          width: 4,
          height: 4,
          borderRadius: 9999,
          backgroundColor: meta.color,
          boxShadow: meta.glow,
        }}
      />
    </span>
  )
}
