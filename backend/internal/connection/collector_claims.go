package connection

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"sub-pool/backend/internal/telemetry"
)

type workerDatabase interface {
	Begin(context.Context) (pgx.Tx, error)
}

type collectorGenerationKey struct{}
type collectorClaimKey struct{}

var errCollectorSuperseded = errors.New("collector leadership ended")

type collectorClaim struct {
	kind, key, generation, token string
}

func collectorGeneration(ctx context.Context) string {
	generation, _ := ctx.Value(collectorGenerationKey{}).(string)
	return generation
}

func startCollectorGeneration(ctx context.Context, conn *pgxpool.Conn, generation string) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `INSERT INTO background_work_claims(kind,work_key,generation,token)
		VALUES('leader','collector',$1,pg_backend_pid()::text)
		ON CONFLICT(kind,work_key) DO UPDATE SET generation=excluded.generation,token=excluded.token`, generation); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM background_work_claims WHERE kind<>'leader'`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func stopCollectorGeneration(ctx context.Context, conn *pgxpool.Conn, generation string) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	result, err := tx.Exec(ctx, `DELETE FROM background_work_claims WHERE kind='leader' AND work_key='collector' AND generation=$1`, generation)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 1 {
		if _, err = tx.Exec(ctx, `DELETE FROM background_work_claims WHERE generation=$1`, generation); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE monitoring_worker SET heartbeat_at=NULL WHERE singleton`); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func lockCollectorGeneration(ctx context.Context, tx pgx.Tx) error {
	generation := collectorGeneration(ctx)
	if generation == "" {
		return nil
	}
	var token string
	// A disconnected leader leaves the generation row behind until the next takeover.
	err := tx.QueryRow(ctx, `SELECT leader.token FROM background_work_claims leader
		WHERE leader.kind='leader' AND leader.work_key='collector' AND leader.generation=$1
		AND EXISTS(SELECT 1 FROM pg_locks l WHERE l.locktype='advisory' AND l.granted
			AND l.pid=leader.token::integer AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database())
			AND l.classid=($2::bigint>>32)::oid AND l.objid=($2::bigint & 4294967295)::oid AND l.objsubid=1)
		FOR SHARE OF leader`, generation, collectorLock).Scan(&token)
	if errors.Is(err, pgx.ErrNoRows) {
		return errCollectorSuperseded
	}
	return err
}

func lockCollectorWork(ctx context.Context, tx pgx.Tx) error {
	if err := lockCollectorGeneration(ctx, tx); err != nil {
		return err
	}
	if claim, ok := ctx.Value(collectorClaimKey{}).(collectorClaim); ok {
		var token string
		return tx.QueryRow(ctx, `SELECT token FROM background_work_claims
			WHERE kind=$1 AND work_key=$2 AND generation=$3 AND token=$4 AND expires_at>clock_timestamp() FOR SHARE`,
			claim.kind, claim.key, claim.generation, claim.token).Scan(&token)
	}
	return nil
}

func claimCollectorWork(ctx context.Context, tx pgx.Tx, kind, key string) (collectorClaim, error) {
	generation := collectorGeneration(ctx)
	if generation == "" {
		return collectorClaim{}, nil
	}
	token, err := newAttemptID()
	if err != nil {
		return collectorClaim{}, err
	}
	deadline, _ := ctx.Deadline()
	result, err := tx.Exec(ctx, `INSERT INTO background_work_claims(kind,work_key,generation,token,expires_at)
		VALUES($1,$2,$3,$4,clock_timestamp()+$5::bigint*interval '1 microsecond')
		ON CONFLICT(kind,work_key) DO UPDATE SET generation=excluded.generation,token=excluded.token,expires_at=excluded.expires_at
		WHERE background_work_claims.expires_at<=clock_timestamp()`, kind, key, generation, token, time.Until(deadline).Microseconds())
	if err != nil {
		return collectorClaim{}, err
	}
	if result.RowsAffected() == 0 {
		return collectorClaim{}, pgx.ErrNoRows
	}
	return collectorClaim{kind: kind, key: key, generation: generation, token: token}, nil
}

func withCollectorClaim(ctx context.Context, claim collectorClaim) context.Context {
	if claim.token == "" {
		return ctx
	}
	return context.WithValue(ctx, collectorClaimKey{}, claim)
}

func (s *Service) releaseCollectorClaim(ctx context.Context, claim collectorClaim) {
	if claim.token == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if _, err := s.pool.Exec(ctx, `DELETE FROM background_work_claims WHERE kind=$1 AND work_key=$2 AND generation=$3 AND token=$4`,
		claim.kind, claim.key, claim.generation, claim.token); err != nil {
		telemetry.Error(ctx, "collector_claim_release", err)
	}
}
