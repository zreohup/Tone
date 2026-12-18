package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tone/migrations"
)

var validRoleIdent = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// Store encapsulates a PostgreSQL connection pool with mandatory per-transaction RLS scoping.
// The underlying pgxpool.Pool is unexported so callers cannot bypass WithTx tenant isolation.
type Store struct {
	pool *pgxpool.Pool
}

// New constructs a Store from an initialized pgxpool.Pool after verifying
// the database role does not hold SUPERUSER or BYPASSRLS privileges.
func New(pool *pgxpool.Pool) (*Store, error) {
	if pool == nil {
		return nil, fmt.Errorf("%w: nil pgxpool", ErrInvalidArgument)
	}
	var (
		isSuper   bool
		bypassRLS bool
	)
	if err := pool.QueryRow(context.Background(), `
		SELECT rolsuper, rolbypassrls
		FROM pg_catalog.pg_roles
		WHERE rolname = current_user
	`).Scan(&isSuper, &bypassRLS); err != nil {
		return nil, fmt.Errorf("verify store role flags: %w", err)
	}
	if isSuper || bypassRLS {
		return nil, fmt.Errorf("%w: database role must not have SUPERUSER or BYPASSRLS", ErrInvalidArgument)
	}
	return &Store{pool: pool}, nil
}

// Open parses dsn, configures AfterConnect role assertion and AfterRelease tenant reset,
// establishes a verified pgxpool.Pool, and returns a Store.
func Open(ctx context.Context, dsn string) (*Store, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("%w: empty database dsn", ErrInvalidArgument)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse pgxpool config: %w", err)
	}
	cfg.AfterConnect = func(cctx context.Context, conn *pgx.Conn) error {
		var (
			isSuper   bool
			bypassRLS bool
		)
		if qErr := conn.QueryRow(cctx, `
			SELECT rolsuper, rolbypassrls
			FROM pg_catalog.pg_roles
			WHERE rolname = current_user
		`).Scan(&isSuper, &bypassRLS); qErr != nil {
			return fmt.Errorf("inspect connection role flags: %w", qErr)
		}
		if isSuper || bypassRLS {
			return fmt.Errorf("%w: connection role must be NOSUPERUSER NOBYPASSRLS", ErrInvalidArgument)
		}
		return nil
	}
	cfg.AfterRelease = func(conn *pgx.Conn) bool {
		_, rErr := conn.Exec(context.Background(), "RESET app.tenant_id")
		return rErr == nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect pgxpool: %w", err)
	}
	if pingErr := pool.Ping(ctx); pingErr != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", pingErr)
	}
	return &Store{pool: pool}, nil
}

// Close releases all connections held by the underlying pool.
func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// Ping verifies database connectivity.
func (s *Store) Ping(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	return s.pool.Ping(ctx)
}

// ListenChannel subscribes to PostgreSQL LISTEN/NOTIFY on a validated channel name until ctx is canceled.
func (s *Store) ListenChannel(ctx context.Context, channel string, onNotify func(payload string)) error {
	if s == nil || s.pool == nil {
		return fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	ch := strings.TrimSpace(channel)
	if !validRoleIdent.MatchString(ch) {
		return fmt.Errorf("%w: invalid notify channel %q", ErrInvalidArgument, channel)
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire listen conn: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{ch}.Sanitize()); err != nil {
		return fmt.Errorf("listen %s: %w", ch, err)
	}
	for {
		notif, waitErr := conn.Conn().WaitForNotification(ctx)
		if waitErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("wait %s notification: %w", ch, waitErr)
		}
		if onNotify != nil && notif != nil {
			onNotify(notif.Payload)
		}
	}
}

// ListenOutbox subscribes to PostgreSQL LISTEN/NOTIFY on OutboxNotifyChannel until ctx is canceled.
func (s *Store) ListenOutbox(ctx context.Context, onNotify func(payload string)) error {
	return s.ListenChannel(ctx, OutboxNotifyChannel, onNotify)
}

