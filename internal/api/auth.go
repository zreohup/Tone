package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"vox/internal/store"
)

func readLimitedBody(r *http.Request) []byte {
	if r == nil || r.Body == nil {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return nil
	}
	return b
}

func (p *Portal) handleMeta(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"edition":        p.edition,
		"min_client_ver": p.cfg.MinClientVer,
		"brand": map[string]any{
			"name":     p.cfg.BrandName,
			"logo_url": p.cfg.BrandLogoURL,
		},
		"vdi_enabled": p.edition == EditionOnPrem,
	})
}

func (p *Portal) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	var req struct {
		BootstrapToken string `json:"bootstrap_token"`
		LicBase64      string `json:"lic_base64"`
		AdminLogin     string `json:"admin_login"`
		AdminName      string `json:"admin_name"`
		AdminPwd       string `json:"admin_pwd"`
		TOTPSecret     string `json:"totp_secret"`
		TOTPCode       string `json:"totp_code"`
	}
	if err := json.Unmarshal(readLimitedBody(r), &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid bootstrap json")
		return
	}
	cnt, err := p.store.CountUsers(r.Context(), "local")
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if cnt > 0 {
		writeError(w, r, http.StatusConflict, ErrCodeAlreadyBootstrapped, "system already bootstrapped")
		return
	}

	tokenBytes, err := os.ReadFile(p.cfg.BootstrapTokenPath)
	if err != nil {
		writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "bootstrap token unavailable")
		return
	}
	wantTok := strings.TrimSpace(string(tokenBytes))
	if wantTok == "" || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(req.BootstrapToken)), []byte(wantTok)) != 1 {
		writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "invalid bootstrap token")
		return
	}

	pwdHash, err := p.auth.HashPassword(req.AdminPwd)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}
	var totpEnc []byte
	if strings.TrimSpace(req.TOTPSecret) != "" {
		totpEnc, err = p.auth.EncryptTOTP(req.TOTPSecret)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "encrypt totp secret")
			return
		}
		if req.TOTPCode != "" && !p.auth.VerifyTOTP(totpEnc, req.TOTPCode) {
			writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "invalid totp code")
			return
		}
	}

	lic := store.License{
		SerialNo:   "lic_boot_" + hex.EncodeToString([]byte(wantTok[:minInt(4, len(wantTok))])),
		Profile:    "baremetal",
		MaxDevices: 20,
		MaxSeats:   10,
		MaxLines:   30,
		Packs:      []string{"default"},
	}
	if strings.TrimSpace(req.LicBase64) != "" {
		parsedLic, lErr := p.licenses.Parse("local", req.LicBase64)
		if lErr != nil {
			writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, lErr.Error())
			return
		}
		lic = parsedLic
	}

	if err := p.store.BootstrapFirstAdmin(r.Context(), "local", store.User{
		Login:         strings.TrimSpace(req.AdminLogin),
		Name:          nonEmptyOr(req.AdminName, req.AdminLogin),
		PwdHash:       pwdHash,
		TOTPEnc:       totpEnc,
		MustChangePwd: false,
	}, lic); err != nil {
		if errors.Is(err, store.ErrAlreadyBootstrapped) {
			writeError(w, r, http.StatusConflict, ErrCodeAlreadyBootstrapped, "system already bootstrapped")
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if rmErr := os.Remove(p.cfg.BootstrapTokenPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "failed to burn bootstrap token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bootstrapped": true, "tenant_id": "local"})
}

func (p *Portal) handleLogin(w http.ResponseWriter, r *http.Request) {
	p.handleLoginWithOptions(w, r, false)
}

