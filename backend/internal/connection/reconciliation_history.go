package connection

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/estimation"
)

type reconciliationQuery struct {
	WalletApplicationQuery
	PoolID     string `json:"pool_id"`
	Record     string `json:"record"`
	closedOnly bool
}

type reconciliationPage struct {
	Entries []reconciliationEntry `json:"entries"`
	Next    *string               `json:"next_after"`
}
type reconciliationEntry struct {
	ID           string               `json:"id"`
	At           time.Time            `json:"at"`
	Participant  string               `json:"participant_id"`
	Name         string               `json:"name"`
	Binding      string               `json:"binding"`
	Source       string               `json:"source_id"`
	Application  string               `json:"application_id,omitempty"`
	Ledger       string               `json:"ledger_id,omitempty"`
	Net          string               `json:"net,omitempty"`
	CorrectedNet string               `json:"corrected_net,omitempty"`
	State        string               `json:"state"`
	Version      int                  `json:"version"`
	Lines        []reconciliationLine `json:"lines"`
}

type reconciliationLine struct {
	Origin       string              `json:"origin"`
	Pool         string              `json:"pool_id"`
	Account      string              `json:"account_id"`
	Contract     string              `json:"contract_id,omitempty"`
	End          time.Time           `json:"period_end"`
	Phase        string              `json:"phase"`
	Gross        string              `json:"gross,omitempty"`
	Spent        string              `json:"spent,omitempty"`
	AdvanceSpent string              `json:"advance_spent,omitempty"`
	Offset       string              `json:"offset,omitempty"`
	Expected     string              `json:"expected,omitempty"`
	Actual       string              `json:"actual,omitempty"`
	Recovered    string              `json:"recovered,omitempty"`
	Principal    string              `json:"principal,omitempty"`
	Paid         string              `json:"paid,omitempty"`
	Findings     []string            `json:"findings"`
	Difference   string              `json:"difference,omitempty"`
	Handled      string              `json:"handled"`
	Remaining    string              `json:"remaining,omitempty"`
	Action       string              `json:"action,omitempty"`
	Evidence     []string            `json:"evidence,omitempty"`
	Decisions    []correctionReceipt `json:"decisions,omitempty"`
}

type correctionReceipt struct {
	ID          string    `json:"id"`
	At          time.Time `json:"at"`
	Actor       string    `json:"actor"`
	Kind        string    `json:"kind"`
	Amount      string    `json:"amount"`
	Reason      string    `json:"reason"`
	State       string    `json:"state"`
	Application string    `json:"application_id,omitempty"`
	Ledger      string    `json:"ledger_id,omitempty"`
}