// WithTx executes fn inside a database transaction pinned to tenantID via
// PostgreSQL session-local configuration app.tenant_id.
func (s *Store) WithTx(ctx context.Context, tenantID string, fn func(pgx.Tx) error) error {
	if s == nil || s.pool == nil {
		return fmt.Errorf("%w: uninitialized store", ErrInvalidArgument)
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return ErrEmptyTenant
	}
	if fn == nil {
		return fmt.Errorf("%w: nil transaction callback", ErrInvalidArgument)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}

	_, err = tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tid)
	if err != nil {
		return abortTx(ctx, tx, fmt.Errorf("set app.tenant_id: %w", err))
	}

	if runErr := fn(tx); runErr != nil {
		return abortTx(ctx, tx, runErr)
	}

	if commitErr := tx.Commit(ctx); commitErr != nil {
		return fmt.Errorf("commit tx: %w", commitErr)
	}
	return nil
}

func abortTx(ctx context.Context, tx pgx.Tx, cause error) error {
	rbErr := tx.Rollback(ctx)
	if rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
		return errors.Join(cause, fmt.Errorf("rollback tx: %w", rbErr))
	}
	return cause
}

// Migrate executes embedded SQL migrations in lexical order inside an atomic transaction,
// tracking applied versions and SHA-256 digests in tone_parts.schema_migrations (owned by tone_migrator).
func Migrate(ctx context.Context, adminPool *pgxpool.Pool) error {
	if adminPool == nil {
		return fmt.Errorf("%w: nil admin pool", ErrInvalidArgument)
	}

	files, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return fmt.Errorf("list embedded migrations: %w", err)
	}
	if len(files) == 0 {
		return fmt.Errorf("%w: no sql migrations found", ErrInvalidArgument)
	}
	sort.Strings(files)

	tx, err := adminPool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin migration tx: %w", err)
	}
	if _, lockErr := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(769002026)"); lockErr != nil {
		return abortTx(ctx, tx, fmt.Errorf("acquire migration lock: %w", lockErr))
	}

	if _, sErr := tx.Exec(ctx, `
		DO $$
		BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_migrator') THEN
				CREATE ROLE tone_migrator NOLOGIN;
			END IF;
		END
		$$;
		CREATE SCHEMA IF NOT EXISTS tone_parts AUTHORIZATION tone_migrator;
		ALTER SCHEMA tone_parts OWNER TO tone_migrator;
		CREATE TABLE IF NOT EXISTS tone_parts.schema_migrations (
			version    TEXT PRIMARY KEY,
			sha256     TEXT NOT NULL,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		ALTER TABLE tone_parts.schema_migrations OWNER TO tone_migrator;
	`); sErr != nil {
		return abortTx(ctx, tx, fmt.Errorf("ensure tone_parts.schema_migrations: %w", sErr))
	}

	for _, name := range files {
		raw, readErr := fs.ReadFile(migrations.FS, name)
		if readErr != nil {
			return abortTx(ctx, tx, fmt.Errorf("read migration %s: %w", name, readErr))
		}
		sum := sha256.Sum256(raw)
		digest := hex.EncodeToString(sum[:])

		var recordedSHA string
		qErr := tx.QueryRow(ctx, `
			SELECT sha256
			FROM tone_parts.schema_migrations
			WHERE version = $1
		`, name).Scan(&recordedSHA)
		if qErr == nil {
			if recordedSHA != digest {
				return abortTx(ctx, tx, fmt.Errorf("migration %s sha256 mismatch: recorded=%s actual=%s", name, recordedSHA, digest))
			}
			continue
		}
		if !errors.Is(qErr, pgx.ErrNoRows) {
			return abortTx(ctx, tx, fmt.Errorf("check migration %s: %w", name, qErr))
		}

		if _, execErr := tx.Exec(ctx, string(raw)); execErr != nil {
			return abortTx(ctx, tx, fmt.Errorf("apply migration %s: %w", name, execErr))
		}
		if _, insErr := tx.Exec(ctx, `
			INSERT INTO tone_parts.schema_migrations (version, sha256)
			VALUES ($1, $2)
		`, name, digest); insErr != nil {
			return abortTx(ctx, tx, fmt.Errorf("record migration %s: %w", name, insErr))
		}
	}

	if _, ownErr := tx.Exec(ctx, `
		DO $$
		BEGIN
			IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_migrator') THEN
				ALTER TABLE tone_parts.schema_migrations OWNER TO tone_migrator;
			END IF;
		END
		$$;
	`); ownErr != nil {
		return abortTx(ctx, tx, fmt.Errorf("set schema_migrations owner: %w", ownErr))
	}

	if commitErr := tx.Commit(ctx); commitErr != nil {
		return fmt.Errorf("commit migrations: %w", commitErr)
	}
	return nil
}