func (p *Portal) handleLoginWithOptions(w http.ResponseWriter, r *http.Request, opsOnly bool) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	var req struct {
		TenantCode      string `json:"tenant_code"`
		Login           string `json:"login"`
		PasswordOrSSO   string `json:"password_or_sso_code"`
		Password        string `json:"password"`
		TOTPCode        string `json:"totp_code"`
		ClientMode      string `json:"client_mode"`
		DevicePubDERB64 string `json:"device_pub_der_b64"`
		FPSHA256Hex     string `json:"fp_sha256_hex"`
		Challenge       string `json:"challenge"`
		ChallengeSigB64 string `json:"challenge_sig_b64"`
		ShiftPIN        string `json:"shift_pin_optional"`
	}
	if err := json.Unmarshal(readLimitedBody(r), &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid login json")
		return
	}
	tc := nonEmptyOr(req.TenantCode, "local")
	secret := nonEmptyOr(req.PasswordOrSSO, req.Password)

	cand, err := p.store.AuthLookup(r.Context(), tc, req.Login)
	if err != nil {
		writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "invalid credentials")
		return
	}
	if cand.TenantStatus != "active" {
		writeError(w, r, http.StatusUnauthorized, ErrCodeSessionRevoked, "tenant suspended")
		return
	}
	if cand.Status == "locked" && cand.LockedUntil != nil && p.nowFn().UTC().Before(*cand.LockedUntil) {
		writeError(w, r, http.StatusUnauthorized, ErrCodeAccountTempLocked, "account temporarily locked")
		return
	}
	if cand.Status == "disabled" {
		writeError(w, r, http.StatusUnauthorized, ErrCodeSessionRevoked, "account disabled")
		return
	}

	isWebSession := strings.EqualFold(strings.TrimSpace(req.ClientMode), "web_session")
	if (opsOnly || isWebSession || isWebClientRequest(r)) && (cand.Role == "agent" || cand.Role == "supervisor") {
		writeError(w, r, http.StatusForbidden, ErrCodeDesktopClientRequired, "desktop voxapp client required for agent and supervisor")
		return
	}
	if opsOnly && cand.Role != "org_admin" && cand.Role != "auditor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "only org_admin or auditor allowed on ops portal")
		return
	}
	if isWebSession && cand.Role != "super_admin" && cand.Role != "org_admin" && cand.Role != "auditor" {
		writeError(w, r, http.StatusForbidden, ErrCodeDesktopClientRequired, "web_session only allowed for admin or auditor roles")
		return
	}

	pwdOK := cand.PwdHash != "" && p.auth.VerifyPassword(secret, cand.PwdHash)
	totpOK := true
	if len(cand.TOTPEnc) > 0 {
		totpOK = p.auth.VerifyTOTP(cand.TOTPEnc, req.TOTPCode)
	}
	if !pwdOK || !totpOK {
		cnt, _ := p.store.RecordAuthFailure(r.Context(), cand.TenantID, cand.UserID, 900)
		if cnt >= 5 {
			writeError(w, r, http.StatusUnauthorized, ErrCodeAccountTempLocked, "too many failed login attempts")
			return
		}
		writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "invalid credentials")
		return
	}

	var matchedDev store.Device
	var pubDER []byte
	var jkt string
	if isWebSession {
		pubDER = decodeB64Any(req.DevicePubDERB64)
		if len(pubDER) == 0 {
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, "web_session requires ECDSA P-256 public key")
			return
		}
		sum := sha256.Sum256(pubDER)
		fpHex := strings.TrimSpace(req.FPSHA256Hex)
		if fpHex == "" {
			fpHex = hex.EncodeToString(sum[:])
		}
		ch := tc + "|" + strings.TrimSpace(req.Login) + "|" + fpHex
		if strings.TrimSpace(req.ChallengeSigB64) == "" {
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, "web_session challenge signature required")
			return
		}
		if cErr := p.auth.VerifyChallengeSig(pubDER, ch, req.ChallengeSigB64); cErr != nil {
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, "web_session challenge signature invalid")
			return
		}
		var webRnd [8]byte
		_, _ = rand.Read(webRnd[:])
		webDevID := "web_" + hex.EncodeToString(webRnd[:])
		matchedDev = store.Device{
			ID:       webDevID,
			TenantID: cand.TenantID,
			Kind:     "web_session",
			Status:   "active",
			SessVer:  1,
			PubKey:   pubDER,
		}
		jkt = base64.RawURLEncoding.EncodeToString(sum[:])
		if p.kv != nil {
			_ = p.kv.Set(r.Context(), "vox:websess:"+cand.TenantID+":"+webDevID, base64.StdEncoding.EncodeToString(pubDER), 8*time.Hour)
		}
	} else if !opsOnly {
		pubDER = decodeB64Any(req.DevicePubDERB64)
		fpBytes, _ := hex.DecodeString(strings.TrimSpace(req.FPSHA256Hex))
		devs, dErr := p.store.ListDevices(r.Context(), cand.TenantID)
		if dErr != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, dErr.Error())
			return
		}
		for _, d := range devs {
			if (len(pubDER) > 0 && subtle.ConstantTimeCompare(d.PubKey, pubDER) == 1) ||
				(len(fpBytes) > 0 && subtle.ConstantTimeCompare(d.FPSHA256, fpBytes) == 1) {
				matchedDev = d
				break
			}
		}
		if matchedDev.ID == "" || matchedDev.Status == "pending" {
			writeError(w, r, http.StatusAccepted, ErrCodeDeviceEnrollmentRequired, "device enrollment required")
			return
		}
		if matchedDev.Status == "revoked" {
			writeError(w, r, http.StatusForbidden, ErrCodeDeviceRevoked, "device revoked")
			return
		}
		fpHex := strings.TrimSpace(req.FPSHA256Hex)
		if fpHex == "" && len(matchedDev.FPSHA256) > 0 {
			fpHex = hex.EncodeToString(matchedDev.FPSHA256)
		}
		ch := tc + "|" + strings.TrimSpace(req.Login) + "|" + fpHex
		if strings.TrimSpace(req.ChallengeSigB64) == "" {
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, "device challenge signature required")
			return
		}
		if cErr := p.auth.VerifyChallengeSig(matchedDev.PubKey, ch, req.ChallengeSigB64); cErr != nil {
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, "device challenge signature invalid")
			return
		}
		sum := sha256.Sum256(matchedDev.PubKey)
		jkt = base64.RawURLEncoding.EncodeToString(sum[:])
	}

	scope := "full"
	if cand.MustChangePwd {
		scope = "pwd_reset_only"
	}

	// Bind device session if physical/vdi device present.
	rtRaw := make([]byte, 32)
	_, _ = rand.Read(rtRaw)
	rtSum := sha256.Sum256(rtRaw)
	if matchedDev.ID != "" && !isWebSession {
		newSessVer, bErr := p.store.BindDeviceSession(r.Context(), cand.TenantID, matchedDev.ID, cand.UserID, rtSum[:], clientIPFromRequest(r))
		if bErr != nil {
			if errors.Is(bErr, store.ErrDeviceRevoked) {
				writeError(w, r, http.StatusForbidden, ErrCodeDeviceRevoked, "device revoked")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, bErr.Error())
			return
		}
		matchedDev.SessVer = newSessVer
		if req.ShiftPIN != "" {
			_ = p.seats.SetUnlockPIN(r.Context(), cand.TenantID, matchedDev.ID, cand.UserID, req.ShiftPIN, 12*time.Hour)
		}
	}

	toks, err := p.auth.IssueTokens(r.Context(), cand, matchedDev, jkt, scope)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if p.kv != nil {
		_ = p.kv.Set(r.Context(), "vox:uver:"+cand.TenantID+":"+cand.UserID, fmt.Sprintf("%d:%s", cand.AuthVer, cand.Status), 30*time.Second)
		_ = p.kv.Set(r.Context(), "vox:ulogin:"+cand.TenantID+":"+cand.UserID, strings.TrimSpace(req.Login), 24*time.Hour)
		if matchedDev.ID != "" {
			_ = p.kv.Set(r.Context(), "vox:dver:"+cand.TenantID+":"+matchedDev.ID, fmt.Sprintf("%d", matchedDev.SessVer), 30*time.Second)
		}
		_ = p.kv.Set(r.Context(), "vox:tstatus:"+cand.TenantID, cand.TenantStatus, 30*time.Second)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  toks.AccessToken,
		"refresh_token": toks.RefreshToken,
		"expires_in":    toks.ExpiresIn,
		"scope":         scope,
		"user": map[string]any{
			"id":              cand.UserID,
			"tenant_id":       cand.TenantID,
			"name":            cand.UserName,
			"role":            cand.Role,
			"must_change_pwd": cand.MustChangePwd,
			"allowed_rooms":   cand.AllowedRooms,
		},
		"device": map[string]any{
			"id":   matchedDev.ID,
			"kind": matchedDev.Kind,
		},
	})
}