// Page original operations, never their component rows. A shared receipt has a single owner.
const reconciliationSQL = `WITH history AS (
 SELECT 'issuance:'||w.id AS ref,w.binding_id,w.recorded_at,w.application_id,
  ARRAY(SELECT x->>'pool_id' FROM jsonb_array_elements(w.snapshot->'contributions') x
    UNION SELECT jsonb_array_elements_text(w.snapshot#>'{reclaim,pools}')
    UNION SELECT pool_id FROM weekly_wallet_issuance_phases WHERE issuance_id=w.id) pools,
  w.snapshot,0 priority FROM weekly_wallet_issuances w
 UNION ALL SELECT 'legacy:group:'||id,binding_id,recorded_at,application_id,pool_ids,snapshot,1 FROM weekly_wallet_groups
 UNION ALL SELECT 'legacy:single:'||id,binding_id,recorded_at,application_id,ARRAY[pool_id],
  snapshot||jsonb_build_object('pool_id',pool_id,'account_id',account_id,'period_end',period_end,'phase',phase),2 FROM weekly_wallet_allocations
 UNION ALL SELECT 'allowance:'||o.id,r.binding_id,r.attempted_at,o.application_id,ARRAY[a.pool_id],
  jsonb_build_object('pool_id',a.pool_id,'account_id',a.snapshot->'lines'->o.line_no->>'account_id','period_end',o.period_end,
  'kind',o.kind,'amount',o.amount::text,'round',a.id),0 FROM allowance_operations o
  JOIN allowance_rounds a ON a.id=o.round_id JOIN wallet_application_requests r ON r.id=o.application_id
 UNION ALL SELECT 'debt:'||id,binding_id,recorded_at,NULL,ARRAY[pool_id],
  jsonb_build_object('pool_id',pool_id,'account_id',account_id,'period_end',period_end,'principal',principal::text,'proof',proof),0 FROM wallet_debts
), scoped AS (
 SELECT h.*,b.source_id,b.participant_id,b.upstream_user_id,p.name,
 row_number() OVER(PARTITION BY COALESCE(h.application_id::text,h.ref) ORDER BY h.priority,h.ref) AS ordinal
 FROM history h JOIN participant_bindings b ON b.id=h.binding_id JOIN participants p ON p.id=b.participant_id
 WHERE ($1='' OR b.participant_id=$1) AND ($2='' OR $2=ANY(h.pools))
 AND ($3::timestamptz IS NULL OR h.recorded_at>=$3) AND ($4::timestamptz IS NULL OR h.recorded_at<$4)
), page AS (
 SELECT * FROM scoped WHERE ordinal=1 AND ($5='' OR (recorded_at,ref)<(SELECT recorded_at,ref FROM scoped WHERE ref=$5))
 AND ($7='' OR ref=$7)
 AND ($8::timestamptz IS NULL OR (ref LIKE 'issuance:%' AND snapshot->>'settlement_version'=$9 AND
   (snapshot ? 'reclaim' OR EXISTS(SELECT FROM jsonb_array_elements(snapshot->'contributions') j WHERE (j->>'period_end')::timestamptz<=$8))))
 ORDER BY recorded_at DESC,ref DESC LIMIT $6
)
 SELECT h.ref,h.recorded_at,h.binding_id::text,h.source_id,h.participant_id,h.name,h.upstream_user_id::text,
 coalesce(h.application_id::text,''),h.snapshot,` + walletApplicationSnapshotSQL + `,
 r.binding_id=h.binding_id AND r.participant_id=h.participant_id AND (` + walletApplicationResolvedSQL + `)
 FROM page h LEFT JOIN wallet_application_requests r ON r.id=h.application_id ORDER BY h.recorded_at DESC,h.ref DESC`

type historyFact struct {
	reconciliationEntry
	snapshot json.RawMessage
	receipt  *WalletApplicationSnapshot
	user     string
	resolved *bool
}

func (s *Service) Reconciliation(ctx context.Context, token string, q reconciliationQuery) (reconciliationPage, error) {
	tx, _, err := s.manualSession(ctx, token)
	if err != nil {
		return reconciliationPage{}, err
	}
	defer tx.Rollback(ctx)
	page, err := readReconciliation(ctx, tx, q, q.Record, s.monitoringNow())
	if err != nil {
		return page, err
	}
	return page, s.finish(ctx, tx, token, true)
}

func readReconciliation(ctx context.Context, tx pgx.Tx, q reconciliationQuery, ref string, now time.Time) (reconciliationPage, error) {
	page := reconciliationPage{Entries: []reconciliationEntry{}}
	start, end, err := walletTimeBounds(q.StartAt, q.EndAt)
	if err != nil || q.ParticipantID != "" && !managedID(q.ParticipantID) || q.PoolID != "" && !managedID(q.PoolID) || q.Limit < 1 || q.Limit > 100 || len(q.After) > 160 {
		return page, auth.ErrInput
	}
	if len(ref) > 160 {
		return page, auth.ErrInput
	}
	var cutoff *time.Time
	if q.closedOnly {
		cutoff = &now
	}
	rows, err := tx.Query(ctx, reconciliationSQL, q.ParticipantID, q.PoolID, start, end, q.After, q.Limit+1, ref, cutoff, fmt.Sprint(weeklySettlementVersion))
	if err != nil {
		return page, err
	}
	facts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (historyFact, error) {
		var f historyFact
		err := row.Scan(&f.ID, &f.At, &f.Binding, &f.Source, &f.Participant, &f.Name, &f.user, &f.Application, &f.snapshot, &f.receipt, &f.resolved)
		f.At = f.At.UTC()
		return f, err
	})
	if err != nil {
		return page, err
	}
	if len(facts) > q.Limit {
		facts = facts[:q.Limit]
		page.Next = &facts[q.Limit-1].ID
	}
	for i := range facts {
		f := &facts[i]
		if err = f.describe(ctx, tx, now); err != nil {
			return page, err
		}
		net := weeklyWalletAmount(f.Net)
		for j := range f.Lines {
			l := &f.Lines[j]
			if err = l.readDecisions(ctx, tx); err != nil {
				return page, err
			}
			for _, receipt := range l.Decisions {
				if receipt.State == "applied" && net != nil {
					net.Add(net, weeklyWalletAmount(allowanceDelta(receipt.Kind, receipt.Amount)))
					f.CorrectedNet = usageDecimal(net)
				}
			}
		}
		page.Entries = append(page.Entries, f.reconciliationEntry)
	}
	return page, nil
}

