package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tone/internal/store"
)

type authCtxKey struct{}

type authCtx struct {
	Claims       *Claims
	Device       store.Device
	AllowedRooms []string
	UserName     string
	UserLogin    string
	RawBody      []byte
	AuthFactor   string
}

type authOpts struct {
	requirePoP        bool
	allowBootstrap    bool
	allowPwdResetOnly bool
	roles             []string
}

func withAuthCtx(ctx context.Context, ac *authCtx) context.Context {
	return context.WithValue(ctx, authCtxKey{}, ac)
}

func authCtxFrom(ctx context.Context) (*authCtx, bool) {
	v, ok := ctx.Value(authCtxKey{}).(*authCtx)
	return v, ok && v != nil
}

func clientIPFromRequest(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func sanitizeRequestID(raw string) string {
	rid := strings.TrimSpace(raw)
	if rid == "" || len(rid) > 128 {
		return ""
	}
	for i := 0; i < len(rid); i++ {
		c := rid[i]
		if c < 0x21 || c > 0x7e {
			return ""
		}
	}
	return rid
}

// RequestIDMiddleware propagates a valid incoming X-Request-ID or generates a UUID if absent,
// echoes it on the response header, and stores it in the request context.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rid := sanitizeRequestID(r.Header.Get("X-Request-ID"))
		if rid == "" {
			rid = newRequestID()
		}
		w.Header().Set("X-Request-ID", rid)
		next.ServeHTTP(w, r.WithContext(withRequestID(r.Context(), rid)))
	})
}

func (p *Portal) requestIDMiddleware(next http.Handler) http.Handler {
	return RequestIDMiddleware(next)
}

