package connection

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"sub-pool/backend/internal/telemetry"
	"sub-pool/backend/internal/timeutil"
)

const budgetQueryTimeout = 250 * time.Millisecond

var errUpstreamBudgetConflict = errors.New("upstream limits differ across live service processes")
var errUpstreamBudgetBusy = errors.New("upstream admission is busy")

type upstreamBudget struct {
	mu      sync.Mutex
	queues  map[string]*originQueue
	pool    *pgxpool.Pool
	slot    chan *pgxpool.Conn
	owner   string
	maximum int
	rate    int
	spacing time.Duration
}

type originQueue struct {
	turn  chan struct{}
	users int
}

// EnableUpstreamLimits reserves one existing worker connection independently of business transactions.
func (s *Service) EnableUpstreamLimits(ctx context.Context, pool *pgxpool.Pool, owner string, maximum, rate int) (func(), error) {
	if maximum <= 0 || maximum > math.MaxInt32 || rate <= 0 || rate > math.MaxInt32 || owner == "" {
		return nil, errors.New("invalid upstream limits")
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	b := &upstreamBudget{queues: make(map[string]*originQueue), pool: pool, slot: make(chan *pgxpool.Conn, 1), owner: owner, maximum: maximum, rate: rate,
		spacing: time.Duration((1_000_000+int64(rate)-1)/int64(rate)) * time.Microsecond}
	b.slot <- conn
	s.upstream.budget = b
	transport := s.upstream.http.Transport.(*http.Transport)
	transport.MaxConnsPerHost = maximum
	transport.MaxIdleConnsPerHost = min(transport.MaxIdleConnsPerHost, maximum)
	return func() {
		if current := <-b.slot; current != nil {
			current.Release()
		}
	}, nil
}

func upstreamOrigin(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("invalid upstream origin")
	}
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	} else {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return "", errors.New("invalid upstream port")
		}
		port = strconv.FormatUint(number, 10)
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port), nil
}

func newAttemptID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func (b *upstreamBudget) onConnection(ctx context.Context, immediate bool, run func(*pgxpool.Conn) error) error {
	var conn *pgxpool.Conn
	if immediate {
		select {
		case conn = <-b.slot:
		default:
			return errUpstreamBudgetBusy
		}
	} else {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case conn = <-b.slot:
		}
	}
	defer func() {
		if conn != nil && (conn.Conn().IsClosed() || conn.Conn().PgConn().TxStatus() != 'I') {
			conn.Release()
			conn = nil
		}
		b.slot <- conn
	}()
	if conn == nil {
		if immediate {
			return errUpstreamBudgetBusy
		}
		var err error
		conn, err = b.pool.Acquire(ctx)
		if err != nil {
			return err
		}
	}
	return run(conn)
}

type budgetAdmission struct {
	id      string
	retryAt *time.Time
	wait    time.Duration
}

func (b *upstreamBudget) admission(ctx context.Context, origin string, deadline time.Time, reserve bool) (budgetAdmission, error) {
	var out budgetAdmission
	timeout := budgetQueryTimeout
	wait, explicit := ctx.Value(upstreamWaitKey{}).(bool)
	immediate := explicit && !wait
	if wait {
		timeout = time.Second
	}
	txContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := b.onConnection(txContext, immediate, func(conn *pgxpool.Conn) error {
		tx, err := conn.Begin(txContext)
		if err != nil {
			return err
		}
		defer tx.Rollback(txContext)
		lock := "FOR UPDATE"
		if immediate {
			lock += " NOWAIT"
		} else {
			if _, err = tx.Exec(txContext, `INSERT INTO upstream_request_budgets(origin,max_in_flight,requests_per_second)
				VALUES($1,$2,$3) ON CONFLICT(origin) DO NOTHING`, origin, b.maximum, b.rate); err != nil {
				return err
			}
		}
		var maximum, rate int
		var now time.Time
		var next, retry *time.Time
		var owners []string
		var permits map[string]time.Time
		var leaseMicros int64
		err = tx.QueryRow(txContext, `SELECT max_in_flight,requests_per_second,next_at,retry_at,owners,permits,clock_timestamp()
			FROM upstream_request_budgets WHERE origin=$1 `+lock, origin).Scan(&maximum, &rate, &next, &retry, &owners, &permits, &now)
		if err != nil {
			return err
		}
		dirty := false
		for id, until := range permits {
			if !until.After(now) {
				delete(permits, id)
				dirty = true
			}
		}
		changed := maximum != b.maximum || rate != b.rate
		if changed || !slices.Contains(owners, b.owner) {
			if err = tx.QueryRow(txContext, `SELECT ARRAY(SELECT DISTINCT application_name FROM pg_stat_activity
				WHERE datname=current_database() AND application_name<>$1 AND application_name=ANY($2::text[]))`, b.owner, owners).Scan(&owners); err != nil {
				return err
			}
			if changed && (len(owners) != 0 || len(permits) != 0) {
				return errUpstreamBudgetConflict
			}
			owners = append(owners, b.owner)
			dirty = true
		}
		switch {
		case retry != nil && retry.After(now):
			out.retryAt, out.wait = timeutil.UTC(retry), retry.Sub(now)
		case len(permits) >= b.maximum:
			out.wait = 50 * time.Millisecond
			soon := now.Add(out.wait).UTC()
			out.retryAt = &soon
		case next != nil && next.After(now):
			out.retryAt, out.wait = timeutil.UTC(next), next.Sub(now)
		case reserve:
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return context.DeadlineExceeded
			}
			out.id, err = newAttemptID()
			if err != nil {
				return err
			}
			leaseMicros = remaining.Microseconds() + 1
			dirty = true
		}
		if dirty {
			_, err = tx.Exec(txContext, `UPDATE upstream_request_budgets SET max_in_flight=$2,requests_per_second=$3,
				next_at=CASE WHEN $7='' THEN next_at ELSE clock_timestamp()+$4::bigint*interval '1 microsecond' END,
				owners=$5,permits=$6::jsonb || CASE WHEN $7='' THEN '{}'::jsonb
					ELSE jsonb_build_object($7::text,clock_timestamp()+$8::bigint*interval '1 microsecond') END
				WHERE origin=$1`, origin, b.maximum, b.rate, b.spacing.Microseconds(), owners, permits, out.id, leaseMicros)
			if err != nil {
				return err
			}
		}
		return tx.Commit(txContext)
	})
	var pgErr *pgconn.PgError
	if immediate && (errors.Is(err, errUpstreamBudgetBusy) || errors.Is(err, pgx.ErrNoRows) ||
		errors.As(err, &pgErr) && pgErr.Code == "55P03") {
		at := time.Now().UTC().Add(50 * time.Millisecond)
		return budgetAdmission{retryAt: &at, wait: 50 * time.Millisecond}, nil
	}
	return out, err
}

