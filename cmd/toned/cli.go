package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/auth"
	"tone/internal/seal"
	"tone/internal/seed"
	"tone/internal/store"
)

func runCLI(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("missing subcommand")
	}
	switch args[0] {
	case "fingerprint":
		return cliFingerprint(stdout)
	case "pack":
		return cliPack(args[1:], stdout)
	case "reset-admin":
		return cliResetAdmin(args[1:], stdout)
	case "bootstrap":
		return cliBootstrap(args[1:], stdout)
	case "lic-issue":
		return cliLicIssue(args[1:], stdout)
	case "onnx-seal":
		return cliONNXSeal(args[1:], stdout)
	case "diag":
		return runDiagCLI(args[1:], stdout, nil)
	case "migrate":
		return cliMigrate(args[1:], stdout)
	case "init-ops":
		return cliInitOps(args[1:], stdout)
	case "rewrap-keys":
		return cliRewrapKeys(args[1:], stdout)
	default:
		return fmt.Errorf("unknown subcommand %q (supported: fingerprint, pack, reset-admin, bootstrap, lic-issue, onnx-seal, diag, migrate, init-ops, rewrap-keys)", args[0])
	}
}

func cliFingerprint(stdout io.Writer) error {
	profile := "baremetal"
	if v := strings.TrimSpace(os.Getenv("TONE_LIC_PROFILE")); v != "" {
		profile = v
	}
	anchors := auth.CollectHostAnchors(profile)
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(anchors)
}

func cliPack(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("pack", flag.ContinueOnError)
	fs.SetOutput(stdout)
	dir := fs.String("dir", "packs/default", "industry pack directory")
	outPath := fs.String("out", "default.tonepack", "output .tonepack path")
	keyHex := fs.String("key", "", "32-byte hex encryption key")
	tag16 := fs.Uint("tag16", 0, "16-bit tenant traitor tag")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tag16 > 65535 {
		return fmt.Errorf("tag16 %d exceeds uint16", *tag16)
	}
	rawKey, err := hex.DecodeString(strings.TrimSpace(*keyHex))
	if err != nil || len(rawKey) != 32 {
		return fmt.Errorf("--key must be 64 hex chars (32 bytes)")
	}
	var kPack [32]byte
	copy(kPack[:], rawKey)
	defer clear(rawKey)
	defer clear(kPack[:])

	blob, err := seed.CompileTonePack(*dir, kPack, uint16(*tag16))
	if err != nil {
		return err
	}
	if err := os.WriteFile(*outPath, blob, 0o600); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "compiled %s -> %s (%d bytes, tag16=%d)\n", *dir, *outPath, len(blob), *tag16)
	return err
}

func cliResetAdmin(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("reset-admin", flag.ContinueOnError)
	fs.SetOutput(stdout)
	login := fs.String("user", "", "org_admin login to reset")
	newPwd := fs.String("password", "", "temporary password (>= 10 chars)")
	dsn := fs.String("dsn", os.Getenv("DATABASE_URL"), "PostgreSQL DSN")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*login) == "" || strings.TrimSpace(*newPwd) == "" || strings.TrimSpace(*dsn) == "" {
		return fmt.Errorf("--user, --password, and DATABASE_URL/--dsn are required")
	}
	if err := auth.ValidatePasswordComplexity(*newPwd); err != nil {
		return err
	}
	hash, err := auth.HashPassword(*newPwd)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := store.Open(ctx, *dsn)
	if err != nil {
		return err
	}
	defer st.Close()

	cand, err := st.AuthLookup(ctx, "local", *login)
	if err != nil {
		return err
	}
	if cand.Role != auth.RoleOrgAdmin {
		return fmt.Errorf("user %q has role %s (expected org_admin)", *login, cand.Role)
	}
	mustChange := true
	activeStatus := "active"
	if _, err := st.UpdateUser(ctx, "local", store.UserPatch{
		ID:            cand.UserID,
		PwdHash:       &hash,
		MustChangePwd: &mustChange,
		Status:        &activeStatus,
	}); err != nil {
		return err
	}
	if err := st.AppendAudit(ctx, "local", store.AuditEntry{
		ActorID:    "cli_operator",
		ActorRole:  "system",
		AuthFactor: "local_cli",
		Action:     "auth.reset_admin",
		TargetKind: "user",
		TargetID:   cand.UserID,
	}); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "reset org_admin %s (must_change_pwd=true, auth_ver bumped)\n", *login)
	return err
}

