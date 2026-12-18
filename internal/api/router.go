package api

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func (p *Portal) buildMainHandler() http.Handler {
	mux := http.NewServeMux()

	// Public / Pre-auth routes
	mux.HandleFunc("/api/v1/meta", p.handleMeta)
	mux.HandleFunc("/api/v1/public/ca.crt", p.handlePublicCACert)
	mux.HandleFunc("/api/v1/auth/providers", p.handleAuthProviders)
	mux.HandleFunc("/api/v1/auth/bootstrap", p.handleBootstrap)
	mux.HandleFunc("/api/v1/auth/login", p.handleLogin)
	mux.HandleFunc("/api/v1/auth/refresh", p.handleRefresh)
	mux.HandleFunc("/api/v1/auth/reset-request", p.handleResetRequest)
	mux.HandleFunc("/api/v1/devices/enroll-by-code", p.handleDeviceEnrollByCode)
	mux.HandleFunc("/api/v1/devices/vdi-bind", p.handleVDIBind)
	mux.HandleFunc("/internal/v1/tenants/provision", p.handleInternalProvision)
	if p.cfg.MediaWSHandler != nil {
		mux.Handle("/internal/media/ws", p.cfg.MediaWSHandler)
	}

	// Authenticated routes (with pwd_reset_only allowed ONLY on password/change)
	mux.HandleFunc("/api/v1/auth/password/change", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true, allowPwdResetOnly: true}, p.handlePasswordChange))
	mux.HandleFunc("/api/v1/auth/unlock", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true}, p.handleUnlock))
	mux.HandleFunc("/api/v1/auth/logout", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true}, p.handleLogout))

	mux.HandleFunc("/api/v1/devices/enroll", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true}, p.handleDeviceEnroll))
	mux.HandleFunc("/api/v1/devices/status", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true}, p.handleDevicesStatus))
	mux.HandleFunc("/api/v1/devices/activation-code", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true}, p.handleActivationCode))
	mux.HandleFunc("/api/v1/devices/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true}, p.handleDeviceSubroute))

	mux.HandleFunc("/api/v1/rtc/credentials", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleRTCCredentials))
	mux.HandleFunc("/api/v1/rtc/presence", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true}, p.handleRTCPresence))

	mux.HandleFunc("/api/v1/ws", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true}, p.handleWS))

	mux.HandleFunc("/api/bot", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleBotProxy))
	mux.HandleFunc("/api/bot/file/", p.requireAuth(authOpts{requirePoP: false}, p.handleBotFile))

	mux.HandleFunc("/api/v1/calls", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleCallsList))
	mux.HandleFunc("/api/v1/calls/stats", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleCallsStats))
	mux.HandleFunc("/api/v1/calls/dial", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false, roles: []string{"org_admin", "supervisor"}}, p.handleCallDial))
	mux.HandleFunc("/api/v1/calls/loopback/ticket", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleCallLoopbackTicket))
	mux.HandleFunc("/api/v1/calls/loopback/ws", p.handleCallLoopbackWS)
	mux.HandleFunc("/api/v1/calls/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleCallsSubroute))
	mux.HandleFunc("/api/v1/records", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleRecords))
	mux.HandleFunc("/api/v1/records/export", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleRecordsExport))
	mux.HandleFunc("/api/v1/speech-configs", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleSpeechConfigs))
	mux.HandleFunc("/api/v1/support-grants", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleSupportGrants))
	mux.HandleFunc("/api/v1/support-grants/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleSupportGrantsSubroute))
	mux.HandleFunc("/api/v1/seal/verify", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleSealVerify))

	mux.HandleFunc("/api/v1/users", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleUsers))
	mux.HandleFunc("/api/v1/users/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleUsersSubroute))
	mux.HandleFunc("/api/v1/trunks", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleTrunks))
	mux.HandleFunc("/api/v1/trunks/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleTrunksSubroute))
	mux.HandleFunc("/api/v1/creds", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleCreds))
	mux.HandleFunc("/api/v1/creds/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleCredsSubroute))
	mux.HandleFunc("/api/v1/providers/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleProvidersSubroute))
	mux.HandleFunc("/api/v1/entries", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleEntries))
	mux.HandleFunc("/api/v1/entries/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleEntriesSubroute))
	mux.HandleFunc("/api/v1/settings/quiet-hours", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleQuietHoursSettings))
	mux.HandleFunc("/api/v1/onboarding/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleOnboardingSubroute))
	mux.HandleFunc("/api/v1/routes", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleRoutes))
	mux.HandleFunc("/api/v1/depts", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleDepts))
	mux.HandleFunc("/api/v1/depts/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleDeptsSubroute))
	mux.HandleFunc("/api/v1/tags", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleTags))
	mux.HandleFunc("/api/v1/tags/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleTagsSubroute))
	mux.HandleFunc("/api/v1/queues/live", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleQueuesLive))
	mux.HandleFunc("/api/v1/queues/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleQueuesSubroute))
	mux.HandleFunc("/api/v1/voices", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleVoices))
	mux.HandleFunc("/api/v1/voices/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleVoicesSubroute))
	mux.HandleFunc("/api/v1/guards", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleGuards))
	mux.HandleFunc("/api/v1/guards/test", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleGuardsTest))
	mux.HandleFunc("/api/v1/schemas", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleSchemas))
	mux.HandleFunc("/api/v1/schemas/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleSchemasSubroute))
	mux.HandleFunc("/api/v1/kb/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleKBSubroute))
	mux.HandleFunc("/api/v1/resources", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleResources))
	mux.HandleFunc("/api/v1/schedules", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleSchedules))
	mux.HandleFunc("/api/v1/schedules/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleSchedulesSubroute))
	mux.HandleFunc("/api/v1/batches", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleBatches))
	mux.HandleFunc("/api/v1/batches/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleBatchesSubroute))
	mux.HandleFunc("/api/v1/briefs", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleBriefs))
	mux.HandleFunc("/api/v1/briefs/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleBriefsSubroute))
	mux.HandleFunc("/api/v1/audits", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleAudits))
	mux.HandleFunc("/api/v1/audits/export", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleAuditsExport))
	mux.HandleFunc("/api/v1/license/status", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true}, p.handleLicenseStatus))
	mux.HandleFunc("/api/v1/license/fingerprint", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true}, p.handleLicenseFingerprint))
	mux.HandleFunc("/api/v1/license/import", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: true}, p.handleLicenseImport))
	mux.HandleFunc("/api/v1/mcp/approvals/", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false}, p.handleMCPApprovalConfirm))
	mux.HandleFunc("/api/v1/ops/", p.requireAuth(authOpts{requirePoP: false}, p.handleCloudOpsSubroute))

	mux.HandleFunc("/api/v1/diag/report", p.handleDiagReport)
	mux.HandleFunc("/api/v1/diag/incidents", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false, roles: []string{"org_admin", "super_admin"}}, p.handleDiagIncidents))
	mux.HandleFunc("/api/v1/diag/run", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false, roles: []string{"org_admin", "super_admin"}}, p.handleDiagRun))
	mux.HandleFunc("/api/v1/diag/silence", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false, roles: []string{"org_admin", "super_admin"}}, p.handleDiagSilence))
	mux.HandleFunc("/api/v1/diag/ack", p.requireAuth(authOpts{requirePoP: true, allowBootstrap: false, roles: []string{"org_admin", "super_admin"}}, p.handleDiagAck))

	if webDir := resolveWebDistDir(p.cfg.WebDistDir); webDir != "" {
		mux.Handle("/", newSPAStaticHandler(webDir))
	}

	// First middleware rejects /29 sandbox source IPs!
	return p.rejectSandboxCIDR(p.requestIDMiddleware(mux))
}

