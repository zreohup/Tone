import { formatUserError, registerBizErrMap, sanitizeUserText } from './auth-err'

export const BIZ_ERR_MAP: Record<string, string> = {
  // Multi-tenant governance locks & vault security
  sip_locked_by_ops: '当前机构的语音线路已由平台统一托管，不可自行修改，如需调整请联系平台总管。',
  cred_locked_by_ops: '当前机构的模型与语音算力已由平台统一托管，不可自行修改，如需调整请联系平台总管。',
  lock_without_effective_resource: '关闭全局托底并启用平台强托管前，请先为该机构配置至少一条有效的托管线路或算力凭据。',
  secret_required_on_host_change: '修改服务地址、端口或鉴权头时必须重新输入完整密钥，以防止凭据外泄。',
  ssrf_blocked: '目标服务地址不在允许的网络访问范围内，已被安全策略拦截，请核对地址后重试。',
  sensitive_extra_cfg_key: '扩展配置中禁止填入密钥、令牌或密码类字段，请改用专用密钥输入框。',
  ops_tenant_protected: '平台总控组织受系统保护，不允许停用或删除。',
  ops_managed_readonly: '平台托管资产为只读状态，仅平台总管可维护。',

  // Device, user & role governance
  device_quota_exceeded: '当前机构的终端入池数量已达授权上限，请先清理闲置终端或联系升级配额。',
  vdi_slot_busy: '当前虚拟桌面工位已被其他同事占用，请稍后再试或切换工位。',
  last_org_admin_protected: '系统必须至少保留一名正常状态的机构管理员，无法停用或降级最后一位管理员。',
  seat_limit_reached: '当前在线并发坐席数已达上限，您已进入候补队列或请稍后重试。',
  step_up_required: '此敏感操作需要再次验证身份，请完成二次校验后继续。',
  room_access_denied: '您尚未获得该协同群组的访问权限，请联系主管或管理员添加。',
  tenant_privacy_protected: '受数据隐私隔离保护，查看详情前需先获取临时授权凭证。',

  // Billing, license & compliance
  insufficient_funds: '当前机构账户余额不足，请充值后再发起呼叫或批量任务。',
  compliance_approval_required: '该配置需经合规复核通过后方可启用，请等待审核或联系平台总管。',
  right_channel_evidence_required: '解锁受保护信息前，请先选中对应的客户语音核身记录。',
  schedule_rank_locked: '该排班时段已被更高级别规则锁定，如需调整请先解除锁定。',
  audio_rate_frozen: '录音计费状态已冻结，当前暂不支持变更音频配置。',
  audit_immutable_violation: '审计日志受防篡改保护，禁止修改或删除。',
  license_expired: '当前授权许可已过期，请导入新的商业许可文件或联系技术支持。',
  license_invalid: '授权许可文件格式或签名校验失败，请确认文件完整且与本机指纹匹配。',
  license_fingerprint_mismatch: '该许可文件与当前服务器硬件指纹不匹配，请重新签发。',

  // Voice, trunk, provider & probe operations
  voice_in_use_by_route: '该音色正被活跃路由使用，请先在路由配置中更换音色后再撤权。',
  voice_bound_to_route: '该音色正被活跃路由或话术配置使用，请先切换替补音色后再停用。',
  voice_engine_not_configured: '当前语音引擎尚未配置或未就绪，请先在「模型与凭据」中完成配置并测试连通。',
  cloud_blocked_onprem: '当前为离线私有化模式，已禁止调用云端语音服务，请改用本地语音引擎。',
  mcp_approval_required: '该敏感协同动作需要业务主管或机构管理员审批放行后方可执行。',
  license_outbound_restricted: '当前授权状态已限制外呼功能，请续期授权（呼入与人工接管不受影响）。',
  managed_by_cloud_gateway: '当前云端实例由平台网关统一托管该能力，无需在本地重复配置。',
  vdi_pool_disabled_on_cloud: '当前云端版本未启用虚拟桌面共享池功能，请联系平台总管核对套餐。',
  voice_preview_failed: '语音合成服务响应异常，请检查引擎状态后重试。',
  trunk_probe_timeout: '语音网关拨测超时，请检查网络连通性、端口放行及网关在线状态。',
  trunk_scan_forbidden: '局域网网关扫描仅限私有化部署环境的管理员手动触发。',
  provider_probe_failed: '模型或语音服务测速失败，请核对服务地址、模型名称与密钥是否正确。',
  provider_scan_forbidden: '内网算力端口嗅探仅限私有化部署环境的管理员手动触发。',
  route_required: '请先选择一条已启用的业务路由后再创建外呼批次。',
  did_already_assigned: '该主叫号码已分配给其他机构，请选择未分配的空闲号码。',
  did_not_found: '指定的主叫号码不存在，请刷新号池列表后重试。',
  review_reason_required: '驳回审核时必须填写明确的驳回理由。',
  batch_empty_targets: '当前筛选条件下没有可外呼的有效目标号码，请先导入客户档案或核对筛选条件。',
  customer_opt_out: '该客户已退订外呼，系统已自动跳过',
  duty_phone_not_allowed: '目标值班号码未在本机构登记，已拦截转接',
  call_not_active: '当前通话已结束，无法下发实时指引或转接',
  loopback_unavailable: '内网回环试拨通道暂未就绪，请检查麦克风权限及语音引擎配置。',
  conflict: '当前操作与最新数据状态冲突，请刷新页面后重试。',
  not_found: '请求的业务数据不存在或已被移除。',
  validation_error: '填写的内容不符合业务规则，请检查标红提示项后重试。',
}

registerBizErrMap(BIZ_ERR_MAP)

export { formatUserError, sanitizeUserText }