func (f *historyFact) verify() {
	f.State = "unknown"
	x := f.receipt
	if f.Application == "" || x == nil || f.resolved == nil || !*f.resolved || x.Unit != "native_wallet" || x.Details == nil {
		return
	}
	d := x.Details
	if d.Input.SourceID != f.Source || d.UpstreamUserID != f.user || d.Input.BindingID != f.Binding || d.Input.ParticipantID != f.Participant {
		return
	}
	if x.State == "rejected" && x.DispatchState == "not_dispatched" {
		f.State, f.Net = "not_dispatched", "0"
		return
	}
	if x.State != "applied" || x.DispatchState != "confirmed" || d.NativeAdjustment == nil || !validRevision(d.NativeAdjustment.LedgerID) ||
		!validNativeDelta(d.Input.NativeDelta) || !d.NativeAdjustment.WeeklyIssuance && d.NativeAdjustment.BalanceAfter == nil {
		return
	}
	f.State, f.Net, f.Ledger = "confirmed", d.Input.NativeDelta, d.NativeAdjustment.LedgerID
}

func (f *historyFact) describe(ctx context.Context, tx pgx.Tx, now time.Time) error {
	f.verify()
	f.Lines = []reconciliationLine{}
	var base struct {
		weeklyWalletAccountKey
		End       time.Time `json:"period_end"`
		Phase     string    `json:"phase"`
		Kind      string    `json:"kind"`
		Amount    string    `json:"amount"`
		Principal string    `json:"principal"`
		Round     string    `json:"round"`
		Proof     debtProof `json:"proof"`
	}
	if err := json.Unmarshal(f.snapshot, &base); err != nil {
		return err
	}
	line := reconciliationLine{Origin: f.ID, Pool: base.PoolID, Account: base.AccountID, Phase: base.Phase, End: base.End.UTC(), Findings: []string{}}
	switch {
	case strings.HasPrefix(f.ID, "debt:"):
		f.State = "local"
		line.Origin = strings.TrimPrefix(f.ID, "debt:")
		line.Phase = "debt"
		line.Principal = base.Principal
		if base.Proof.Debit != nil {
			line.Evidence = append(base.Proof.Captures, base.Proof.Round, base.Proof.Debit.Operation, base.Proof.Debit.ID)
		}
		if base.Proof.Advance != nil {
			line.Evidence = append(base.Proof.Advance.Captures, base.Proof.Advance.AdvanceOrigin, base.Proof.Advance.LedgerID)
		}
		if err := line.readDebt(ctx, tx, now); err != nil {
			return err
		}
	case strings.HasPrefix(f.ID, "allowance:"):
		line.Phase = base.Kind
		line.Expected = allowanceDelta(base.Kind, base.Amount)
		line.Actual = f.Net
		line.Evidence = []string{base.Round}
		if line.Expected != line.Actual {
			line.Findings = []string{"check_original"}
		}
	case strings.HasPrefix(f.ID, "legacy:single:"):
		var old weeklyWalletPlan
		if err := json.Unmarshal(f.snapshot, &old); err != nil {
			return err
		}
		line.Contract, line.Gross, line.Spent, line.Actual = old.ContractID, old.Gross, old.Spent, f.Net
		line.Findings = []string{"missing_rule"}
	case strings.HasPrefix(f.ID, "legacy:group:"):
		var group weeklyWalletGroupPlan
		if err := json.Unmarshal(f.snapshot, &group); err != nil {
			return err
		}
		for i, c := range append(group.Closed, group.Contributions...) {
			item := reconciliationLine{Origin: fmt.Sprintf("%s:%d", f.ID, i), Pool: c.PoolID, Account: c.AccountID, Contract: c.ContractID, End: c.End.UTC(), Phase: c.Phase, Gross: c.Gross, Spent: c.Spent, Findings: []string{"missing_rule"}}
			if len(group.Closed)+len(group.Contributions) == 1 {
				item.Actual = f.Net
			} else {
				item.Findings = append(item.Findings, "unsplit")
			}
			f.Lines = append(f.Lines, item)
		}
		if len(f.Lines) > 0 {
			return nil
		}
		line.Findings = []string{"unsplit"}
	default:
		return f.describeIssuance(ctx, tx)
	}
	f.Lines = append(f.Lines, line)
	return nil
}