func resolveWebDistDir(configured string) string {
	candidates := []string{
		strings.TrimSpace(configured),
		"/usr/share/tone/web",
		"./ui/dist",
	}
	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		info, err := os.Stat(absDir)
		if err != nil || !info.IsDir() {
			continue
		}
		if idxInfo, iErr := os.Stat(filepath.Join(absDir, "index.html")); iErr == nil && !idxInfo.IsDir() {
			return absDir
		}
	}
	return ""
}

func newSPAStaticHandler(webDir string) http.Handler {
	cleanRoot := filepath.Clean(webDir)
	indexPath := filepath.Join(cleanRoot, "index.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := r.URL.Path
		if rawPath == "/api" || strings.HasPrefix(rawPath, "/api/") ||
			rawPath == "/internal" || strings.HasPrefix(rawPath, "/internal/") {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		cleanURL := path.Clean("/" + rawPath)
		if strings.HasSuffix(strings.ToLower(cleanURL), ".map") {
			http.NotFound(w, r)
			return
		}
		rel := strings.TrimPrefix(cleanURL, "/")
		if rel != "" && rel != "index.html" {
			target := filepath.Join(cleanRoot, filepath.FromSlash(rel))
			if strings.HasPrefix(target, cleanRoot+string(filepath.Separator)) {
				if st, err := os.Stat(target); err == nil && !st.IsDir() {
					if strings.HasPrefix(cleanURL, "/assets/") {
						w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
					}
					http.ServeFile(w, r, target)
					return
				}
			}
		}
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		http.ServeFile(w, r, indexPath)
	})
}
