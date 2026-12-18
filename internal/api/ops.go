package api

import (
	"net/http"
	"strings"
)

func (p *Portal) buildOpsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/meta", p.handleMeta)
	mux.HandleFunc("/api/v1/auth/login", p.handleOpsLogin)
	mux.HandleFunc("/api/v1/auth/logout", p.requireOpsAuth(false, false, p.handleLogout))
	mux.HandleFunc("/api/v1/auth/password/change", p.requireOpsAuth(true, true, p.handlePasswordChange))
	mux.HandleFunc("/api/v1/license/status", p.requireOpsAuth(false, false, p.handleLicenseStatus))
	mux.HandleFunc("/api/v1/license/fingerprint", p.requireOpsAuth(false, false, p.handleLicenseFingerprint))
	mux.HandleFunc("/api/v1/license/import", p.requireOpsAuth(true, false, p.handleLicenseImport))
	mux.HandleFunc("/api/v1/ops/licenses/clock-grant", p.requireOpsAuth(true, false, p.handleOpsClockGrant))
	mux.HandleFunc("/api/v1/devices/status", p.requireOpsAuth(false, false, p.handleDevicesStatus))
	mux.HandleFunc("/api/v1/devices/activation-code", p.requireOpsAuth(true, false, p.handleActivationCode))
	mux.HandleFunc("/api/v1/devices/", p.requireOpsAuth(true, false, p.handleDeviceSubroute))
	mux.HandleFunc("/api/v1/trunks", p.requireOpsAuth(false, false, p.handleTrunks))
	mux.HandleFunc("/api/v1/audits", p.requireOpsAuth(false, false, p.handleAudits))
	mux.HandleFunc("/api/v1/audits/export", p.requireOpsAuth(false, false, p.handleAuditsExport))
	mux.HandleFunc("/api/v1/mcp/approvals/", p.requireOpsAuth(true, false, p.handleMCPApprovalConfirm))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "endpoint unavailable on emergency ops gateway")
	})
	return p.requestIDMiddleware(mux)
}

func (p *Portal) handleOpsLogin(w http.ResponseWriter, r *http.Request) {
	// Emergency :8081 portal strictly rejects agent & supervisor logins.
	p.handleLoginWithOptions(w, r, true)
}

func (p *Portal) requireOpsAuth(writeOp bool, allowPwdReset bool, fn func(http.ResponseWriter, *http.Request, *authCtx)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p.edition != EditionOnPrem {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "emergency ops portal is onprem only")
			return
		}
		tok := extractBearer(r)
		if tok == "" {
			writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "missing bearer token")
			return
		}
		claims, err := p.auth.VerifyJWT(r.Context(), tok)
		if err != nil {
			writeError(w, r, http.StatusUnauthorized, ErrCodeSessionRevoked, "invalid or expired token")
			return
		}
		if claims.Role == "agent" || claims.Role == "supervisor" {
			writeError(w, r, http.StatusForbidden, ErrCodeDesktopClientRequired, "agent and supervisor are barred from :8081 ops gateway")
			return
		}
		if claims.Role != "org_admin" && claims.Role != "auditor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or auditor role required")
			return
		}
		if claims.Scope == "pwd_reset_only" && !allowPwdReset {
			writeError(w, r, http.StatusForbidden, ErrCodePasswordChangeRequired, "password change required")
			return
		}

		isMutating := r.Method != http.MethodGet && r.Method != http.MethodHead
		if isMutating && claims.Role == "auditor" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "auditor is read-only on ops gateway")
			return
		}

		authFactor := "web_emergency_read"
		if isMutating || writeOp {
			factor, ok := p.auth.VerifyStepUp(r.Context(), claims.TID, claims.UID, r.Header.Get("X-Tone-StepUp"))
			if !ok {
				writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "X-Tone-StepUp MFA required for ops write")
				return
			}
			authFactor = factor
		}

		dev, rooms, uname, ulogin, status, code, ok := p.loadDeviceAndCheckVersions(r.Context(), claims)
		if !ok {
			writeError(w, r, status, code, "session revoked or invalid")
			return
		}

		var rawBody []byte
		if r.Body != nil {
			rawBody = readLimitedBody(r)
		}
		ac := &authCtx{
			Claims:       claims,
			Device:       dev,
			AllowedRooms: rooms,
			UserName:     nonEmptyOr(uname, claims.UID),
			UserLogin:    nonEmptyOr(ulogin, claims.UID),
			RawBody:      rawBody,
			AuthFactor:   nonEmptyOr(authFactor, "web_emergency_mfa"),
		}
		if strings.HasPrefix(r.URL.Path, "/api/v1/mcp/approvals/") && !strings.HasSuffix(r.URL.Path, "/confirm") {
			writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "not found")
			return
		}
		fn(w, r.WithContext(withAuthCtx(r.Context(), ac)), ac)
	}
}
