package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
)

func TestBackgroundRevocationCancelsOwnedJobs(t *testing.T) {
	for _, operation := range []string{"disable", "demote", "delete", "local reset"} {
		t.Run(operation, func(t *testing.T) {
			s, db, token, c, _ := maintenanceFixture(t)
			ctx := context.Background()
			session, err := s.auth.Current(ctx, token, false)
			if err != nil {
				t.Fatal(err)
			}
			owner := session.User
			grants := auth.Grants{Features: []string{}, AccountIDs: []string{}, ParticipantIDs: []string{}}
			other, err := s.auth.CreateUser(ctx, token, auth.UserCreate{Username: "replacement", Password: "ReplacementTest123", Role: "admin", CurrentPassword: "TestPassword123", Enabled: true, Grants: grants})
			if err != nil {
				t.Fatal(err)
			}
			_, otherToken, err := s.auth.Login(ctx, other.Username, "ReplacementTest123", netip.MustParseAddr("127.0.0.1"))
			if err != nil {
				t.Fatal(err)
			}
			a := passiveManaged(t, s, token, c, 1)
			observation := collectObservation(t, s, db, token, c, a)
			plan, err := s.PreflightMaintenance(ctx, token, maintenanceInputFor(a, observation, observation))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.ApplyMaintenancePlan(ctx, token, plan.ID, plan.Basis.Fingerprint, true); err != nil {
				t.Fatal(err)
			}
			advanceCollectionFixture(t, db)
			run := queueAccount(t, s, token, c, a.ID)
			day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
			input := UsageCaptureInput{AccountReadInput: readInput(a, c), StartAt: day.Format(time.RFC3339), EndAt: day.AddDate(0, 0, 1).Format(time.RFC3339)}
			if _, err = s.QueueUsageDays(ctx, token, input); err != nil {
				t.Fatal(err)
			}
			exec(t, db, `INSERT INTO usage_day_jobs(source_id,account_id,day,connection_revision,fingerprint,scheduled)
				SELECT source_id,account_id,day-1,connection_revision,fingerprint,true FROM usage_day_jobs WHERE account_id=$1`, a.ID)
			exec(t, db, `INSERT INTO notifications(event_key,kind,subject_type,subject_id,config_revision,channel,from_address,recipient_address,subject,body,event_reason,actor_id,actor_revision,actor_digest,request_key,created_at,state,reason)
				SELECT 'test:'||id,'test','system','mail',1,'smtp','from@example.test','to@example.test','test','test','TEST',id,revision,decode(repeat('ab',32),'hex'),id,clock_timestamp(),'queued','QUEUED'
				FROM auth_users WHERE id IN ($1,$2)`, owner.ID, other.ID)
			leader, err := db.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer leader.Release()
			job, config, account, _, err := s.nextUsageDay(ctx, leader)
			if err != nil || job.scheduled || job.actor == nil || *job.actor != owner.ID {
				t.Fatal("manual usage batch was not selected", err)
			}
			update := auth.UserUpdate{ID: owner.ID, Username: owner.Username, Revision: owner.Revision, Enabled: operation != "disable", Role: "admin", CurrentPassword: "ReplacementTest123", Grants: grants}
			if operation == "demote" {
				update.Role = "user"
			}
			var changed auth.ManagedUser
			switch operation {
			case "disable", "demote":
				if operation == "disable" {
					exec(t, db, `ALTER TABLE management_events ADD CONSTRAINT reject_revocation CHECK (action <> 'usage.days.cancel') NOT VALID`)
					if _, err = s.auth.UpdateUser(ctx, otherToken, update); err == nil {
						t.Fatal("revoked despite an audit failure")
					}
					if _, err = s.auth.Current(ctx, token, false); err != nil {
						t.Fatal("audit failure revoked the existing session", err)
					}
					exec(t, db, `ALTER TABLE management_events DROP CONSTRAINT reject_revocation`)
				}
				changed, err = s.auth.UpdateUser(ctx, otherToken, update)
			case "delete":
				const origin = "http://127.0.0.1:3000"
				boundary, err := auth.NewHandler(s.auth, origin, true)
				if err != nil {
					t.Fatal(err)
				}
				body, err := json.Marshal(map[string]string{"id": owner.ID, "revision": owner.Revision, "confirmation": owner.Username, "role": "admin"})
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodPost, "/api/v1/users/delete", bytes.NewReader(body))
				r.Header.Set("Origin", origin)
				r.Header.Set("Content-Type", "application/json")
				r.AddCookie(&http.Cookie{Name: "sub_pool_dev_session", Value: otherToken})
				w := httptest.NewRecorder()
				boundary.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("deletion: %d %s", w.Code, w.Body)
				}
			case "local reset":
				err = s.auth.ResetAdministratorPassword(ctx, owner.Username, "RestartTestPassword123")
			}
			if err != nil {
				t.Fatal(err)
			}
			if operation == "disable" || operation == "demote" {
				update.Revision, update.Enabled, update.Role = changed.Revision, true, "admin"
				if _, err = s.auth.UpdateUser(ctx, otherToken, update); err != nil {
					t.Fatal(err)
				}
			}
			if err = s.saveUsageDayBatch(ctx, leader, job, config, account, usageDayBatch{state: "complete", reason: "COMPLETE"}, false, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			var collection, usage, maintenance, mail, scheduled, otherMail bool
			var audits int
			err = db.QueryRow(ctx, `SELECT
				(SELECT state='skipped' AND reason='ACTOR_UNAVAILABLE' FROM collection_jobs WHERE run_id=$1),
				(SELECT state='blocked' AND reason='AUTHORITY_CHANGED' AND published_capture_id IS NULL AND revision=$5::bigint+1 FROM usage_day_jobs WHERE actor_id=$2),
				(SELECT state='failed' AND reason='ACTOR_UNAVAILABLE' FROM maintenance_plans WHERE id=$3),
				(SELECT state='skipped' AND reason='ACTOR_UNAVAILABLE' FROM notifications WHERE actor_id=$2),
				(SELECT state='queued' FROM usage_day_jobs WHERE scheduled),
				(SELECT state='queued' FROM notifications WHERE actor_id=$4),
				(SELECT count(*) FROM management_events WHERE task_id='background_authority.revoke')`, run.ID, owner.ID, plan.ID, other.ID, job.revision).
				Scan(&collection, &usage, &maintenance, &mail, &scheduled, &otherMail, &audits)
			if err != nil || !collection || !usage || !maintenance || !mail || !scheduled || !otherMail || audits != 4 {
				t.Fatal("unexpected cancellation or audit state", collection, usage, maintenance, mail, scheduled, otherMail, audits, err)
			}
			tx, err := leader.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if identity, err := s.auth.AuthorizeBackgroundAdmin(ctx, tx, owner.ID, owner.Revision); !auth.BackgroundAuthorityLost(err) || identity.ID != "" {
				t.Fatal("revoked owner regained old background authority", identity.ID, err)
			}
		})
	}
}
