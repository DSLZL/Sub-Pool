package backups

import (
	"bytes"
	"context"
	"reflect"
	"testing"
)

func TestRestoreBlockersBothSides(t *testing.T) {
	f := setup(t)
	seedEveryBusinessTable(t, f)
	exec(t, f.pool, `WITH native_result AS (
		UPDATE wallet_application_results SET snapshot=(snapshot-'simulation')||
		 '{"unit":"native_wallet","details":{"input":{"native_delta":"1"},"native_adjustment":{"ledger_id":"1","balance_after":"2"}}}'::jsonb
		RETURNING application_id
	)
	UPDATE wallet_application_requests SET snapshot=(snapshot-'simulation')||
	 '{"unit":"native_wallet","details":{"input":{"native_delta":"1"}}}'::jsonb
	WHERE id=(SELECT application_id FROM native_result)`)
	archive := export(t, f, true)
	raw := downloadBytes(t, f, archive.ID, "")
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	shape, err := readSchema(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.loadArchiveCandidate(ctx, tx, shape, bytes.NewReader(raw), int64(len(raw))); err != nil {
		t.Fatal(err)
	}
	if reasons, err := restoreBlockers(ctx, tx, shape, true); err != nil || len(reasons) != 0 {
		t.Fatal("confirmed work blocked a restore", reasons, err)
	}
	for _, side := range []struct {
		name, reason string
		table        func(string) string
	}{
		{"current", "REMOTE_WRITE_UNCONFIRMED", shape.table},
		{"candidate", "BACKUP_REMOTE_WRITE_UNCONFIRMED", tempTable},
	} {
		dispatch, pricing, results := side.table("dispatch_pauses"), side.table("pricing_changes"), side.table("wallet_application_results")
		for _, tc := range []struct{ name, query string }{
			{"dispatch pausing", `UPDATE ` + dispatch + ` SET state='pausing'`},
			{"dispatch paused", `UPDATE ` + dispatch + ` SET state='paused'`},
			{"dispatch restoring", `UPDATE ` + dispatch + ` SET state='restoring'`},
			{"dispatch review required", `UPDATE ` + dispatch + ` SET state='needs_review'`},
			{"price applying", `UPDATE ` + pricing + ` SET state='applying'`},
			{"price applied", `UPDATE ` + pricing + ` SET state='applied'`},
			{"price reverting", `UPDATE ` + pricing + ` SET state='reverting'`},
			{"price review required", `UPDATE ` + pricing + ` SET state='needs_review'`},
			{"wallet unknown", `UPDATE ` + results + ` SET resolved=false,snapshot=snapshot||'{"state":"unknown","dispatch_state":"unknown"}'::jsonb`},
			{"wallet amount mismatch", `UPDATE ` + results + ` SET snapshot=jsonb_set(snapshot,'{details,input,native_delta}','"3"')`},
			{"wallet result missing", `DELETE FROM ` + results},
		} {
			t.Run(side.name+"/"+tc.name, func(t *testing.T) {
				change, err := tx.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer change.Rollback(ctx)
				if _, err = change.Exec(ctx, tc.query); err != nil {
					t.Fatal(err)
				}
				reasons, err := restoreBlockers(ctx, change, shape, true)
				if err != nil || !reflect.DeepEqual(reasons, []string{side.reason}) {
					t.Fatal("restore blocker on wrong side or missing", reasons, err)
				}
			})
		}
	}
}