func (p *Portal) rejectSandboxCIDR(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := clientIPFromRequest(r)
		if isValidCIDRMatch(ip, p.sandboxNets) {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "sandbox container IP forbidden on main portal")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isWebClientRequest(r *http.Request) bool {
	clientHdr := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Tone-Client")))
	if clientHdr == "web" || clientHdr == "browser" {
		return true
	}
	if clientHdr == "desktop" || clientHdr == "toneapp" {
		return false
	}
	if strings.TrimSpace(r.Header.Get("Origin")) != "" && strings.TrimSpace(r.Header.Get("X-Tone-PoP")) == "" {
		return true
	}
	return false
}

func extractBearer(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(raw) > 7 && strings.EqualFold(raw[:7], "Bearer ") {
		return strings.TrimSpace(raw[7:])
	}
	if q := strings.TrimSpace(r.URL.Query().Get("access_token")); q != "" {
		return q
	}
	if q := strings.TrimSpace(r.URL.Query().Get("token")); q != "" {
		return q
	}
	return ""
}

func (p *Portal) loadDeviceAndCheckVersions(ctx context.Context, claims *Claims) (store.Device, []string, string, string, int, string, bool) {
	var dev store.Device
	var allowedRooms []string
	var userName, userLogin string

	// Fast Redis hot cache for revocations (<50ms propagation when invalidated).
	if p.kv != nil {
		if verStr, ok, err := p.kv.Get(ctx, "tone:uver:"+claims.TID+":"+claims.UID); err == nil && ok && verStr != "" {
			parts := strings.SplitN(verStr, ":", 2)
			if v, pErr := strconv.Atoi(parts[0]); pErr == nil && v != claims.UVer {
				return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
			}
			if len(parts) == 2 && parts[1] != "active" {
				return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
			}
		}
		if dverStr, ok, err := p.kv.Get(ctx, "tone:dver:"+claims.TID+":"+claims.DID); err == nil && ok && dverStr != "" {
			parts := strings.SplitN(dverStr, ":", 2)
			if v, pErr := strconv.Atoi(parts[0]); pErr == nil && v != claims.DVer {
				return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
			}
			if len(parts) == 2 && parts[1] != "active" {
				if parts[1] == "revoked" {
					return dev, nil, "", "", http.StatusForbidden, ErrCodeDeviceRevoked, false
				}
				return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
			}
		}
		if st, ok, err := p.kv.Get(ctx, "tone:tstatus:"+claims.TID); err == nil && ok && st != "active" {
			return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
		}
	}

	if p.store != nil {
		var err error
		if claims.DID != "" {
			if strings.HasPrefix(claims.DID, "web_") {
				if p.kv == nil {
					return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
				}
				pubB64, ok, kErr := p.kv.Get(ctx, "tone:websess:"+claims.TID+":"+claims.DID)
				if kErr != nil || !ok || strings.TrimSpace(pubB64) == "" {
					return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
				}
				dev = store.Device{
					ID:       claims.DID,
					TenantID: claims.TID,
					Kind:     "web_session",
					Status:   "active",
					SessVer:  claims.DVer,
					PubKey:   decodeB64Any(pubB64),
				}
			} else {
				dev, err = p.store.VerifyDevice(ctx, claims.TID, claims.DID)
				if err != nil {
					if errors.Is(err, store.ErrNotFound) {
						return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
					}
					return dev, nil, "", "", http.StatusInternalServerError, ErrCodeInternalError, false
				}
				if dev.Status == "revoked" {
					return dev, nil, "", "", http.StatusForbidden, ErrCodeDeviceRevoked, false
				}
				if dev.Status != "active" {
					return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
				}
				if dev.SessVer != claims.DVer {
					return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
				}
			}
		}

		t, tErr := p.store.GetTenant(ctx, claims.TID)
		if tErr == nil && t.Status != "active" {
			return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
		}

		userFound := false
		if p.kv != nil {
			if login, ok, kErr := p.kv.Get(ctx, "tone:ulogin:"+claims.TID+":"+claims.UID); kErr == nil && ok && login != "" {
				if cand, lErr := p.store.AuthLookup(ctx, claims.TID, login); lErr == nil && cand.UserID == claims.UID {
					if cand.Status != "active" || cand.AuthVer != claims.UVer {
						return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
					}
					allowedRooms = cand.AllowedRooms
					userName = cand.UserName
					userLogin = login
					userFound = true
				}
			}
		}
		if !userFound {
			users, uErr := p.store.ListUsers(ctx, claims.TID, store.UserFilter{Limit: 500})
			if uErr != nil {
				return dev, nil, "", "", http.StatusInternalServerError, ErrCodeInternalError, false
			}
			for _, u := range users {
				if u.ID == claims.UID {
					if u.Status != "active" || u.AuthVer != claims.UVer {
						return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
					}
					allowedRooms = u.AllowedRooms
					userName = u.Name
					userLogin = u.Login
					userFound = true
					if p.kv != nil && u.Login != "" {
						_ = p.kv.Set(ctx, "tone:ulogin:"+claims.TID+":"+claims.UID, u.Login, 24*time.Hour)
					}
					break
				}
			}
		}
		if !userFound {
			return dev, nil, "", "", http.StatusUnauthorized, ErrCodeSessionRevoked, false
		}
	} else {
		// When running without PG store in isolated unit tests, check in-memory KV for pubkey/rooms.
		if p.kv != nil {
			if pubB64, ok, err := p.kv.Get(ctx, "tone:devpub:"+claims.TID+":"+claims.DID); err == nil && ok {
				dev.ID = claims.DID
				dev.TenantID = claims.TID
				dev.Status = "active"
				dev.SessVer = claims.DVer
				dev.PubKey = decodeB64Any(pubB64)
			}
			if roomsRaw, ok, err := p.kv.Get(ctx, "tone:urooms:"+claims.TID+":"+claims.UID); err == nil && ok && roomsRaw != "" {
				allowedRooms = strings.Split(roomsRaw, ",")
			}
			if nameRaw, ok, err := p.kv.Get(ctx, "tone:uname:"+claims.TID+":"+claims.UID); err == nil && ok {
				parts := strings.SplitN(nameRaw, "|", 2)
				userName = parts[0]
				if len(parts) == 2 {
					userLogin = parts[1]
				}
			}
		}
	}

	return dev, allowedRooms, userName, userLogin, 0, "", true
}

func (p *Portal) requireAuth(opts authOpts, fn func(http.ResponseWriter, *http.Request, *authCtx)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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

		if isWebClientRequest(r) && (claims.Role == "agent" || claims.Role == "supervisor") {
			writeError(w, r, http.StatusForbidden, ErrCodeDesktopClientRequired, "agent and supervisor must use toneapp desktop client")
			return
		}

		if claims.Scope == "pwd_reset_only" && !opts.allowPwdResetOnly {
			writeError(w, r, http.StatusForbidden, ErrCodePasswordChangeRequired, "password change required before accessing portal")
			return
		}

		if len(opts.roles) > 0 && !roleAllowed(claims.Role, opts.roles) {
			writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "insufficient role privileges")
			return
		}

		dev, allowedRooms, userName, userLogin, errStatus, errCode, ok := p.loadDeviceAndCheckVersions(r.Context(), claims)
		if !ok {
			writeError(w, r, errStatus, errCode, "session invalid or device revoked")
			return
		}

		var rawBody []byte
		if r.Body != nil {
			rawBody, err = io.ReadAll(io.LimitReader(r.Body, 4<<20))
			if err != nil {
				writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "failed to read request body")
				return
			}
		}

		if opts.requirePoP {
			activeCID := p.hub.ActiveConnID(claims.UID, claims.DID)
			if popErr := p.auth.CheckPoP(r.Context(), r, claims, dev, rawBody, activeCID, opts.allowBootstrap); popErr != nil {
				var pe *PoPError
				if errors.As(popErr, &pe) {
					writeError(w, r, pe.Status, pe.Code, pe.Message)
					return
				}
				writeError(w, r, http.StatusUnauthorized, ErrCodePoPSignatureInvalid, popErr.Error())
				return
			}
		}

		ac := &authCtx{
			Claims:       claims,
			Device:       dev,
			AllowedRooms: allowedRooms,
			UserName:     nonEmptyOr(userName, claims.UID),
			UserLogin:    nonEmptyOr(userLogin, claims.UID),
			RawBody:      rawBody,
			AuthFactor:   "pop",
		}
		fn(w, r.WithContext(withAuthCtx(r.Context(), ac)), ac)
	}
}

