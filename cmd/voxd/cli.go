package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"vox/internal/auth"
	"vox/internal/seed"
	"vox/internal/store"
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
	default:
		return fmt.Errorf("unknown subcommand %q (supported: fingerprint, pack, reset-admin, bootstrap)", args[0])
	}
}

func cliFingerprint(stdout io.Writer) error {
	profile := "baremetal"
	if v := strings.TrimSpace(os.Getenv("VOX_LIC_PROFILE")); v != "" {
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
	outPath := fs.String("out", "default.voxpack", "output .voxpack path")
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

	blob, err := seed.CompileVoxPack(*dir, kPack, uint16(*tag16))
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
	tokenPath := fs.String("token-file", "/var/lib/vox/bootstrap.token", "bootstrap.token file path")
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
	if pkHex := strings.TrimSpace(os.Getenv("VOX_LICENSE_PUBKEY_HEX")); pkHex != "" {
		decodedPK, decErr := hex.DecodeString(pkHex)
		if decErr != nil || len(decodedPK) != 32 {
			return fmt.Errorf("invalid VOX_LICENSE_PUBKEY_HEX")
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
