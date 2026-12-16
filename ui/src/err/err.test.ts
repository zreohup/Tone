import { describe, expect, it, beforeEach } from 'vitest'
import { ApiError } from '../lib/bridge'
import { clearDiagState, getDiagRingSnapshot, recordDiagEvent, scrubDiagText } from '../lib/diag'
import { formatRoleLabel } from '../lib/roles'
import { AUTH_ERR_MAP, formatUserError, sanitizeUserText } from './auth-err'
import { BIZ_ERR_MAP } from './biz-err'

describe('Dual-layer error firewall & DiagLogRing', () => {
  beforeEach(() => {
    clearDiagState()
  })

  it('covers 37+ distinct auth and business error codes with natural Chinese guidance', () => {
    const allCodes = new Set([...Object.keys(AUTH_ERR_MAP), ...Object.keys(BIZ_ERR_MAP)])
    expect(allCodes.size).toBeGreaterThanOrEqual(45)

    for (const code of allCodes) {
      const msg = formatUserError(new ApiError(400, code, 'raw_english_code'))
      expect(msg).toMatch(/[\u4e00-\u9fff]/)
      expect(msg).not.toContain(code)
      expect(msg).not.toContain('SQLSTATE')
    }
  })

  it('maps SQLSTATE 23503/23505 and blocks stack traces, Bearer tokens, and snake_case', () => {
    const fkMsg = formatUserError(new Error('ERROR: insert violates foreign key constraint (SQLSTATE 23503)'))
    expect(fkMsg).toContain('关联配置')
    expect(fkMsg).not.toContain('23503')

    const dupMsg = formatUserError(new Error('ERROR: duplicate key value violates unique constraint (SQLSTATE 23505)'))
    expect(dupMsg).toContain('已存在')
    expect(dupMsg).not.toContain('23505')

    const stackMsg = formatUserError(
      new ApiError(500, 'unknown_err', 'TypeError: cannot read at foo.ts:42', 'req_abc123'),
      '保存失败，请稍后重试。',
    )
    expect(stackMsg).toContain('服务处理遇到临时异常')
    expect(stackMsg).toContain('req_abc123')
    expect(stackMsg).not.toContain('foo.ts')

    const rawSnake = sanitizeUserText('internal_db_panic', '操作失败，请重试。', 'req_999')
    expect(rawSnake).toBe('操作失败，请重试。（参考编号：req_999）')

    const bearerLeak = sanitizeUserText('授权失败 Bearer eyJhbGciOi.abc.def', '请重新登录。')
    expect(bearerLeak).toBe('请重新登录。')
  })

  it('scrubs secrets and retains up to 200 entries in DiagLogRing', () => {
    expect(scrubDiagText('Authorization: Bearer secretTok123')).toBe('Authorization: Bearer [REDACTED]')
    expect(scrubDiagText('token=dsb_live_12345678_abcdef')).toContain('[REDACTED]')

    for (let i = 0; i < 220; i += 1) {
      recordDiagEvent({
        level: 'warn',
        component: 'test',
        errorCode: 'ev',
        message: `item ${i} password=supersecret`,
      })
    }
    const snap = getDiagRingSnapshot(250)
    expect(snap.length).toBe(200)
    expect(snap[0].message).toContain('item 20')
    expect(snap[199].message).toContain('item 219')
    expect(snap[199].message).not.toContain('supersecret')
  })

  it('formats all user roles into Chinese labels without leaking raw codes', () => {
    expect(formatRoleLabel('super_admin')).toBe('平台总管')
    expect(formatRoleLabel('org_admin')).toBe('机构管理员')
    expect(formatRoleLabel('supervisor')).toBe('业务主管')
    expect(formatRoleLabel('agent')).toBe('坐席专员')
    expect(formatRoleLabel('auditor')).toBe('合规审计')
    expect(formatRoleLabel('unknown_role')).toBe('普通成员')
  })
})