func roleAllowed(role string, allowed []string) bool {
	for _, a := range allowed {
		if role == a {
			return true
		}
	}
	return false
}

func (p *Portal) revokeSessionImmediate(ctx context.Context, tenantID, userID, deviceID, reason string) {
	if p.kv != nil {
		if userID != "" {
			_, _ = p.kv.IncrWithWindow(ctx, "tone:uver_bump:"+tenantID+":"+userID, 60*time.Second)
			_ = p.kv.Del(ctx, "tone:uver:"+tenantID+":"+userID)
		}
		if deviceID != "" {
			_ = p.kv.Del(ctx, "tone:dver:"+tenantID+":"+deviceID)
			if strings.HasPrefix(deviceID, "web_") {
				_ = p.kv.Del(ctx, "tone:websess:"+tenantID+":"+deviceID)
			}
		}
	}
	p.hub.EvictDevice(ctx, tenantID, userID, deviceID, reason)
	if p.seats != nil && userID != "" && deviceID != "" {
		_ = p.seats.ReleaseSeat(ctx, tenantID, userID, deviceID)
	}
	if p.media != nil && userID != "" && deviceID != "" {
		_ = p.media.KickSIPUser(ctx, tenantID, userID, deviceID)
	}
}

func decodeB64Any(s string) []byte {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		return b
	}
	if b, err := base64.RawStdEncoding.DecodeString(trimmed); err == nil {
		return b
	}
	if b, err := base64.RawURLEncoding.DecodeString(trimmed); err == nil {
		return b
	}
	return nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum[:])
}
