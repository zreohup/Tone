import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from 'react'
import { Checkbox } from './liquid-glass/controls/Checkbox'
import { RangeSlider } from './liquid-glass/controls/RangeSlider'
import { Switch } from './liquid-glass/controls/Switch'

const LITE_KEY = 'vox:lite_mode'
const SW_RENDERER_RE = /swiftshader|basic render driver|llvmpipe|software rasterizer/i

export interface WebGLProbeResult {
  webglReady: boolean
  reason: 'ok' | 'no_webgl2' | 'software_renderer' | 'context_lost' | 'low_fps'
  renderer: string
}

export function probeWebGL2Hardware(): WebGLProbeResult {
  if (typeof document === 'undefined') {
    return { webglReady: false, reason: 'no_webgl2', renderer: 'ssr' }
  }
  try {
    const canvas = document.createElement('canvas')
    const gl = canvas.getContext('webgl2', {
      powerPreference: 'low-power',
      failIfMajorPerformanceCaveat: false,
    })
    if (!gl) {
      return { webglReady: false, reason: 'no_webgl2', renderer: 'none' }
    }
    const ext = gl.getExtension('WEBGL_debug_renderer_info')
    const rawRenderer = ext
      ? String(gl.getParameter(ext.UNMASKED_RENDERER_WEBGL) ?? '')
      : String(gl.getParameter(gl.RENDERER) ?? '')
    const loseExt = gl.getExtension('WEBGL_lose_context')
    loseExt?.loseContext()
    if (SW_RENDERER_RE.test(rawRenderer)) {
      return {
        webglReady: false,
        reason: 'software_renderer',
        renderer: rawRenderer || 'software',
      }
    }
    return {
      webglReady: true,
      reason: 'ok',
      renderer: rawRenderer || 'hardware',
    }
  } catch {
    return { webglReady: false, reason: 'no_webgl2', renderer: 'error' }
  }
}

interface GlassEnvValue {
  webglReady: boolean
  liteMode: boolean
  fallbackActive: boolean
  probeReason: WebGLProbeResult['reason']
  renderer: string
  fps: number
  setLiteMode: (next: boolean) => void
  reportContextLost: () => void
}

const GlassEnvContext = createContext<GlassEnvValue>({
  webglReady: true,
  liteMode: false,
  fallbackActive: false,
  probeReason: 'ok',
  renderer: 'hardware',
  fps: 60,
  setLiteMode: () => {},
  reportContextLost: () => {},
})

export function useGlassEnv(): GlassEnvValue {
  return useContext(GlassEnvContext)
}

export function GlassEnvProvider({
  children,
  initialLite,
  onFallbackToast,
}: {
  children: ReactNode
  initialLite?: boolean
  onFallbackToast?: (reason: string) => void
}) {
  const [probe, setProbe] = useState<WebGLProbeResult>(() => probeWebGL2Hardware())
  const [liteMode, setLiteState] = useState<boolean>(() => {
    if (initialLite !== undefined) return initialLite
    try {
      return localStorage.getItem(LITE_KEY) === '1'
    } catch {
      return false
    }
  })
  const [fps, setFps] = useState<number>(60)

  const setLiteMode = useCallback((next: boolean) => {
    setLiteState(next)
    try {
      localStorage.setItem(LITE_KEY, next ? '1' : '0')
    } catch {
      // ignore storage quota errors
    }
  }, [])

  const reportContextLost = useCallback(() => {
    setProbe((prev) => {
      if (!prev.webglReady && prev.reason === 'context_lost') return prev
      onFallbackToast?.('检测到图形上下文丢失，已切换至轻量高对比视图以保障通话不中断')
      return { ...prev, webglReady: false, reason: 'context_lost' }
    })
  }, [onFallbackToast])

  useEffect(() => {
    const onLost = (ev: Event) => {
      ev.preventDefault()
      reportContextLost()
    }
    window.addEventListener('webglcontextlost', onLost, true)
    return () => window.removeEventListener('webglcontextlost', onLost, true)
  }, [reportContextLost])

  useEffect(() => {
    if (!probe.webglReady || liteMode || typeof requestAnimationFrame === 'undefined') return
    let frames = 0
    let lowStreak = 0
    let start = performance.now()
    let rafId = 0

    const tick = (now: number) => {
      if (document.visibilityState === 'visible') {
        frames += 1
        const elapsed = now - start
        if (elapsed >= 1000) {
          const currentFps = Math.round((frames * 1000) / elapsed)
          setFps(currentFps)
          if (currentFps < 24) {
            lowStreak += 1
          } else {
            lowStreak = 0
          }
          if (lowStreak >= 3) {
            setProbe((prev) => ({ ...prev, webglReady: false, reason: 'low_fps' }))
            onFallbackToast?.('检测到图形帧率低于 24 FPS，已自动切入轻量保护视图')
            return
          }
          frames = 0
          start = now
        }
      } else {
        frames = 0
        start = now
      }
      rafId = requestAnimationFrame(tick)
    }

    rafId = requestAnimationFrame(tick)
    return () => cancelAnimationFrame(rafId)
  }, [probe.webglReady, liteMode, onFallbackToast])

  const fallbackActive = !probe.webglReady || liteMode

  const value = useMemo<GlassEnvValue>(
    () => ({
      webglReady: probe.webglReady,
      liteMode,
      fallbackActive,
      probeReason: probe.reason,
      renderer: probe.renderer,
      fps,
      setLiteMode,
      reportContextLost,
    }),
    [probe, liteMode, fallbackActive, fps, setLiteMode, reportContextLost],
  )

  return <GlassEnvContext.Provider value={value}>{children}</GlassEnvContext.Provider>
}

