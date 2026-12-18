import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from 'react'

const LITE_KEY = 'tone:lite_mode'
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