func cliBootstrap(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	fs.SetOutput(stdout)
	licPath := fs.String("lic", "", "path to signed .lic file")
	tokenPath := fs.String("token-file", "/var/lib/tone/bootstrap.token", "bootstrap.token file path")
	login := fs.String("user", "admin", "initial org_admin login")
	name := fs.String("name", "Org Admin", "initial org_admin display name")
	pwd := fs.String("password", "", "initial password (>= 10 chars)")
	dsn := fs.String("dsn", os.Getenv("DATABASE_URL"), "PostgreSQL DSN")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*licPath) == "" || strings.TrimSpace(*pwd) == "" || strings.TrimSpace(*dsn) == "" {
		return fmt.Errorf("--lic, --password, and DATABASE_URL/--dsn are required")
	}
	if err := auth.ValidatePasswordComplexity(*pwd); err != nil {
		return err
	}
	tokenBytes, err := os.ReadFile(*tokenPath)
	if err != nil {
		return fmt.Errorf("read bootstrap token: %w", err)
	}
	if strings.TrimSpace(string(tokenBytes)) == "" {
		return fmt.Errorf("empty bootstrap token")
	}
	licBytes, err := os.ReadFile(*licPath)
	if err != nil {
		return fmt.Errorf("read license: %w", err)
	}
	var pubKey []byte
	if pkHex := strings.TrimSpace(os.Getenv("TONE_LICENSE_PUBKEY_HEX")); pkHex != "" {
		decodedPK, decErr := hex.DecodeString(pkHex)
		if decErr != nil || len(decodedPK) != 32 {
			return fmt.Errorf("invalid TONE_LICENSE_PUBKEY_HEX")
		}
		pubKey = decodedPK
	}
	licB64 := base64.StdEncoding.EncodeToString(licBytes)
	claims, env, err := auth.ParseAndVerifyLicense(pubKey, licB64)
	if err != nil {
		return fmt.Errorf("verify license: %w", err)
	}
	hash, err := auth.HashPassword(*pwd)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := store.Open(ctx, *dsn)
	if err != nil {
		return err
	}
	defer st.Close()

	lic := store.License{
		SerialNo:   claims.LicID,
		Profile:    claims.Profile,
		Tag16:      claims.Tag16,
		MaxDevices: claims.MaxDevices,
		VDISlots:   claims.VDISlots,
		MaxSeats:   claims.MaxSeats,
		MaxLines:   claims.MaxLines,
		Packs:      claims.Packs,
		RawBlob:    licBytes,
		SigEd25519: env.SigEd25519,
		IssuedAt:   time.Unix(claims.IssuedAt, 0).UTC(),
		ExpiresAt:  time.Unix(claims.ExpiresAt, 0).UTC(),
		Status:     "active",
	}
	if err := st.BootstrapFirstAdmin(ctx, "local", store.User{
		Login:         *login,
		Name:          *name,
		PwdHash:       hash,
		Role:          auth.RoleOrgAdmin,
		MustChangePwd: false,
	}, lic); err != nil {
		return err
	}
	if rmErr := os.Remove(*tokenPath); rmErr != nil {
		return fmt.Errorf("remove bootstrap token: %w", rmErr)
	}
	_, err = fmt.Fprintf(stdout, "bootstrapped local org_admin=%s\n", *login)
	return err
}

