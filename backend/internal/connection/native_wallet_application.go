package connection

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"sub-pool/backend/internal/auth"
)

type nativeWalletAdjustment struct {
	Search               *ledgerSearch `json:"search,omitempty"`
	BalanceBefore        *string       `json:"balance_before"`
	BalanceAfter         *string       `json:"balance_after"`
	LedgerID             string        `json:"ledger_id,omitempty"`
	WeeklyIssuance       bool          `json:"weekly_issuance,omitempty"`
	WeeklyTarget         string        `json:"weekly_target,omitempty"`
	WeeklyReclaim        string        `json:"weekly_reclaim,omitempty"`
	WeeklyAvailableAfter *string       `json:"weekly_available_after,omitempty"`
}

var nativeDeltaPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,11})(\.[0-9]{1,8})?$`)

func validNativeDelta(value string) bool {
	if !nativeDeltaPattern.MatchString(value) {
		return false
	}
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || n == 0 {
		return false
	}
	exact, ok := walletNumber(json.RawMessage(value), false)
	// The stock handler decodes balance as float64.
	return ok && *exact == strconv.FormatFloat(n, 'f', -1, 64)
}

func (s *Service) prepareNativeWalletApplication(ctx context.Context, tx pgx.Tx, c storedConfig, p Participant, read *WalletRead, out *WalletApplication) error {
	if !p.Enabled || c.reverificationRequired ||
		read == nil || read.Unit != "native_wallet" || read.ConnectionRevision != c.Revision ||
		read.ParticipantRevision != p.Revision || read.UpstreamUserID != p.Binding.UpstreamUserID ||
		read.Balance.Value == nil || read.FrozenBalance.Value == nil ||
		read.Read.State != "available" || read.FieldAuthority.State != "available" {
		return auth.ErrConflict
	}
	wallet := nativeWalletLockKey(p.Binding.SourceID, p.Binding.UpstreamUserID)
	if err := lockWallet(ctx, tx, wallet); err != nil {
		return err
	}
	pending, _, err := pendingWeeklyIssuance(ctx, tx, p)
	if err != nil {
		return err
	}
	if pending != "" {
		return auth.ErrConflict
	}
	var blocked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet_application_requests r WHERE r.participant_id=$1 AND `+walletApplicationObligationSQL+`)
	 OR EXISTS(SELECT 1 FROM pools p JOIN pool_contracts c ON c.pool_id=p.id AND c.revision=p.revision
	  JOIN pool_contract_participants m ON m.contract_id=c.id
	  WHERE m.participant_id=$1 AND p.enabled AND (p.weekly_wallet->>'enabled'='true' OR p.weekly_wallet->>'auto_allocate'='true'))`, p.ID).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return auth.ErrConflict
	}
	in := out.Details.Input
	basisHash, err := requestDigest(struct {
		WalletExpected
		UpstreamUserID   string `json:"upstream_user_id"`
		RecommendationID string `json:"recommendation_id"`
		NativeDelta      string `json:"native_delta"`
		Balance          string `json:"balance"`
		FrozenBalance    string `json:"frozen_balance"`
	}{
		WalletExpected:   in.WalletExpected,
		UpstreamUserID:   read.UpstreamUserID,
		RecommendationID: in.RecommendationID,
		NativeDelta:      in.NativeDelta,
		Balance:          *read.Balance.Value,
		FrozenBalance:    *read.FrozenBalance.Value,
	})
	if err != nil {
		return err
	}
	out.Details.EvaluatedBasisHash = basisHash
	out.State, out.DispatchState, out.Reason = "pending", "pending", "NATIVE_WALLET_ADJUST_PENDING"
	out.UpdatedAt = &out.AttemptedAt
	out.Details.Reasons = []string{out.Reason}
	out.Details.NativeAdjustment = &nativeWalletAdjustment{BalanceBefore: read.Balance.Value}
	return nil
}

func nativeWalletRequestKey(out *WalletApplication) string {
	return "sub-pool-wallet-" + out.Details.Input.RequestID + "-" + out.ID
}

func nativeWalletLockKey(source, user string) string {
	return "native-wallet:" + source + ":" + user
}

func (s *Service) nativeWalletFields(ctx context.Context, c storedConfig, kind, secret, user string) (*string, *string, bool) {
	return s.boundWalletFields(ctx, c, kind, secret, user, nil)
}

