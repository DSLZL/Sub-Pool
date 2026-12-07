package backups

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"sub-pool/backend/internal/database"
)

func prepareArchiveCandidate(ctx context.Context, tx pgx.Tx, target schema, fingerprint, format string, migrations map[string]string, load func(schema) (streamFooter, error)) (streamFooter, error) {
	var receipt streamFooter
	if maps.Equal(migrations, target.Migrations) {
		if fingerprint != target.Fingerprint {
			return receipt, ErrSchema
		}
		return load(target)
	}
	// The two projection migrations were supported together. v1 predates the streaming catalog.
	if migrations[weeklyGroupsMigration] == "" || format != fileFormat && migrations[streamingMigration] == "" ||
		migrations[usageProjectionMigration] != "" && migrations[weeklyProjectionMigration] == "" {
		return receipt, ErrSchema
	}

	var searchPath string
	if err := tx.QueryRow(ctx, `SELECT current_setting('search_path')`).Scan(&searchPath); err != nil {
		return receipt, err
	}
	if _, err := tx.Exec(ctx, `SET LOCAL search_path TO pg_temp`); err != nil {
		return receipt, err
	}
	if err := database.ReplayMigrations(ctx, tx, migrations); err != nil {
		if errors.Is(err, database.ErrMigrationMismatch) {
			err = ErrSchema
		}
		return receipt, err
	}
	source, err := readReplaySchema(ctx, tx, migrations)
	if err != nil {
		return receipt, err
	}
	if source.Fingerprint != fingerprint {
		return receipt, ErrSchema
	}
	receipt, err = load(source)
	if err != nil {
		return receipt, err
	}

	order, err := importOrder(ctx, tx, source)
	if err != nil {
		return receipt, err
	}
	for _, name := range slices.Backward(order) {
		if _, err = tx.Exec(ctx, `DELETE FROM `+source.table(name)); err != nil {
			return receipt, err
		}
	}
	if err = copyArchiveRows(ctx, tx, source, order, tempTable, source.table); err != nil {
		return receipt, err
	}
	if err = restartSequences(ctx, tx, source, receipt.Sequences); err != nil {
		return receipt, err
	}
	if err = dropReplayTables(ctx, tx, order, tempTable); err != nil {
		return receipt, err
	}
	if err = database.ReplayMigrations(ctx, tx, target.Migrations); err != nil {
		var invalid *pgconn.PgError
		if errors.As(err, &invalid) && (invalid.ConstraintName == "retiring_audit_evidence" || invalid.Code == "22P02" || invalid.Code == "22003") {
			err = ErrInvalid
		}
		return receipt, err
	}
	upgraded, err := readSchema(ctx, tx)
	if err != nil {
		return receipt, err
	}
	if upgraded.Fingerprint != target.Fingerprint {
		return receipt, ErrSchema
	}

	tables := archiveBusinessTables(target)
	receipt.Sequences = []sequenceNext{}
	for _, name := range tables {
		if err = createCandidate(ctx, tx, target, name); err != nil {
			return receipt, err
		}
		receipt.Sequences, err = readSequenceHeads(ctx, tx, upgraded, name, receipt.Sequences)
		if err != nil {
			return receipt, err
		}
	}
	if err = copyArchiveRows(ctx, tx, target, tables, upgraded.table, tempTable); err != nil {
		return receipt, err
	}
	if err = dropReplayTables(ctx, tx, slices.Sorted(maps.Keys(upgraded.Tables)), upgraded.table); err != nil {
		return receipt, err
	}
	if _, err = tx.Exec(ctx, `SELECT set_config('search_path',$1,true)`, searchPath); err != nil {
		return receipt, err
	}
	return receipt, validateCandidate(ctx, tx, target, receipt.Manifest.IncludeSecrets, receipt.Sequences)
}

func readReplaySchema(ctx context.Context, tx pgx.Tx, migrations map[string]string) (schema, error) {
	s := schema{Migrations: migrations, Tables: make(map[string]tableSchema)}
	if err := tx.QueryRow(ctx, `SELECT pg_my_temp_schema()::regnamespace::text`).Scan(&s.Namespace); err != nil {
		return s, err
	}
	tables, err := schemaTableNames(ctx, tx, s.Namespace)
	if err != nil {
		return s, err
	}
	return describeSchema(ctx, tx, s, tables)
}

func copyArchiveRows(ctx context.Context, tx pgx.Tx, shape schema, tables []string, from, to func(string) string) error {
	for _, name := range tables {
		columns := columnSQL(names(shape.Tables[name].Columns))
		if _, err := tx.Exec(ctx, `INSERT INTO `+to(name)+` (`+columns+`) OVERRIDING SYSTEM VALUE SELECT `+columns+` FROM `+from(name)); err != nil {
			return err
		}
	}
	return nil
}

func restartSequences(ctx context.Context, tx pgx.Tx, shape schema, heads []sequenceNext) error {
	for _, head := range heads {
		var sequence string
		for _, col := range shape.Tables[head.Table].Columns {
			if col.Name == head.Column && col.Sequence != nil {
				sequence = col.Sequence.Name
			}
		}
		if sequence == "" {
			return ErrSchema
		}
		// ALTER SEQUENCE rolls back with the candidate or replacement.
		if _, err := tx.Exec(ctx, `ALTER SEQUENCE `+ident(shape.Namespace, sequence)+` RESTART WITH `+head.Next); err != nil {
			return err
		}
	}
	return nil
}

func dropReplayTables(ctx context.Context, tx pgx.Tx, tables []string, qualify func(string) string) error {
	names := make([]string, 0, len(tables))
	for _, table := range tables {
		names = append(names, qualify(table))
	}
	_, err := tx.Exec(ctx, `DROP TABLE `+strings.Join(names, ","))
	return err
}
