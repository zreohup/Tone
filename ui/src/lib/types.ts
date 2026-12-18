export type UserRole = 'super_admin' | 'org_admin' | 'supervisor' | 'agent' | 'auditor'

export type Edition = 'onprem' | 'cloud'

export type LicenseLevel = 'L0' | 'L1' | 'L2' | 'L3'

export type SeatState = 'offline' | 'active_ready' | 'standby_queued' | 'away_locked'

export type CallState = 'IDLE' | 'RINGING' | 'IN_CALL'

export type VoiceCallState = 'standby' | 'live' | 'task_running' | 'takeover'

export type GateState = 'none' | 'locked' | 'verified' | 'manual_unlocked'

export type ToneErrorCode =
  | 'unauthenticated'
  | 'forbidden'
  | 'desktop_client_required'
  | 'password_change_required'
  | 'mfa_required'
  | 'session_revoked'
  | 'session_superseded'
  | 'pop_signature_invalid'
  | 'device_revoked'
  | 'device_quota_exceeded'
  | 'vdi_slot_busy'
  | 'already_bootstrapped'
  | 'last_org_admin_protected'
  | 'seat_limit_reached'
  | 'insufficient_funds'
  | 'compliance_approval_required'
  | 'right_channel_evidence_required'
  | 'schedule_rank_locked'
  | 'room_access_denied'
  | 'tenant_privacy_protected'
  | 'audio_rate_frozen'
  | 'audit_immutable_violation'
  | 'step_up_required'
  | 'rate_limited'
  | 'conflict'
  | 'device_enrollment_required'
  | 'enroll_ticket_invalid'
  | 'enroll_code_invalid'
  | 'enroll_code_exhausted'
  | 'sip_locked_by_ops'
  | 'cred_locked_by_ops'
  | 'lock_without_effective_resource'
  | 'secret_required_on_host_change'
  | 'ssrf_blocked'
  | 'sensitive_extra_cfg_key'
  | 'ops_tenant_protected'
  | 'voice_in_use_by_route'
  | 'setup_code_invalid'
  | 'setup_code_gone'
  | 'clock_skew_exceeded'
  | 'license_expired'
  | 'license_invalid'
  | 'trunk_not_ready'
  | 'loopback_unavailable'
  | 'customer_opt_out'
  | 'duty_phone_not_allowed'
  | 'call_not_active'

export interface LanNodeInfo {
  endpoint: string
  brandName: string
  tenantCode: string
  edition: Edition
  tlsCertSha256: string
  latencyMs: number
}

export interface EnrollByCodeInput {
  enrollTicket: string
  code6: string
  label?: string
  slotKey?: string
  shiftPinOptional?: string
  tenantCode?: string
  login?: string
}

export interface MetaView {
  serverUrl: string
  tenantCode: string
  edition: Edition
  opsEnabled?: boolean
  brandName: string
  minClientMajor: number
  clientMajor: number
  certPinned: boolean
  certFingerprint: string
  tlsCertSha256?: string
  serverUnixMs?: number
  discoverySource: 'endpoint_json' | 'srv' | 'short_code' | 'mdns' | 'manual'
}

export interface SessionView {
  userId: string
  login: string
  displayName: string
  role: UserRole
  tenantId: string
  tenantName: string
  edition: Edition
  opsEnabled?: boolean
  tlsCertSha256?: string
  scope: 'full' | 'pwd_reset_only'
  mustChangePwd: boolean
  deviceId: string
  deviceKind: 'physical' | 'vdi_ephemeral'
  connId: string
  seatState: SeatState
  licenseLevel: LicenseLevel
  licenseDaysLeft: number
  flagshipCollab: boolean
  allowedRooms: string[]
  mfaBound: boolean
}

export interface UtteranceItem {
  callId: string
  seq: number
  channel: 0 | 1
  speaker: string
  text: string
  startMs: number
  endMs: number
  guardHit?: string
}

export interface RecordFieldItem {
  key: string
  label: string
  value: string
  utteranceSeq?: number
  channel?: 0 | 1
  startMs?: number
  endMs?: number
  needEvidence: boolean
}

export interface GuardAlertEvent {
  callId: string
  caller: string
  entryLabel: string
  keyword: string
  guardCode: string
  recentUtterances: UtteranceItem[]
  receivedAtMs: number
  claimedBy?: string
}

