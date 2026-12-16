import type { UserRole } from './types'

export const ROLE_LABELS: Record<UserRole, string> = {
  super_admin: '平台总管',
  org_admin: '机构管理员',
  supervisor: '业务主管',
  agent: '坐席专员',
  auditor: '合规审计',
}

export function formatRoleLabel(role: string | null | undefined): string {
  if (!role) return '普通成员'
  const key = role.trim() as UserRole
  return ROLE_LABELS[key] ?? '普通成员'
}
