import { useRef, useState, type ReactNode } from 'react'

export const CONTROLS_CSS = ''

export function splitMiddleEllipsis(raw: string, { minLength = 12 } = {}) {
  const text = String(raw ?? '')
  if (text.length <= minLength) return { head: text, tail: '' }
  const keep = Math.min(10, Math.max(4, Math.floor(text.length * 0.35)))
  return { head: text.slice(0, text.length - keep), tail: text.slice(text.length - keep) }
}

export function MiddleEllipsis({ text, className = '' }: { text: string; className?: string }) {
  return <span className={`truncate ${className}`}>{text}</span>
}

export function useStableBusyWidth(_busy: boolean) {
  const ref = useRef<HTMLButtonElement | null>(null)
  return { ref, capture: () => {}, style: undefined }
}

export function Switch({
  on,
  label,
  disabled = false,
  onChange,
}: {
  on: boolean
  label: string
  disabled?: boolean
  onChange: (next: boolean) => void
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={on}
      aria-label={label}
      disabled={disabled}
      onClick={() => onChange(!on)}
      className={`inline-flex h-6 w-11 items-center rounded-full border transition-colors ${
        on ? 'border-sky-400/60 bg-sky-500' : 'border-white/15 bg-slate-800'
      }`}
    >
      <span
        aria-hidden="true"
        className={`size-4 rounded-full bg-white transition-transform ${
          on ? 'translate-x-6' : 'translate-x-1'
        }`}
      />
    </button>
  )
}

export function SwitchRow({
  label,
  hint,
  on,
  disabled,
  onChange,
}: {
  label: string
  hint?: string | null
  on: boolean
  disabled?: boolean
  onChange: (next: boolean) => void
}) {
  return (
    <div className="flex items-center justify-between gap-3 py-2">
      <div>
        <div className="text-sm text-slate-100">{label}</div>
        {hint && <div className="text-xs text-slate-400">{hint}</div>}
      </div>
      <Switch on={on} label={label} disabled={disabled} onChange={onChange} />
    </div>
  )
}

export function InlineText({
  label,
  value,
  onSave,
}: {
  label: string
  value: string
  onSave?: (next: string) => void
}) {
  const [val, setVal] = useState(value)
  return (
    <input
      aria-label={label}
      value={val}
      onChange={(e) => setVal(e.target.value)}
      onBlur={() => onSave?.(val)}
      className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-sm text-slate-100 outline-none focus:border-sky-400"
    />
  )
}

export function SettingSection({ title, children }: { title?: string | null; children?: ReactNode }) {
  return (
    <section className="space-y-2 rounded-xl border border-white/10 bg-white/[0.03] p-4">
      {title && <h3 className="text-sm font-semibold text-slate-100">{title}</h3>}
      {children}
    </section>
  )
}

export function SettingCard({ title, children }: { title?: string | null; children?: ReactNode }) {
  return <SettingSection title={title}>{children}</SettingSection>
}

export function SettingRow({ label, children }: { label: string; children?: ReactNode }) {
  return (
    <div className="flex items-center justify-between gap-4 py-1.5 text-sm text-slate-200">
      <span>{label}</span>
      <div>{children}</div>
    </div>
  )
}

export function Segmented({
  options,
  value,
  onChange,
}: {
  options: Array<{ value: string; label: string }>
  value: string
  onChange: (v: string) => void
}) {
  return (
    <div className="inline-flex rounded-lg border border-white/10 bg-slate-900 p-0.5">
      {options.map((opt) => (
        <button
          key={opt.value}
          type="button"
          onClick={() => onChange(opt.value)}
          className={`rounded-md px-2.5 py-1 text-xs font-medium ${
            value === opt.value ? 'bg-sky-600 text-white' : 'text-slate-300 hover:text-white'
          }`}
        >
          {opt.label}
        </button>
      ))}
    </div>
  )
}

export function SelectMenu({
  label,
  value,
  options,
  onChange,
}: {
  label: string
  value: string
  options: Array<{ value: string; label: string }>
  onChange: (v: string) => void
}) {
  return (
    <select
      aria-label={label}
      value={value}
      onChange={(e) => onChange(e.target.value)}
      className="h-9 rounded-lg border border-white/10 bg-slate-900 px-3 text-sm text-slate-100"
    >
      {options.map((o) => (
        <option key={o.value} value={o.value}>
          {o.label}
        </option>
      ))}
    </select>
  )
}