export interface BriefItem {
  id: string
  callId: string
  entryId: string
  entryLabel: string
  phone: string
  risk: 'critical' | 'high' | 'normal'
  summary: string
  utteranceSeq: number
  startMs: number
  endMs: number
  claimedBy?: string
  claimedUntil?: string
  resolved: boolean
  createdAt: string
  status?: string
  remind_at?: string
  auto_callback?: boolean
  customer_name?: string
  entry_name?: string
  title?: string
  latest_note?: string
}

export interface McpApprovalItem {
  id: string
  roomId: string
  toolName: 'queue_calls' | 'put_schedule' | 'send_sms'
  targetCount: number
  routeLabel: string
  estimatedMicros: number
  expiresAt: string
  status: 'pending' | 'approved' | 'expired' | 'rejected'
  summary: string
}

export interface UserItem {
  id: string
  login: string
  displayName: string
  dept: string
  role: UserRole
  status: 'active' | 'disabled' | 'locked'
  mfaBound: boolean
  mustChangePwd: boolean
  allowedRooms: string[]
  activeCallId?: string
  lastLoginAt: string
}

export interface DeviceItem {
  id: string
  kind: 'physical' | 'vdi_ephemeral'
  label: string
  fpPrefix: string
  slotKey?: string
  status: 'pending' | 'active' | 'revoked'
  activeUserLogin?: string
  lastIp: string
  lastSeenAt: string
}

export interface TrunkItem {
  id: string
  name: string
  mode: 'byoc_5061' | 'pbx_onprem' | 'carrier_5060'
  host: string
  port: number
  pool?: 'public_service' | 'commercial_outbound'
  status: 'online' | 'degraded' | 'offline' | 'cooldown'
  rttMs: number
  lossPct: number
  tlsDaysLeft: number
  cpsLimit: number
  inbound_resv?: number
  cooldownEnabled: boolean
  quietStart: string
  quietEnd: string
  holidaySync: boolean
}

export interface RouteItem {
  id: string
  name: string
  direction: 'inbound' | 'outbound'
  didOrPrefix: string
  trunkId: string
  speechCfgId: string
  voiceId: string
  schemaId: string
  guardGroupId: string
  collabGroupId: string
  dept_id?: string
  reviewSig?: string
  cooldownUntil?: string
  max_retries?: number
  retry_delay_sec?: number
}

export interface VoiceItem {
  id: string
  name: string
  role: 'tts_clone' | 'verify_subject'
  status: 'ready' | 'sampling' | 'revoked'
  snrDb: number
  werAccuracyPct: number
  authDocHash: string
  watermarkTag: string
}

export interface GuardItem {
  id: string
  code: string
  keyword: string
  aliases: string[]
  action: 'flush_transfer' | 'alert_only'
  negationGuard: boolean
  collisionRisk: number
  enabled: boolean
}

export interface SchemaFieldSpec {
  key: string
  label: string
  dataType: 'text' | 'number' | 'enum' | 'datetime'
  required: boolean
  needEvidence: boolean
}

export interface SchemaItem {
  id: string
  name: string
  version: number
  reviewStatus: 'draft' | 'pending' | 'approved' | 'rejected'
  reviewSig?: string
  fields: SchemaFieldSpec[]
}

export interface ScheduleSlot {
  id: string
  resourceId: string
  resourceName: string
  date: string
  slotLabel: string
  status: 'OPEN' | 'CLOSED'
  sourceRank: 1 | 2 | 3
  quotaUsed: number
  quotaTotal: number
  locked: boolean
  closedAt?: string
  affectedCount: number
}

export interface KbDocItem {
  id: string
  title: string
  status: 'indexed' | 'parsing' | 'failed'
  chunks: number
  updatedAt: string
}

export interface BatchTargetInput {
  phone: string
  name?: string
  entry_id?: string
  brief_id?: string
  callback_reason?: string
  variables?: Record<string, string>
}

export interface BatchCreateInput {
  name: string
  route_id: string
  source?: 'manual' | 'entries' | 'briefs' | 'tags'
  targets?: Array<string | BatchTargetInput>
  numbers_text?: string
  entry_tag?: string
  include_tags?: string[]
  exclude_tags?: string[]
  brief_ids?: string[]
  callback_reason?: string
  variables?: Record<string, string>
}

export interface BatchCreateResponse {
  batch_id?: string
  id?: string
  status?: string
  total?: number
  total_count?: number
  queued?: number
  queued_count?: number
  dialing?: number
  done?: number
  answered?: number
  failed?: number
  canceled?: number
  skipped_opt_out?: number
}

export interface BatchAbortResponse {
  aborted?: boolean
  batch_id?: string
  status?: string
  canceled_count?: number
}

