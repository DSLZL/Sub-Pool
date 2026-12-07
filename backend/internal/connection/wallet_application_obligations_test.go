package connection

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
)

func TestOnlyProvenRetiredWalletApplicationsReleaseCurrentWrites(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	server, _ := poolUpstream(t)
	config := save(t, s, token, server.URL)
	account := adoptManaged(t, s, token, config, 1, "Root")
	p := createParticipant(t, s, token, config, 21, "Member")
	id := seedArchivedWalletApplication(t, db, p)
	history, err := s.GetWalletApplication(ctx, token, id)
	if err != nil || history.Unit != "simulated_wallet_usd" || history.Simulation == nil ||
		*history.Simulation != archivedSimulation || history.State != "unknown" || history.Details == nil ||
		history.Details.Input.Simulation == nil || *history.Details.Input.Simulation != archivedSimulation ||
		history.Details.SimulationWrite == nil || history.Details.SimulationProof == nil ||
		history.Details.SimulationWrite.Request.OperationID != p.ID || history.Details.SimulationProof.Protocol != simulationProtocol {
		t.Fatal("missing historical simulation evidence", history, err)
	}
	now := time.Now().UTC()
	check := MaintenanceInput{MaintenanceScope: MaintenanceScope{AccountID: account.ID,
		From: now.Add(-time.Hour).Format(time.RFC3339Nano), Until: now.Format(time.RFC3339Nano)},
		Kind: "rebuild", RulesVersion: maintenanceRules}
	next := SaveInput{BaseURL: "https://next.example", Revision: config.Revision, CredentialAction: "clear", Confirmation: "更换地址"}
	assertObligation := func(want string) {
		t.Helper()
		impact, err := s.GetConnectionImpact(ctx, token)
		if err != nil || impact.WalletUnconfirmed != want {
			t.Fatal("wrong current source obligation count", impact, err)
		}
		preflight, err := s.PreflightMaintenance(ctx, token, check)
		blocked := slices.ContainsFunc(preflight.Issues, func(issue MaintenanceIssue) bool {
			return issue.Blocking && issue.Code == "REMOTE_OPERATION_UNRESOLVED"
		})
		if err != nil || blocked != (want == "1") {
			t.Fatal("wrong maintenance obligation", preflight.Issues, err)
		}
		if want == "1" {
			if _, err = s.ExitParticipant(ctx, token, p.ID, p.Revision, p.Name); !errors.Is(err, errParticipantExitBlocked) {
				t.Fatal("uncertain wallet request allowed exit", err)
			}
			if _, err = s.Save(ctx, token, next); !errors.Is(err, auth.ErrConflict) {
				t.Fatal("uncertain wallet request allowed source change", err)
			}
		}
	}
	assertObligation("0")

	exec(t, db, `UPDATE wallet_application_requests SET snapshot=snapshot #- '{simulation,epoch}' WHERE id=$1`, id)
	assertObligation("1")
	exec(t, db, `UPDATE wallet_application_requests SET snapshot=jsonb_set(snapshot,'{simulation,epoch}',to_jsonb($2::text)) WHERE id=$1`,
		id, archivedSimulation.Epoch)

	exec(t, db, `INSERT INTO wallet_application_results(application_id,recorded_at,resolved,snapshot)
		VALUES($1,now(),false,'{"unit":"native_wallet","state":"unknown","dispatch_state":"unknown",
			"details":{"input":{"native_delta":"1"},"native_adjustment":{}}}')`, id)
	assertObligation("1")
	exec(t, db, `DELETE FROM wallet_application_results WHERE application_id=$1`, id)
	assertObligation("0")

	if _, err = s.ExitParticipant(ctx, token, p.ID, p.Revision, p.Name); err != nil {
		t.Fatal("retired simulator held exit", err)
	}
	if switched, err := s.Save(ctx, token, next); err != nil || !switched.SourceChanged {
		t.Fatal("retired simulator held source change", switched, err)
	}
	if receipt, err := s.GetWalletApplication(ctx, token, id); err != nil || !reflect.DeepEqual(receipt, history) {
		t.Fatal("releasing the runtime obligation rewrote history", receipt, err)
	}
}
