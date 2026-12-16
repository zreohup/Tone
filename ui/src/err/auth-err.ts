import { recordApiDiag } from '../lib/diag'

export interface UserErrorInfo {
  message: string
  requestId?: string
  code?: string
}

export const AUTH_ERR_MAP: Record<string, string> = {
  unauthenticated: '登录状态已过期，请重新登录账号。',
  invalid_credentials: '账号或密码不正确，请核对后重试。',
  forbidden: '当前账号无权执行此操作，请联系管理员核对权限。',
  mfa_required: '当前账号已开启手机动态验证码，请输入 6 位验证码后重试。',
  mfa_invalid: '手机动态验证码不正确或已过期，请核对设备时间后重新输入。',
  password_change_required: '首次登录或密码已重置，请先设置新密码。',
  session_revoked: '当前登录会话已被管理员终止，请重新登录。',
  session_superseded: '该账号已在其他终端登录，当前会话已下线。',
  pop_signature_invalid: '终端安全校验未通过，请刷新页面或重新登录后重试。',
  pop_clock_skew: '本机与服务器时钟偏差过大，请校准系统时间后重试。',
  pop_replay_detected: '检测到重复请求签名，请刷新页面后重新提交。',
  account_temp_locked: '账号连续验证失败已临时锁定，请稍后再试或联系管理员重置。',
  device_enrollment_required: '当前设备尚未完成入池绑定，请输入管理员提供的 6 位装机激活码。',
  enroll_ticket_invalid: '设备配对凭证已过期，请重新输入账号密码发起配对。',
  enroll_code_invalid: '6 位装机激活码不正确，请向管理员核对后重新输入。',
  enroll_code_exhausted: '该激活码错误次数过多已自动作废，请向管理员重新获取。',
  enroll_code_locked: '装机激活码验证失败次数过多已锁定，请向管理员重新获取新码。',
  device_revoked: '当前终端已被停用，请联系机构管理员重新授权。',
  already_bootstrapped: '系统已完成初始化激活，请直接前往登录页面。',
  bootstrap_token_burned: '初始化激活链接已使用并自动销毁，请直接前往登录页面。',
  setup_code_invalid: '初始化引导码无效，请核对部署输出中的激活链接。',
  setup_code_gone: '初始化引导码已使用并销毁，请直接前往登录页面。',
  clock_skew_exceeded: '本机与服务器时钟偏差超过 30 秒，请先校准系统时间。',
  rate_limited: '操作过于频繁，请稍等片刻后再试。',
  web_crypto_unavailable: '当前连接未启用安全加密通道，请通过内网安全地址访问或安装证书。',
  desktop_client_required: '该功能仅支持在桌面客户端中使用，请切换至桌面端操作。',
  network_error: '网络连接中断或服务暂不可达，请检查网络后重试。',
}

const bizErrMap: Record<string, string> = {}

export function registerBizErrMap(entries: Record<string, string>): void {
  Object.assign(bizErrMap, entries)
}

const TECH_PATTERNS = [
  /SQLSTATE/i,
  /\b2350[35]\b/,
  /\bpq:/i,
  /\bpgx\b/i,
  /\bgoroutine\b/i,
  /\bat\s+\S+\s*\(/,
  /\.(go|ts|tsx|js):\d+/i,
  /\b(TypeError|ReferenceError|SyntaxError|Error):/,
  /\bBearer\s+[A-Za-z0-9._-]+/i,
  /\bHTTP\/\d/,
  /\b(postgres|redis|amqp|tcp|udp):\/\//i,
  /^[a-z0-9_.-]{3,}$/,
  /[a-z]+_[a-z0-9_]+/,
]

const SERVER_MSG_CODES = new Set([
  'voice_bound_to_route',
  'voice_engine_not_configured',
  'voice_preview_failed',
  'cloud_blocked_onprem',
  'conflict',
  'bad_request',
  'unprocessable_entity',
  'validation_error',
])

function isCleanChineseText(text: string): boolean {
  const clean = text.trim()
  if (!clean) return false
  for (const re of TECH_PATTERNS) {
    if (re.test(clean)) return false
  }
  return /[\u4e00-\u9fff]/.test(clean)
}

function appendReqRef(msg: string, requestId?: string): string {
  const ref = (requestId ?? '').trim()
  if (!ref) return msg
  return `${msg}（参考编号：${ref}）`
}

export function sanitizeUserText(text: string, fallback: string, requestId?: string): string {
  if (!isCleanChineseText(text)) return appendReqRef(fallback, requestId)
  return appendReqRef(text.trim(), requestId)
}

const HTTP_STATUS_MAP: Record<number, string> = {
  400: '提交的信息格式有误，请检查必填项后重试。',
  401: '登录状态已失效，请重新登录。',
  403: '当前账号没有执行该操作的权限。',
  404: '请求的记录不存在或已被删除。',
  409: '操作与当前配置或状态冲突，请刷新后核对。',
  410: '该一次性链接或凭证已失效，请重新发起操作。',
  422: '提交的参数未通过业务校验，请按提示补充或修改。',
  429: '请求过于频繁，请稍后再试。',
  500: '服务处理遇到临时异常，请稍后重试或联系运维。',
  502: '上游服务暂未响应，请稍后重试。',
  503: '服务正在维护或启动中，请稍后重试。',
  504: '服务响应超时，请检查网络连通性后重试。',
}

function extractErrFields(err: unknown): {
  code: string
  status: number
  message: string
  requestId: string
} {
  if (err && typeof err === 'object') {
    const rec = err as Record<string, unknown>
    return {
      code: typeof rec.code === 'string' ? rec.code.trim() : '',
      status: typeof rec.status === 'number' ? rec.status : 0,
      message: typeof rec.message === 'string' ? rec.message : '',
      requestId:
        typeof rec.requestId === 'string'
          ? rec.requestId
          : typeof rec.request_id === 'string'
            ? rec.request_id
            : '',
    }
  }
  return {
    code: '',
    status: 0,
    message: typeof err === 'string' ? err : '',
    requestId: '',
  }
}

export function formatUserError(
  err: unknown,
  fallback = '操作未能完成，请稍后重试或联系管理员。',
): string {
  const { code, status, message, requestId } = extractErrFields(err)

  recordApiDiag({
    status: status || undefined,
    code: code || undefined,
    requestId: requestId || undefined,
    message: message || fallback,
  })

  if (code) {
    if (SERVER_MSG_CODES.has(code) && isCleanChineseText(message)) {
      return appendReqRef(message.trim(), requestId)
    }
    const mapped = AUTH_ERR_MAP[code] ?? bizErrMap[code]
    if (mapped) return appendReqRef(mapped, requestId)
  }

  if (/23503|foreign key/i.test(message)) {
    return appendReqRef('关联配置不存在或正被其他业务引用，请先检查并解除关联后重试。', requestId)
  }
  if (/23505|duplicate key|unique constraint/i.test(message)) {
    return appendReqRef('相同编号或名称的记录已存在，请修改后再提交。', requestId)
  }
  if (/Failed to fetch|NetworkError|Load failed|fetch failed/i.test(message)) {
    return appendReqRef(AUTH_ERR_MAP.network_error, requestId)
  }

  if (status && HTTP_STATUS_MAP[status]) {
    return appendReqRef(HTTP_STATUS_MAP[status], requestId)
  }

  return sanitizeUserText(message, fallback, requestId)
}