export interface BatchItem {
  id: string
  name: string
  status: 'running' | 'paused' | 'aborted' | 'completed'
  route_id?: string
  callback_reason?: string
  variables?: Record<string, string>
  concurrency: number
  total: number
  queued: number
  dialing?: number
  earlyMediaProbe: number
  connected: number
  done?: number
  failed?: number
  canceled?: number
  skipped_opt_out?: number
  confirmed: number
  escalated: number
  filteredDuplicates: number
  filteredOptOut: number
  filteredQuiet: number
}

export interface CallSteeredEvent {
  call_id: string
  directive: string
  speak_now?: boolean
  server_ts?: number
}

export interface CallTransferEvent {
  call_id: string
  mode: 'seat' | 'duty_phone' | string
  target?: string
  reason: string
  summary?: string
  caller?: string
  customer_name?: string
  server_ts?: number
}

export interface CallItem {
  id: string
  tenantId: string
  entryId?: string
  entry_id?: string
  customerName?: string
  customer_name?: string
  entryName?: string
  entry_name?: string
  direction: 'inbound' | 'outbound'
  caller: string
  callee: string
  durationSec: number
  status: 'dialing' | 'active' | 'ended'
  sealStatus: 'verified' | 'tampered' | 'pending'
  tamperSeq?: number
  tamperReason?: string
  watermarkPayload: string
  gateState: GateState
  protectedMeta?: string
  tags?: string[]
  added_tags?: string[]
  utterances: UtteranceItem[]
  records: RecordFieldItem[]
}

export interface AuditItem {
  id: string
  seq: number
  actor: string
  role: UserRole
  action: string
  target: string
  authFactor: string
  summary: string
  rowHash: string
  createdAt: string
}

export interface TenantItem {
  id: string
  name: string
  shortCode: string
  pack: string
  tier: 'standard' | 'flagship'
  status: 'active' | 'suspended' | 'expired'
  maxDevices: number
  vdiSlots: number
  maxSeats: number
  maxLines: number
  cpsLimit: number
  balanceMicros: number
  frozenMicros: number
  autoLimitOnExpiry: boolean
  certExpiresAt: string
}

export interface SipLadderStep {
  seq: number
  ts: string
  src: string
  dst: string
  method: string
  code: string
  rttMs: number
}

export interface DiagLogEntry {
  time_utc: string
  level: 'info' | 'warn' | 'error'
  source?: string
  message: string
  attrs?: Record<string, string>
}

export interface DiagProbeResult {
  name: string
  status: 'ok' | 'warn' | 'critical'
  latency_ms: number
  error_code?: string
  detail: string
}

export interface DiagIncident {
  tenant_id?: string
  id: string
  fingerprint: string
  source: string
  severity: 'info' | 'warn' | 'critical'
  status: 'open' | 'acked' | 'resolved'
  component: string
  error_code: string
  summary: string
  detail: string
  logs: DiagLogEntry[]
  client_ip: string
  node_or_host: string
  device_id: string
  device_kind: string
  fp_prefix: string
  user_id?: string
  occurrences: number
  dispatched_at?: string
  dsbot_pending?: boolean
  thread_key?: string
  first_seen_at: string
  last_seen_at: string
  acked_at?: string
  acked_by?: string
  resolved_at?: string
}

export interface DiagIncidentsResponse {
  incidents: DiagIncident[]
  probes: DiagProbeResult[]
  diag_group_id?: string
  last_checked_at?: string
  silenced_until?: string
}

export interface DiagSilenceResponse {
  silenced: boolean
  silenced_until: string
  minutes: number
}

export interface DiagAckResponse {
  incident: DiagIncident
  status: 'acked' | 'resolved'
}

export interface DiagReportResponse {
  accepted: boolean
  incident_id?: string
  fingerprint?: string
  occurrences?: number
  dispatched?: boolean
}

export interface DiagRunResponse {
  probes: DiagProbeResult[]
  checked_at: string
  diag_group_id?: string
  critical_count?: number
  warn_count?: number
}

export interface LoopbackTicketResponse {
  ticket: string
  expires_in: number
}

export interface CallDialResponse {
  call_id: string
  status: string
}

export type DialectMode = 'mandarin_clear' | 'match_dialect' | 'escalate_heavy'

export type AmbientKind = 'none' | 'hall_soft' | 'office_desk' | 'room_warm'

export type IMPolicy = 'off' | 'urgent_only' | 'actionable' | 'all'

