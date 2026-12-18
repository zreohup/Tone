package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/crypto/argon2"

	"tone/internal/store"
)

// Canonical five RBAC roles across PG17, Go, and UI.
const (
	RoleSuperAdmin = "super_admin"
	RoleOrgAdmin   = "org_admin"
	RoleSupervisor = "supervisor"
	RoleAgent      = "agent"
	RoleAuditor    = "auditor"
)

// Client carrier channels.
const (
	CarrierDesktop      = "desktop"
	CarrierOpsWeb       = "ops_web"
	CarrierEmergencyWeb = "emergency_web"
)

// Permission identifies an RBAC capability gate.
type Permission string

const (
	PermTenantManage        Permission = "tenant:manage"
	PermLicenseSign         Permission = "license:sign"
	PermLicenseImport       Permission = "license:import"
	PermLicenseRead         Permission = "license:read"
	PermMemberManage        Permission = "member:manage"
	PermDeviceManage        Permission = "device:manage"
	PermDSBotProvider       Permission = "dsbot:provider"
	PermRouteManage         Permission = "route:manage"
	PermGuardUrgent         Permission = "guard:urgent"
	PermMCPApprove          Permission = "mcp:approve"
	PermAudioExport         Permission = "audio:export"
	PermAudioStream         Permission = "audio:stream"
	PermAudioUnarchivedSelf Permission = "audio:unarchived_self"
	PermTroubleshootGrant   Permission = "troubleshoot:grant"
	PermSoftphonePickup     Permission = "softphone:pickup"
	PermAuditExport         Permission = "audit:export"
)

// Canonical 25 error codes (plus auxiliary auth/tls subtypes).
const (
	CodeDeviceEnrollmentRequired   = "device_enrollment_required"
	CodeInvalidCredentials         = "invalid_credentials"
	CodeSessionRevoked             = "session_revoked"
	CodePoPSignatureInvalid        = "pop_signature_invalid"
	CodePoPReplayDetected          = "pop_replay_detected"
	CodePoPClockSkew               = "pop_clock_skew"
	CodeInsufficientFunds          = "insufficient_funds"
	CodeDesktopClientRequired      = "desktop_client_required"
	CodePasswordChangeRequired     = "password_change_required"
	CodeDeviceQuotaExceeded        = "device_quota_exceeded"
	CodeDeviceRevoked              = "device_revoked"
	CodeVDIPoolDisabledOnCloud     = "vdi_pool_disabled_on_cloud"
	CodeManagedByCloudGateway      = "managed_by_cloud_gateway"
	CodeRoomAccessDenied           = "room_access_denied"
	CodeTenantPrivacyProtected     = "tenant_privacy_protected"
	CodeComplianceApprovalRequired = "compliance_approval_required"
	CodeLicenseOutboundRestricted  = "license_outbound_restricted"
	CodeMCPApprovalRequired        = "mcp_approval_required"
	CodeStreamKeyEvicted           = "stream_key_evicted"
	CodeAlreadyBootstrapped        = "already_bootstrapped"
	CodeVDISlotBusy                = "vdi_slot_busy"
	CodeScheduleRankLocked         = "schedule_rank_locked"
	CodeLastOrgAdminProtected      = "last_org_admin_protected"
	CodeRightChannelEvidence       = "right_channel_evidence_required"
	CodeSeatLimitReached           = "seat_limit_reached"
	CodeAudioRateFrozen            = "audio_rate_frozen"
	CodeAccountTempLocked          = "account_temp_locked"
	CodeTLSPinMismatch             = "tls_pin_mismatch"
	CodeStandbyQueued              = "standby_queued"
)