export interface SwitchFieldProps {
  label: string
  checked?: boolean
  defaultChecked?: boolean
  onCheckedChange?: (checked: boolean) => void
  disabled?: boolean
  className?: string
}

export function SwitchField({
  label,
  checked,
  defaultChecked = false,
  onCheckedChange,
  disabled = false,
  className = '',
}: SwitchFieldProps) {
  const { fallbackActive } = useGlassEnv()
  const [inner, setInner] = useState(defaultChecked)
  const isOn = checked !== undefined ? checked : inner

  const toggle = (next: boolean) => {
    if (disabled) return
    if (checked === undefined) setInner(next)
    onCheckedChange?.(next)
  }

  if (fallbackActive) {
    return (
      <div className={`inline-flex items-center gap-2.5 ${className}`}>
        <button
          type="button"
          role="switch"
          aria-checked={isOn}
          aria-label={label}
          disabled={disabled}
          onClick={() => toggle(!isOn)}
          className={`relative inline-flex h-6 w-11 shrink-0 cursor-pointer items-center rounded-full border transition-colors focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-sky-400 disabled:cursor-not-allowed disabled:opacity-40 ${
            isOn
              ? 'border-sky-400/60 bg-sky-500'
              : 'border-white/20 bg-slate-800'
          }`}
        >
          <span
            aria-hidden="true"
            className={`inline-block size-4 rounded-full bg-white shadow transition-transform ${
              isOn ? 'translate-x-6' : 'translate-x-1'
            }`}
          />
        </button>
        <span className="text-xs font-medium text-slate-200 select-none">{label}</span>
      </div>
    )
  }

  return (
    <div className={className}>
      <Switch
        label={label}
        theme="dark"
        size="sm"
        checked={isOn}
        onChange={toggle}
        disabled={disabled}
      />
    </div>
  )
}

export interface CheckboxFieldProps {
  label: string
  checked?: boolean
  defaultChecked?: boolean
  onCheckedChange?: (checked: boolean) => void
  disabled?: boolean
  className?: string
}

export function CheckboxField({
  label,
  checked,
  defaultChecked = false,
  onCheckedChange,
  disabled = false,
  className = '',
}: CheckboxFieldProps) {
  const { fallbackActive } = useGlassEnv()
  const [inner, setInner] = useState(defaultChecked)
  const isOn = checked !== undefined ? checked : inner

  const toggle = (next: boolean) => {
    if (disabled) return
    if (checked === undefined) setInner(next)
    onCheckedChange?.(next)
  }

  if (fallbackActive) {
    return (
      <label className={`inline-flex cursor-pointer items-center gap-2 select-none ${disabled ? 'cursor-not-allowed opacity-40' : ''} ${className}`}>
        <input
          type="checkbox"
          checked={isOn}
          aria-label={label}
          disabled={disabled}
          onChange={(e) => toggle(e.target.checked)}
          className="size-4 accent-sky-500 rounded border border-white/25 bg-slate-900"
        />
        <span className="text-xs font-medium text-slate-200">{label}</span>
      </label>
    )
  }

  return (
    <div className={className}>
      <Checkbox
        label={label}
        theme="dark"
        size="sm"
        checked={isOn}
        onChange={toggle}
        disabled={disabled}
      />
    </div>
  )
}

export interface SliderFieldProps {
  label: string
  value?: number
  defaultValue?: number
  min?: number
  max?: number
  step?: number
  onValueChange?: (value: number) => void
  disabled?: boolean
  className?: string
}

export function SliderField({
  label,
  value,
  defaultValue = 50,
  min = 0,
  max = 100,
  step = 1,
  onValueChange,
  disabled = false,
  className = '',
}: SliderFieldProps) {
  const { fallbackActive } = useGlassEnv()
  const [inner, setInner] = useState(defaultValue)
  const current = value !== undefined ? value : inner

  const update = (next: number) => {
    if (disabled) return
    if (value === undefined) setInner(next)
    onValueChange?.(next)
  }

  if (fallbackActive) {
    return (
      <div className={`flex flex-col gap-1 ${className}`}>
        <div className="flex items-center justify-between text-xs text-slate-200">
          <span>{label}</span>
          <span className="tabular-nums font-mono text-sky-300">{current}</span>
        </div>
        <input
          type="range"
          aria-label={label}
          min={min}
          max={max}
          step={step}
          value={current}
          disabled={disabled}
          onChange={(e) => update(Number(e.target.value))}
          className="h-2 w-full cursor-pointer accent-sky-500 rounded-lg bg-slate-800"
        />
      </div>
    )
  }

  return (
    <div className={`${disabled ? 'pointer-events-none opacity-45 ' : ''}${className}`}>
      <RangeSlider
        label={label}
        theme="dark"
        size="sm"
        value={current}
        min={min}
        max={max}
        step={step}
        onChange={update}
      />
    </div>
  )
}
