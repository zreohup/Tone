import { useEffect, useState, type CSSProperties } from 'react'

export type ToneAuraState = 'idle' | 'listening' | 'speaking' | 'attention'

export interface ToneAuraProps {
  state: ToneAuraState
  liteMode?: boolean
  scope?: 'viewport' | 'panel'
  className?: string
}

const AURA_KEYFRAMES = `
@keyframes tone-aura-breathe {
  0%, 100% { opacity: 0.55; }
  50% { opacity: 1; }
}
@keyframes tone-aura-speak {
  0%, 100% { opacity: 0.62; transform: scale(1); }
  50% { opacity: 1; transform: scale(0.999); }
}
@keyframes tone-aura-attention {
  0%, 100% { opacity: 0.42; }
  30% { opacity: 1; }
  55% { opacity: 0.5; }
  80% { opacity: 0.96; }
}
`

const LITE_BORDER_COLOR: Record<Exclude<ToneAuraState, 'idle'>, string> = {
  listening: 'rgba(56, 189, 248, 0.55)',
  speaking: 'rgba(255, 90, 31, 0.62)',
  attention: 'rgba(251, 113, 133, 0.72)',
}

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

export function ToneAura({
  state,
  liteMode = false,
  scope = 'viewport',
  className = '',
}: ToneAuraProps) {
  const prefersReduced = usePrefersReducedMotion()
  const isLite = liteMode || prefersReduced
  const positionClass =
    scope === 'panel'
      ? 'absolute inset-0 z-20 rounded-[inherit]'
      : 'fixed inset-0 z-30'

  if (state === 'idle') {
    return (
      <div
        aria-hidden="true"
        data-tone-aura="idle"
        data-scope={scope}
        data-lite={isLite ? 'true' : 'false'}
        className={`pointer-events-none opacity-0 ${positionClass} ${className}`}
        style={{ pointerEvents: 'none' }}
      />
    )
  }

  let visualStyle: CSSProperties
  if (isLite) {
    visualStyle = {
      pointerEvents: 'none',
      border: `1.5px solid ${LITE_BORDER_COLOR[state]}`,
      animation: 'none',
    }
  } else if (state === 'listening') {
    visualStyle = {
      pointerEvents: 'none',
      boxShadow:
        'inset 0 0 14px 2px rgba(56, 189, 248, 0.22), inset 0 0 0 1px rgba(56, 189, 248, 0.28)',
      animation: 'tone-aura-breathe 3.2s ease-in-out infinite',
      willChange: 'opacity',
    }
  } else if (state === 'speaking') {
    visualStyle = {
      pointerEvents: 'none',
      boxShadow:
        'inset 0 0 14px 2px rgba(255, 90, 31, 0.24), inset 0 0 0 1px rgba(255, 90, 31, 0.34)',
      animation: 'tone-aura-speak 1.8s ease-in-out infinite',
      willChange: 'opacity, transform',
    }
  } else {
    visualStyle = {
      pointerEvents: 'none',
      boxShadow:
        'inset 0 3px 14px -2px rgba(251, 113, 133, 0.42), inset -3px 0 14px -2px rgba(255, 90, 31, 0.38)',
      animation: 'tone-aura-attention 2s ease-in-out infinite',
      willChange: 'opacity',
    }
  }

  return (
    <>
      {!isLite && <style>{AURA_KEYFRAMES}</style>}
      <div
        aria-hidden="true"
        data-tone-aura={state}
        data-scope={scope}
        data-lite={isLite ? 'true' : 'false'}
        className={`pointer-events-none ${positionClass} ${className}`}
        style={visualStyle}
      />
    </>
  )
}