func (s *Service) boundWalletFields(ctx context.Context, c storedConfig, kind, secret, user string, expected *NativeUser) (*string, *string, bool) {
	body, check := s.upstream.get(ctx, c.BaseURL, "/api/v1/admin/users/"+user, kind, secret, "users.balance.read", true)
	if check.State != "available" {
		return nil, nil, false
	}
	profile, ok := projectNativeUser(body, user, secret)
	if !ok || expected != nil && (profile.Status != "active" || !profile.CreatedAt.Equal(expected.CreatedAt)) {
		return nil, nil, false
	}
	fields, _ := usageObject(body)
	balance, _ := walletNumber(fields["balance"], false)
	frozen, _ := walletNumber(fields["frozen_balance"], true)
	return balance, frozen, true
}

func (s *Service) observeNativeWalletApplication(ctx context.Context, c storedConfig, out *WalletApplication) {
	out.State, out.DispatchState, out.Reason = "unknown", "unknown", "NATIVE_WALLET_WRITE_UNCONFIRMED"
	kind, secret, err := s.decrypt(c)
	if err != nil {
		return
	}
	user := out.Details.UpstreamUserID
	rows, search := s.nativeLedger(ctx, c, kind, secret, user)
	out.Details.NativeAdjustment.Search = &search
	id := search.match(rows, nativeWalletRequestKey(out), out.Details.Input.NativeDelta)
	if id == "" {
		return
	}
	after, frozen, _ := s.nativeWalletFields(ctx, c, kind, secret, user)
	if after != nil || out.Details.NativeAdjustment.WeeklyIssuance {
		out.Details.NativeAdjustment.LedgerID, out.Details.NativeAdjustment.BalanceAfter = id, after
		if out.Details.NativeAdjustment.WeeklyTarget != "" && after != nil && frozen != nil {
			available := usageDecimal(new(big.Rat).Sub(weeklyWalletAmount(*after), weeklyWalletAmount(*frozen)))
			out.Details.NativeAdjustment.WeeklyAvailableAfter = &available
		}
		out.State, out.DispatchState, out.Reason = "applied", "confirmed", "NATIVE_WALLET_ADJUSTED"
	} else {
		search.Limit = "balance_unavailable"
	}
}

type ledgerSearch struct {
	Pages   int    `json:"pages"`
	Records int    `json:"records"`
	FirstID string `json:"first_id,omitempty"`
	LastID  string `json:"last_id,omitempty"`
	Limit   string `json:"limit,omitempty"`
}
type nativeLedgerEntry struct{ notes, value string }

func (s *Service) nativeLedger(ctx context.Context, c storedConfig, kind, secret, user string) (map[int64]nativeLedgerEntry, ledgerSearch) {
	var scan ledgerSearch
	seen := map[int64]nativeLedgerEntry{}
	var total int64
	for page := 1; ; page++ {
		body, check := s.upstream.get(ctx, c.BaseURL, "/api/v1/admin/users/"+user+"/balance-history?page="+strconv.Itoa(page)+"&page_size=100&type=admin_balance", kind, secret, "users.balance.history", true)
		if check.State != "available" {
			scan.Limit = "unavailable"
			return nil, scan
		}
		data, ok := parsePage(body, page, 100)
		if !ok || !unambiguousPageControls(body) || page > 1 && total != *data.Total {
			scan.Limit = "pagination"
			return nil, scan
		}
		total = *data.Total
		for _, raw := range data.Items {
			f, valid := usageObject(raw)
			var id, uid int64
			var name, status, notes string
			val, number := walletNumber(f["value"], false)
			if !valid || !number || decode(f["id"], &id) != nil || id <= 0 || decode(f["used_by"], &uid) != nil || strconv.FormatInt(uid, 10) != user ||
				decode(f["type"], &name) != nil || name != "admin_balance" || decode(f["status"], &status) != nil || status != "used" ||
				f["notes"] != nil && decode(f["notes"], &notes) != nil {
				scan.Limit = "invalid"
				return nil, scan
			}
			item := nativeLedgerEntry{notes, *val}
			if old, exists := seen[id]; exists && old != item {
				scan.Limit = "conflict"
				return nil, scan
			}
			seen[id] = item
			scan.Records = len(seen)
			scan.LastID = strconv.FormatInt(id, 10)
			if scan.FirstID == "" {
				scan.FirstID = scan.LastID
			}
		}
		scan.Pages = page
		if int64(page)*100 >= total {
			if int64(len(seen)) != total {
				scan.Limit = "pagination"
				return nil, scan
			}
			return seen, scan
		}
	}
}

func (scan *ledgerSearch) match(rows map[int64]nativeLedgerEntry, notes, delta string) string {
	if scan.Limit != "" {
		return ""
	}
	expected, valid := walletNumber(json.RawMessage(delta), false)
	var id string
	for key, item := range rows {
		if item.notes != notes {
			continue
		}
		if !valid || id != "" || item.value != *expected {
			scan.Limit = "conflict"
			return ""
		}
		id = strconv.FormatInt(key, 10)
	}
	if id == "" {
		scan.Limit = "not_found"
	}
	return id
}

