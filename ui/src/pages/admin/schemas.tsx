import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useState } from 'react'
import { CheckboxField, SliderField, SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassDateReel } from '../../components/liquid-glass/glass-date-reel'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { KbDocItem, ScheduleSlot, SchemaFieldSpec } from '../../lib/types'

export function SchemasPage() {
  const { openModal, notify } = useAppStore()
  const [section, setSection] = useState<'schedule' | 'schema' | 'kb'>('schedule')
  const [slots, setSlots] = useState<ScheduleSlot[]>([])
  const [resources, setResources] = useState<Array<{ id: string; name: string }>>([])
  const [resourceFilter, setResourceFilter] = useState('all')
  const [dateVal, setDateVal] = useState('2026-12-16')
  const [lockEdit, setLockEdit] = useState(true)
  const [holidaySync, setHolidaySync] = useState(true)
  const [fields, setFields] = useState<SchemaFieldSpec[]>([])
  const [docs, setDocs] = useState<KbDocItem[]>([])
  const [newKey, setNewKey] = useState('')
  const [newLabel, setNewLabel] = useState('')
  const [newEvidence, setNewEvidence] = useState(true)
  const [kbQuery, setKbQuery] = useState('')
  const [kbThreshold, setKbThreshold] = useState(75)
  const [kbDocTitle, setKbDocTitle] = useState('')
  const [kbDocKind, setKbDocKind] = useState<'markdown' | 'txt' | 'csv' | 'faq'>('markdown')
  const [kbDocText, setKbDocText] = useState('')
  const [kbHits, setKbHits] = useState<Array<{ title?: string; heading?: string; text: string; score: number; source?: string }>>([])
  const [loadError, setLoadError] = useState('')

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      setLoadError('')
      try {
        const [schRes, formRes, resList, docRes] = await Promise.allSettled([
          apiFetch<{ items?: ScheduleSlot[]; schedules?: ScheduleSlot[] }>('GET', '/api/v1/schedules', undefined, true),
          apiFetch<{ items?: Array<{ spec?: SchemaFieldSpec[] }> }>('GET', '/api/v1/schemas', undefined, true),
          apiFetch<{ items?: Array<{ id: string; name: string }> }>('GET', '/api/v1/resources', undefined, true),
          apiFetch<{ items?: KbDocItem[]; docs?: KbDocItem[] }>('GET', '/api/v1/kb/docs', undefined, true),
        ])
        if (cancelled) return
        if (schRes.status === 'fulfilled') {
          setSlots(schRes.value.items ?? schRes.value.schedules ?? [])
        } else {
          setLoadError(schRes.reason instanceof Error ? schRes.reason.message : '排班数据加载失败')
        }
        if (formRes.status === 'fulfilled') {
          const spec = formRes.value.items?.[0]?.spec
          if (Array.isArray(spec)) setFields(spec)
        }
        if (resList.status === 'fulfilled') {
          setResources(resList.value.items ?? [])
        }
        if (docRes.status === 'fulfilled') {
          const rawDocs = (docRes.value.docs ?? docRes.value.items ?? []) as unknown as Array<Record<string, unknown>>
          setDocs(
            rawDocs.map((d) => ({
              id: String(d.id ?? ''),
              title: String(d.title ?? ''),
              status: (d.idx_state === 'failed' ? 'failed' : 'indexed') as KbDocItem['status'],
              chunks: Number(d.chunk_cnt ?? d.chunks ?? 0),
              updatedAt: String(d.updated_at ?? d.updatedAt ?? ''),
            })),
          )
        }
      } catch (err) {
        if (!cancelled) {
          setLoadError(err instanceof Error ? err.message : '加载表单与排班配置失败')
        }
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const visibleSlots = slots.filter((s) => resourceFilter === 'all' || s.resourceId === resourceFilter)

  const toggleSlotStatus = (slot: ScheduleSlot) => {
    if (slot.status === 'OPEN') {
      openModal({
        kind: 'confirm_slide',
        title: `关闭排期 ${slot.resourceName} (${slot.slotLabel})`,
        description: `预计影响 ${slot.affectedCount} 位已预约对象；确认后由主管锁定并通知协同群，3 分钟内支持撤回关闭。`,
        confirmLabel: '向右滑动确认关闭排期',
        danger: true,
        onConfirm: async () => {
          try {
            await apiFetch(
              'POST',
              '/api/v1/schedules',
              {
                id: slot.id,
                resource_id: slot.resourceId,
                slot_date: slot.date,
                slot_window: slot.slotLabel,
                status: 'CLOSED',
                source_rank: 3,
                quota_total: slot.quotaTotal,
                quota_used: slot.quotaUsed,
                reason: 'supervisor_lock',
              },
              true,
            )
            setSlots((prev) =>
              prev.map((s) =>
                s.id === slot.id
                  ? { ...s, status: 'CLOSED', sourceRank: 3, locked: true, closedAt: new Date().toISOString() }
                  : s,
              ),
            )
            notify('排期已锁定关闭', '已写入 outbox 通知协同群', 'success')
          } catch (err) {
            notify('排期关闭失败', err instanceof Error ? err.message : '请求失败', 'error')
            throw err
          }
        },
      })
      return
    }
    void apiFetch(
      'POST',
      '/api/v1/schedules',
      {
        id: slot.id,
        resource_id: slot.resourceId,
        slot_date: slot.date,
        slot_window: slot.slotLabel,
        status: 'OPEN',
        source_rank: 3,
        quota_total: slot.quotaTotal,
        quota_used: slot.quotaUsed,
        reason: 'revert_within_3m',
      },
      true,
    )
      .then(() => {
        setSlots((prev) =>
          prev.map((s) => (s.id === slot.id ? { ...s, status: 'OPEN', sourceRank: 3, locked: false } : s)),
        )
        notify('撤回关闭成功', '已恢复开放并取消未拨 queued 任务', 'success')
      })
      .catch((err) => {
        notify('排期撤回失败', err instanceof Error ? err.message : '可能受优先级锁保护', 'error')
      })
  }

  const publishAction = async () => {
    try {
      if (section === 'schema') {
        const next = newKey.trim() && newLabel.trim()
          ? [...fields, { key: newKey.trim(), label: newLabel.trim(), dataType: 'text' as const, required: true, needEvidence: newEvidence }]
          : fields
        await apiFetch(
          'POST',
          '/api/v1/schemas',
          {
            code: 'default_confirm',
            title: '机构动态采集表单',
            spec: next,
            need_evidence: true,
          },
          true,
        )
        setFields(next)
        setNewKey('')
        setNewLabel('')
        notify('动态采集表单已发布', '版本号已递增，强制右声道证据锁已生效', 'success')
        return
      }
      if (section === 'kb') {
        const res = await apiFetch<{ kb_space_id: number }>('GET', '/api/v1/kb/spaces', undefined, true)
        notify('知识库空间已同步', `租户隔离空间 ID ${res.kb_space_id}`, 'success')
        return
      }
      await apiFetch(
        'POST',
        '/api/v1/trunks',
        {
          id: 'trk_01',
          name: '默认主干线',
          quiet_hours: { holiday_sync: holidaySync, start: '21:30', end: '08:30' },
          enabled: true,
        },
        true,
      )
      notify('排班锁与静默日历已保存', '离线 tzdata 时区规则已同步', 'success')
    } catch (err) {
      notify('保存配置失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
    }
  }

  return (
    <div data-testid="page-p4-4" className="space-y-4">
      <div className="flex items-center justify-between">
        <div className="flex items-center gap-2">
          <h1 className="text-base font-semibold text-white">排班与采集表单</h1>
          <div className="flex gap-1.5 text-xs">
            {(
              [
                ['schedule', '排班与静默窗'],
                ['schema', '采集表单编排'],
                ['kb', '知识库检索测试'],
              ] as const
            ).map(([k, lbl]) => (
              <button
                key={k}
                type="button"
                onClick={() => setSection(k)}
                className={`rounded-full px-3 py-1 ${
                  section === k ? 'bg-sky-600 text-white' : 'bg-white/[0.05] text-slate-300'
                }`}
              >
                {lbl}
              </button>
            ))}
          </div>
        </div>

        <GlassSelect
          label="资源筛选"
          value={resourceFilter}
          onValueChange={(v) => setResourceFilter(v ?? 'all')}
          options={[
            { value: 'all', label: '全部资源' },
            ...resources.map((r) => ({ value: r.id, label: r.name })),
          ]}
          className="w-48"
        />
      </div>

      {section === 'schedule' && (
        <div className="grid grid-cols-12 gap-4">
          <section className="col-span-8 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
            {visibleSlots.length === 0 ? (
              <div className="rounded-xl border border-white/10 bg-white/[0.02] p-6 text-center text-xs text-slate-400">
                {loadError || '当前日期暂无排班时段'}
              </div>
            ) : (
              <div className="grid grid-cols-2 gap-3">
                {visibleSlots.map((s) => (
                  <div
                    key={s.id}
                    className={`rounded-xl border p-3.5 text-xs ${
                      s.status === 'CLOSED'
                        ? 'border-rose-500/40 bg-rose-500/10'
                        : 'border-emerald-500/30 bg-emerald-500/10'
                    }`}
                  >
                    <div className="flex items-center justify-between font-semibold text-white">
                      <span>{s.resourceName} · {s.slotLabel}</span>
                      <span className="rounded bg-white/10 px-2 py-0.5 text-[11px]">
                        {s.sourceRank === 3 ? '主管锁定' : s.sourceRank === 2 ? '同步排班' : '默认排班'}
                      </span>
                    </div>
                    <div className="mt-2 flex items-center justify-between text-slate-300">
                      <span>余号 {s.quotaUsed} / {s.quotaTotal}</span>
                      <button
                        type="button"
                        onClick={() => toggleSlotStatus(s)}
                        className="rounded-lg bg-white/10 px-2.5 py-1 text-white hover:bg-white/20"
                      >
                        {s.status === 'OPEN' ? '紧急关闭排期' : '撤回关闭'}
                      </button>
                    </div>
                  </div>
                ))}
              </div>
            )}
          </section>

          <aside className="col-span-4 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
            <div className="font-semibold text-white">排期日期与静默日历</div>
            <GlassDateReel
              mode="date"
              aria-label="选择排期日期"
              value={dateVal}
              onValueChange={(v) => v && setDateVal(v)}
            />
            <SwitchField label="锁定期禁止同步回刷" checked={lockEdit} onCheckedChange={setLockEdit} />
            <SwitchField label="法定节假日自动静默" checked={holidaySync} onCheckedChange={setHolidaySync} />
          </aside>
        </div>
      )}

      {section === 'schema' && (
        <div className="grid grid-cols-12 gap-4">
          <section className="col-span-7 overflow-hidden rounded-2xl border border-white/10 bg-[#0d1424]">
            <table className="w-full text-left text-xs">
              <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
                <tr className="h-9">
                  <th className="px-3">字段键名</th>
                  <th className="px-3">显示标签</th>
                  <th className="px-3">类型</th>
                  <th className="px-3">右声道证据锁</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-white/5">
                {fields.length === 0 ? (
                  <tr>
                    <td colSpan={4} className="px-3 py-6 text-center text-slate-400">
                      暂无已发布采集字段，可在右侧添加并发布
                    </td>
                  </tr>
                ) : (
                  fields.map((f) => (
                    <tr key={f.key} className="h-9">
                      <td className="px-3 font-mono text-sky-300">{f.key}</td>
                      <td className="px-3 text-white">{f.label}</td>
                      <td className="px-3 text-slate-300">{f.dataType}</td>
                      <td className="px-3 text-emerald-300">{f.needEvidence ? '强制 channel=1' : '可选'}</td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </section>

          <aside className="col-span-5 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-slate-300">新增字段键名</FieldLabel>
              <input
                aria-label="新增字段键名"
                value={newKey}
                onChange={(e) => setNewKey(e.target.value)}
                className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-white outline-none focus:border-sky-400"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-slate-300">字段中文名称</FieldLabel>
              <input
                aria-label="字段中文名称"
                value={newLabel}
                onChange={(e) => setNewLabel(e.target.value)}
                className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-white outline-none focus:border-sky-400"
              />
            </Field>
            <CheckboxField label="强制右声道证据锁" checked={newEvidence} onCheckedChange={setNewEvidence} />
          </aside>
        </div>
      )}

      {section === 'kb' && (
        <div className="grid grid-cols-12 gap-4 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
          <div className="col-span-5 space-y-3">
            <div className="font-semibold text-white">上传或粘贴知识文档（离线自动切片）</div>
            <div className="space-y-2 rounded-xl border border-white/10 bg-slate-950/60 p-3">
              <div className="grid grid-cols-3 gap-2">
                <Field className="col-span-2 flex flex-col gap-1">
                  <FieldLabel className="text-slate-300">文档标题</FieldLabel>
                  <input
                    aria-label="文档标题"
                    value={kbDocTitle}
                    onChange={(e) => setKbDocTitle(e.target.value)}
                    className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 text-white outline-none focus:border-sky-400"
                  />
                </Field>
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-slate-300">格式</FieldLabel>
                  <select
                    aria-label="知识文档格式"
                    value={kbDocKind}
                    onChange={(e) => setKbDocKind(e.target.value as 'markdown' | 'txt' | 'csv' | 'faq')}
                    className="h-9 rounded-lg border border-white/10 bg-slate-950 px-2 text-white"
                  >
                    <option value="markdown">Markdown</option>
                    <option value="faq">FAQ 问答</option>
                    <option value="txt">纯文本</option>
                    <option value="csv">CSV 表格</option>
                  </select>
                </Field>
              </div>
              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-slate-300">文档正文内容</FieldLabel>
                <textarea
                  aria-label="文档正文内容"
                  rows={4}
                  value={kbDocText}
                  onChange={(e) => setKbDocText(e.target.value)}
                  className="rounded-lg border border-white/10 bg-white/[0.04] p-2.5 text-white outline-none focus:border-sky-400"
                />
              </Field>
              <button
                type="button"
                onClick={async () => {
                  if (!kbDocTitle.trim() || !kbDocText.trim()) {
                    notify('请填写文档标题与正文', '支持 Markdown、FAQ 问答、TXT 或 CSV', 'error')
                    return
                  }
                  try {
                    const res = await apiFetch<{ doc?: { id?: string; title?: string; chunk_cnt?: number }; chunk_cnt?: number }>(
                      'POST',
                      '/api/v1/kb/docs',
                      { title: kbDocTitle.trim(), kind: kbDocKind, raw_text: kbDocText },
                      true,
                    )
                    const cnt = res.chunk_cnt ?? res.doc?.chunk_cnt ?? 0
                    setDocs((prev) => [
                      {
                        id: res.doc?.id || `kbd_${Date.now()}`,
                        title: res.doc?.title || kbDocTitle.trim(),
                        status: 'indexed',
                        chunks: cnt,
                        updatedAt: new Date().toISOString(),
                      },
                      ...prev,
                    ])
                    setKbDocTitle('')
                    setKbDocText('')
                    notify('知识库文档已切片入库', `生成 ${cnt} 个离线混合检索切片`, 'success')
                  } catch (err) {
                    notify('文档入库失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
                  }
                }}
                className="w-full rounded-lg bg-sky-600 py-2 font-medium text-white hover:bg-sky-500"
              >
                上传并自动切片训练
              </button>
            </div>

            <div className="font-semibold text-white">已入库文档（{docs.length}）</div>
            {docs.length === 0 ? (
              <div className="rounded-xl border border-white/10 bg-white/[0.02] p-3 text-slate-400">
                暂无已索引知识库文档
              </div>
            ) : (
              <div className="max-h-48 space-y-2 overflow-y-auto">
                {docs.map((d) => (
                  <div key={d.id} className="flex items-center justify-between rounded-xl border border-white/10 bg-white/[0.03] p-2.5">
                    <div>
                      <div className="text-white">{d.title}</div>
                      <div className="mt-0.5 text-[11px] text-slate-400">切片 {d.chunks} · 状态 {d.status}</div>
                    </div>
                    <button
                      type="button"
                      onClick={async () => {
                        try {
                          await apiFetch('DELETE', `/api/v1/kb/docs/${encodeURIComponent(d.id)}`, undefined, true)
                          setDocs((prev) => prev.filter((x) => x.id !== d.id))
                          notify('知识文档已删除', d.title, 'success')
                        } catch (err) {
                          notify('删除失败', err instanceof Error ? err.message : '请求失败', 'error')
                        }
                      }}
                      className="rounded border border-rose-500/30 px-2 py-0.5 text-[11px] text-rose-300 hover:bg-rose-500/15"
                    >
                      删除
                    </button>
                  </div>
                ))}
              </div>
            )}
          </div>

          <div className="col-span-7 space-y-3">
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-slate-300">测试问题</FieldLabel>
              <input
                aria-label="测试问题"
                value={kbQuery}
                onChange={(e) => setKbQuery(e.target.value)}
                className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-white outline-none focus:border-sky-400"
              />
            </Field>
            <SliderField label="混合检索相似度阈值" value={kbThreshold} min={30} max={95} onValueChange={setKbThreshold} />
            <div className="space-y-1.5">
              {kbHits.length === 0 ? (
                <div className="rounded-xl border border-white/10 bg-white/[0.02] p-3 text-slate-400">
                  输入测试问题后点击下方「检索」验证离线中文短词与全文混合召回
                </div>
              ) : (
                kbHits.map((h, i) => (
                  <div key={i} className="rounded-xl border border-emerald-500/30 bg-emerald-500/10 p-2.5 text-emerald-100">
                    {(h.title || h.heading) && (
                      <div className="mb-1 text-[11px] font-semibold text-sky-200">
                        {h.title}{h.heading ? ` · ${h.heading}` : ''}
                      </div>
                    )}
                    <div>{h.text}</div>
                    <div className="mt-1 font-mono text-[11px] text-emerald-300">
                      得分 {h.score.toFixed(2)}{h.source ? ` · 来源 ${h.source}` : ''}
                    </div>
                  </div>
                ))
              )}
            </div>
          </div>
        </div>
      )}

      <div className="flex h-10 items-center justify-between border-t border-white/10 pt-3">
        <GlassButtonGroup size="md">
          <GlassButtonGroupItem
            onClick={async () => {
              if (!kbQuery.trim()) return
              try {
                const res = await apiFetch<{
                  hits?: Array<{ title?: string; heading?: string; content?: string; score?: number; source?: string }>
                }>('POST', '/api/v1/kb/search', { query: kbQuery }, true)
                const hits = (res.hits ?? []).map((h) => ({
                  title: h.title,
                  heading: h.heading,
                  text: h.content ?? '命中知识切片',
                  score: h.score ?? 0.9,
                  source: h.source ?? 'pg_hybrid',
                }))
                setKbHits(
                  hits.length > 0
                    ? hits
                    : [{ text: `「${kbQuery}」未命中知识切片`, score: 0 }],
                )
              } catch (err) {
                notify('知识库检索失败', err instanceof Error ? err.message : '请求失败', 'error')
              }
            }}
          >
            检索
          </GlassButtonGroupItem>
          <GlassButtonGroupItem onClick={() => setSection('schedule')}>排期视图</GlassButtonGroupItem>
        </GlassButtonGroup>

        <GlassActionButton
          size="md"
          material="tinted"
          className="bg-sky-600 text-white"
          pendingLabel="提交中"
          successLabel="已保存"
          resetAfter={1000}
          onAction={publishAction}
        >
          发布当前配置
        </GlassActionButton>
      </div>
    </div>
  )
}