func (l *reconciliationLine) readDebt(ctx context.Context, tx pgx.Tx, now time.Time) error {
	var continuous bool
	err := tx.QueryRow(ctx, `SELECT `+debtContinuousSQL+`,coalesce((
 SELECT sum((o->>'amount')::numeric) FROM weekly_wallet_issuances w LEFT JOIN wallet_application_requests r ON r.id=w.application_id
 CROSS JOIN LATERAL jsonb_array_elements(w.snapshot->'contributions') c CROSS JOIN LATERAL jsonb_array_elements(NULLIF(c->'offsets','null')) o
 WHERE w.binding_id=d.binding_id AND o->>'origin'=d.id AND (w.application_id IS NULL AND coalesce(w.snapshot->>'delta',w.snapshot->>'amount')='0'
 OR (`+walletApplicationResolvedSQL+`) AND `+walletApplicationSnapshotSQL+`->>'state'='applied'
 AND r.snapshot#>>'{details,input,native_delta}'=coalesce(w.snapshot->>'delta',w.snapshot->>'amount'))),0)::text
 FROM wallet_debts d JOIN participant_bindings b ON b.id=d.binding_id WHERE d.id=$2`, now, l.Origin).Scan(&continuous, &l.Paid)
	if err != nil {
		return err
	}
	n := new(big.Rat).Sub(weeklyWalletAmount(l.Principal), weeklyWalletAmount(l.Paid))
	if n.Sign() < 0 {
		l.Findings = []string{"incorrect_offset"}
		return nil
	}
	l.Difference, l.Action = usageDecimal(n), "waive"
	if !continuous && n.Sign() > 0 {
		l.Findings = append(l.Findings, "interrupted")
	}
	return nil
}

func (l *reconciliationLine) readDecisions(ctx context.Context, tx pgx.Tx) error {
	var handled big.Rat
	rows, err := tx.Query(ctx, `SELECT c.id,c.recorded_at,c.actor_id,c.kind,c.amount::text,c.snapshot->>'reason',
 COALESCE(c.application_id::text,''),CASE WHEN c.kind='waive' THEN 'applied'
 WHEN NOT (`+walletApplicationResolvedSQL+`) THEN 'unknown'
 WHEN `+walletApplicationSnapshotSQL+`->>'dispatch_state'='not_dispatched' THEN 'not_dispatched'
 ELSE `+walletApplicationSnapshotSQL+`->>'state' END,
 COALESCE(`+walletApplicationSnapshotSQL+`#>>'{details,native_adjustment,ledger_id}','')
 FROM wallet_corrections c LEFT JOIN wallet_application_requests r ON r.id=c.application_id WHERE c.origin=$1 AND (c.kind='waive')=$2
 ORDER BY c.recorded_at,c.id`, l.Origin, l.Phase == "debt")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var x correctionReceipt
		if err = rows.Scan(&x.ID, &x.At, &x.Actor, &x.Kind, &x.Amount, &x.Reason, &x.Application, &x.State, &x.Ledger); err != nil {
			return err
		}
		x.At = x.At.UTC()
		l.Decisions = append(l.Decisions, x)
		if x.State == "applied" {
			handled.Add(&handled, weeklyWalletAmount(x.Amount))
		} else if x.State != "not_dispatched" {
			l.Findings = append(l.Findings, "pending_correction")
			l.Action = ""
		}
	}
	l.Handled = usageDecimal(&handled)
	if l.Difference != "" {
		left := new(big.Rat).Sub(weeklyWalletAmount(l.Difference), &handled)
		if left.Sign() <= 0 {
			l.Action = ""
			if left.Sign() < 0 {
				l.Findings = append(l.Findings, "check_original")
				left.SetInt64(0)
			}
		}
		l.Remaining = usageDecimal(left)
	}
	return rows.Err()
}

