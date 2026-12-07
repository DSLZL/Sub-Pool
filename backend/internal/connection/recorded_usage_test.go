package connection

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strconv"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/fakesub2api"
)

func TestRecordedUsageLatestUsesPreciseTimeAndActualInterval(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	fixture := httptest.NewServer(fakesub2api.New(fakesub2api.Options{}))
	defer fixture.Close()
	config := save(t, s, token, fixture.URL)
	account := adoptManaged(t, s, token, config, 1, "Recorded account")

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	captured := end.Add(time.Hour)
	insert := func(at time.Time) string {
		t.Helper()
		body, err := json.Marshal(UsageCapture{
			AccountID: account.ID, SourceID: account.SourceID, ConnectionRevision: config.Revision,
			StartAt: start, EndAt: end, CapturedAt: at, State: "exhausted",
		})
		if err != nil {
			t.Fatal(err)
		}
		var id string
		err = db.QueryRow(ctx, `INSERT INTO usage_captures(account_id,actor_id,captured_at,snapshot)
			VALUES($1,(SELECT id FROM auth_users WHERE role='admin'),$2,$3::jsonb) RETURNING id::text`,
			account.ID, captured, body).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	insert(captured.Add(900 * time.Nanosecond))
	expected := insert(captured.Add(900 * time.Nanosecond))
	manualHead := insert(captured.Add(100 * time.Nanosecond))
	query := RecordedUsageQuery{AccountIDs: []string{account.ID}, ParticipantBreakdown: "summary",
		AttributedUsageQuery: AttributedUsageQuery{After: "0", Grain: "day", StartAt: end.Format(time.RFC3339Nano), EndAt: end.Add(time.Hour).Format(time.RFC3339Nano)}}
	explicit, err := s.GetRecordedUsage(ctx, token, query)
	if err != nil || explicit.Selection != "" || explicit.View != nil || len(explicit.MissingAccounts) != 1 {
		t.Fatalf("explicit query must stay empty: %+v %v", explicit, err)
	}
	query.FallbackLatest = true
	latest, err := s.GetRecordedUsage(ctx, token, query)
	if err != nil || latest.View == nil || latest.Selection != "latest" || len(latest.MissingAccounts) != 0 {
		t.Fatalf("latest fallback unavailable: %+v %v", latest, err)
	}
	view := latest.View
	if len(view.History.Selections) != 1 || view.History.Selections[0].ID != expected ||
		!view.History.Selections[0].CapturedAt.Equal(captured.Add(900*time.Nanosecond)) ||
		!view.QueryStartAt.Equal(start) || !view.QueryEndAt.Equal(end) {
		t.Fatalf("fallback selected a different capture or interval: %+v", view.History.Selections)
	}
	if latest.ParticipantBreakdown == nil || len(*latest.ParticipantBreakdown) != 0 {
		t.Fatal("requested empty participant breakdown must use an empty array")
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, head, _, err := estimateHeads(ctx, tx, account.ID); err != nil || head != manualHead {
		t.Fatalf("maintenance lost retained capture head: %s (%v)", head, err)
	}
}

func TestRecordedUsageSegmentsMatchExactClippedFacts(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	upstream, _ := poolUpstream(t)
	c := save(t, s, token, upstream.URL)
	a := adoptManaged(t, s, token, c, 1, "Segment account")
	p := createParticipant(t, s, token, c, 21, "Visible member")
	q := createParticipant(t, s, token, c, 22, "Other member")
	day := time.Date(2028, 3, 1, 0, 0, 0, 0, time.UTC)
	midnight := day.Add(16 * time.Hour)
	var id int64
	err := db.QueryRow(ctx, `INSERT INTO usage_captures(account_id,captured_at,snapshot,collection_day)
		VALUES($1,$2,'{}',$3::date) RETURNING id`, a.ID, day.Add(24*time.Hour), day.Format(weeklyDate)).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO usage_capture_facts(capture_id,upstream_id,fact)
		SELECT $1,n,jsonb_build_object('id',n::text) FROM generate_series(1,4400) n`, id)
	exec(t, db, `INSERT INTO usage_attributions(capture_id,upstream_id,participant_id,binding_id,participant_name,basis)
		SELECT $1,n,p.id,b.id,p.name,'local_binding_at_log_time' FROM generate_series(1,4400) n
		JOIN participant_bindings b ON b.upstream_user_id=21+n%2 JOIN participants p ON p.id=b.participant_id`, id)
	exec(t, db, `INSERT INTO usage_fact_projections(capture_id,upstream_id,account_id,model,created_seconds,created_nanoseconds,total_cost,actual_cost)
		SELECT $1,n,$2,'model',CASE WHEN n<=1200 THEN $3::bigint-1 ELSE $3::bigint END,
			CASE WHEN n<=800 THEN 999999998 WHEN n<=1200 THEN 999999999 WHEN n<=2300 THEN 0 WHEN n<=3300 THEN 1 ELSE 2 END,
			0.000000000000000001,CASE WHEN n=1300 THEN NULL ELSE 0 END FROM generate_series(1,4400) n`, id, a.ID, midnight.Unix())
	exec(t, db, `INSERT INTO usage_projection_progress(capture_id,complete) VALUES($1,true)`, id)
	reader, err := s.auth.CreateUser(ctx, token, auth.UserCreate{Username: "segment-reader", Password: "ReaderPassword123", Enabled: true,
		Grants: auth.Grants{Features: []string{"usage"}, AccountIDs: []string{a.ID}, ParticipantIDs: []string{p.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	_, readerToken, err := s.auth.Login(ctx, reader.Username, "ReaderPassword123", netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	location, err := time.LoadLocation("Asia/Taipei")
	if err != nil {
		t.Fatal(err)
	}
	from, until := midnight.Add(-time.Nanosecond), midnight.Add(2*time.Nanosecond)
	windows := map[string][]UsageSelection{strconv.FormatInt(id, 10): {{StartAt: from, EndAt: until}}}
	input := AttributedUsageQuery{After: "0", Grain: "day", participantBreakdown: "day"}
	base := AttributedUsageView{StartAt: from, EndAt: until, QueryStartAt: &from, QueryEndAt: &until}
	read := func(session string) AttributedUsageView {
		t.Helper()
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		access, err := s.auth.AuthorizeRead(ctx, tx, session, "usage")
		if err != nil {
			t.Fatal(err)
		}
		out, err := readProjectedUsage(ctx, tx, access, input, []int64{id}, location, base, windows, false)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	plain, scoped := read(token), read(readerToken)
	if plain.Summary.RequestCount != "2500" || plain.Summary.Metrics["actual_cost"] != nil ||
		len(plain.Buckets) != 2 || plain.Buckets[0].RequestCount != "400" || plain.Buckets[1].RequestCount != "2100" ||
		scoped.Summary.RequestCount != "1250" || len(scoped.Groups) != 1 || *scoped.Groups[0].ParticipantID != p.ID || p.ID == q.ID {
		t.Fatal("unexpected exact window or scoped totals")
	}
	if worked, err := s.processReadProjections(ctx); err != nil || !worked {
		t.Fatal("segment summaries were not built", err)
	}
	if !reflect.DeepEqual(read(token), plain) || !reflect.DeepEqual(read(readerToken), scoped) {
		t.Fatal("segment summary changed a clipped or scoped result")
	}
}
