import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useMemo, useRef, useState } from 'react'
import { SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { formatUserError } from '../../err/biz-err'
import { apiFetch } from '../../lib/bridge'
import { formatRoleLabel } from '../../lib/roles'
import { useAppStore } from '../../lib/store'
import type { UserItem, UserRole } from '../../lib/types'

export function UsersPage() {
  const { navigate, openModal, notify } = useAppStore()
  const [users, setUsers] = useState<UserItem[]>([])
  const [deptFilter, setDeptFilter] = useState('all')
  const [query, setQuery] = useState('')
  const [autoSync, setAutoSync] = useState(true)
  const [selectedId, setSelectedId] = useState<string>('')
  const [newLogin, setNewLogin] = useState('')
  const [newName, setNewName] = useState('')
  const [newRole, setNewRole] = useState<UserRole>('agent')
  const [tempPwdReveal, setTempPwdReveal] = useState<{ login: string; password: string } | null>(null)
  const [grantCode, setGrantCode] = useState('')
  const [grantExpiresAt, setGrantExpiresAt] = useState('')
  const [loading, setLoading] = useState(false)
  const [loadError, setLoadError] = useState('')
  const mountedRef = useRef(true)

  const loadUsers = async () => {
    if (!mountedRef.current) return
    setLoading(true)
    setLoadError('')
    try {
      const res = await apiFetch<{ items?: UserItem[]; users?: UserItem[] }>('GET', '/api/v1/users', undefined, true)
      if (!mountedRef.current) return
      const list = res.users ?? res.items ?? []
      setUsers(list)
      if (list.length > 0) {
        setSelectedId((prev) => prev || list[0].id)
      }
    } catch (err) {
      if (!mountedRef.current) return
      setLoadError(formatUserError(err, '成员列表加载失败，请稍后重试'))
    } finally {
      if (mountedRef.current) {
        setLoading(false)
      }
    }
  }

  useEffect(() => {
    mountedRef.current = true
    void loadUsers()
    return () => {
      mountedRef.current = false
    }
  }, [])

  const depts = useMemo(() => {
    const set = new Set<string>()
    for (const u of users) {
      if (u.dept) set.add(u.dept)
    }
    return ['all', ...Array.from(set)]
  }, [users])

  const filtered = useMemo(() => {
    return users.filter(
      (u) =>
        (deptFilter === 'all' || u.dept === deptFilter) &&
        (!query || u.displayName.includes(query) || u.login.includes(query)),
    )
  }, [users, deptFilter, query])

  const selected = users.find((u) => u.id === selectedId) ?? users[0]

  const createOrSyncMember = async () => {
    try {
      if (newLogin.trim() && newName.trim()) {
        const createdRes = await apiFetch<{ id?: string; user?: { id?: string }; temp_password?: string }>(
          'POST',
          '/api/v1/users',
          {
            login: newLogin.trim(),
            name: newName.trim(),
            role: newRole,
            must_change_pwd: true,
          },
          true,
        )
        const created: UserItem = {
          id: createdRes.id || createdRes.user?.id || `usr_${Date.now()}`,
          login: newLogin.trim(),
          displayName: newName.trim(),
          dept: deptFilter === 'all' ? '一线服务组' : deptFilter,
          role: newRole,
          status: 'active',
          mfaBound: false,
          mustChangePwd: true,
          allowedRooms: [],
          lastLoginAt: '未登录',
        }
        setUsers((prev) => [created, ...prev])
        setSelectedId(created.id)
        if (createdRes.temp_password) {
          setTempPwdReveal({ login: created.login, password: createdRes.temp_password })
        }
        setNewLogin('')
        setNewName('')
        notify('成员已创建', '初始临时口令已生成，首次登录须立即修改密码', 'success')
        return
      }
      await loadUsers()
      notify('组织目录同步完成', '已校验成员在职状态并联动座席权限', 'success')
    } catch (err) {
      notify('成员操作失败', formatUserError(err, '成员保存或同步未通过，请稍后重试'), 'error')
    }
  }

  const resetCredentials = async (user: UserItem) => {
    try {
      const res = await apiFetch<{ temp_password?: string }>(
        'POST',
        `/api/v1/users/${encodeURIComponent(user.id)}/reset-credentials`,
        {},
        true,
      )
      if (res.temp_password) {
        setTempPwdReveal({ login: user.login, password: res.temp_password })
      }
      notify('已签发一次性临时密码', '旧会话已全局注销，员工首次登录须立即修改密码', 'success')
    } catch (err) {
      notify('重置凭证失败', formatUserError(err, '无法重置该成员登录凭证，请核对管理员权限'), 'error')
    }
  }

  const requestDisable = (user: UserItem) => {
    const activeAdmins = users.filter((u) => u.role === 'org_admin' && u.status === 'active')
    if (user.role === 'org_admin' && activeAdmins.length <= 1) {
      notify('操作被安全策略拦截', '机构必须至少保留一名有效的机构管理员，无法停用最后一个管理员账号', 'error')
      return
    }
    openModal({
      kind: 'confirm_slide',
      title: `停用账号 ${user.displayName}`,
      description: user.activeCallId
        ? '该坐席当前正在通话中，确认后将回收席位并在挂机后断开连接。'
        : '确认后立即吊销该账号全部登录会话、回收并发席位并注销软电话。',
      confirmLabel: '向右滑动确认停用账号',
      danger: true,
      onConfirm: async () => {
        try {
          await apiFetch('PATCH', '/api/v1/users', { id: user.id, status: 'disabled' }, true)
          setUsers((prev) =>
            prev.map((item) => (item.id === user.id ? { ...item, status: 'disabled' } : item)),
          )
          notify('账号已停用', `${user.login} 会话与软电话已注销`, 'success')
        } catch (err) {
          notify('停用账号失败', formatUserError(err, '停用账号请求未通过，请稍后重试'), 'error')
          throw err
        }
      },
    })
  }

  return (
    <div data-testid="page-p4-1-users" className="space-y-4">
      <div className="flex h-12 items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          <h1 className="text-base font-semibold text-white">部门成员与终端台账</h1>
          <button
            type="button"
            onClick={() => navigate('/admin/devices')}
            className="rounded-full border border-white/[0.16] bg-white/[0.04] px-3 py-1 text-xs text-[#81ff07] hover:bg-white/[0.1]"
          >
            切换硬件与桌面槽位台账
          </button>
        </div>

        <div className="flex items-center gap-3">
          <GlassSearch
            label="检索成员姓名或工号"
            hintText="检索成员姓名或工号"
            onQueryChange={setQuery}
            layers={[
              {
                value: 'users',
                label: '成员',
                icon: <span className="text-xs">@</span>,
                items: users.map((u) => ({ value: u.id, label: `${u.displayName} (${u.login})` })),
              },
            ]}
            onAction={(item) => setSelectedId(item.value)}
            className="w-72"
          />

          <GlassSelect
            label="部门筛选"
            value={deptFilter}
            onValueChange={(v) => setDeptFilter(v ?? 'all')}
            options={depts.map((d) => ({ value: d, label: d === 'all' ? '全部部门' : d }))}
            className="w-44"
          />

          <GlassActionButton
            size="lg"
            material="tinted"
            className="bg-[#81ff07] font-semibold text-black"
            pendingLabel="同步中"
            successLabel="已完成"
            resetAfter={1000}
            onAction={createOrSyncMember}
          >
            新建或同步成员
          </GlassActionButton>
        </div>
      </div>

      {tempPwdReveal && (
        <div
          data-testid="temp-password-banner"
          role="status"
          className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-emerald-400/40 bg-emerald-500/15 px-4 py-3 text-xs text-emerald-100"
        >
          <div className="space-y-0.5">
            <div className="font-semibold">一次性临时密码已签发（仅本次展示，请复制下发给员工）</div>
            <div className="font-mono">
              工号：{tempPwdReveal.login} · 临时密码：{tempPwdReveal.password}
            </div>
          </div>
          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={() => {
                void navigator.clipboard?.writeText(tempPwdReveal.password)
                notify('已复制临时密码', '员工首次登录时系统将强制要求修改为个人密码', 'success')
              }}
              className="rounded-lg bg-emerald-600 px-3 py-1.5 font-medium text-white hover:bg-emerald-500"
            >
              复制临时密码
            </button>
            <button
              type="button"
              onClick={() => setTempPwdReveal(null)}
              className="rounded-lg border border-emerald-300/30 px-2.5 py-1.5 text-emerald-200 hover:bg-emerald-500/20"
            >
              关闭
            </button>
          </div>
        </div>
      )}

      <div className="grid grid-cols-12 gap-4">
        <aside className="col-span-2 rounded-2xl border border-white/[0.09] bg-[#171717] p-3 text-xs">
          <div className="mb-2 font-semibold text-[#c4c4c4]">组织部门树</div>
          {depts.map((d) => (
            <button
              key={d}
              type="button"
              onClick={() => setDeptFilter(d)}
              className={`mb-1 block w-full rounded-lg px-2.5 py-2 text-left ${
                deptFilter === d ? 'bg-[#81ff07]/10 text-[#c4c4c4]' : 'text-[#c4c4c4] hover:bg-white/[0.05]'
              }`}
            >
              {d === 'all' ? '全机构成员' : d}
            </button>
          ))}
          <div className="mt-4 border-t border-white/[0.09] pt-3">
            <SwitchField label="自动同步目录" checked={autoSync} onCheckedChange={setAutoSync} />
          </div>
        </aside>

        <section className="col-span-6 overflow-hidden rounded-2xl border border-white/[0.09] bg-[#171717]">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
              <tr className="h-9">
                <th className="px-3">工号</th>
                <th className="px-3">姓名</th>
                <th className="px-3">职务角色</th>
                <th className="px-3">状态</th>
                <th className="px-3">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/5">
              {filtered.length === 0 ? (
                <tr>
                  <td colSpan={5} className="px-3 py-8 text-center text-[#9b9b9b]">
                    {loading ? '正在加载成员列表...' : loadError || '暂无成员记录'}
                  </td>
                </tr>
              ) : (
                filtered.map((u) => (
                  <tr
                    key={u.id}
                    onClick={() => setSelectedId(u.id)}
                    className={`h-9 cursor-pointer ${
                      selected?.id === u.id ? 'bg-[#81ff07]/10' : 'hover:bg-white/[0.03]'
                    }`}
                  >
                    <td className="px-3 font-mono text-white/85">{u.login}</td>
                    <td className="px-3 text-white">{u.displayName}</td>
                    <td className="px-3 text-[#c4c4c4]">{formatRoleLabel(u.role)}</td>
                    <td className="px-3">
                      <span className={u.status === 'active' ? 'text-emerald-300' : 'text-rose-300'}>
                        {u.status === 'active' ? '在职' : '已停用'}
                      </span>
                    </td>
                    <td className="px-3">
                      <button
                        type="button"
                        onClick={(e) => {
                          e.stopPropagation()
                          requestDisable(u)
                        }}
                        className="text-rose-300 hover:underline"
                      >
                        停用账号
                      </button>
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </section>

        <aside className="col-span-4 space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
          <div className="font-semibold text-white">成员详情与新增表单</div>
          {selected && (
            <div className="space-y-2 rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-3">
              <div>
                当前选中：{selected.displayName}（{selected.login} · {formatRoleLabel(selected.role)}）
              </div>
              <div>授权协同群：{selected.allowedRooms.join('、') || '默认机构协同空间'}</div>
              <div className="flex gap-2 pt-1">
                <button
                  type="button"
                  onClick={() => void resetCredentials(selected)}
                  className="rounded-lg border border-amber-400/40 bg-amber-500/15 px-2.5 py-1 text-amber-200 hover:bg-amber-500/25"
                >
                  重置登录凭证
                </button>
              </div>
            </div>
          )}

          <div className="space-y-2.5 border-t border-white/[0.09] pt-3">
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">新建成员工号</FieldLabel>
              <input
                aria-label="新建成员工号"
                value={newLogin}
                onChange={(e) => setNewLogin(e.target.value)}
                className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">新建成员姓名</FieldLabel>
              <input
                aria-label="新建成员姓名"
                value={newName}
                onChange={(e) => setNewName(e.target.value)}
                className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">分配职务角色</FieldLabel>
              <select
                aria-label="分配职务角色"
                value={newRole}
                onChange={(e) => setNewRole(e.target.value as UserRole)}
                className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
              >
                <option value="agent">{formatRoleLabel('agent')}</option>
                <option value="supervisor">{formatRoleLabel('supervisor')}</option>
                <option value="auditor">{formatRoleLabel('auditor')}</option>
                <option value="org_admin">{formatRoleLabel('org_admin')}</option>
              </select>
            </Field>
          </div>

          <div className="space-y-2 border-t border-white/[0.09] pt-3">
            <div className="font-semibold text-white">四小时排障授权码</div>
            <p className="text-[11px] text-[#9b9b9b]">
              签发后可提供给总后台临时解锁本组织明文线索与录音排障，四小时自动失效且可随时吊销。
            </p>
            <div className="flex flex-wrap items-center gap-2">
              <button
                type="button"
                onClick={async () => {
                  try {
                    const res = await apiFetch<{ code: string; expires_at: string }>(
                      'POST',
                      '/api/v1/support-grants',
                      { ttl_hours: 4 },
                      true,
                    )
                    setGrantCode(res.code)
                    setGrantExpiresAt(res.expires_at)
                    notify('已签发四小时排障授权码', res.code, 'success')
                  } catch (err) {
                    notify('签发授权码失败', formatUserError(err, '需要机构管理员权限方可签发排障授权码'), 'error')
                  }
                }}
                className="rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 px-3 py-1.5 text-[#c4c4c4] hover:brightness-105/25"
              >
                签发排障授权码
              </button>
              {grantCode && (
                <button
                  type="button"
                  onClick={async () => {
                    try {
                      await apiFetch('DELETE', `/api/v1/support-grants/${encodeURIComponent(grantCode)}`, undefined, true)
                      setGrantCode('')
                      setGrantExpiresAt('')
                      notify('排障授权码已吊销', '总后台已立即恢复脱敏只读视图', 'success')
                    } catch (err) {
                      notify('吊销失败', formatUserError(err, '排障授权码吊销失败，请稍后重试'), 'error')
                    }
                  }}
                  className="rounded-lg border border-rose-400/40 bg-rose-500/15 px-3 py-1.5 text-rose-200 hover:bg-rose-500/25"
                >
                  立即吊销
                </button>
              )}
            </div>
            {grantCode && (
              <div className="rounded-lg border border-emerald-500/30 bg-emerald-500/10 px-2.5 py-1.5 font-mono text-[11px] text-emerald-200">
                <div>授权码：{grantCode}</div>
                {grantExpiresAt && <div className="text-[#c4c4c4]">到期：{grantExpiresAt}</div>}
              </div>
            )}
          </div>
        </aside>
      </div>
    </div>
  )
}
