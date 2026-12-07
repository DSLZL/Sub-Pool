package database

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"sub-pool/backend/internal/telemetry"
)

//go:embed migrations/*.sql
var migrations embed.FS

var ErrMigrationMismatch = errors.New("database migrations do not match this service")

// Migrate never changes an applied migration or resets existing data.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	return apply(ctx, pool, migrations)
}

// MigrationManifest identifies the complete schema understood by this binary.
func MigrationManifest() (map[string]string, error) {
	_, manifest, err := readMigrations(migrations)
	return manifest, err
}

type migrationFile struct {
	name string
	body []byte
}

func readMigrations(source fs.FS) ([]migrationFile, map[string]string, error) {
	names, err := fs.Glob(source, "migrations/*.sql")
	if err != nil || len(names) == 0 {
		return nil, nil, errors.New("migration source unavailable")
	}
	// File systems implementing fs.GlobFS may return matches in any order.
	slices.Sort(names)
	files := make([]migrationFile, 0, len(names))
	manifest := make(map[string]string, len(names))
	for _, name := range names {
		body, err := fs.ReadFile(source, name)
		if err != nil {
			return nil, nil, err
		}
		digest := sha256.Sum256(body)
		files = append(files, migrationFile{name: name, body: body})
		manifest[name] = hex.EncodeToString(digest[:])
	}
	return files, manifest, nil
}

type migrationQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func CheckMigrations(ctx context.Context, pool *pgxpool.Pool, expected map[string]string) error {
	return checkMigrations(ctx, pool, expected)
}

func checkMigrations(ctx context.Context, db migrationQuerier, expected map[string]string) error {
	rows, err := db.Query(ctx, `SELECT name,digest FROM schema_migrations`)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var name, digest string
		if err = rows.Scan(&name, &digest); err != nil {
			return err
		}
		if want, known := expected[name]; !known || digest != want {
			return ErrMigrationMismatch
		}
		count++
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if count != len(expected) {
		return ErrMigrationMismatch
	}
	return nil
}

func apply(ctx context.Context, pool *pgxpool.Pool, source fs.FS) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, runtimeLock); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7210461101)`); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY, digest text NOT NULL)`); err != nil {
		return err
	}
	files, known, err := readMigrations(source)
	if err != nil {
		return err
	}
	if err = applyMigrationFiles(ctx, tx, files, known, true); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ReplayMigrations applies an exact embedded prefix in the current session's temporary schema.
func ReplayMigrations(ctx context.Context, tx pgx.Tx, target map[string]string) error {
	files, known, err := readMigrations(migrations)
	if err != nil {
		return err
	}
	if len(target) == 0 || len(target) > len(files) {
		return ErrMigrationMismatch
	}
	files = files[:len(target)]
	for _, file := range files {
		if target[file.name] != known[file.name] {
			return ErrMigrationMismatch
		}
	}
	var isolated bool
	if err = tx.QueryRow(ctx, `SELECT current_setting('search_path')='pg_temp'`).Scan(&isolated); err != nil {
		return err
	}
	if !isolated {
		return errors.New("migration replay requires an isolated search path")
	}
	if _, err = tx.Exec(ctx, `CREATE TEMP TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY, digest text NOT NULL) ON COMMIT DROP`); err != nil {
		return err
	}
	return applyMigrationFiles(ctx, tx, files, target, false)
}

func applyMigrationFiles(ctx context.Context, tx pgx.Tx, files []migrationFile, known map[string]string, live bool) error {
	var upgrading, projectionUpgradeChecked bool
	for _, file := range files {
		name := file.name
		digest := known[name]
		var applied string
		err := tx.QueryRow(ctx, `SELECT digest FROM schema_migrations WHERE name=$1`, name).Scan(&applied)
		if err == nil {
			upgrading = true
			if applied != digest {
				telemetry.Error(ctx, "migration_digest", ErrMigrationMismatch, slog.String("migration", name))
				return fmt.Errorf("applied migration changed: %s", name)
			}
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if live && upgrading && !projectionUpgradeChecked &&
			(name == "migrations/043_usage_fact_projection.sql" || name == "migrations/044_weekly_observation_projection.sql") {
			if err := checkProjectionUpgrade(ctx, tx); err != nil {
				return err
			}
			projectionUpgradeChecked = true
		}
		if _, err = tx.Exec(ctx, string(file.body)); err != nil {
			telemetry.Error(ctx, "migration_apply", err, slog.String("migration", name))
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO schema_migrations(name,digest) VALUES ($1,$2)`, name, digest); err != nil {
			return err
		}
	}
	if err := checkMigrations(ctx, tx, known); err != nil {
		if errors.Is(err, ErrMigrationMismatch) {
			telemetry.Error(ctx, "migration_version", ErrMigrationMismatch)
			return errors.New("database migration version is newer than this service")
		}
		return err
	}
	return nil
}

func checkProjectionUpgrade(ctx context.Context, tx pgx.Tx) error {
	// A running older process can still write raw rows after the migration.
	var otherRuntime bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid
		WHERE l.locktype='advisory' AND l.granted AND l.objsubid=1
		AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database())
		AND l.classid=($1::bigint>>32)::oid AND l.objid=($1::bigint & 4294967295)::oid
		AND a.application_name IS DISTINCT FROM current_setting('application_name'))`, runtimeLock).Scan(&otherRuntime)
	if err != nil {
		return err
	}
	if otherRuntime {
		telemetry.Log(ctx, slog.LevelError, "stop other Sub-Pool instances before installing the read projections")
		return ErrRuntimeBusy
	}
	return nil
}