var canonicalErrorStatuses = map[string]int{
	CodeDeviceEnrollmentRequired:   http.StatusAccepted,
	CodeInvalidCredentials:         http.StatusUnauthorized,
	CodeSessionRevoked:             http.StatusUnauthorized,
	CodePoPSignatureInvalid:        http.StatusUnauthorized,
	CodePoPReplayDetected:          http.StatusUnauthorized,
	CodeInsufficientFunds:          http.StatusPaymentRequired,
	CodeDesktopClientRequired:      http.StatusForbidden,
	CodePasswordChangeRequired:     http.StatusForbidden,
	CodeDeviceQuotaExceeded:        http.StatusForbidden,
	CodeDeviceRevoked:              http.StatusForbidden,
	CodeVDIPoolDisabledOnCloud:     http.StatusForbidden,
	CodeManagedByCloudGateway:      http.StatusForbidden,
	CodeRoomAccessDenied:           http.StatusForbidden,
	CodeTenantPrivacyProtected:     http.StatusForbidden,
	CodeComplianceApprovalRequired: http.StatusForbidden,
	CodeLicenseOutboundRestricted:  http.StatusForbidden,
	CodeMCPApprovalRequired:        http.StatusForbidden,
	CodeStreamKeyEvicted:           http.StatusForbidden,
	CodeAlreadyBootstrapped:        http.StatusConflict,
	CodeVDISlotBusy:                http.StatusConflict,
	CodeScheduleRankLocked:         http.StatusConflict,
	CodeLastOrgAdminProtected:      http.StatusConflict,
	CodeRightChannelEvidence:       http.StatusUnprocessableEntity,
	CodeSeatLimitReached:           http.StatusTooManyRequests,
	CodeAudioRateFrozen:            http.StatusTooManyRequests,
}

var auxErrorStatuses = map[string]int{
	CodePoPClockSkew:      http.StatusUnauthorized,
	CodeAccountTempLocked: http.StatusLocked,
	CodeTLSPinMismatch:    http.StatusBadGateway,
	CodeStandbyQueued:     http.StatusAccepted,
}

// CanonicalErrorCodes returns a copy of the frozen 25-entry canonical error code map.
func CanonicalErrorCodes() map[string]int {
	out := make(map[string]int, len(canonicalErrorStatuses))
	for k, v := range canonicalErrorStatuses {
		out[k] = v
	}
	return out
}

// HTTPStatusForCode resolves the HTTP status for any canonical or auxiliary code.
func HTTPStatusForCode(code string) int {
	if st, ok := canonicalErrorStatuses[code]; ok {
		return st
	}
	if st, ok := auxErrorStatuses[code]; ok {
		return st
	}
	return http.StatusInternalServerError
}

