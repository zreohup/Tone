package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
)

// Canonical 25 error codes (plus PoP clock skew / lock / transport subcodes) anchored in specs/04-api-dsbot.md.
const (
	ErrCodeDeviceEnrollmentRequired   = "device_enrollment_required"
	ErrCodeInvalidCredentials         = "invalid_credentials"
	ErrCodeAccountTempLocked          = "account_temp_locked"
	ErrCodeSessionRevoked             = "session_revoked"
	ErrCodePoPSignatureInvalid        = "pop_signature_invalid"
	ErrCodePoPReplayDetected          = "pop_replay_detected"
	ErrCodePoPClockSkew               = "pop_clock_skew"
	ErrCodeInsufficientFunds          = "insufficient_funds"
	ErrCodeDesktopClientRequired      = "desktop_client_required"
	ErrCodePasswordChangeRequired     = "password_change_required"
	ErrCodeDeviceQuotaExceeded        = "device_quota_exceeded"
	ErrCodeDeviceRevoked              = "device_revoked"
	ErrCodeVDIPoolDisabledOnCloud     = "vdi_pool_disabled_on_cloud"
	ErrCodeManagedByCloudGateway      = "managed_by_cloud_gateway"
	ErrCodeRoomAccessDenied           = "room_access_denied"
	ErrCodeTenantPrivacyProtected     = "tenant_privacy_protected"
	ErrCodeComplianceApprovalRequired = "compliance_approval_required"
	ErrCodeLicenseOutboundRestricted  = "license_outbound_restricted"
	ErrCodeMCPApprovalRequired        = "mcp_approval_required"
	ErrCodeStreamKeyEvicted           = "stream_key_evicted"
	ErrCodeAlreadyBootstrapped        = "already_bootstrapped"
	ErrCodeVDISlotBusy                = "vdi_slot_busy"
	ErrCodeScheduleRankLocked         = "schedule_rank_locked"
	ErrCodeLastOrgAdminProtected      = "last_org_admin_protected"
	ErrCodeRightChannelEvidenceReq    = "right_channel_evidence_required"
	ErrCodeSeatLimitReached           = "seat_limit_reached"
	ErrCodeAudioRateFrozen            = "audio_rate_frozen"
	ErrCodeConflict                   = "conflict"

	ErrCodeBadRequest    = "bad_request"
	ErrCodeForbidden     = "forbidden"
	ErrCodeNotFound      = "not_found"
	ErrCodeInternalError = "internal_error"
)

// CanonicalErrorCodes lists the 25 primary canonical error codes in specs/04-api-dsbot.md.
var CanonicalErrorCodes = []string{
	ErrCodeDeviceEnrollmentRequired,
	ErrCodeInvalidCredentials,
	ErrCodeSessionRevoked,
	ErrCodePoPSignatureInvalid,
	ErrCodePoPReplayDetected,
	ErrCodeInsufficientFunds,
	ErrCodeDesktopClientRequired,
	ErrCodePasswordChangeRequired,
	ErrCodeDeviceQuotaExceeded,
	ErrCodeDeviceRevoked,
	ErrCodeVDIPoolDisabledOnCloud,
	ErrCodeManagedByCloudGateway,
	ErrCodeRoomAccessDenied,
	ErrCodeTenantPrivacyProtected,
	ErrCodeComplianceApprovalRequired,
	ErrCodeLicenseOutboundRestricted,
	ErrCodeMCPApprovalRequired,
	ErrCodeStreamKeyEvicted,
	ErrCodeAlreadyBootstrapped,
	ErrCodeVDISlotBusy,
	ErrCodeScheduleRankLocked,
	ErrCodeLastOrgAdminProtected,
	ErrCodeRightChannelEvidenceReq,
	ErrCodeSeatLimitReached,
	ErrCodeAudioRateFrozen,
}

type reqIDCtxKey struct{}

// ErrorBody is the canonical error wire payload.
type ErrorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

// ErrorEnvelope wraps ErrorBody under {"error": ...}.
type ErrorEnvelope struct {
	Error ErrorBody `json:"error"`
}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req_0000000000000000"
	}
	return "req_" + hex.EncodeToString(b[:])
}

func withRequestID(ctx context.Context, rid string) context.Context {
	return context.WithValue(ctx, reqIDCtxKey{}, rid)
}

// RequestIDFromContext extracts the request_id assigned by requestIDMiddleware.
func RequestIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(reqIDCtxKey{}).(string); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return newRequestID()
}

func writeError(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	rid := ""
	if r != nil {
		rid = RequestIDFromContext(r.Context())
	} else {
		rid = newRequestID()
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-ID", rid)
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	if err := enc.Encode(ErrorEnvelope{
		Error: ErrorBody{
			Code:      code,
			Message:   msg,
			RequestID: rid,
		},
	}); err != nil {
		return
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v == nil {
		return
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return
	}
}
