export type ToneMarkStatus = 'ready' | 'active' | 'offline'
export type ToneMarkVariant = 'lime-on-dark' | 'black-on-lime' | 'transparent-lime'
export type ToneLockupVariant = 'dark' | 'light'

export interface ToneMarkProps {
  size?: number
  status?: ToneMarkStatus
  variant?: ToneMarkVariant
  className?: string
}

export interface ToneLockupProps {
  size?: number
  variant?: ToneLockupVariant
  className?: string
}

const WAVE_POLYGONS = [
  '8,58 21,50 15,74 2,82',
  '32,43 45,35 41.2,52 28.2,52',
  '26.2,60 39.2,60 31.8,92 18.8,100',
  '56,28 69,20 61.6,52 48.6,52',
  '46.6,60 59.6,60 50,101 37,109',
  '81,10 95,2 71,110 57,118',
  '103,26 116,18 108.6,52 95.6,52',
  '93.6,60 106.6,60 97,99 84,107',
  '127,40 140,32 135.4,52 122.4,52',
  '120.4,60 133.4,60 126.4,90 113.4,98',
  '146,56 159,48 153,73 140,81',
] as const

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

const MARK_VARIANT_PALETTE: Record<
  ToneMarkVariant,
  { bg: string | null; fg: string; shadow: string }
> = {
  'lime-on-dark': {
    bg: '#141518',
    fg: '#C4F82A',
    shadow:
      '0 2px 8px rgba(0, 0, 0, 0.45), inset 0 0 0 1px rgba(196, 248, 42, 0.14)',
  },
  'black-on-lime': {
    bg: '#C4F82A',
    fg: '#111214',
    shadow: '0 2px 8px rgba(196, 248, 42, 0.25)',
  },
  'transparent-lime': {
    bg: null,
    fg: '#C4F82A',
    shadow: 'none',
  },
}

export function ToneMark({
  size = 32,
  status = 'ready',
  variant = 'lime-on-dark',
  className = '',
}: ToneMarkProps) {
  const safeSize = Math.max(20, Math.round(size))
  const radius = Math.max(5, Math.round((safeSize * 48) / 256))
  const meta = STATUS_META[status] ?? STATUS_META.ready
  const palette = MARK_VARIANT_PALETTE[variant] ?? MARK_VARIANT_PALETTE['lime-on-dark']

  return (
    <span
      role="img"
      aria-label={`Tone 声学徽标（${meta.label}）`}
      data-tone-mark="true"
      data-status={status}
      data-variant={variant}
      className={`relative inline-flex shrink-0 select-none items-center justify-center ${className}`}
      style={{
        width: safeSize,
        height: safeSize,
        borderRadius: radius,
        boxShadow: palette.shadow,
      }}
    >
      <svg
        width={safeSize}
        height={safeSize}
        viewBox="0 0 256 256"
        fill="none"
        aria-hidden="true"
      >
        {palette.bg !== null && (
          <rect width="256" height="256" rx="48" fill={palette.bg} />
        )}
        <g fill={palette.fg} transform="translate(35.425 59) scale(1.15)">
          {WAVE_POLYGONS.map((pts, idx) => (
            <polygon key={idx} points={pts} />
          ))}
        </g>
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

export function ToneLockup({
  size = 44,
  variant = 'dark',
  className = '',
}: ToneLockupProps) {
  const safeHeight = Math.max(24, Math.round(size))
  const safeWidth = Math.round((safeHeight * 540) / 160)
  const isLight = variant === 'light'
  const bgFill = isLight ? '#FFFFFF' : '#141518'
  const waveFill = isLight ? '#111214' : '#C4F82A'
  const textFill = isLight ? '#111214' : '#F8FAFC'

  return (
    <svg
      role="img"
      aria-label="Tone"
      data-tone-lockup="true"
      data-variant={variant}
      width={safeWidth}
      height={safeHeight}
      viewBox="0 0 540 160"
      fill="none"
      className={`inline-block shrink-0 select-none ${className}`}
    >
      <rect width="540" height="160" rx="28" fill={bgFill} />
      <g fill={waveFill} transform="translate(58.36 30.8) scale(0.82)">
        {WAVE_POLYGONS.map((pts, idx) => (
          <polygon key={idx} points={pts} />
        ))}
      </g>
      <g transform="translate(207.86 39.52) scale(1.16)">
        <path fill={textFill} d="M35.5,6 L49.5,2 L44.2,23.5 L31.2,23.5 Z" />
        <path
          fill={textFill}
          d="M29,31.5 L42.2,31.5 L36.6,54.2 C35.9,56.9 37.3,58.2 40.3,58.2 L47.2,58.2 L41.8,67.2 L29.2,67.2 C21.8,67.2 18.6,62.3 20.6,54.2 Z"
        />
        <polygon fill="#C4F82A" points="16.5,24 58.2,24 52.8,32.5 11.1,32.5" />
        <path
          fill={textFill}
          fillRule="evenodd"
          d="M77.5,24 L106.5,24 C115.6,24 120.5,30 118.2,39.5 L114.2,55.5 C112.1,63.9 105.6,67.8 96.4,67.8 L67.8,67.8 C58.6,67.8 53.9,61.9 56.1,52.8 L60.1,36.8 C62.3,28.1 68.4,24 77.5,24 Z M80.8,33.5 C76.9,33.5 74.6,35.6 73.6,39.6 L70.6,51.8 C69.7,55.6 71.1,58.2 75,58.2 L93.2,58.2 C97.2,58.2 99.6,55.9 100.6,51.8 L103.6,39.6 C104.5,35.8 103.1,33.5 99.1,33.5 Z"
        />
        <path
          fill={textFill}
          d="M132.4,24 L146.2,24 L144.4,31.2 L152.2,24 L167.2,24 C176.2,24 180.8,29.8 178.4,39.2 L171.4,67.2 L157.4,67.2 L163.8,41.6 C164.8,37.4 163.2,34.4 159.1,34.4 L149.4,34.4 C145.6,34.4 143.1,36.6 142.1,40.8 L135.5,67.2 L121.6,67.2 Z"
        />
        <path
          fill={textFill}
          fillRule="evenodd"
          d="M204.2,24 L224.2,24 C232.6,24 236.5,29.8 234.4,38.4 L231.5,49.8 L195.8,49.8 L195.1,52.8 C194.2,56.5 196.1,58.8 200.2,58.8 L227.6,58.8 L220.4,67.2 L195.4,67.2 C185.6,67.2 180.8,61.2 183.1,51.8 L186.6,37.6 C188.9,28.5 195,24 204.2,24 Z M197.8,41.8 L219.6,41.8 L220.4,38.8 C221.2,35.4 219.6,33.2 215.9,33.2 L205.5,33.2 C201.8,33.2 199.4,35.2 198.6,38.6 Z"
        />
      </g>
    </svg>
  )
}