func cliLicIssue(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("lic-issue", flag.ContinueOnError)
	fs.SetOutput(stdout)
	privHex := fs.String("priv", "", "Ed25519 private key hex (64-byte full key or 32-byte seed)")
	anchorsPath := fs.String("anchors", "", "path to host anchors JSON from toned fingerprint")
	profile := fs.String("profile", "baremetal", "anchor profile (baremetal or virtualized)")
	orgName := fs.String("org", "Local Org", "organization name")
	tenantID := fs.String("tenant", "local", "tenant id")
	licID := fs.String("lic-id", "", "license serial id")
	tag16 := fs.Uint("tag16", 1, "16-bit tenant tag")
	days := fs.Int("days", 365, "license validity in days")
	maxDevices := fs.Int("max-devices", 20, "maximum bound devices")
	maxSeats := fs.Int("max-seats", 10, "maximum concurrent seats")
	maxLines := fs.Int("max-lines", 30, "maximum concurrent lines")
	vdiSlots := fs.Int("vdi-slots", 0, "maximum VDI live slots")
	packsCSV := fs.String("packs", "default", "comma-separated authorized pack codes")
	masterHex := fs.String("master-key", "", "optional 32-byte hex M_asset (random if omitted)")
	outPath := fs.String("out", "tone.lic", "output .lic file path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tag16 > 65535 {
		return fmt.Errorf("tag16 %d exceeds uint16", *tag16)
	}

	rawPriv, err := hex.DecodeString(strings.TrimSpace(*privHex))
	if err != nil {
		return fmt.Errorf("decode --priv hex: %w", err)
	}
	var privKey ed25519.PrivateKey
	switch len(rawPriv) {
	case ed25519.PrivateKeySize:
		privKey = ed25519.PrivateKey(rawPriv)
	case ed25519.SeedSize:
		privKey = ed25519.NewKeyFromSeed(rawPriv)
	default:
		return fmt.Errorf("--priv must be 32-byte seed or 64-byte Ed25519 private key hex")
	}
	defer auth.ClearBytes(rawPriv)
	defer auth.ClearBytes(privKey)

	var anchors auth.HostAnchors
	if strings.TrimSpace(*anchorsPath) != "" {
		rawAnchors, readErr := os.ReadFile(*anchorsPath)
		if readErr != nil {
			return fmt.Errorf("read anchors file: %w", readErr)
		}
		if uErr := json.Unmarshal(rawAnchors, &anchors); uErr != nil {
			return fmt.Errorf("parse anchors json: %w", uErr)
		}
	} else {
		anchors = auth.CollectHostAnchors(*profile)
	}

	var mAsset []byte
	if strings.TrimSpace(*masterHex) != "" {
		dec, dErr := hex.DecodeString(strings.TrimSpace(*masterHex))
		if dErr != nil || len(dec) != 32 {
			return fmt.Errorf("--master-key must be 64 hex chars (32 bytes)")
		}
		mAsset = dec
	} else {
		mAsset = make([]byte, 32)
		if _, rErr := rand.Read(mAsset); rErr != nil {
			return fmt.Errorf("generate M_asset: %w", rErr)
		}
	}
	defer auth.ClearBytes(mAsset)

	now := time.Now().UTC()
	serial := strings.TrimSpace(*licID)
	if serial == "" {
		serial = fmt.Sprintf("LIC-%d", now.Unix())
	}
	var packs []string
	for _, p := range strings.Split(*packsCSV, ",") {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			packs = append(packs, trimmed)
		}
	}
	if len(packs) == 0 {
		packs = []string{"default"}
	}

	claims := auth.LicClaims{
		Edition:    "onprem",
		IssuedAt:   now.Unix(),
		ExpiresAt:  now.Add(time.Duration(*days) * 24 * time.Hour).Unix(),
		GraceDays:  auth.LicGraceDays,
		LicID:      serial,
		MaxDevices: *maxDevices,
		MaxLines:   *maxLines,
		MaxSeats:   *maxSeats,
		OrgName:    *orgName,
		Packs:      packs,
		Profile:    *profile,
		Tag16:      int(*tag16),
		TenantID:   *tenantID,
		VDISlots:   *vdiSlots,
		Ver:        3,
	}

	blob, err := auth.SealLicense(privKey, claims, anchors, mAsset)
	if err != nil {
		return fmt.Errorf("seal license: %w", err)
	}
	if err := os.WriteFile(*outPath, blob, 0o600); err != nil {
		return fmt.Errorf("write license: %w", err)
	}
	pubKey := privKey.Public().(ed25519.PublicKey)
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{
		"lic_id":     serial,
		"out":        *outPath,
		"profile":    *profile,
		"tag16":      *tag16,
		"expires_at": claims.ExpiresAt,
		"pubkey_hex": hex.EncodeToString(pubKey),
	})
}