func saveNativeWalletResult(ctx context.Context, tx pgx.Tx, out *WalletApplication, actor string) error {
	out.Details.Reasons = []string{out.Reason}
	return saveWalletApplicationResult(ctx, tx, out, actor, "")
}

func (s *Service) sendNativeWalletAdjustment(ctx context.Context, tx pgx.Tx, c storedConfig, token, grantID string, out *WalletApplication) error {
	out.Reason = "NATIVE_WALLET_WRITE_UNAVAILABLE"
	kind, secret, err := s.decrypt(c)
	if err != nil {
		return err
	}
	mode, _ := s.upstream.readRunMode(ctx, c.BaseURL, kind, secret)
	if mode == nil || *mode != "standard" {
		return nil
	}
	user := out.Details.UpstreamUserID
	before, _, _ := s.nativeWalletFields(ctx, c, kind, secret, user)
	if before == nil {
		return nil
	}
	out.Details.NativeAdjustment.BalanceBefore = before
	if amount, debitRequest := strings.CutPrefix(out.Details.Input.NativeDelta, "-"); debitRequest {
		balance, _ := new(big.Rat).SetString(*before)
		debit, _ := new(big.Rat).SetString(amount)
		if balance.Cmp(debit) < 0 {
			out.Reason = "NATIVE_WALLET_INSUFFICIENT_BALANCE"
			return nil
		}
	}
	sent, err := s.dispatchNativeWalletAdjustment(ctx, tx, c, kind, secret, grantID, out, func() (bool, error) {
		_, err := s.authorize(ctx, tx, token, true)
		return err == nil, err
	})
	if sent {
		s.observeNativeWalletApplication(ctx, c, out)
	}
	return err
}

func (s *Service) dispatchNativeWalletAdjustment(ctx context.Context, tx pgx.Tx, c storedConfig, kind, secret, grantID string, out *WalletApplication, canSend func() (bool, error)) (bool, error) {
	amount, operation := out.Details.Input.NativeDelta, "add"
	if after, ok := strings.CutPrefix(amount, "-"); ok {
		operation, amount = "subtract", after
	}
	key := nativeWalletRequestKey(out)
	body, err := json.Marshal(struct {
		Balance   json.Number `json:"balance"`
		Operation string      `json:"operation"`
		Notes     string      `json:"notes"`
	}{json.Number(amount), operation, key})
	if err != nil {
		return false, err
	}
	reason, err := s.checkWriteDispatch(ctx, tx, c, writeWallet, grantID)
	if err != nil {
		return false, err
	}
	if reason != "" {
		out.Reason = reason
		return false, nil
	}
	if ready, err := canSend(); err != nil || !ready {
		return false, err
	}
	_, check := s.upstream.request(ctx, http.MethodPost, c.BaseURL, "/api/v1/admin/users/"+out.Details.UpstreamUserID+"/balance", kind, secret, "wallet.write", body, true, key)
	if !check.attempted {
		out.Reason = "NATIVE_WALLET_WRITE_UNAVAILABLE"
		if check.admissionDenied {
			out.Reason = "UPSTREAM_BUSY"
		}
	}
	return check.attempted, nil
}

func (s *Service) executeNativeWalletApplication(ctx context.Context, conn *pgxpool.Conn, token, grantID string, out WalletApplication) (WalletApplication, error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return WalletApplication{}, err
	}
	defer tx.Rollback(ctx)
	actor, err := s.authorize(ctx, tx, token, true)
	if err != nil {
		return WalletApplication{}, err
	}
	c, p, err := s.walletReferences(ctx, tx, out.Details.Input.WalletExpected)
	if err != nil && !errors.Is(err, auth.ErrConflict) && !errors.Is(err, auth.ErrNotFound) {
		return WalletApplication{}, err
	}
	out.State, out.DispatchState, out.Reason = "rejected", "not_dispatched", "NATIVE_WALLET_PRECONDITION_CHANGED"
	if err == nil && p.Enabled && p.Binding.UpstreamUserID == out.Details.UpstreamUserID && !c.reverificationRequired {
		if err = s.sendNativeWalletAdjustment(ctx, tx, c, token, grantID, &out); err != nil {
			return WalletApplication{}, err
		}
	}
	if err = saveNativeWalletResult(ctx, tx, &out, actor.ID); err == nil {
		err = s.finish(ctx, tx, token, true)
	}
	if err != nil {
		return WalletApplication{}, err
	}
	return out, nil
}
