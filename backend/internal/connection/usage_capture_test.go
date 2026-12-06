package connection

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/auth"
)

const usageMaxPages = 10

func (s *Service) CaptureUsage(ctx context.Context, token string, input UsageCaptureInput) (UsageCapture, error) {
	start, end, valid := usageRange(input.StartAt, input.EndAt)
	if !validAccountRead(input.AccountReadInput) || !valid {
		return UsageCapture{}, auth.ErrInput
	}
	tx, actor, err := s.begin(ctx, token, true)
	if err != nil {
		return UsageCapture{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = readMonitoringConfig(ctx, tx, false); err != nil {
		return UsageCapture{}, err
	}
	c, err := s.config(ctx, tx, false)
	if err != nil {
		return UsageCapture{}, err
	}
	a, err := readManaged(ctx, tx, input.ID, c, false)
	if err != nil {
		return UsageCapture{}, err
	}
	if !accountReadMatches(input.AccountReadInput, a, c) {
		return UsageCapture{}, auth.ErrConflict
	}
	kind, secret, err := s.decrypt(c)
	if err != nil {
		return UsageCapture{}, err
	}
	if _, err = s.auth.AuthorizeAdmin(ctx, tx, token); err != nil {
		return UsageCapture{}, err
	}
	result := UsageCapture{
		AccountID: a.ID, SourceID: a.SourceID, ConnectionRevision: c.Revision, AccountRevision: a.Revision, UpstreamAccountID: a.UpstreamID,
		StartAt: start, EndAt: end, StartedAt: time.Now().UTC(), State: "failed", SourceCurrent: true, ConnectionCurrent: true,
		ScannedCount: "0", ObservedCount: "0", TimestampBasis: "native_created_at", Currency: "USD",
		Limitations: []string{"RETENTION_UNVERIFIED", "OFFSET_SNAPSHOT_UNVERIFIED", "HISTORICAL_BILLING_PATH_UNKNOWN", "PARTICIPANT_MAPPING_UNAVAILABLE", "REQUEST_START_TIME_UNAVAILABLE"},
	}
	// Leave time for persistence and the final authority check after bounded network reads.
	network, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	facts, scanned, lastID := []UsageFact{}, 0, int64(0)
	query := url.Values{
		"account_id": {a.UpstreamID}, "start_date": {start.Format("2006-01-02")}, "end_date": {end.Add(-time.Nanosecond).Format("2006-01-02")},
		"timezone": {"UTC"}, "page_size": {strconv.Itoa(usagePageSize)}, "exact_total": {"true"}, "sort_by": {"id"}, "sort_order": {"asc"},
	}
	dayStart, _ := time.Parse("2006-01-02", query.Get("start_date"))
	dayEnd, _ := time.Parse("2006-01-02", query.Get("end_date"))
	dayEnd = dayEnd.AddDate(0, 0, 1)
	for page := 1; page <= usageMaxPages; page++ {
		if _, err = s.auth.AuthorizeAdmin(ctx, tx, token); err != nil {
			return UsageCapture{}, err
		}
		query.Set("page", strconv.Itoa(page))
		body, check := s.upstream.get(network, c.BaseURL, "/api/v1/admin/usage?"+query.Encode(), kind, secret, "usage.read", true)
		result.Read = check
		if check.State != "available" {
			break
		}
		data, ok := parsePage(body, page, usagePageSize)
		if !ok {
			result.Read = invalid(check)
			break
		}
		total := strconv.FormatInt(*data.Total, 10)
		if result.UpstreamDayTotal != nil && *result.UpstreamDayTotal != total {
			result.Read.State, result.Read.Reason = "failed", "PAGINATION_CHANGED"
			break
		}
		projected, nextID := []UsageFact{}, lastID
		for _, item := range data.Items {
			fact, valid := projectUsage(item, a.UpstreamID, secret)
			id, _ := strconv.ParseInt(fact.ID, 10, 64)
			if !valid || id <= nextID || fact.CreatedAt.Before(dayStart) || !fact.CreatedAt.Before(dayEnd) {
				ok = false
				break
			}
			nextID = id
			if !fact.CreatedAt.Before(start) && fact.CreatedAt.Before(end) {
				projected = append(projected, fact)
			}
		}
		if !ok {
			result.Read = invalid(check)
			break
		}
		result.UpstreamDayTotal = &total
		result.PagesRead++
		scanned += len(data.Items)
		lastID = nextID
		facts = append(facts, projected...)
		if int64(scanned) == *data.Total {
			result.State = "exhausted"
			break
		}
		result.State = "partial"
		if page == usageMaxPages {
			result.Limitations = append(result.Limitations, "SCAN_LIMIT")
		}
	}
	cancel()
	result.CapturedAt = time.Now().UTC()
	result.ScannedCount, result.ObservedCount = strconv.Itoa(scanned), strconv.Itoa(len(facts))
	if result.Read.State != "available" {
		result.Limitations = append(result.Limitations, result.Read.Reason)
	}
	if _, err = s.auth.AuthorizeAdmin(ctx, tx, token); err != nil {
		return UsageCapture{}, err
	}
	body, err := json.Marshal(result)
	if err != nil {
		return UsageCapture{}, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO usage_captures(account_id,actor_id,captured_at,snapshot) VALUES ($1,$2,$3,$4) RETURNING id::text`, a.ID, actor.ID, result.CapturedAt, body).Scan(&result.ID)
	if err != nil {
		return UsageCapture{}, err
	}
	for _, fact := range facts {
		body, err = json.Marshal(fact)
		if err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO usage_capture_facts(capture_id,upstream_id,fact) VALUES ($1,$2,$3)`, result.ID, fact.ID, body)
		}
		if err != nil {
			return UsageCapture{}, err
		}
	}
	captureID, err := strconv.ParseInt(result.ID, 10, 64)
	if err != nil {
		return UsageCapture{}, err
	}
	if err = copyUsageProjection(ctx, tx, captureID, a.ID, facts); err != nil {
		return UsageCapture{}, err
	}
	if err = markUsageProjectionComplete(ctx, tx, result.ID); err != nil {
		return UsageCapture{}, err
	}
	if err = attributeUsage(ctx, tx, result.ID, result.SourceID, facts); err != nil {
		return UsageCapture{}, err
	}
	if err = attributePoolUsage(ctx, tx, result.ID, facts); err != nil {
		return UsageCapture{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO usage_events(occurred_at,actor_id,capture_id,action) VALUES ($1,$2,$3,'usage.capture')`, result.CapturedAt, actor.ID, result.ID)
	if err == nil {
		outcome := "succeeded"
		if result.State == "partial" {
			outcome = "unknown"
		} else if result.State == "failed" {
			outcome = "failed"
		}
		_, err = audit.Record(ctx, tx, audit.Entry{OperationID: "usage:capture:" + result.ID, ActorID: &actor.ID, Action: "usage.capture", Outcome: outcome, TargetType: "usage_capture", TargetID: result.ID, Revision: &result.AccountRevision, SourceID: &result.SourceID})
	}
	if err == nil {
		err = s.finish(ctx, tx, token, true)
	}
	if err != nil {
		return UsageCapture{}, err
	}
	return result, nil
}

func projectUsage(body json.RawMessage, account, secret string) (UsageFact, bool) {
	return projectUsageFact(body, account, secret, false)
}

type recordedPoolContract struct {
	id      string
	start   time.Time
	end     *time.Time
	members map[string]string
}

func attributePoolUsage(ctx context.Context, tx pgx.Tx, capture string, facts []UsageFact) error {
	type assignment struct{ participant, binding *string }
	assignments := map[string]assignment{}
	participantIDs, seen := []string{}, map[string]bool{}
	rows, err := tx.Query(ctx, `SELECT upstream_id::text,participant_id,binding_id::text FROM usage_attributions WHERE capture_id=$1`, capture)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		var a assignment
		if err = rows.Scan(&id, &a.participant, &a.binding); err != nil {
			break
		}
		assignments[id] = a
		if a.participant != nil && !seen[*a.participant] {
			seen[*a.participant] = true
			participantIDs = append(participantIDs, *a.participant)
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	// Pool changes lock this capture's managed account exclusively before closing an interval.
	rows, err = tx.Query(ctx, `SELECT c.id::text,c.effective_at,c.ended_at,cp.participant_id,cp.binding_id::text
        FROM pool_contracts c JOIN pool_contract_accounts ca ON ca.contract_id=c.id
		JOIN usage_captures u ON u.account_id=ca.account_id AND NOT u.staging AND u.snapshot->>'source_id'=c.source_id
        LEFT JOIN pool_contract_participants cp ON cp.contract_id=c.id AND cp.participant_id=ANY($2::text[])
        WHERE u.id=$1 ORDER BY c.id FOR SHARE OF c`, capture, participantIDs)
	if err != nil {
		return err
	}
	contracts := []recordedPoolContract{}
	for rows.Next() {
		var id string
		var start time.Time
		var end *time.Time
		var participant, binding *string
		if err = rows.Scan(&id, &start, &end, &participant, &binding); err != nil {
			break
		}
		if len(contracts) == 0 || contracts[len(contracts)-1].id != id {
			contracts = append(contracts, recordedPoolContract{id: id, start: start, end: end, members: map[string]string{}})
		}
		if participant != nil && binding != nil {
			contracts[len(contracts)-1].members[*participant] = *binding
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	type evidence struct {
		ID       string  `json:"id"`
		Contract *string `json:"contract_id"`
		Basis    string  `json:"basis"`
	}
	items := []evidence{}
	for _, f := range facts {
		a, ok := assignments[f.ID]
		if !ok {
			return auth.ErrConflict
		}
		e := evidence{ID: f.ID, Basis: "unassigned_participant"}
		if a.participant != nil {
			e.Basis = "no_recorded_contract"
			matched := false
			for _, c := range contracts {
				if f.CreatedAt.Before(c.start) || c.end != nil && !f.CreatedAt.Before(*c.end) {
					continue
				}
				if matched {
					return auth.ErrConflict
				}
				matched = true
				e.Basis = "contract_member_missing"
				if a.binding != nil && c.members[*a.participant] == *a.binding {
					id := c.id
					e.Contract, e.Basis = &id, "recorded_contract"
				}
			}
		}
		items = append(items, e)
	}
	body, err := json.Marshal(items)
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE usage_attributions a SET pool_contract_id=(v->>'contract_id')::bigint,pool_basis=v->>'basis'
            FROM jsonb_array_elements($2::jsonb) v WHERE a.capture_id=$1 AND a.upstream_id=(v->>'id')::bigint`, capture, body)
	}
	return err
}