func cliONNXSeal(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("onnx-seal", flag.ContinueOnError)
	fs.SetOutput(stdout)
	inPath := fs.String("in", "", "input plaintext .onnx model path")
	outPath := fs.String("out", "", "output encrypted .onnx.enc path")
	keyHex := fs.String("key", "", "32-byte hex K_ONNX encryption key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*inPath) == "" || strings.TrimSpace(*outPath) == "" {
		return fmt.Errorf("--in and --out are required")
	}
	rawKey, err := hex.DecodeString(strings.TrimSpace(*keyHex))
	if err != nil || len(rawKey) != seal.ONNXKeySize {
		return fmt.Errorf("--key must be 64 hex chars (32 bytes)")
	}
	defer auth.ClearBytes(rawKey)

	plain, err := os.ReadFile(*inPath)
	if err != nil {
		return fmt.Errorf("read onnx input: %w", err)
	}
	defer auth.ClearBytes(plain)

	encBlob, err := seal.EncryptONNX(rawKey, plain)
	if err != nil {
		return fmt.Errorf("encrypt onnx: %w", err)
	}
	if err := os.WriteFile(*outPath, encBlob, 0o600); err != nil {
		return fmt.Errorf("write encrypted onnx: %w", err)
	}
	_, err = fmt.Fprintf(stdout, "sealed %s -> %s (%d bytes)\n", *inPath, *outPath, len(encBlob))
	return err
}