export interface DeptItem {
  id: string
  tenant_id?: string
  code: string
  name: string
  seat_name: string
  seat_role: string
  persona: string
  greeting: string
  dialect_mode: DialectMode
  hotwords: string[]
  voice_id: string
  ambient_kind: AmbientKind
  ambient_db: number
  kb_id: string
  group_id: string
  im_policy: IMPolicy
  max_inbound: number
  max_outbound: number
  priority: number
  enabled: boolean
  created_at?: string
  updated_at?: string
}

export interface DeptUpsertInput {
  id?: string
  code: string
  name: string
  seat_name?: string
  seat_role?: string
  persona?: string
  greeting?: string
  dialect_mode?: DialectMode
  hotwords?: string[]
  voice_id?: string
  ambient_kind?: AmbientKind
  ambient_db?: number
  kb_id?: string
  group_id?: string
  im_policy?: IMPolicy
  max_inbound?: number
  max_outbound?: number
  priority?: number
  enabled?: boolean
}

export interface TrunkLiveStat {
  trunk_id: string
  name: string
  max_lines: number
  inbound_resv: number
  inbound_active: number
  outbound_active: number
}

export interface DeptQueueStat {
  queue_key: string
  dept_id: string
  dept_name?: string
  inbound_active: number
  outbound_active: number
  outbound_queued: number
  max_inbound?: number
  max_outbound?: number
  paused: boolean
  priority: number
  originated?: number
  failed?: number
}

export interface LiveCallItem {
  call_id: string
  entry_id?: string
  direction: 'inbound' | 'outbound'
  dept_id?: string
  dept_name?: string
  seat_name?: string
  customer_name?: string
  phone: string
  purpose?: string
  started_at?: string
  duration_sec: number
  tags?: string[]
  added_tags?: string[]
  candidate_tags?: string[]
  last_utterances?: UtteranceItem[]
  guard_hits?: number
  needs_attention?: boolean
}

export interface QueuesLiveSnapshot {
  trunks: TrunkLiveStat[]
  queues: DeptQueueStat[]
  active_calls: LiveCallItem[]
  server_ts?: number
}

export type TagKind = 'preset' | 'candidate'

export type TagActorKind = 'postcall_auto' | 'rule_signal' | 'dsbot_im' | 'manual' | 'tag_merge'

export interface TagDefItem {
  id: string
  tenant_id?: string
  dept_id: string
  code: string
  name: string
  group_code: string
  exclusive: boolean
  kind: TagKind
  color: string
  criteria: string
  auto_opt_out: boolean
  escalate_im: boolean
  hit_count: number
  enabled: boolean
  created_at?: string
  updated_at?: string
}

export interface TagReplacementItem {
  old: string
  new: string
  group_code?: string
}

export interface TagEventItem {
  id: string
  tenant_id?: string
  entry_id: string
  call_id?: string
  dept_id?: string
  actor_kind: TagActorKind | string
  actor_name?: string
  added_tags: string[]
  replaced_tags: TagReplacementItem[]
  removed_tags: string[]
  after_tags: string[]
  utterance_seq?: number | null
  quote?: string
  reason?: string
  created_at: string
}

export interface EntryItem {
  id: string
  tenant_id?: string
  name: string
  phone: string
  tags: string[] | string
  locked_tags?: string[]
  opt_out?: boolean
  notes?: string
  created_at?: string
  updated_at?: string
}

export interface EntryTagsPayload {
  entry_id: string
  entry_name?: string
  phone?: string
  tags: string[]
  locked_tags: string[]
  opt_out?: boolean
  events: TagEventItem[]
}

export interface EntryTagsUpdateInput {
  add_tags?: string[]
  remove_tags?: string[]
  lock_tags?: string[]
  unlock_tags?: string[]
  reason?: string
}

export interface TagUpsertInput {
  id?: string
  dept_id?: string
  code?: string
  name: string
  group_code?: string
  exclusive?: boolean
  kind?: TagKind
  color?: string
  criteria?: string
  auto_opt_out?: boolean
  escalate_im?: boolean
  enabled?: boolean
}

export interface TagPromoteInput {
  dept_id?: string
  name?: string
  group_code?: string
  exclusive?: boolean
  color?: string
  criteria?: string
  auto_opt_out?: boolean
  escalate_im?: boolean
}

export interface CallTaggedEvent {
  call_id?: string
  entry_id?: string
  phone?: string
  tags?: string[]
  added_tags?: string[]
  replaced_tags?: TagReplacementItem[]
  candidate_tags?: string[]
  auto_opted_out?: boolean
  server_ts?: number
}