func (p *Portal) handleUnlock(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	var req struct {
		CredentialKind string `json:"credential_kind"`
		Secret         string `json:"secret"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid unlock json")
		return
	}

	verified := false
	switch strings.ToLower(strings.TrimSpace(req.CredentialKind)) {
	case "password":
		if p.store != nil {
			users, err := p.store.ListUsers(r.Context(), ac.Claims.TID, store.UserFilter{Limit: 500})
			if err == nil {
				for _, u := range users {
					if u.ID == ac.Claims.UID {
						verified = u.PwdHash != "" && p.auth.VerifyPassword(req.Secret, u.PwdHash)
						break
					}
				}
			}
		} else if p.kv != nil {
			if hash, ok, _ := p.kv.Get(r.Context(), "vox:upwd:"+ac.Claims.TID+":"+ac.Claims.UID); ok {
				verified = p.auth.VerifyPassword(req.Secret, hash)
			}
		}
	case "shift_pin":
		ok, err := p.seats.VerifyUnlockPIN(r.Context(), ac.Claims.TID, ac.Claims.DID, ac.Claims.UID, req.Secret)
		verified = err == nil && ok
	case "sso_ticket":
		ticket := strings.TrimSpace(req.Secret)
		if ticket != "" && p.kv != nil {
			key := "vox:sso_ticket:" + ac.Claims.TID + ":" + ac.Claims.UID
			if stored, ok, kErr := p.kv.Get(r.Context(), key); kErr == nil && ok && stored != "" &&
				subtle.ConstantTimeCompare([]byte(stored), []byte(ticket)) == 1 {
				_ = p.kv.Del(r.Context(), key)
				verified = true
			}
		}
	default:
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "unsupported credential_kind")
		return
	}
	if !verified {
		writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "unlock verification failed")
		return
	}

	maxSeats := p.resolveMaxSeats(r, ac.Claims.TID)
	cid := nonEmptyOr(p.hub.ActiveConnID(ac.Claims.UID, ac.Claims.DID), "unlock")
	seatRes, err := p.seats.AcquireOrRenewSeat(r.Context(), ac.Claims.TID, ac.Claims.UID, ac.Claims.DID, cid, maxSeats)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if seatRes.EvictedDeviceID != "" {
		p.revokeSessionImmediate(r.Context(), ac.Claims.TID, ac.Claims.UID, seatRes.EvictedDeviceID, "session_superseded")
	}

	var sipCreds any
	if seatRes.SeatState == "active_ready" && ac.Claims.Role != "auditor" {
		creds, cErr := p.media.IssueRTCCreds(r.Context(), ac.Claims.TID, ac.Claims.UID, ac.Claims.DID, 90*time.Second)
		if cErr == nil {
			sipCreds = creds
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"unlocked":      true,
		"seat_state":    seatRes.SeatState,
		"sip_ephemeral": sipCreds,
	})
}

func (p *Portal) handleLogout(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if p.store != nil && ac.Claims.DID != "" {
		_ = p.store.ClearDeviceSession(r.Context(), ac.Claims.TID, ac.Claims.DID)
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "auth.logout",
			TargetKind: "device",
			TargetID:   ac.Claims.DID,
			IPAddr:     clientIPFromRequest(r),
		})
	}
	p.revokeSessionImmediate(r.Context(), ac.Claims.TID, ac.Claims.UID, ac.Claims.DID, "logout")
	writeJSON(w, http.StatusOK, map[string]any{"logged_out": true})
}

func (p *Portal) handlePasswordChange(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	var req struct {
		NewPassword string `json:"new_password"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil || len(req.NewPassword) < 8 {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "new_password must be >= 8 characters")
		return
	}
	hash, err := p.auth.HashPassword(req.NewPassword)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, err.Error())
		return
	}
	if p.store != nil {
		must := false
		if _, uErr := p.store.UpdateUser(r.Context(), ac.Claims.TID, store.UserPatch{
			ID:            ac.Claims.UID,
			PwdHash:       &hash,
			MustChangePwd: &must,
		}); uErr != nil {
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, uErr.Error())
			return
		}
		_ = p.store.AppendAudit(r.Context(), ac.Claims.TID, store.AuditEntry{
			ActorID:    ac.Claims.UID,
			ActorRole:  ac.Claims.Role,
			DeviceID:   ac.Claims.DID,
			AuthFactor: ac.AuthFactor,
			Action:     "auth.password_change",
			TargetKind: "user",
			TargetID:   ac.Claims.UID,
			IPAddr:     clientIPFromRequest(r),
		})
	}
	p.revokeSessionImmediate(r.Context(), ac.Claims.TID, ac.Claims.UID, "", "password_changed")
	writeJSON(w, http.StatusOK, map[string]any{"password_changed": true})
}