export function Choice(props: {
  label: string
  value: string
  options: Array<{ value: string; label: string }>
  pick: (v: string) => void
}) {
  return <Segmented options={props.options} value={props.value} onChange={props.pick} />
}

export function StatusAlert({ error, notice }: { error?: string; notice?: string }) {
  if (!error && !notice) return null
  return (
    <div
      className={`rounded-lg border px-3 py-2 text-xs ${
        error
          ? 'border-rose-500/40 bg-rose-500/10 text-rose-200'
          : 'border-sky-500/40 bg-sky-500/10 text-sky-200'
      }`}
    >
      {error || notice}
    </div>
  )
}

export function EmptyState({ children }: { children?: ReactNode }) {
  return <div className="py-6 text-center text-xs text-slate-400">{children}</div>
}

export function SearchInput({
  value,
  onChange,
  label,
}: {
  value: string
  onChange: (v: string) => void
  label: string
}) {
  return (
    <input
      type="search"
      aria-label={label}
      value={value}
      onChange={(e) => onChange(e.target.value)}
      className="h-9 w-full rounded-lg border border-white/10 bg-white/[0.04] px-3 text-sm text-slate-100 outline-none focus:border-sky-400"
    />
  )
}

export function Button({
  children,
  onClick,
  disabled,
  className = '',
}: {
  children?: ReactNode
  onClick?: () => void
  disabled?: boolean
  className?: string
}) {
  return (
    <button
      type="button"
      disabled={disabled}
      onClick={onClick}
      className={`rounded-lg border border-white/15 bg-white/[0.06] px-3 py-1.5 text-xs font-medium text-slate-100 hover:bg-white/[0.12] disabled:opacity-40 ${className}`}
    >
      {children}
    </button>
  )
}

export function Modal({ open, children }: { open: boolean; children?: ReactNode }) {
  if (!open) return null
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4">
      <div className="w-full max-w-md rounded-2xl border border-white/10 bg-slate-900 p-5">
        {children}
      </div>
    </div>
  )
}

export function Tooltip({ children }: { children?: ReactNode }) {
  return <>{children}</>
}

export function RiskConfirmation({ children }: { children?: ReactNode }) {
  return <div className="rounded-lg border border-amber-500/40 bg-amber-500/10 p-3 text-xs text-amber-200">{children}</div>
}

export function ConnectionIndicator({ connected = true }: { connected?: boolean }) {
  return (
    <span className="inline-flex items-center gap-1.5 text-xs text-slate-300">
      <span className={`size-2 rounded-full ${connected ? 'bg-emerald-400' : 'bg-rose-400'}`} />
      {connected ? '协同通道已连接' : '重连中'}
    </span>
  )
}

export function MarkdownText({ text }: { text: string }) {
  return <div className="whitespace-pre-wrap text-sm leading-relaxed text-slate-200">{text}</div>
}

export function JsonBlock({ value }: { value: unknown }) {
  return (
    <pre className="overflow-x-auto rounded-lg bg-slate-950 p-2.5 text-xs font-mono text-sky-300">
      {JSON.stringify(value, null, 2)}
    </pre>
  )
}

export function FileTypeIcon() {
  return <span aria-hidden="true" className="text-xs font-mono text-slate-400">FILE</span>
}

export function fileExtension(name: string): string {
  const idx = name.lastIndexOf('.')
  return idx >= 0 ? name.slice(idx + 1).toLowerCase() : ''
}

export function fileSizeText(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
}

export function projectUserText(raw: string): string {
  return String(raw ?? '').trim()
}

export async function writeClipboard(text: string): Promise<void> {
  if (typeof navigator !== 'undefined' && navigator.clipboard) {
    await navigator.clipboard.writeText(text)
  }
}

export function FishLogo() {
  return null
}

export const IconAgentPresetOutlineMedium = () => null
export const IconArchiveOutlineMedium = () => null
export const IconPersonalizationOutlineMedium = () => null
export const IconSettingsOutlineMedium = () => null
export const IconUserOutlineMedium = () => null
export const IconDownloadOutlineRegular = () => null
export const IconLoadingOutlineRegular = () => null
