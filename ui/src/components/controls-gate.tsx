import { useState } from 'react'
import { useGlassEnv } from './controls-env'
import { Checkbox } from './liquid-glass/controls/Checkbox'
import { RangeSlider } from './liquid-glass/controls/RangeSlider'
import { Switch } from './liquid-glass/controls/Switch'

export {
  GlassEnvProvider,
  probeWebGL2Hardware,
  useGlassEnv,
  type WebGLProbeResult,
} from './controls-env'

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