func (p *Portal) handleResetRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	var req struct {
		TenantCode string `json:"tenant_code"`
		Login      string `json:"login"`
		Reason     string `json:"reason"`
	}
	if err := json.Unmarshal(readLimitedBody(r), &req); err != nil || strings.TrimSpace(req.Login) == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "tenant_code and login required")
		return
	}
	tc := nonEmptyOr(req.TenantCode, "local")
	if p.store != nil {
		if cand, err := p.store.AuthLookup(r.Context(), tc, req.Login); err == nil {
			_ = p.store.AppendAudit(r.Context(), cand.TenantID, store.AuditEntry{
				ActorID:    cand.UserID,
				ActorRole:  cand.Role,
				AuthFactor: "closed_loop_reset",
				Action:     "auth.reset_request",
				TargetKind: "user",
				TargetID:   cand.UserID,
				IPAddr:     clientIPFromRequest(r),
				Detail:     json.RawMessage(fmt.Sprintf(`{"reason":%q}`, req.Reason)),
			})
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"accepted": true})
}

func (p *Portal) handleDeviceEnroll(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	var req struct {
		Mode            string `json:"mode"`
		Code6           string `json:"code6"`
		SlotKey         string `json:"slot_key"`
		Label           string `json:"label"`
		OSInfo          string `json:"os_info"`
		PubDERB64       string `json:"pub_der_b64"`
		FPSHA256Hex     string `json:"fp_sha256_hex"`
		ReplaceDeviceID string `json:"replace_device_id"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid device enroll json")
		return
	}
	pub := decodeB64Any(req.PubDERB64)
	fp, _ := hex.DecodeString(strings.TrimSpace(req.FPSHA256Hex))
	if len(pub) == 0 || len(fp) == 0 || strings.TrimSpace(req.SlotKey) == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "slot_key, pub_der_b64, and fp_sha256_hex required")
		return
	}

	status := "pending"
	switch strings.ToLower(strings.TrimSpace(req.Mode)) {
	case "token":
		if ac.Claims.Role != "org_admin" {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required for direct enrollment")
			return
		}
		status = "active"
	case "code6":
		if p.kv != nil {
			if _, ok, _ := p.kv.Get(r.Context(), "vox:actcode:"+ac.Claims.TID+":"+strings.TrimSpace(req.Code6)); ok {
				_ = p.kv.Del(r.Context(), "vox:actcode:"+ac.Claims.TID+":"+strings.TrimSpace(req.Code6))
				status = "active"
			} else {
				writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidCredentials, "invalid or expired 6-digit code")
				return
			}
		}
	case "approval", "":
		if ac.Claims.Role == "org_admin" {
			status = "active"
		}
	default:
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "unsupported enrollment mode")
		return
	}

	if p.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": status, "slot_key": req.SlotKey})
		return
	}
	dev, err := p.store.EnrollPhysicalDevice(r.Context(), ac.Claims.TID, store.DeviceEnroll{
		Kind:            "physical",
		SlotKey:         req.SlotKey,
		Label:           req.Label,
		OSInfo:          req.OSInfo,
		PubKey:          pub,
		FPSHA256:        fp,
		LastIP:          clientIPFromRequest(r),
		Status:          status,
		ApprovedBy:      ac.Claims.UID,
		ReplaceDeviceID: req.ReplaceDeviceID,
	})
	if err != nil {
		if errors.Is(err, store.ErrDeviceQuota) {
			writeError(w, r, http.StatusForbidden, ErrCodeDeviceQuotaExceeded, "organization device quota M exceeded")
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if dev.Status == "active" {
		p.hub.EmitDeviceApproved(ac.Claims.TID, dev.ID)
	}
	writeJSON(w, http.StatusOK, dev)
}

func (p *Portal) handleVDIBind(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if p.edition == EditionCloud {
		writeError(w, r, http.StatusForbidden, ErrCodeVDIPoolDisabledOnCloud, "VDI pool disabled on cloud edition")
		return
	}
	var req struct {
		TenantID       string `json:"tenant_id"`
		VDIPoolSealB64 string `json:"vdi_pool_seal_b64"`
		SlotKeyHex     string `json:"slot_key_hex"`
		NewPubDERB64   string `json:"new_pub_der_b64"`
		FPSHA256Hex    string `json:"fp_sha256_hex"`
		HostLabel      string `json:"host_label"`
	}
	if err := json.Unmarshal(readLimitedBody(r), &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid vdi-bind json")
		return
	}
	tid := nonEmptyOr(req.TenantID, "local")
	srcIP := clientIPFromRequest(r)
	if len(p.vdiNets) > 0 && !isValidCIDRMatch(srcIP, p.vdiNets) {
		writeError(w, r, http.StatusForbidden, ErrCodeVDIPoolDisabledOnCloud, "source IP outside authorized VDI CIDR")
		return
	}
	if len(p.cfg.VDISealPubKey) > 0 {
		sealBytes := decodeB64Any(req.VDIPoolSealB64)
		var sealEnv struct {
			Claims json.RawMessage `json:"claims"`
			Sig    string          `json:"sig"`
			SigAlt string          `json:"sig_ed25519"`
		}
		if err := json.Unmarshal(sealBytes, &sealEnv); err != nil || len(sealEnv.Claims) == 0 {
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, "invalid vdi_pool.seal")
			return
		}
		var sealClaims struct {
			PoolID   string   `json:"pool_id"`
			Exp      int64    `json:"exp"`
			VDICIDRs []string `json:"vdi_cidrs"`
			CIDRs    []string `json:"cidrs"`
		}
		if err := json.Unmarshal(sealEnv.Claims, &sealClaims); err != nil {
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, "invalid vdi_pool.seal claims")
			return
		}
		canonClaims, err := canonicalizeJSONBytes(sealEnv.Claims)
		if err != nil {
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, "invalid vdi_pool.seal canonical json")
			return
		}
		sig := decodeB64Any(nonEmptyOr(sealEnv.Sig, sealEnv.SigAlt))
		if len(sig) != ed25519.SignatureSize || !ed25519.Verify(p.cfg.VDISealPubKey, canonClaims, sig) || p.nowFn().UTC().Unix() > sealClaims.Exp {
			writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, "invalid or expired vdi_pool.seal signature")
			return
		}
		cidrs := sealClaims.VDICIDRs
		if len(cidrs) == 0 {
			cidrs = sealClaims.CIDRs
		}
		if len(cidrs) > 0 {
			var claimNets []*net.IPNet
			for _, rawCIDR := range cidrs {
				if _, ipNet, cErr := net.ParseCIDR(strings.TrimSpace(rawCIDR)); cErr == nil {
					claimNets = append(claimNets, ipNet)
				}
			}
			if len(claimNets) > 0 && !isValidCIDRMatch(srcIP, claimNets) {
				writeError(w, r, http.StatusForbidden, ErrCodeVDIPoolDisabledOnCloud, "source IP outside vdi_pool.seal CIDRs")
				return
			}
		}
	}

	newPub := decodeB64Any(req.NewPubDERB64)
	fp, _ := hex.DecodeString(strings.TrimSpace(req.FPSHA256Hex))
	if strings.TrimSpace(req.SlotKeyHex) == "" || len(newPub) == 0 || len(fp) == 0 {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "slot_key_hex, new_pub_der_b64, and fp_sha256_hex required")
		return
	}

	isLive, _ := p.seats.IsSlotLive(r.Context(), tid, req.SlotKeyHex)
	if p.store == nil {
		if isLive {
			writeError(w, r, http.StatusConflict, ErrCodeVDISlotBusy, "VDI slot currently holds a live session")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"slot_key": req.SlotKeyHex, "status": "active"})
		return
	}
	dev, err := p.store.RebindVDISlot(r.Context(), tid, store.VDIRebind{
		SlotKey:  req.SlotKeyHex,
		NewPub:   newPub,
		FPSHA256: fp,
		IP:       srcIP,
	}, isLive)
	if err != nil {
		if errors.Is(err, store.ErrVDISlotBusy) {
			writeError(w, r, http.StatusConflict, ErrCodeVDISlotBusy, "VDI slot currently holds a live session")
			return
		}
		if errors.Is(err, store.ErrDeviceQuota) {
			writeError(w, r, http.StatusForbidden, ErrCodeDeviceQuotaExceeded, "VDI or device quota exceeded")
			return
		}
		if strings.Contains(err.Error(), ErrCodeVDIPoolDisabledOnCloud) {
			writeError(w, r, http.StatusForbidden, ErrCodeVDIPoolDisabledOnCloud, err.Error())
			return
		}
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, dev)
}

func (p *Portal) handleDevicesStatus(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodGet {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "GET required")
		return
	}
	if p.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"devices": []any{}})
		return
	}
	devs, err := p.store.ListDevices(r.Context(), ac.Claims.TID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": devs})
}

func (p *Portal) handleActivationCode(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
		return
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	n := (uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])) % 1000000
	code6 := fmt.Sprintf("%06d", n)
	if p.kv != nil {
		_ = p.kv.Set(r.Context(), "vox:actcode:"+ac.Claims.TID+":"+code6, ac.Claims.UID, 10*time.Minute)
	}
	writeJSON(w, http.StatusOK, map[string]any{"code6": code6, "ttl_sec": 600})
}

func (p *Portal) handleDeviceSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role != "org_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin required")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/devices/")
	if !strings.HasSuffix(rest, "/revoke") {
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown device action")
		return
	}
	devID := strings.TrimSuffix(rest, "/revoke")
	if devID == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "device id required")
		return
	}
	var activeUserID string
	if p.store != nil {
		dev, vErr := p.store.VerifyDevice(r.Context(), ac.Claims.TID, devID)
		if vErr != nil {
			if errors.Is(vErr, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "device not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, vErr.Error())
			return
		}
		activeUserID = dev.ActiveUserID
		if err := p.store.RevokeDevice(r.Context(), ac.Claims.TID, devID, ac.Claims.UID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "device not found")
				return
			}
			writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
			return
		}
	}
	p.revokeSessionImmediate(r.Context(), ac.Claims.TID, activeUserID, devID, "device_revoked")
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "device_id": devID})
}

func (p *Portal) handleRTCCredentials(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	if ac.Claims.Role == "auditor" || ac.Claims.Role == "super_admin" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "softphone disabled for role")
		return
	}
	maxSeats := p.resolveMaxSeats(r, ac.Claims.TID)
	cid := nonEmptyOr(p.hub.ActiveConnID(ac.Claims.UID, ac.Claims.DID), "rtc")
	seatRes, err := p.seats.AcquireOrRenewSeat(r.Context(), ac.Claims.TID, ac.Claims.UID, ac.Claims.DID, cid, maxSeats)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	if seatRes.EvictedDeviceID != "" {
		p.revokeSessionImmediate(r.Context(), ac.Claims.TID, ac.Claims.UID, seatRes.EvictedDeviceID, "session_superseded")
	}
	if seatRes.SeatState == "standby_queued" {
		writeError(w, r, http.StatusTooManyRequests, ErrCodeSeatLimitReached, "concurrent seat limit reached; queued in standby")
		return
	}
	if ac.Device.Kind == "vdi_ephemeral" && ac.Device.SlotKey != "" {
		_ = p.seats.MarkSlotHeartbeat(r.Context(), ac.Claims.TID, ac.Device.SlotKey)
	}
	creds, err := p.media.IssueRTCCreds(r.Context(), ac.Claims.TID, ac.Claims.UID, ac.Claims.DID, 90*time.Second)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, creds)
}

func (p *Portal) handleRTCPresence(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if r.Method != http.MethodPost {
		writeError(w, r, http.StatusMethodNotAllowed, ErrCodeBadRequest, "POST required")
		return
	}
	var req struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(ac.RawBody, &req)
	state := strings.ToLower(strings.TrimSpace(req.State))
	if state == "away_locked" || state == "offline" {
		_ = p.seats.ReleaseSeat(r.Context(), ac.Claims.TID, ac.Claims.UID, ac.Claims.DID)
		_ = p.media.KickSIPUser(r.Context(), ac.Claims.TID, ac.Claims.UID, ac.Claims.DID)
	} else if ac.Device.Kind == "vdi_ephemeral" && ac.Device.SlotKey != "" {
		_ = p.seats.MarkSlotHeartbeat(r.Context(), ac.Claims.TID, ac.Device.SlotKey)
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": nonEmptyOr(state, "active_ready")})
}

func (p *Portal) resolveMaxSeats(r *http.Request, tenantID string) int {
	if p.store != nil {
		if lic, err := p.store.GetLatestLicense(r.Context(), tenantID); err == nil && lic.MaxSeats > 0 {
			return lic.MaxSeats
		}
	}
	return 10
}