func (b *upstreamBudget) release(ctx context.Context, origin, id string, retry *time.Time, relative bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	var delay *int64
	if relative && retry != nil {
		micros := time.Until(*retry).Microseconds()
		delay, retry = &micros, nil
	}
	if err := b.onConnection(ctx, false, func(conn *pgxpool.Conn) error {
		_, err := conn.Exec(ctx, `UPDATE upstream_request_budgets SET permits=permits-$2::text,
			retry_at=GREATEST(retry_at,$3::timestamptz,clock_timestamp()+$4::bigint*interval '1 microsecond')
			WHERE origin=$1 AND (permits ? $2 OR $3::timestamptz IS NOT NULL OR $4::bigint IS NOT NULL)`, origin, id, retry, delay)
		return err
	}); err != nil {
		telemetry.Error(ctx, "upstream_budget_release", err)
	}
}

type upstreamWaitKey struct{}

func allowUpstreamWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, upstreamWaitKey{}, true)
}

func tryUpstreamOnce(ctx context.Context) context.Context {
	return context.WithValue(ctx, upstreamWaitKey{}, false)
}

func (b *upstreamBudget) wait(ctx context.Context, origin string, reserve bool) (budgetAdmission, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return budgetAdmission{}, errors.New("upstream operation has no deadline")
	}
	waitUntil := deadline
	if permitted, explicit := ctx.Value(upstreamWaitKey{}).(bool); explicit {
		if !permitted {
			return b.admission(ctx, origin, deadline, reserve)
		}
	} else {
		waitUntil = minTimeLimit(deadline, time.Now().Add(budgetQueryTimeout))
	}
	// Only the head waiter polls the shared budget. A permit releases the turn before network I/O.
	b.mu.Lock()
	q := b.queues[origin]
	if q == nil {
		q = &originQueue{turn: make(chan struct{}, 1)}
		b.queues[origin] = q
	}
	q.users++
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		q.users--
		if q.users == 0 {
			delete(b.queues, origin)
		}
		b.mu.Unlock()
	}()
	timer := time.NewTimer(time.Until(waitUntil))
	defer timer.Stop()
	select {
	case q.turn <- struct{}{}:
		defer func() { <-q.turn }()
	case <-ctx.Done():
		return budgetAdmission{}, ctx.Err()
	case <-timer.C:
		return budgetAdmission{}, context.DeadlineExceeded
	}
	for {
		out, err := b.admission(ctx, origin, deadline, reserve)
		if err != nil || out.wait <= 0 || out.wait >= time.Until(waitUntil) {
			return out, err
		}
		timer := time.NewTimer(out.wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return out, ctx.Err()
		case <-timer.C:
		}
	}
}

func minTimeLimit(left, right time.Time) time.Time {
	if left.Before(right) {
		return left
	}
	return right
}

func (u *upstreamClient) waitToWrite(ctx context.Context, base string) error {
	if u.budget == nil {
		return nil
	}
	origin, err := upstreamOrigin(base)
	if err != nil {
		return err
	}
	out, err := u.budget.wait(allowUpstreamWait(ctx), origin, false)
	if err == nil && out.wait > 0 {
		return context.DeadlineExceeded
	}
	return err
}
