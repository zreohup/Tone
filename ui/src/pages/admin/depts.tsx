import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useCallback, useEffect, useRef, useState } from 'react'
import { SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { isVoiceEnabled, VoicePicker, type VoiceItemExt } from '../../components/voice_picker'
import { formatUserError } from '../../err/biz-err'
import { apiFetch } from '../../lib/bridge'
import { deleteDept, listDepts, upsertDept } from '../../lib/depts-api'
import { useAppStore } from '../../lib/store'
import type { AmbientKind, DeptItem, DialectMode, IMPolicy } from '../../lib/types'

const DIALECT_OPTIONS: Array<{ value: DialectMode; label: string }> = [
  { value: 'mandarin_clear', label: '亲切清晰普通话' },
  { value: 'match_dialect', label: '匹配方言音色回复' },
  { value: 'escalate_heavy', label: '听不清自动登记转人工' },
]

const AMBIENT_OPTIONS: Array<{ value: AmbientKind; label: string }> = [
  { value: 'none', label: '无背景音' },
  { value: 'hall_soft', label: '服务大厅柔和背景' },
  { value: 'office_desk', label: '工位座机自然底噪' },
  { value: 'room_warm', label: '安静房间温暖空气声' },
]

const IM_POLICY_OPTIONS: Array<{ value: IMPolicy; label: string }> = [
  { value: 'off', label: '关闭' },
  { value: 'urgent_only', label: '仅紧急告警' },
  { value: 'actionable', label: '需人工介入事项' },
  { value: 'all', label: '全部通话摘要' },
]

function dialectLabel(mode: DialectMode): string {
  return DIALECT_OPTIONS.find((o) => o.value === mode)?.label ?? '亲切清晰普通话'
}

function ambientLabel(kind: AmbientKind): string {
  return AMBIENT_OPTIONS.find((o) => o.value === kind)?.label ?? '工位座机自然底噪'
}

function imPolicyLabel(policy: IMPolicy): string {
  return IM_POLICY_OPTIONS.find((o) => o.value === policy)?.label ?? '需人工介入事项'
}

function parseHotwords(raw: string): string[] {
  return raw
    .split(/[,，\n]+/)
    .map((s) => s.trim())
    .filter(Boolean)
}

function clampInt(raw: string, fallback: number, min: number, max: number): number {
  const n = Number(raw.trim())
  if (!Number.isFinite(n)) return fallback
  return Math.min(max, Math.max(min, Math.round(n)))
}

export function DeptsPage() {
  const { notify } = useAppStore()
  const [depts, setDepts] = useState<DeptItem[]>([])
  const [voices, setVoices] = useState<VoiceItemExt[]>([])
  const [loading, setLoading] = useState(false)
  const [loadError, setLoadError] = useState('')
  const [deletingId, setDeletingId] = useState('')

  const [editingId, setEditingId] = useState('')
  const [code, setCode] = useState('')
  const [name, setName] = useState('')
  const [seatName, setSeatName] = useState('值班专员')
  const [seatRole, setSeatRole] = useState('接待专员')
  const [persona, setPersona] = useState('')
  const [greeting, setGreeting] = useState('')
  const [voiceId, setVoiceId] = useState('')
  const [dialectMode, setDialectMode] = useState<DialectMode>('mandarin_clear')
  const [hotwordsText, setHotwordsText] = useState('')
  const [ambientKind, setAmbientKind] = useState<AmbientKind>('office_desk')
  const [ambientDb, setAmbientDb] = useState('-40')
  const [kbId, setKbId] = useState('')
  const [maxInbound, setMaxInbound] = useState('0')
  const [maxOutbound, setMaxOutbound] = useState('8')
  const [priority, setPriority] = useState('10')
  const [groupId, setGroupId] = useState('')
  const [imPolicy, setImPolicy] = useState<IMPolicy>('actionable')
  const [enabled, setEnabled] = useState(true)

  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const applyDeptToForm = useCallback((d: DeptItem) => {
    setEditingId(d.id)
    setCode(d.code)
    setName(d.name)
    setSeatName(d.seat_name || '值班专员')
    setSeatRole(d.seat_role || '接待专员')
    setPersona(d.persona || '')
    setGreeting(d.greeting || '')
    setVoiceId(d.voice_id || '')
    setDialectMode(d.dialect_mode || 'mandarin_clear')
    setHotwordsText(Array.isArray(d.hotwords) ? d.hotwords.join('，') : '')
    setAmbientKind(d.ambient_kind || 'office_desk')
    setAmbientDb(String(typeof d.ambient_db === 'number' ? d.ambient_db : -40))
    setKbId(d.kb_id || '')
    setMaxInbound(String(typeof d.max_inbound === 'number' ? d.max_inbound : 0))
    setMaxOutbound(String(typeof d.max_outbound === 'number' ? d.max_outbound : 8))
    setPriority(String(typeof d.priority === 'number' ? d.priority : 10))
    setGroupId(d.group_id || '')
    setImPolicy(d.im_policy || 'actionable')
    setEnabled(d.enabled !== false)
  }, [])

  const resetForm = useCallback(() => {
    setEditingId('')
    setCode('')
    setName('')
    setSeatName('值班专员')
    setSeatRole('接待专员')
    setPersona('')
    setGreeting('')
    setVoiceId('')
    setDialectMode('mandarin_clear')
    setHotwordsText('')
    setAmbientKind('office_desk')
    setAmbientDb('-40')
    setKbId('')
    setMaxInbound('0')
    setMaxOutbound('8')
    setPriority('10')
    setGroupId('')
    setImPolicy('actionable')
    setEnabled(true)
  }, [])

  const loadAll = useCallback(async () => {
    if (!mountedRef.current) return
    setLoading(true)
    setLoadError('')
    try {
      const [deptRes, voiceRes] = await Promise.allSettled([
        listDepts(),
        apiFetch<{ items?: VoiceItemExt[]; voices?: VoiceItemExt[] }>('GET', '/api/v1/voices', undefined, true),
      ])
      if (!mountedRef.current) return

      if (deptRes.status === 'fulfilled') {
        setDepts(deptRes.value)
      } else {
        setLoadError(formatUserError(deptRes.reason, '部门列表加载失败，请稍后重试'))
      }

      if (voiceRes.status === 'fulfilled') {
        const list = (voiceRes.value.voices ?? voiceRes.value.items ?? []).filter(isVoiceEnabled)
        setVoices(list)
      }
    } catch (err) {
      if (mountedRef.current) {
        setLoadError(formatUserError(err, '部门与岗位配置加载失败，请稍后重试'))
      }
    } finally {
      if (mountedRef.current) setLoading(false)
    }
  }, [])

  useEffect(() => {
    void loadAll()
  }, [loadAll])

  const handleSave = async () => {
    const cleanCode = code.trim()
    const cleanName = name.trim()
    if (!cleanCode) {
      notify('请填写部门编码', '请输入唯一的部门编码标识，用于路由与队列绑定', 'error')
      return
    }
    if (!cleanName) {
      notify('请填写部门名称', '请输入清晰的部门中文名称', 'error')
      return
    }
    try {
      const saved = await upsertDept({
        id: editingId || undefined,
        code: cleanCode,
        name: cleanName,
        seat_name: seatName.trim() || '值班专员',
        seat_role: seatRole.trim() || '接待专员',
        persona: persona.trim(),
        greeting: greeting.trim(),
        voice_id: voiceId,
        dialect_mode: dialectMode,
        hotwords: parseHotwords(hotwordsText),
        ambient_kind: ambientKind,
        ambient_db: clampInt(ambientDb, -40, -56, -24),
        kb_id: kbId.trim(),
        max_inbound: clampInt(maxInbound, 0, 0, 500),
        max_outbound: clampInt(maxOutbound, 8, 0, 500),
        priority: clampInt(priority, 10, 1, 100),
        group_id: groupId.trim(),
        im_policy: imPolicy,
        enabled,
      })
      notify(
        editingId ? '部门配置已更新' : '部门岗位已创建',
        `${saved.name || cleanName} 的角色设定与队列配额已生效`,
        'success',
      )
      await loadAll()
      if (saved?.id) {
        applyDeptToForm(saved)
      }
    } catch (err) {
      notify('部门配置保存失败', formatUserError(err, '无法保存部门与岗位设定，请核对输入项后重试'), 'error')
    }
  }

  const handleDelete = async (d: DeptItem) => {
    setDeletingId(d.id)
    try {
      await deleteDept(d.id)
      notify('部门已删除', `已移除「${d.name}」`, 'success')
      if (editingId === d.id) {
        resetForm()
      }
      await loadAll()
    } catch (err) {
      notify('无法删除部门', formatUserError(err, '该部门可能仍被业务路由占用，请先解除路由绑定'), 'error')
    } finally {
      if (mountedRef.current) setDeletingId('')
    }
  }

  return (
    <div data-testid="page-admin-depts" className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-base font-semibold text-white">部门与岗位</h1>
          <p className="text-xs text-slate-400">
            按组织真实建制配置当班专员角色、方言应答方式、环境背景底噪、并发配额与外部即时消息升级策略
          </p>
        </div>
        <button
          type="button"
          onClick={resetForm}
          className="rounded-full border border-sky-400/40 bg-sky-500/15 px-3.5 py-1.5 text-xs font-medium text-sky-200 hover:bg-sky-500/25"
        >
          新建部门岗位
        </button>
      </div>

      <div className="grid grid-cols-12 gap-4">
        <aside className="col-span-4 space-y-2.5 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
          <div className="flex items-center justify-between">
            <span className="font-semibold text-white">已建制部门（{depts.length}）</span>
            <button
              type="button"
              onClick={() => void loadAll()}
              className="text-[11px] text-sky-300 hover:underline"
            >
              刷新
            </button>
          </div>

          {loading && depts.length === 0 && (
            <div className="rounded-xl border border-white/10 bg-white/[0.02] p-3 text-slate-400">
              正在加载部门建制列表...
            </div>
          )}

          {loadError && (
            <div className="rounded-xl border border-rose-500/30 bg-rose-500/10 p-3 text-rose-200">
              {loadError}
            </div>
          )}

          {!loading && !loadError && depts.length === 0 && (
            <div className="rounded-xl border border-white/10 bg-white/[0.02] p-3 text-slate-400">
              暂无部门记录，请在右侧表单新建第一个岗位部门
            </div>
          )}

          {depts.map((d) => {
            const isSelected = editingId === d.id
            return (
              <div
                key={d.id}
                className={`rounded-xl border p-3 transition ${
                  isSelected
                    ? 'border-emerald-400/60 bg-emerald-500/15'
                    : 'border-white/10 bg-white/[0.03] hover:bg-white/[0.06]'
                }`}
              >
                <button
                  type="button"
                  onClick={() => applyDeptToForm(d)}
                  className="w-full text-left"
                >
                  <div className="flex items-center justify-between gap-2">
                    <span className="truncate font-medium text-white">{d.name}</span>
                    <span className={d.enabled !== false ? 'text-[10px] text-emerald-300' : 'text-[10px] text-slate-400'}>
                      {d.enabled !== false ? '已启用' : '已停用'}
                    </span>
                  </div>
                  <div className="mt-1 text-[11px] text-slate-300">
                    {d.seat_name || '值班专员'} · {d.seat_role || '接待专员'} · 编码 {d.code}
                  </div>
                  <div className="mt-1 flex flex-wrap gap-1.5 text-[10px] text-slate-400">
                    <span className="rounded-full border border-white/10 bg-slate-950/60 px-2 py-0.5">
                      {dialectLabel(d.dialect_mode)}
                    </span>
                    <span className="rounded-full border border-white/10 bg-slate-950/60 px-2 py-0.5">
                      {ambientLabel(d.ambient_kind)}
                    </span>
                    <span className="rounded-full border border-white/10 bg-slate-950/60 px-2 py-0.5">
                      {imPolicyLabel(d.im_policy)}
                    </span>
                  </div>
                  <div className="mt-1 text-[10px] text-slate-400">
                    呼入上限 {d.max_inbound === 0 ? '随中继' : `${d.max_inbound} 路`} · 外呼上限 {d.max_outbound} 路 · 优先级 {d.priority}
                  </div>
                </button>
                {d.code !== 'default' && (
                  <div className="mt-2 flex justify-end border-t border-white/10 pt-2">
                    <button
                      type="button"
                      disabled={deletingId === d.id}
                      onClick={() => void handleDelete(d)}
                      className="rounded-lg border border-rose-400/35 bg-rose-500/10 px-2.5 py-0.5 text-[11px] text-rose-200 hover:bg-rose-500/20 disabled:opacity-50"
                    >
                      {deletingId === d.id ? '删除中...' : '删除部门'}
                    </button>
                  </div>
                )}
              </div>
            )
          })}
        </aside>

        <section className="col-span-8 flex flex-col justify-between gap-4 rounded-2xl border border-white/10 bg-[#0d1424] p-5">
          <div className="space-y-4">
            {editingId && (
              <div className="flex items-center justify-between rounded-xl border border-emerald-400/35 bg-emerald-500/10 px-3.5 py-2 text-xs text-emerald-100">
                <span>正在编辑部门「{name || code}」，保存后新呼入与新外呼将即时生效</span>
                <button
                  type="button"
                  onClick={resetForm}
                  className="rounded-lg border border-white/15 bg-white/10 px-2.5 py-1 text-[11px] text-white hover:bg-white/20"
                >
                  切换为新建部门
                </button>
              </div>
            )}

            <div className="grid grid-cols-2 gap-4 text-xs">
              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">部门编码</FieldLabel>
                <input
                  aria-label="部门编码"
                  value={code}
                  onChange={(e) => setCode(e.target.value)}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 font-mono text-sm text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">部门名称</FieldLabel>
                <input
                  aria-label="部门名称"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">当班专员姓名</FieldLabel>
                <input
                  aria-label="当班专员姓名"
                  value={seatName}
                  onChange={(e) => setSeatName(e.target.value)}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">岗位角色</FieldLabel>
                <input
                  aria-label="岗位角色"
                  value={seatRole}
                  onChange={(e) => setSeatRole(e.target.value)}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="col-span-2 flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">岗位职责与人设边界</FieldLabel>
                <textarea
                  aria-label="岗位职责与人设边界"
                  rows={3}
                  value={persona}
                  onChange={(e) => setPersona(e.target.value)}
                  className="rounded-xl border border-white/10 bg-white/[0.04] px-3.5 py-2.5 text-xs text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="col-span-2 flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">开场问候语</FieldLabel>
                <input
                  aria-label="开场问候语"
                  value={greeting}
                  onChange={(e) => setGreeting(e.target.value)}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-xs text-white outline-none focus:border-sky-400"
                />
              </Field>

              <VoicePicker
                className="col-span-2"
                label="默认音色"
                emptyLabel="使用机构默认音色"
                value={voiceId}
                onChange={setVoiceId}
                voices={voices}
                onVoicesChanged={setVoices}
                allowQuickAdopt
              />

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">方言应答方式</FieldLabel>
                <select
                  aria-label="方言应答方式"
                  value={dialectMode}
                  onChange={(e) => setDialectMode(e.target.value as DialectMode)}
                  className="h-10 rounded-xl border border-white/10 bg-slate-950 px-3 text-white"
                >
                  {DIALECT_OPTIONS.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">本地俚语热词（以逗号分隔）</FieldLabel>
                <input
                  aria-label="本地俚语热词"
                  value={hotwordsText}
                  onChange={(e) => setHotwordsText(e.target.value)}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-xs text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">环境背景底噪</FieldLabel>
                <select
                  aria-label="环境背景底噪"
                  value={ambientKind}
                  onChange={(e) => setAmbientKind(e.target.value as AmbientKind)}
                  className="h-10 rounded-xl border border-white/10 bg-slate-950 px-3 text-white"
                >
                  {AMBIENT_OPTIONS.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">背景音量（dBFS，范围 -56 至 -24）</FieldLabel>
                <input
                  aria-label="背景音量"
                  type="number"
                  min={-56}
                  max={-24}
                  step={1}
                  value={ambientDb}
                  onChange={(e) => setAmbientDb(e.target.value)}
                  onBlur={() => setAmbientDb(String(clampInt(ambientDb, -40, -56, -24)))}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 font-mono text-sm text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">专属知识库</FieldLabel>
                <input
                  aria-label="专属知识库"
                  value={kbId}
                  onChange={(e) => setKbId(e.target.value)}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 font-mono text-xs text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">绑定协同群</FieldLabel>
                <input
                  aria-label="绑定协同群"
                  value={groupId}
                  onChange={(e) => setGroupId(e.target.value)}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 font-mono text-xs text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">呼入并发上限（0 表示随中继线路）</FieldLabel>
                <input
                  aria-label="呼入并发上限"
                  type="number"
                  min={0}
                  max={500}
                  step={1}
                  value={maxInbound}
                  onChange={(e) => setMaxInbound(e.target.value)}
                  onBlur={() => setMaxInbound(String(clampInt(maxInbound, 0, 0, 500)))}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 font-mono text-sm text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">外呼并发上限</FieldLabel>
                <input
                  aria-label="外呼并发上限"
                  type="number"
                  min={0}
                  max={500}
                  step={1}
                  value={maxOutbound}
                  onChange={(e) => setMaxOutbound(e.target.value)}
                  onBlur={() => setMaxOutbound(String(clampInt(maxOutbound, 8, 0, 500)))}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 font-mono text-sm text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">队列优先级（1 至 100）</FieldLabel>
                <input
                  aria-label="队列优先级"
                  type="number"
                  min={1}
                  max={100}
                  step={1}
                  value={priority}
                  onChange={(e) => setPriority(e.target.value)}
                  onBlur={() => setPriority(String(clampInt(priority, 10, 1, 100)))}
                  className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 font-mono text-sm text-white outline-none focus:border-sky-400"
                />
              </Field>

              <Field className="flex flex-col gap-1.5">
                <FieldLabel className="text-slate-300">外部即时消息推送策略</FieldLabel>
                <select
                  aria-label="外部即时消息推送策略"
                  value={imPolicy}
                  onChange={(e) => setImPolicy(e.target.value as IMPolicy)}
                  className="h-10 rounded-xl border border-white/10 bg-slate-950 px-3 text-white"
                >
                  {IM_POLICY_OPTIONS.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </Field>

              <div className="col-span-2 flex items-center pt-1">
                <SwitchField label="启用该部门建制与队列调度" checked={enabled} onCheckedChange={setEnabled} />
              </div>
            </div>
          </div>

          <div className="flex items-center justify-end gap-2 border-t border-white/10 pt-3">
            <GlassActionButton
              size="md"
              material="tinted"
              className="bg-emerald-600 text-white"
              pendingLabel={editingId ? '保存中' : '创建中'}
              successLabel={editingId ? '已保存' : '已创建'}
              resetAfter={1200}
              onAction={handleSave}
            >
              {editingId ? '保存部门配置' : '创建部门岗位'}
            </GlassActionButton>
          </div>
        </section>
      </div>
    </div>
  )
}

export default DeptsPage
