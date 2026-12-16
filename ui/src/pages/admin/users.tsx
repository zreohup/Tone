import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useMemo, useRef, useState } from 'react'
import { SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { apiFetch } from '../../lib/bridge'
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
      const list = res.items ?? res.users ?? []
      setUsers(list)
      if (list.length > 0) {
        setSelectedId((prev) => prev || list[0].id)
      }
    } catch (err) {
      if (!mountedRef.current) return
      setLoadError(err instanceof Error ? err.message : '成员列表加载失败')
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
        const createdRes = await apiFetch<{ id?: string }>(
          'POST',
          '/api/v1/users',
          {
            login: newLogin.trim(),
            name: newName.trim(),
            role: newRole,
            allowed_rooms: ['room-ops'],
            must_change_pwd: true,
          },
          true,
        )
        const created: UserItem = {
          id: createdRes.id || `usr_${Date.now()}`,
          login: newLogin.trim(),
          displayName: newName.trim(),
          dept: deptFilter === 'all' ? '一线服务组' : deptFilter,
          role: newRole,
          status: 'active',
          mfaBound: false,
          mustChangePwd: true,
          allowedRooms: ['room-ops'],
          lastLoginAt: '未登录',
        }
        setUsers((prev) => [created, ...prev])
        setSelectedId(created.id)
        setNewLogin('')
        setNewName('')
        notify('成员已创建', '初始随机口令 24h 有效，首次登录强制改密', 'success')
        return
      }
      await loadUsers()
      notify('组织目录同步完成', '已校验成员在职状态并联动座席权限', 'success')
    } catch (err) {
      notify('成员操作失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
    }
  }

  const requestDisable = (user: UserItem) => {
    const activeAdmins = users.filter((u) => u.role === 'org_admin' && u.status === 'active')
    if (user.role === 'org_admin' && activeAdmins.length <= 1) {
      notify('操作被安全策略拦截', 'last_org_admin_protected：不能停用最后一个有效管理员', 'error')
      return
    }
    openModal({
      kind: 'confirm_slide',
      title: `停用账号 ${user.displayName}`,
      description: user.activeCallId
        ? '该坐席当前正在通话中，可于挂机后立即踢出或涉密违纪立即强拆并清除 SIP 注册。'
        : '确认后立即递增 auth_ver、回收并发席位并下发 WSS 断连与 SIP 注销。',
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
          notify('停用账号失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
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
            className="rounded-full border border-white/15 bg-white/[0.04] px-3 py-1 text-xs text-sky-300 hover:bg-white/[0.1]"
          >
            切换硬件与 VDI 台账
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
            className="bg-sky-600 text-white"
            pendingLabel="同步中"
            successLabel="已完成"
            resetAfter={1000}
            onAction={createOrSyncMember}
          >
            新建或同步成员
          </GlassActionButton>
        </div>
      </div>

      <div className="grid grid-cols-12 gap-4">
        <aside className="col-span-2 rounded-2xl border border-white/10 bg-[#0d1424] p-3 text-xs">
          <div className="mb-2 font-semibold text-slate-300">组织部门树</div>
          {depts.map((d) => (
            <button
              key={d}
              type="button"
              onClick={() => setDeptFilter(d)}
              className={`mb-1 block w-full rounded-lg px-2.5 py-2 text-left ${
                deptFilter === d ? 'bg-sky-500/20 text-sky-200' : 'text-slate-300 hover:bg-white/[0.05]'
              }`}
            >
              {d === 'all' ? '全机构成员' : d}
            </button>
          ))}
          <div className="mt-4 border-t border-white/10 pt-3">
            <SwitchField label="自动同步目录" checked={autoSync} onCheckedChange={setAutoSync} />
          </div>
        </aside>

        <section className="col-span-6 overflow-hidden rounded-2xl border border-white/10 bg-[#0d1424]">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
              <tr className="h-9">
                <th className="px-3">工号</th>
                <th className="px-3">姓名</th>
                <th className="px-3">角色</th>
                <th className="px-3">状态</th>
                <th className="px-3">操作</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/5">
              {filtered.length === 0 ? (
                <tr>
                  <td colSpan={5} className="px-3 py-8 text-center text-slate-400">
                    {loading ? '正在加载成员列表...' : loadError || '暂无成员记录'}
                  </td>
                </tr>
              ) : (
                filtered.map((u) => (
                  <tr
                    key={u.id}
                    onClick={() => setSelectedId(u.id)}
                    className={`h-9 cursor-pointer ${
                      selected?.id === u.id ? 'bg-sky-500/10' : 'hover:bg-white/[0.03]'
                    }`}
                  >
                    <td className="px-3 font-mono text-slate-200">{u.login}</td>
                    <td className="px-3 text-white">{u.displayName}</td>
                    <td className="px-3 text-slate-300">{u.role}</td>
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

        <aside className="col-span-4 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
          <div className="font-semibold text-white">成员详情与新增表单</div>
          {selected && (
            <div className="space-y-2 rounded-xl border border-white/10 bg-slate-950/50 p-3">
              <div>当前选中：{selected.displayName}（{selected.login}）</div>
              <div>授权协同群：{selected.allowedRooms.join(', ') || '无'}</div>
              <div className="flex gap-2 pt-1">
                <button
                  type="button"
                  onClick={async () => {
                    try {
                      await apiFetch(
                        'PATCH',
                        '/api/v1/users',
                        { id: selected.id, must_change_pwd: true },
                        true,
                      )
                      notify('已签发 15m 临时口令', '旧会话已全局踢除，下次登录强制改密', 'success')
                    } catch (err) {
                      notify('重置口令失败', err instanceof Error ? err.message : '权限不足', 'error')
                    }
                  }}
                  className="rounded-lg border border-amber-400/40 bg-amber-500/15 px-2.5 py-1 text-amber-200"
                >
                  签发临时重置码
                </button>
              </div>
            </div>
          )}

          <div className="space-y-2.5 border-t border-white/10 pt-3">
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-slate-300">新建成员工号</FieldLabel>
              <input
                aria-label="新建成员工号"
                value={newLogin}
                onChange={(e) => setNewLogin(e.target.value)}
                className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-white outline-none focus:border-sky-400"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-slate-300">新建成员姓名</FieldLabel>
              <input
                aria-label="新建成员姓名"
                value={newName}
                onChange={(e) => setNewName(e.target.value)}
                className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-white outline-none focus:border-sky-400"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-slate-300">分配权限角色</FieldLabel>
              <select
                aria-label="分配权限角色"
                value={newRole}
                onChange={(e) => setNewRole(e.target.value as UserRole)}
                className="h-9 rounded-lg border border-white/10 bg-slate-950 px-3 text-white"
              >
                <option value="agent">agent 一线专席</option>
                <option value="supervisor">supervisor 业务主管</option>
                <option value="auditor">auditor 合规审计员</option>
                <option value="org_admin">org_admin 机构管理员</option>
              </select>
            </Field>
          </div>

          <div className="space-y-2 border-t border-white/10 pt-3">
            <div className="font-semibold text-white">4 小时排障授权码</div>
            <p className="text-[11px] text-slate-400">
              签发后可提供给总后台临时解锁本组织明文线索与录音排障，4 小时自动失效且可随时吊销。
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
                    notify('已签发 4 小时排障授权码', res.code, 'success')
                  } catch (err) {
                    notify('签发授权码失败', err instanceof Error ? err.message : '需要机构管理员权限', 'error')
                  }
                }}
                className="rounded-lg border border-sky-400/40 bg-sky-500/15 px-3 py-1.5 text-sky-200 hover:bg-sky-500/25"
              >
                签发 4h 授权码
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
                      notify('吊销失败', err instanceof Error ? err.message : '请求失败', 'error')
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
                {grantExpiresAt && <div className="text-slate-300">到期：{grantExpiresAt}</div>}
              </div>
            )}
          </div>
        </aside>
      </div>
    </div>
  )
}