// DomainError represents a typed API/domain error carrying canonical code and HTTP status.
type DomainError struct {
	HTTPStatus int    `json:"status"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	Cause      error  `json:"-"`
}

func (e *DomainError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return e.Code
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *DomainError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// NewDomainError builds a DomainError from a canonical code.
func NewDomainError(code, msg string) *DomainError {
	return &DomainError{
		HTTPStatus: HTTPStatusForCode(code),
		Code:       code,
		Message:    msg,
	}
}

// WrapDomainError wraps an underlying error with a canonical code.
func WrapDomainError(code, msg string, cause error) *DomainError {
	return &DomainError{
		HTTPStatus: HTTPStatusForCode(code),
		Code:       code,
		Message:    msg,
		Cause:      cause,
	}
}

// HasCode reports whether err or any wrapped error matches the canonical code.
func HasCode(err error, code string) bool {
	var de *DomainError
	if errors.As(err, &de) {
		return de.Code == code
	}
	return false
}

// MapStoreError translates store sentinel errors into canonical DomainErrors.
func MapStoreError(err error) *DomainError {
	if err == nil {
		return nil
	}
	var de *DomainError
	if errors.As(err, &de) {
		return de
	}
	switch {
	case errors.Is(err, store.ErrVDISlotBusy):
		return WrapDomainError(CodeVDISlotBusy, "vdi slot holds active session", err)
	case errors.Is(err, store.ErrDeviceQuota):
		return WrapDomainError(CodeDeviceQuotaExceeded, "device quota exceeded", err)
	case errors.Is(err, store.ErrDeviceRevoked):
		return WrapDomainError(CodeDeviceRevoked, "device is revoked", err)
	case errors.Is(err, store.ErrLastOrgAdmin):
		return WrapDomainError(CodeLastOrgAdminProtected, "last active org_admin cannot be removed", err)
	case errors.Is(err, store.ErrInsufficientFunds):
		return WrapDomainError(CodeInsufficientFunds, "insufficient tenant balance", err)
	case errors.Is(err, store.ErrAlreadyBootstrapped):
		return WrapDomainError(CodeAlreadyBootstrapped, "tenant already bootstrapped", err)
	case errors.Is(err, store.ErrRankLocked):
		return WrapDomainError(CodeScheduleRankLocked, "schedule locked by higher source_rank", err)
	case errors.Is(err, store.ErrLeftChannelEvidence):
		return WrapDomainError(CodeRightChannelEvidence, "right channel customer audio evidence required", err)
	default:
		return WrapDomainError("internal_error", err.Error(), err)
	}
}

// ValidRole returns true iff role is one of the 5 canonical RBAC roles.
func ValidRole(role string) bool {
	switch role {
	case RoleSuperAdmin, RoleOrgAdmin, RoleSupervisor, RoleAgent, RoleAuditor:
		return true
	default:
		return false
	}
}

// CanUseCarrier checks whether role is permitted on carrier (desktop, ops_web, emergency_web)
// for the given deployment edition (onprem or cloud).
func CanUseCarrier(role, edition, carrier string) error {
	if !ValidRole(role) {
		return NewDomainError(CodeInvalidCredentials, "unknown role")
	}
	if edition == "onprem" && role == RoleSuperAdmin {
		return NewDomainError(CodeInvalidCredentials, "super_admin is disabled in onprem edition")
	}
	switch carrier {
	case CarrierDesktop:
		if role == RoleSuperAdmin {
			return NewDomainError(CodeDesktopClientRequired, "super_admin uses ops web console")
		}
		return nil
	case CarrierOpsWeb:
		if role != RoleSuperAdmin || edition != "cloud" {
			return NewDomainError(CodeDesktopClientRequired, "desktop client required for this role")
		}
		return nil
	case CarrierEmergencyWeb:
		if edition != "onprem" || (role != RoleOrgAdmin && role != RoleAuditor) {
			return NewDomainError(CodeDesktopClientRequired, "desktop client required for this role")
		}
		return nil
	default:
		return NewDomainError(CodeDesktopClientRequired, "unsupported client carrier")
	}
}

// HasPermission evaluates the static 5-role capability matrix from SPEC.md section 1.3.
func HasPermission(role, edition string, perm Permission) bool {
	if !ValidRole(role) {
		return false
	}
	if edition == "onprem" && role == RoleSuperAdmin {
		return false
	}
	switch perm {
	case PermTenantManage, PermLicenseSign, PermTroubleshootGrant:
		return role == RoleSuperAdmin
	case PermLicenseImport:
		return role == RoleOrgAdmin && edition == "onprem"
	case PermLicenseRead:
		return role == RoleSuperAdmin || role == RoleOrgAdmin || role == RoleSupervisor || role == RoleAuditor
	case PermMemberManage, PermDeviceManage:
		return role == RoleOrgAdmin
	case PermDSBotProvider:
		return role == RoleOrgAdmin && edition == "onprem"
	case PermRouteManage:
		return role == RoleOrgAdmin || role == RoleSupervisor
	case PermGuardUrgent, PermMCPApprove:
		return role == RoleOrgAdmin || role == RoleSupervisor
	case PermAudioExport, PermAuditExport:
		return role == RoleSupervisor || role == RoleAuditor
	case PermAudioStream:
		return role == RoleSupervisor || role == RoleAuditor
	case PermAudioUnarchivedSelf:
		return role == RoleAgent || role == RoleSupervisor || role == RoleAuditor
	case PermSoftphonePickup:
		return role == RoleAgent || role == RoleSupervisor || role == RoleOrgAdmin
	default:
		return false
	}
}

// EnforcePermission checks role permission and emits the canonical 403 DomainError on denial.
func EnforcePermission(role, edition string, perm Permission) error {
	if HasPermission(role, edition, perm) {
		return nil
	}
	if perm == PermDSBotProvider && role == RoleOrgAdmin && edition == "cloud" {
		return NewDomainError(CodeManagedByCloudGateway, "model source managed by cloud gateway")
	}
	if perm == PermAudioStream && role == RoleSuperAdmin {
		return NewDomainError(CodeTenantPrivacyProtected, "tenant audio requires troubleshoot grant")
	}
	if perm == PermMCPApprove {
		return NewDomainError(CodeMCPApprovalRequired, "supervisor approval required")
	}
	return NewDomainError(CodeDesktopClientRequired, fmt.Sprintf("role %s lacks permission %s", role, perm))
}

// Argon2id parameters mandated by Lane A spec.
const (
	ArgonMemoryKiB uint32 = 65536
	ArgonTime      uint32 = 3
	ArgonThreads   uint8  = 4
	ArgonKeyLen    uint32 = 32
	ArgonSaltLen          = 16
)

// ValidatePasswordComplexity enforces >=10 chars and >=3 character classes.
func ValidatePasswordComplexity(password string) error {
	runes := []rune(password)
	if len(runes) < 10 {
		return NewDomainError(CodeInvalidCredentials, "password must be at least 10 characters")
	}
	var hasUpper, hasLower, hasDigit, hasSymbol bool
	for _, r := range runes {
		switch {
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsLower(r):
			hasLower = true
		case unicode.IsDigit(r):
			hasDigit = true
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			hasSymbol = true
		}
	}
	classes := 0
	for _, ok := range []bool{hasUpper, hasLower, hasDigit, hasSymbol} {
		if ok {
			classes++
		}
	}
	if classes < 3 {
		return NewDomainError(CodeInvalidCredentials, "password must include at least 3 character classes")
	}
	return nil
}

// HashPassword validates password complexity and encodes an Argon2id PHC hash.
func HashPassword(plain string) (string, error) {
	if err := ValidatePasswordComplexity(plain); err != nil {
		return "", err
	}
	return HashArgon2id(plain)
}

// HashArgon2id hashes a secret (password or shift PIN) with Argon2id (m=65536, t=3, p=4).
func HashArgon2id(secret string) (string, error) {
	if secret == "" {
		return "", NewDomainError(CodeInvalidCredentials, "empty secret")
	}
	salt := make([]byte, ArgonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate argon2id salt: %w", err)
	}
	digest := argon2.IDKey([]byte(secret), salt, ArgonTime, ArgonMemoryKiB, ArgonThreads, ArgonKeyLen)
	defer clear(digest)
	b64Salt := base64.RawStdEncoding.EncodeToString(salt)
	b64Hash := base64.RawStdEncoding.EncodeToString(digest)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, ArgonMemoryKiB, ArgonTime, ArgonThreads, b64Salt, b64Hash), nil
}

// VerifyArgon2id verifies secret against a PHC-encoded Argon2id hash in constant time.
func VerifyArgon2id(secret, encoded string) (bool, error) {
	if secret == "" || encoded == "" {
		return false, nil
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, fmt.Errorf("invalid argon2id hash format")
	}
	if !strings.HasPrefix(parts[2], "v=") {
		return false, fmt.Errorf("missing argon2id version")
	}
	ver, err := strconv.Atoi(strings.TrimPrefix(parts[2], "v="))
	if err != nil || ver != argon2.Version {
		return false, fmt.Errorf("unsupported argon2id version")
	}
	var mem, iter uint32
	var par uint8
	for _, kv := range strings.Split(parts[3], ",") {
		pair := strings.SplitN(kv, "=", 2)
		if len(pair) != 2 {
			return false, fmt.Errorf("malformed argon2id param %q", kv)
		}
		v, pErr := strconv.ParseUint(pair[1], 10, 32)
		if pErr != nil {
			return false, fmt.Errorf("invalid argon2id param %q: %w", kv, pErr)
		}
		switch pair[0] {
		case "m":
			mem = uint32(v)
		case "t":
			iter = uint32(v)
		case "p":
			par = uint8(v)
		}
	}
	if mem == 0 || iter == 0 || par == 0 {
		return false, fmt.Errorf("incomplete argon2id parameters")
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, fmt.Errorf("decode argon2id salt: %w", err)
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, fmt.Errorf("decode argon2id digest: %w", err)
	}
	computed := argon2.IDKey([]byte(secret), salt, iter, mem, par, uint32(len(expected)))
	defer clear(computed)
	return subtle.ConstantTimeCompare(computed, expected) == 1, nil
}