func (f *historyFact) describeIssuance(ctx context.Context, tx pgx.Tx) error {
	record := weeklyIssuanceRecord{weeklyIssuancePlan: &weeklyIssuancePlan{}}
	if err := json.Unmarshal(f.snapshot, &record); err != nil {
		return err
	}
	f.Version = record.SettlementVersion
	if record.weeklyIssuancePlan == nil {
		f.State = "unknown"
		return nil
	}
	if f.Application == "" && record.nativeDelta() == "0" {
		f.State, f.Net = "zero", "0"
	}
	var total, reclaimed big.Rat
	valid := true
	for _, c := range record.Contributions {
		if n := weeklyWalletAmount(c.Amount); n != nil && n.Sign() >= 0 {
			total.Add(&total, n)
		} else {
			valid = false
		}
	}
	if record.Reclaim != nil {
		for _, o := range record.Reclaim.Recoveries {
			if n := weeklyWalletAmount(o.Amount); n != nil && n.Sign() > 0 {
				reclaimed.Add(&reclaimed, n)
			} else {
				valid = false
			}
		}
		if usageDecimal(&reclaimed) != record.Reclaim.Amount {
			valid = false
		}
	}
	net := new(big.Rat).Sub(&total, &reclaimed)
	valid = valid && record.Amount == usageDecimal(&total) && record.nativeDelta() == usageDecimal(net)
	if f.State == "confirmed" && f.Net != record.nativeDelta() {
		valid = false
	}
	for i, c := range record.Contributions {
		l := reconciliationLine{Origin: fmt.Sprintf("%s:%d", f.ID, i), Pool: c.PoolID, Account: c.AccountID, Contract: c.ContractID, End: c.End.UTC(),
			Phase: c.Phase, Gross: c.Gross, Findings: []string{}}
		var contract, earlier, later bool
		var historical string
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pool_contracts pc JOIN pool_contract_accounts a ON a.contract_id=pc.id
   JOIN pool_contract_participants m ON m.contract_id=pc.id
   WHERE pc.id::text=$1 AND pc.pool_id=$2 AND a.account_id=$3 AND m.binding_id=$4 AND pc.source_id=$5
    AND pc.enabled AND pc.effective_at<=$6 AND (pc.ended_at IS NULL OR $6<pc.ended_at)),
   coalesce(bool_or(w.id<$7 AND j->>'phase'=$8),false),coalesce(bool_or(w.id>$7 AND j->>'phase'=$8),false),
   coalesce(sum((SELECT coalesce(sum((o->>'amount')::numeric),0) FROM jsonb_array_elements(NULLIF(j->'offsets','null')) o))
    FILTER(WHERE j->>'phase'='advance' AND w.id<$7),0)::text
   FROM weekly_wallet_issuances w CROSS JOIN LATERAL jsonb_array_elements(w.snapshot->'contributions') j
   LEFT JOIN wallet_application_requests r ON r.id=w.application_id
   WHERE w.binding_id=$4 AND j->>'pool_id'=$2 AND j->>'account_id'=$3 AND (j->>'period_end')::timestamptz=$9
    AND coalesce(j->>'manual_mode','') IN ('','advance','fixed') AND
   ((w.application_id IS NULL AND coalesce(w.snapshot->>'delta',w.snapshot->>'amount')='0') OR
    ((`+walletApplicationResolvedSQL+`) AND `+walletApplicationSnapshotSQL+`->>'state'='applied'))`,
			c.ContractID, c.PoolID, c.AccountID, f.Binding, f.Source, f.At, strings.TrimPrefix(f.ID, "issuance:"), c.Phase, c.End).Scan(&contract, &earlier, &later, &historical)
		if err != nil {
			return err
		}
		for _, u := range record.SettlementUsage {
			if u.weeklyWalletAccountKey == c.weeklyWalletAccountKey {
				l.Evidence = append(l.Evidence, u.Captures...)
			}
		}
		if f.State == "not_dispatched" {
			l.Actual = "0"
		} else if f.State != "unknown" && valid {
			l.Actual = c.Amount
		}
		switch {
		case !contract:
			l.Findings = append(l.Findings, "missing_contract")
		case f.Version != weeklySettlementVersion:
			l.Findings = append(l.Findings, "missing_rule")
		case !valid:
			l.Findings = append(l.Findings, "unsplit")
		case f.State == "not_dispatched" && (earlier || later) && !c.extra():
			l.Findings = append(l.Findings, "replaced")
		default:
			l.compare(c, historical, earlier && c.ManualMode != "advance" && !c.extra())
		}
		f.Lines = append(f.Lines, l)
	}
	if record.Reclaim != nil {
		for i, o := range record.Reclaim.Recoveries {
			l := reconciliationLine{Origin: fmt.Sprintf("%s:reclaim:%d", f.ID, i), Pool: o.Cycle.PoolID, Account: o.Cycle.AccountID, End: o.Cycle.End.UTC(), Phase: "reclaim", Expected: o.Amount, Findings: []string{}, Evidence: []string{o.Origin}}
			switch {
			case !valid || f.State == "unknown" || record.SettlementVersion != weeklySettlementVersion:
				l.Findings = append(l.Findings, "check_original")
			case f.State == "not_dispatched":
				l.Recovered, l.Difference = "0", o.Amount
				l.Action = "recover"
				l.Findings = append(l.Findings, "missed_recovery")
			default:
				l.Recovered = o.Amount
			}
			f.Lines = append(f.Lines, l)
		}
	}
	return nil
}

func (l *reconciliationLine) compare(c weeklyIssuanceContribution, priorOffset string, duplicate bool) {
	due := weeklyWalletAmount(c.Gross)
	if due == nil || due.Sign() < 0 {
		l.Findings = append(l.Findings, "missing_evidence")
		return
	}
	var offset big.Rat
	captures := len(l.Evidence)
	for _, o := range c.Offsets {
		n := weeklyWalletAmount(o.Amount)
		if n == nil || n.Sign() <= 0 || o.Origin == "" || slices.Contains(l.Evidence[captures:], o.Origin) ||
			o.Cycle.weeklyWalletAccountKey != c.weeklyWalletAccountKey || o.Cycle.End.After(c.Start) {
			l.Findings = append(l.Findings, "incorrect_offset")
			continue
		}
		offset.Add(&offset, n)
		l.Evidence = append(l.Evidence, o.Origin)
	}
	if c.Phase == "settlement" {
		u := c.Settlement
		if u == nil || weeklyWalletAmount(u.Spent) == nil || weeklyWalletAmount(u.AdvanceRemaining) == nil || weeklyWalletAmount(u.AdvanceSpent) == nil ||
			weeklyWalletAmount(c.Prior) == nil || captures == 0 && c.EstimateID != nil {
			l.Findings = append(l.Findings, "missing_evidence")
			return
		}
		l.Spent, l.AdvanceSpent = u.Spent, u.AdvanceSpent
		left := weeklyWalletAmount(u.AdvanceRemaining)
		advance := new(big.Rat).Add(left, weeklyWalletAmount(u.AdvanceSpent))
		if left.Sign() < 0 || weeklyWalletAmount(u.AdvanceSpent).Sign() < 0 || advance.Cmp(weeklyWalletAmount(c.Prior)) != 0 || weeklyWalletAmount(u.AdvanceSpent).Cmp(weeklyWalletAmount(u.Spent)) > 0 {
			l.Findings = append(l.Findings, "missing_evidence")
			return
		}
		due.Sub(due, weeklyWalletAmount(u.Spent))
		due.Sub(due, left)
		offset.Add(&offset, weeklyWalletAmount(priorOffset))
		if usageDecimal(&offset) != u.HistoricalOffset {
			l.Findings = append(l.Findings, "incorrect_offset")
		}
	}
	l.Offset = usageDecimal(&offset)
	if len(c.Offsets) > 0 && offset.Cmp(due) > 0 && !slices.Contains(l.Findings, "incorrect_offset") {
		l.Findings = append(l.Findings, "incorrect_offset")
	}
	due.Sub(due, &offset)
	if due.Sign() < 0 {
		due.SetInt64(0)
	}
	due = estimation.TruncateMoney(due)
	if duplicate {
		l.Findings = append(l.Findings, "duplicate")
		due.SetInt64(0)
	}
	l.Expected = usageDecimal(due)
	actual := weeklyWalletAmount(l.Actual)
	if actual == nil {
		l.Findings = append(l.Findings, "check_original")
		return
	}
	diff := new(big.Rat).Sub(due, actual)
	if diff.Sign() > 0 {
		l.Action = "credit"
		if actual.Sign() == 0 {
			l.Findings = append(l.Findings, "missing")
		} else {
			l.Findings = append(l.Findings, "short")
		}
	} else if diff.Sign() < 0 {
		l.Findings = append(l.Findings, "excess")
		if !c.gift() {
			l.Action = "recover"
		}
	}
	if slices.Contains(l.Findings, "incorrect_offset") {
		l.Action = ""
	}
	l.Difference = usageDecimal(diff.Abs(diff))
}
