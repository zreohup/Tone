import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { useState } from 'react'
import { afterEach, describe, expect, it } from 'vitest'
import {
  CheckboxField,
  GlassEnvProvider,
  probeWebGL2Hardware,
  SliderField,
  SwitchField,
  useGlassEnv,
} from '../components/controls-gate'
import { RING_BUFFER_BYTES, StereoRingPlayer } from '../lib/audio-player'

afterEach(() => {
  cleanup()
  localStorage.clear()
})

function StatefulFormProbe() {
  const { fallbackActive, liteMode, setLiteMode } = useGlassEnv()
  const [text, setText] = useState('')
  const [checked, setChecked] = useState(false)
  const [sliderVal, setSliderVal] = useState(60)

  return (
    <div>
      <span data-testid="fallback-flag">{String(fallbackActive)}</span>
      <input
        aria-label="在途表单输入"
        value={text}
        onChange={(e) => setText(e.target.value)}
      />
      <SwitchField
        label="轻量视图"
        checked={liteMode}
        onCheckedChange={setLiteMode}
      />
      <CheckboxField
        label="授权确认"
        checked={checked}
        onCheckedChange={setChecked}
      />
      <SliderField
        label="耳麦增益"
        value={sliderVal}
        onValueChange={setSliderVal}
      />
    </div>
  )
}

describe('#112 controls-gate VDI fallback & audio buffer zeroing', () => {
  it('detects SwiftShader / Basic Render Driver / llvmpipe software renderers', () => {
    const origGetContext = HTMLCanvasElement.prototype.getContext
    for (const swName of [
      'ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (Subzero) (0x0000C0DE)))',
      'Microsoft Basic Render Driver',
      'llvmpipe (LLVM 15.0.7, 256 bits)',
    ]) {
      HTMLCanvasElement.prototype.getContext = function (type: string) {
        if (type === 'webgl2') {
          return {
            RENDERER: 0x1f01,
            getExtension: (name: string) =>
              name === 'WEBGL_debug_renderer_info'
                ? { UNMASKED_RENDERER_WEBGL: 0x9246 }
                : name === 'WEBGL_lose_context'
                  ? { loseContext: () => {} }
                  : null,
            getParameter: () => swName,
          } as unknown as WebGL2RenderingContext
        }
        return null
      } as typeof origGetContext

      const res = probeWebGL2Hardware()
      expect(res.webglReady).toBe(false)
      expect(res.reason).toBe('software_renderer')
    }
    HTMLCanvasElement.prototype.getContext = origGetContext
  })

  it('switches to high-contrast native controls in <50ms without losing form state', () => {
    render(
      <GlassEnvProvider initialLite={false}>
        <StatefulFormProbe />
      </GlassEnvProvider>,
    )

    const input = screen.getByLabelText('在途表单输入') as HTMLInputElement
    fireEvent.change(input, { target: { value: '客户已口头确认周五上午' } })

    const switchBtn = screen.getByRole('switch', { name: '轻量视图' })
    const t0 = performance.now()
    fireEvent.click(switchBtn)
    const elapsed = performance.now() - t0

    expect(elapsed).toBeLessThan(50)
    expect(screen.getByTestId('fallback-flag').textContent).toBe('true')
    expect((screen.getByLabelText('在途表单输入') as HTMLInputElement).value).toBe('客户已口头确认周五上午')
    expect(screen.getByRole('checkbox', { name: '授权确认' })).toBeTruthy()
    expect(screen.getByRole('slider', { name: '耳麦增益' })).toBeTruthy()
  })

  it('reacts to webglcontextlost in <50ms without unmounting', () => {
    const origGetContext = HTMLCanvasElement.prototype.getContext
    HTMLCanvasElement.prototype.getContext = function (type: string) {
      if (type === 'webgl2') {
        return {
          RENDERER: 0x1f01,
          getExtension: () => null,
          getParameter: () => 'Apple M3 GPU',
        } as unknown as WebGL2RenderingContext
      }
      return null
    } as typeof origGetContext

    render(
      <GlassEnvProvider initialLite={false}>
        <StatefulFormProbe />
      </GlassEnvProvider>,
    )

    const input = screen.getByLabelText('在途表单输入') as HTMLInputElement
    fireEvent.change(input, { target: { value: '通话保持草稿' } })

    const t0 = performance.now()
    fireEvent(window, new Event('webglcontextlost'))
    const elapsed = performance.now() - t0

    expect(elapsed).toBeLessThan(50)
    expect(screen.getByTestId('fallback-flag').textContent).toBe('true')
    expect((screen.getByLabelText('在途表单输入') as HTMLInputElement).value).toBe('通话保持草稿')
    HTMLCanvasElement.prototype.getContext = origGetContext
  })

  it('zeroes 384KB WebAudio ring buffer immediately on lock/logout', () => {
    const player = new StereoRingPlayer()
    const buf = player.getRingBuffer()
    expect(buf.byteLength).toBe(RING_BUFFER_BYTES)
    buf.fill(0x5a)
    player.zeroMemory()
    expect(buf.every((b) => b === 0)).toBe(true)
  })
})
