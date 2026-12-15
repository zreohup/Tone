import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useState } from 'react'
import { VoxCheckbox, VoxSlider, VoxSwitch } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassDateReel } from '../../components/liquid-glass/glass-date-reel'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { callVoxApi } from '../../lib/bridge'
import { useVoxStore } from '../../lib/store'
import type { KbDocItem, ScheduleSlot, SchemaFieldSpec } from '../../lib/types'

const INITIAL_SLOTS: ScheduleSlot[] = [
  {
    id: 'sch_01',
    resourceId: 'res_01',
    resourceName: '一号服务窗口',
    date: '2026-12-16',
    slotLabel: '09:00-11:30',
    status: 'OPEN',
    sourceRank: 2,
    quotaUsed: 8,
    quotaTotal: 12,
    locked: false,
    affectedCount: 8,
  },
  {
    id: 'sch_02',
    resourceId: 'res_02',
    resourceName: '二号专席资源',
    date: '2026-12-16',
    slotLabel: '14:00-17:00',
    status: 'CLOSED',
    sourceRank: 3,
    quotaUsed: 0,
    quotaTotal: 10,
    locked: true,
    closedAt: '2026-12-15 09:20:00',
    affectedCount: 5,
  },
]

const INITIAL_FIELDS: SchemaFieldSpec[] = [
  { key: 'confirm_slot', label: '确认预约时段', dataType: 'datetime', required: true, needEvidence: true },
  { key: 'contact_phone', label: '核实联系号码', dataType: 'text', required: true, needEvidence: true },
]

const INITIAL_DOCS: KbDocItem[] = [
  { id: 'doc_1', title: '机构服务改约与静默合规指南.pdf', status: 'indexed', chunks: 42, updatedAt: '2026-12-15' },
]