func cliMigrate(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(stdout)
	defaultDSN := strings.TrimSpace(os.Getenv("TONE_ADMIN_DATABASE_URL"))
	if defaultDSN == "" {
		defaultDSN = strings.TrimSpace(os.Getenv("DATABASE_URL"))
	}
	dsn := fs.String("dsn", defaultDSN, "PostgreSQL admin DSN for migrations")
	if err := fs.Parse(args); err != nil {
		return err
	}
	targetDSN := strings.TrimSpace(*dsn)
	if targetDSN == "" {
		return fmt.Errorf("--dsn (or TONE_ADMIN_DATABASE_URL / DATABASE_URL) is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, targetDSN)
	if err != nil {
		return fmt.Errorf("open migration admin pool: %w", err)
	}
	defer pool.Close()

	if err := store.Migrate(ctx, pool); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "migrations applied cleanly")
	return err
}

func cliInitOps(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("init-ops", flag.ContinueOnError)
	fs.SetOutput(stdout)
	login := fs.String("user", "opsadmin", "super_admin login in ops tenant")
	name := fs.String("name", "Platform Super Admin", "super_admin display name")
	pwd := fs.String("password", "", "super_admin password (>= 10 chars)")
	edition := fs.String("edition", strings.TrimSpace(os.Getenv("EDITION")), "deployment edition (cloud or onprem)")
	dsn := fs.String("dsn", os.Getenv("DATABASE_URL"), "PostgreSQL application DSN")
	if err := fs.Parse(args); err != nil {
		return err
	}
	userLogin := strings.TrimSpace(*login)
	userPwd := strings.TrimSpace(*pwd)
	targetDSN := strings.TrimSpace(*dsn)
	if userLogin == "" || userPwd == "" || targetDSN == "" {
		return fmt.Errorf("--user, --password, and DATABASE_URL/--dsn are required")
	}
	if err := auth.ValidatePasswordComplexity(userPwd); err != nil {
		return err
	}
	ed := strings.ToLower(strings.TrimSpace(*edition))
	if ed != "cloud" && ed != "onprem" {
		ed = "onprem"
	}
	hash, err := auth.HashPassword(userPwd)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, err := store.Open(ctx, targetDSN)
	if err != nil {
		return err
	}
	defer st.Close()

	if _, err := st.UpsertTenant(ctx, store.Tenant{
		TenantID: "ops",
		Name:     "Operations Control",
		Edition:  ed,
		Status:   "active",
	}); err != nil {
		return fmt.Errorf("upsert ops tenant: %w", err)
	}

	var userID string
	var created bool
	cand, lookupErr := st.AuthLookup(ctx, "ops", userLogin)
	if lookupErr == nil {
		userID = cand.UserID
		role := auth.RoleSuperAdmin
		active := "active"
		mustChange := false
		displayName := strings.TrimSpace(*name)
		if _, err := st.UpdateUser(ctx, "ops", store.UserPatch{
			ID:            cand.UserID,
			Name:          &displayName,
			PwdHash:       &hash,
			Role:          &role,
			MustChangePwd: &mustChange,
			Status:        &active,
		}); err != nil {
			return fmt.Errorf("update ops super_admin: %w", err)
		}
	} else {
		u, cErr := st.CreateUser(ctx, "ops", store.User{
			Login:         userLogin,
			Name:          strings.TrimSpace(*name),
			PwdHash:       hash,
			Role:          auth.RoleSuperAdmin,
			MustChangePwd: false,
			Status:        "active",
		})
		if cErr != nil {
			return fmt.Errorf("create ops super_admin: %w", cErr)
		}
		userID = u.ID
		created = true
	}

	if err := st.AppendAudit(ctx, "ops", store.AuditEntry{
		ActorID:    "cli_operator",
		ActorRole:  "system",
		AuthFactor: "local_cli",
		Action:     "auth.init_ops",
		TargetKind: "user",
		TargetID:   userID,
	}); err != nil {
		return fmt.Errorf("append init-ops audit: %w", err)
	}

	action := "updated"
	if created {
		action = "created"
	}
	_, err = fmt.Fprintf(stdout, "ops super_admin %s=%s (tenant=ops, edition=%s, user_id=%s)\n", action, userLogin, ed, userID)
	return err
}

type rewrapDEKStore interface {
	ListTenantsWithDEKWrap(ctx context.Context) ([]store.TenantDEKRow, error)
	UpdateTenantDEKWrapCAS(ctx context.Context, tenantID string, oldWrap, newWrap []byte) (bool, error)
}

type rewrapReport struct {
	Scanned   int `json:"scanned"`
	Rewrapped int `json:"rewrapped"`
	Unchanged int `json:"unchanged"`
}

func rewrapTenantDEKs(ctx context.Context, vault *seal.Vault, st rewrapDEKStore) (rewrapReport, error) {
	if vault == nil {
		return rewrapReport{}, seal.ErrVaultKeyMissing
	}
	if st == nil {
		return rewrapReport{}, fmt.Errorf("rewrap-keys: store is nil")
	}
	rows, err := st.ListTenantsWithDEKWrap(ctx)
	if err != nil {
		return rewrapReport{}, fmt.Errorf("list tenants with dek_wrap: %w", err)
	}
	var rep rewrapReport
	for _, row := range rows {
		rep.Scanned++
		newWrap, changed, rErr := vault.RewrapDEK(row.TenantID, row.DEKWrap)
		if rErr != nil {
			return rep, fmt.Errorf("rewrap dek for tenant %s: %w", row.TenantID, rErr)
		}
		if !changed {
			rep.Unchanged++
			continue
		}
		updated, uErr := st.UpdateTenantDEKWrapCAS(ctx, row.TenantID, row.DEKWrap, newWrap)
		if uErr != nil {
			return rep, fmt.Errorf("update dek_wrap cas for tenant %s: %w", row.TenantID, uErr)
		}
		if !updated {
			return rep, fmt.Errorf("dek_wrap cas conflict for tenant %s", row.TenantID)
		}
		rep.Rewrapped++
	}
	return rep, nil
}

func cliRewrapKeys(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("rewrap-keys", flag.ContinueOnError)
	fs.SetOutput(stdout)
	dsn := fs.String("dsn", os.Getenv("DATABASE_URL"), "PostgreSQL application DSN")
	asJSON := fs.Bool("json", false, "output JSON summary")
	if err := fs.Parse(args); err != nil {
		return err
	}
	_ = *asJSON
	targetDSN := strings.TrimSpace(*dsn)
	if targetDSN == "" {
		return fmt.Errorf("--dsn (or DATABASE_URL) is required")
	}

	keyPath := strings.TrimSpace(os.Getenv("TONE_SEAL_KEY_FILE"))
	if keyPath == "" {
		if stateDir := strings.TrimSpace(os.Getenv("TONE_STATE_DIR")); stateDir != "" {
			keyPath = filepath.Join(stateDir, "secrets", "seal_secret")
		}
	}
	vault, err := seal.LoadVault(keyPath)
	if err != nil {
		return fmt.Errorf("load seal vault: %w", err)
	}
	defer vault.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := store.Open(ctx, targetDSN)
	if err != nil {
		return err
	}
	defer st.Close()

	rep, err := rewrapTenantDEKs(ctx, vault, st)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(rep)
}