// EnsureAppRole creates or updates a non-superuser NOBYPASSRLS login role and grants
// DML and sequence privileges across all 26 public tables so RLS policies physically apply.
func EnsureAppRole(ctx context.Context, adminPool *pgxpool.Pool, roleName, password string) error {
	if adminPool == nil {
		return fmt.Errorf("%w: nil admin pool", ErrInvalidArgument)
	}
	role := strings.TrimSpace(roleName)
	if !validRoleIdent.MatchString(role) {
		return fmt.Errorf("%w: invalid role identifier %q", ErrInvalidArgument, roleName)
	}
	if password == "" {
		return fmt.Errorf("%w: empty role password", ErrInvalidArgument)
	}

	quotedIdent := pgx.Identifier{role}.Sanitize()
	escapedRoleLit := strings.ReplaceAll(role, "'", "''")
	escapedPassLit := strings.ReplaceAll(password, "'", "''")

	tx, err := adminPool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin role setup tx: %w", err)
	}
	if _, lockErr := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(769002027)"); lockErr != nil {
		return abortTx(ctx, tx, fmt.Errorf("acquire role setup lock: %w", lockErr))
	}

	roleDDL := fmt.Sprintf(`
DO $role$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = '%s') THEN
        CREATE ROLE %s WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD '%s';
    ELSE
        ALTER ROLE %s WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD '%s';
    END IF;
END
$role$;`, escapedRoleLit, quotedIdent, escapedPassLit, quotedIdent, escapedPassLit)

	if _, err := tx.Exec(ctx, roleDDL); err != nil {
		return abortTx(ctx, tx, fmt.Errorf("ensure role %s: %w", role, err))
	}

	grants := []string{
		fmt.Sprintf("GRANT USAGE ON SCHEMA public TO %s", quotedIdent),
		fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE
			tenants, trunks, routes, entries, resources,
			schedules, guards, schemas, records, briefs,
			speech_cfg, voices, calls, utterances, outbox,
			users, devices, licenses, audits, diag_incidents,
			kb_docs, kb_chunks, provider_creds, depts,
			tag_defs, tag_events
			TO %s`, quotedIdent),
		fmt.Sprintf("GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA public TO %s", quotedIdent),
		fmt.Sprintf("GRANT USAGE ON SCHEMA tone_sys TO %s", quotedIdent),
		fmt.Sprintf("GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA tone_sys TO %s", quotedIdent),
		fmt.Sprintf("REVOKE ALL ON SCHEMA tone_parts FROM PUBLIC, %s", quotedIdent),
	}

	for _, stmt := range grants {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return abortTx(ctx, tx, fmt.Errorf("grant privileges to %s: %w", role, err))
		}
	}

	if commitErr := tx.Commit(ctx); commitErr != nil {
		return fmt.Errorf("commit role setup: %w", commitErr)
	}
	return nil
}