export function SchemasPage() {
  const { openModal, notify } = useVoxStore()
  const [section, setSection] = useState<'schedule' | 'schema' | 'kb'>('schedule')
  const [slots, setSlots] = useState<ScheduleSlot[]>(INITIAL_SLOTS)
  const [resourceFilter, setResourceFilter] = useState('res_01')
  const [dateVal, setDateVal] = useState('2026-12-16')
  const [lockEdit, setLockEdit] = useState(true)
  const [holidaySync, setHolidaySync] = useState(true)
  const [fields, setFields] = useState<SchemaFieldSpec[]>(INITIAL_FIELDS)
  const [newKey, setNewKey] = useState('')
  const [newLabel, setNewLabel] = useState('')
  const [newEvidence, setNewEvidence] = useState(true)
  const [kbQuery, setKbQuery] = useState('跨零点静默外呼怎么处理')
  const [kbThreshold, setKbThreshold] = useState(75)
  const [kbHits, setKbHits] = useState<Array<{ text: string; score: number; latencyMs: number }>>([
    { text: '普通批量外呼命中被叫归属地 21:30-08:30 静默窗时自动顺延。', score: 0.91, latencyMs: 18 },
  ])

  const toggleSlotStatus = (slot: ScheduleSlot) => {
    if (slot.status === 'OPEN') {
      openModal({
        kind: 'confirm_slide',
        title: `关闭排期 ${slot.resourceName} (${slot.slotLabel})`,
        description: `预计影响 ${slot.affectedCount} 位已预约对象；确认后置 source_rank=3 锁死并通知协同群，3 分钟内支持防抖撤回。`,
        confirmLabel: '向右滑动确认关闭排期',
        danger: true,
        onConfirm: async () => {
          try {
            await callVoxApi(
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
    void callVoxApi(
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
        notify('3 分钟防抖撤回成功', '已恢复开放并取消未拨 queued 任务', 'success')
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
        await callVoxApi(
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
        const res = await callVoxApi<{ kb_space_id: number }>('GET', '/api/v1/kb/spaces', undefined, true)
        notify('知识库空间已同步', `租户隔离空间 ID ${res.kb_space_id}`, 'success')
        return
      }
      await callVoxApi(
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
      notify('排期锁与静默日历已保存', '离线 tzdata 时区规则已同步', 'success')
    } catch (err) {
      notify('保存配置失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
    }
  }

  return (
    <div data-testid="page-p4-4" className="space-y-4">
      <div className="flex items-center justify-between">
        <div className="flex items-center gap-2">
          <h1 className="text-base font-semibold text-white">动态表单与排期锁矩阵</h1>
          <div className="flex gap-1.5 text-xs">
            {(
              [
                ['schedule', '排期锁与静默窗'],
                ['schema', '采集表单编排'],
                ['kb', '知识库 60ms 调试'],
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
          onValueChange={(v) => setResourceFilter(v ?? 'res_01')}
          options={[
            { value: 'res_01', label: '一号服务窗口' },
            { value: 'res_02', label: '二号专席资源' },
          ]}
          className="w-48"
        />
      </div>

      {section === 'schedule' && (
        <div className="grid grid-cols-12 gap-4">
          <section className="col-span-8 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
            <div className="grid grid-cols-2 gap-3">
              {slots.map((s) => (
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
                      {s.sourceRank === 3 ? '人工锁 rank=3' : s.sourceRank === 2 ? '同步 rank=2' : '默认 rank=1'}
                    </span>
                  </div>
                  <div className="mt-2 flex items-center justify-between text-slate-300">
                    <span>余号 {s.quotaUsed} / {s.quotaTotal}</span>
                    <button
                      type="button"
                      onClick={() => toggleSlotStatus(s)}
                      className="rounded-lg bg-white/10 px-2.5 py-1 text-white hover:bg-white/20"
                    >
                      {s.status === 'OPEN' ? '紧急关闭排期' : '3m 防抖撤回'}
                    </button>
                  </div>
                </div>
              ))}
            </div>
          </section>

          <aside className="col-span-4 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
            <div className="font-semibold text-white">排期日期与静默日历</div>
            <GlassDateReel
              mode="date"
              aria-label="选择排期日期"
              value={dateVal}
              onValueChange={(v) => v && setDateVal(v)}
            />
            <VoxSwitch label="锁定期禁止同步回刷" checked={lockEdit} onCheckedChange={setLockEdit} />
            <VoxSwitch label="法定节假日自动静默" checked={holidaySync} onCheckedChange={setHolidaySync} />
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
                {fields.map((f) => (
                  <tr key={f.key} className="h-9">
                    <td className="px-3 font-mono text-sky-300">{f.key}</td>
                    <td className="px-3 text-white">{f.label}</td>
                    <td className="px-3 text-slate-300">{f.dataType}</td>
                    <td className="px-3 text-emerald-300">{f.needEvidence ? '强制 channel=1' : '可选'}</td>
                  </tr>
                ))}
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
            <VoxCheckbox label="强制右声道证据锁" checked={newEvidence} onCheckedChange={setNewEvidence} />
          </aside>
        </div>
      )}

      {section === 'kb' && (
        <div className="grid grid-cols-12 gap-4 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
          <div className="col-span-5 space-y-2">
            <div className="font-semibold text-white">空间规则文档列表</div>
            {INITIAL_DOCS.map((d) => (
              <div key={d.id} className="rounded-xl border border-white/10 bg-white/[0.03] p-3">
                <div className="text-white">{d.title}</div>
                <div className="mt-1 text-slate-400">切片 {d.chunks} · 状态 {d.status}</div>
              </div>
            ))}
          </div>

          <div className="col-span-7 space-y-3">
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-slate-300">60ms 快路径模拟提问</FieldLabel>
              <input
                aria-label="60ms 快路径模拟提问"
                value={kbQuery}
                onChange={(e) => setKbQuery(e.target.value)}
                className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-white outline-none focus:border-sky-400"
              />
            </Field>
            <VoxSlider label="混合检索相似度阈值" value={kbThreshold} min={30} max={95} onValueChange={setKbThreshold} />
            <div className="space-y-1.5">
              {kbHits.map((h, i) => (
                <div key={i} className="rounded-xl border border-emerald-500/30 bg-emerald-500/10 p-2.5 text-emerald-100">
                  <div>{h.text}</div>
                  <div className="mt-1 font-mono text-[11px] text-emerald-300">
                    得分 {h.score} · 耗时 {h.latencyMs}ms（60ms Fail-Open 预算内）
                  </div>
                </div>
              ))}
            </div>
          </div>
        </div>
      )}

      <div className="flex h-10 items-center justify-between border-t border-white/10 pt-3">
        <GlassButtonGroup size="md">
          <GlassButtonGroupItem
            onClick={async () => {
              try {
                const res = await callVoxApi<{
                  hits?: Array<{ content?: string; score?: number; latency_ms?: number }>
                }>('POST', '/api/v1/kb/search', { query: kbQuery }, true)
                const hits = (res.hits ?? []).map((h) => ({
                  text: h.content ?? '命中知识切片',
                  score: h.score ?? 0.9,
                  latencyMs: h.latency_ms ?? 15,
                }))
                setKbHits(
                  hits.length > 0
                    ? hits
                    : [{ text: `「${kbQuery}」未命中扩展切片（已启用 60ms Fail-Open 保护）`, score: 0, latencyMs: 12 }],
                )
              } catch (err) {
                notify('知识库检索失败', err instanceof Error ? err.message : '请求失败', 'error')
              }
            }}
          >
            实测 60ms 召回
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
