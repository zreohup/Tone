import type { CSSProperties } from 'react'

export const DOZE_MS = 150_000
export const MARGIN = 12

export function motionSettings() {
  return { tier: 'quiet' as const, effects: 'reduced' as const }
}

export function flatTransform(): string {
  return 'translate(0%,0%) rotate(0deg) scale(1,1)'
}

export function random(seed: number): () => number {
  let a = seed >>> 0
  return () => {
    a = (a + 0x6d2b79f5) | 0
    let t = Math.imul(a ^ (a >>> 15), 1 | a)
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296
  }
}

export const lodOf = (size: number) => (size >= 48 ? 'hero' : size >= 28 ? 'row' : 'chip')

export class Avatar {
  size: number
  state: string
  constructor(opts: { size?: number; state?: string } = {}) {
    this.size = opts.size ?? 36
    this.state = opts.state ?? 'idle'
  }
  get atRest() {
    return true
  }
  setState(next: string) {
    this.state = next
  }
  setOptions(opts: { size?: number }) {
    if (opts.size !== undefined) this.size = opts.size
  }
  tick() {}
}

export class LiveMark {
  host: HTMLElement | null
  engine: Avatar
  constructor(host: HTMLElement | null, opts: { size?: number; state?: string } = {}) {
    this.host = host
    this.engine = new Avatar(opts)
  }
  setState(state: string) {
    this.engine.setState(state)
  }
  setFollow() {}
  resize() {}
  destroy() {}
}

export function StaticAvatar({
  name,
  active = false,
  size = 36,
  accent = '#38bdf8',
  style,
}: {
  name: string
  active?: boolean
  size?: number
  accent?: string
  style?: CSSProperties
}) {
  const initial = (name.trim().charAt(0) || 'V').toUpperCase()
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 40 40"
      role="img"
      aria-label={name}
      style={style}
      className="shrink-0"
    >
      <circle cx="20" cy="20" r="18" fill="#0f172a" stroke={accent} strokeWidth={active ? 2 : 1.2} strokeOpacity={active ? 0.95 : 0.45} />
      <circle cx="20" cy="20" r="13" fill="none" stroke={accent} strokeWidth="1" strokeDasharray={active ? '4 2' : undefined} strokeOpacity="0.4" />
      <text x="20" y="24" textAnchor="middle" fill="#e2e8f0" fontSize="13" fontWeight="600">
        {initial}
      </text>
    </svg>
  )
}
