// Package jobs is Nereus's in-process job engine: persisted heartbeat
// schedules, a leased job queue, a bounded worker pool with retries and
// backoff, and a startup reaper for runs left in flight by a crash.
//
// Durability is at-least-once. A claimed job holds a short-lived lease; if
// the process dies, the lease expires and the job is claimed again, so
// handlers must be idempotent (run steps are keyed, and a retry skips
// recorded ones). Schedules only move forward once their wakes are queued,
// so no wake is silently lost and no wake fires twice.
package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"sync"
	"time"

	"github.com/codentient/nereus/internal/store"
)

// KindWake is a wake job: the payload is a JSON WakePayload naming the
// agent to wake.
const KindWake = "wake"

// Job statuses. A job is queued or leased while outstanding, done once its
// handler succeeded, and failed once its attempts are exhausted.
const (
	StatusQueued = "queued"
	StatusLeased = "leased"
	StatusDone   = "done"
	StatusFailed = "failed"
)

// runStatusInterrupted is the run status the reaper writes to runs left
// in flight by a crash.
const runStatusInterrupted = "interrupted"

// reapOutcome is the readable reason recorded on reaped runs.
const reapOutcome = "process restarted with the run in flight"

// timeLayout is the format SQLite's datetime functions produce and
// compare; it sorts lexicographically, so SQL range comparisons work.
const timeLayout = "2006-01-02 15:04:05"

// maxCatchUpSlots bounds the wakes one schedule may enqueue in a single
// advanceDue pass: a schedule overdue by days would otherwise build one
// enormous transaction on the single pooled connection. The remaining
// overdue slots keep their order and fire on later passes.
const maxCatchUpSlots = 1000

// failLogEvery throttles background failure logging: the worker loop
// spins far faster than an operator can read, but a wedged store must
// stay visible rather than look healthy.
const failLogEvery = 5 * time.Second

// WakePayload names the agent a wake job is for.
type WakePayload struct {
	CompanyID int64 `json:"company_id"`
	AgentID   int64 `json:"agent_id"`
}

// Job is a claimed unit of work: what the handler runs, and how many
// deliveries it has already had.
type Job struct {
	ID       int64
	Kind     string
	Payload  string
	Attempts int
}

// Handler runs one claimed job. Returning an error retries the job with
// exponential backoff until the engine's attempt limit is reached.
type Handler func(ctx context.Context, job Job) error

// Schedule is a persisted heartbeat: wake the agent every Interval, the
// first time at FirstWake. Enabled false stops future wakes; a wake
// already queued or running is unaffected.
type Schedule struct {
	CompanyID int64
	AgentID   int64
	Interval  time.Duration
	FirstWake time.Time
	Enabled   bool
}

// Engine owns the schedules, the job queue, and the worker pool over one
// database. One Engine per process. The lease compare-and-set is safe
// across concurrent claimers, but Start's reaper marks every run in
// flight as interrupted — correct for the single-process v0 deployment,
// unsafe if a second live process ever shares the database.
type Engine struct {
	db          *sql.DB
	owner       string
	workers     int
	maxAttempts int
	backoff     time.Duration
	lease       time.Duration
	tick        time.Duration
	idle        time.Duration

	logMu       sync.Mutex
	lastFailLog time.Time
}

// Option configures an Engine.
type Option func(*Engine)

// WithWorkers sets the worker pool size (default 4).
func WithWorkers(n int) Option { return func(e *Engine) { e.workers = n } }

// WithMaxAttempts sets how many deliveries a job gets before it is marked
// failed (default 5).
func WithMaxAttempts(n int) Option { return func(e *Engine) { e.maxAttempts = n } }

// WithBackoff sets the first retry delay; each later retry doubles it
// (default 1s).
func WithBackoff(d time.Duration) Option { return func(e *Engine) { e.backoff = d } }

// WithLease sets how long a claimed job stays leased before another
// process may reclaim it (default 5m).
func WithLease(d time.Duration) Option { return func(e *Engine) { e.lease = d } }

// WithTick sets how often the heartbeat ticker checks for due wakes
// (default 1s).
func WithTick(d time.Duration) Option { return func(e *Engine) { e.tick = d } }

// New builds an Engine over db with the given options.
func New(db *sql.DB, opts ...Option) *Engine {
	e := &Engine{
		db:          db,
		owner:       newOwner(),
		workers:     4,
		maxAttempts: 5,
		backoff:     time.Second,
		lease:       5 * time.Minute,
		tick:        time.Second,
		idle:        50 * time.Millisecond,
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// newOwner names this process's leases: unique across restarts and across
// concurrent instances sharing one database.
func newOwner() string {
	return fmt.Sprintf("%d-%d", os.Getpid(), rand.Uint64())
}

// Start reaps runs left in flight by a crash, fires every overdue wake
// once, and runs the ticker and worker pool until ctx is done. The
// reaping and catch-up are short, atomic, local work, so they run on a
// detached context: a shutdown signal landing mid-startup is handled by
// the graceful shutdown that follows, not by failing halfway.
func (e *Engine) Start(ctx context.Context, h Handler) error {
	startup := context.WithoutCancel(ctx)
	if err := e.Reap(startup); err != nil {
		return err
	}
	if err := e.CatchUp(startup); err != nil {
		return err
	}
	for range e.workers {
		go e.work(ctx, h)
	}
	go e.schedule(ctx)
	return nil
}

// Reap marks every run still recorded as running as interrupted with a
// readable reason. Call once at startup, before any worker can start: a
// run recorded as running at startup was held by a lease from a process
// that is no longer running.
func (e *Engine) Reap(ctx context.Context) error {
	_, err := e.db.ExecContext(ctx, `
		UPDATE runs SET status = ?, outcome = ?, ended_at = datetime('now')
		WHERE status = 'running'`, runStatusInterrupted, reapOutcome)
	if err != nil {
		return fmt.Errorf("reap interrupted runs: %w", err)
	}
	return nil
}

// Schedule upserts an agent's heartbeat. The interval must be at least a
// second and FirstWake must be set: a zero or sub-second value would make
// catch-up enqueue without end.
func (e *Engine) Schedule(ctx context.Context, s Schedule) error {
	if s.Interval < time.Second {
		return fmt.Errorf("schedule agent %d: interval must be at least 1s", s.AgentID)
	}
	if s.FirstWake.IsZero() {
		return fmt.Errorf("schedule agent %d: first wake must be set", s.AgentID)
	}
	_, err := e.db.ExecContext(ctx, `
		INSERT INTO schedules (company_id, agent_id, interval_seconds, next_wake_at, enabled)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (agent_id) DO UPDATE SET
			company_id = excluded.company_id,
			interval_seconds = excluded.interval_seconds,
			next_wake_at = excluded.next_wake_at,
		 enabled = excluded.enabled`,
		s.CompanyID, s.AgentID, int64(s.Interval/time.Second), formatTime(s.FirstWake), s.Enabled)
	if err != nil {
		return fmt.Errorf("schedule agent %d: %w", s.AgentID, err)
	}
	return nil
}

// CatchUp fires the overdue heartbeat wakes and advances each schedule
// past them. It is the startup half of the ticker; a schedule whose
// backlog exceeds one pass keeps firing on later passes.
func (e *Engine) CatchUp(ctx context.Context) error {
	return e.advanceDue(ctx, time.Now().UTC())
}

// advanceDue enqueues a wake for every schedule slot that came due at or
// before now, then moves each schedule past the last slot it fired — at
// most maxCatchUpSlots per schedule per pass, so one stale schedule
// cannot build an unbounded transaction. The wakes and the advance commit
// together, so a crash mid-catch-up cannot lose or double a wake.
func (e *Engine) advanceDue(ctx context.Context, now time.Time) error {
	return store.WithTx(ctx, e.db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, company_id, agent_id, interval_seconds, next_wake_at
			FROM schedules
			WHERE enabled = 1 AND next_wake_at IS NOT NULL AND next_wake_at <= ?
			ORDER BY id`, formatTime(now))
		if err != nil {
			return fmt.Errorf("list due schedules: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var id, companyID, agentID, interval int64
			var next string
			if err := rows.Scan(&id, &companyID, &agentID, &interval, &next); err != nil {
				return fmt.Errorf("scan schedule %d: %w", id, err)
			}
			wake, err := time.Parse(timeLayout, next)
			if err != nil {
				return fmt.Errorf("parse schedule %d wake %q: %w", id, next, err)
			}
			period := time.Duration(interval) * time.Second
			payload, err := json.Marshal(WakePayload{CompanyID: companyID, AgentID: agentID})
			if err != nil {
				return fmt.Errorf("marshal wake payload: %w", err)
			}
			for fired := 0; !wake.After(now) && fired < maxCatchUpSlots; fired++ {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO jobs (kind, payload, available_at) VALUES (?, ?, ?)`,
					KindWake, string(payload), formatTime(now)); err != nil {
					return fmt.Errorf("enqueue wake: %w", err)
				}
				wake = wake.Add(period)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE schedules SET next_wake_at = ? WHERE id = ?`, formatTime(wake), id); err != nil {
				return fmt.Errorf("advance schedule %d: %w", id, err)
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate due schedules: %w", err)
		}
		return nil
	})
}

// execer is the slice of *sql.DB and *sql.Tx that enqueue needs, so a
// job can join the caller's transaction when atomicity demands it.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Enqueue queues a job of the given kind, available at or after
// availableAt. It returns the job id.
func (e *Engine) Enqueue(ctx context.Context, kind, payload string, availableAt time.Time) (int64, error) {
	return e.enqueue(ctx, e.db, kind, payload, availableAt)
}

// EnqueueTx queues a job inside an open transaction on the same
// database, so a decision and its continuation commit or roll back
// together.
func (e *Engine) EnqueueTx(ctx context.Context, tx *sql.Tx, kind, payload string, availableAt time.Time) (int64, error) {
	return e.enqueue(ctx, tx, kind, payload, availableAt)
}

func (e *Engine) enqueue(ctx context.Context, ex execer, kind, payload string, availableAt time.Time) (int64, error) {
	res, err := ex.ExecContext(ctx, `
		INSERT INTO jobs (kind, payload, available_at) VALUES (?, ?, ?)`,
		kind, payload, formatTime(availableAt))
	if err != nil {
		return 0, fmt.Errorf("enqueue %s job: %w", kind, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("enqueue %s job: %w", kind, err)
	}
	return id, nil
}

// claim leases the next due job: one that is queued and available, or one
// whose lease has expired. The compare-and-set on status makes the lease
// atomic: claimers race, exactly one wins, and a loser sees no job.
func (e *Engine) claim(ctx context.Context, now time.Time) (Job, bool, error) {
	var j Job
	row := e.db.QueryRowContext(ctx, `
		SELECT id, kind, payload, attempts FROM jobs
		WHERE (status = 'queued' AND available_at <= ?)
		   OR (status = 'leased' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?)
		ORDER BY available_at, id
		LIMIT 1`, formatTime(now), formatTime(now))
	if err := row.Scan(&j.ID, &j.Kind, &j.Payload, &j.Attempts); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Job{}, false, nil
		}
		return Job{}, false, fmt.Errorf("select job to claim: %w", err)
	}
	res, err := e.db.ExecContext(ctx, `
		UPDATE jobs SET status = 'leased', lease_owner = ?, lease_expires_at = ?,
		                attempts = attempts + 1
		WHERE id = ? AND (status = 'queued' OR (status = 'leased' AND lease_expires_at <= ?))`,
		e.owner, formatTime(now.Add(e.lease)), j.ID, formatTime(now))
	if err != nil {
		return Job{}, false, fmt.Errorf("lease job %d: %w", j.ID, err)
	}
	claimed, err := res.RowsAffected()
	if err != nil {
		return Job{}, false, fmt.Errorf("lease job %d: %w", j.ID, err)
	}
	if claimed == 0 {
		// Another claimer won the race between select and lease.
		return Job{}, false, nil
	}
	// The increment above records this delivery crash-safely: a process
	// that dies holding the lease still spent an attempt.
	j.Attempts++
	return j, true, nil
}

// finish runs the handler and settles the job: done on success, queued
// again with exponential backoff on failure, or failed once the attempt
// limit is reached.
func (e *Engine) finish(ctx context.Context, h Handler, job Job) {
	now := time.Now().UTC()
	err := h(ctx, job)
	if err != nil {
		// The handler's error is the only trace of why a job failed: the
		// queue records the attempt count, not the cause. Retries are
		// bounded by the attempt limit, so this cannot run away.
		slog.Error("job handler failed", "job", job.ID, "kind", job.Kind,
			"attempt", job.Attempts, "err", err)
	}
	if err == nil {
		if _, err := e.db.ExecContext(ctx, `
			UPDATE jobs SET status = 'done', lease_owner = '', lease_expires_at = NULL
			WHERE id = ? AND status = 'leased' AND lease_owner = ?`, job.ID, e.owner); err != nil {
			// The owner guard: a lease that expired and was re-claimed by
			// another worker is not ours to settle. A failed settle leaves
			// the job to its reclaimer; handlers are idempotent, so the
			// cost is at most one more delivery.
			e.logFailure("settle done job", err)
			return
		}
		return
	}
	attempts := job.Attempts
	status, availableAt := StatusQueued, formatTime(now.Add(e.backoff<<(attempts-1)))
	if attempts >= e.maxAttempts {
		status = StatusFailed
		availableAt = formatTime(now)
	}
	if _, err := e.db.ExecContext(ctx, `
		UPDATE jobs SET status = ?, lease_owner = '', lease_expires_at = NULL,
		                available_at = ?
		WHERE id = ? AND status = 'leased' AND lease_owner = ?`,
		status, availableAt, job.ID, e.owner); err != nil {
		// Same as above: the reclaimer owns the job now.
		e.logFailure("requeue failed job", err)
		return
	}
}

// logFailure reports a background engine failure, throttled to one line
// per failLogEvery window: the worker loop retries far faster than an
// operator can read, but a persistently failing store must stay visible.
func (e *Engine) logFailure(op string, err error) {
	e.logMu.Lock()
	defer e.logMu.Unlock()
	if time.Since(e.lastFailLog) < failLogEvery {
		return
	}
	e.lastFailLog = time.Now()
	slog.Error("jobs engine failure", "op", op, "err", err)
}

// work claims and runs jobs until ctx is done.
func (e *Engine) work(ctx context.Context, h Handler) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		job, ok, err := e.claim(ctx, time.Now().UTC())
		switch {
		case err != nil:
			e.logFailure("claim job", err)
			if !sleep(ctx, e.idle) {
				return
			}
		case !ok:
			if !sleep(ctx, e.idle) {
				return
			}
		default:
			e.finish(ctx, h, job)
		}
	}
}

// schedule ticks the heartbeat schedules until ctx is done. A failed
// advance retries on the next tick: next_wake_at only moves when its wakes
// are queued, so nothing is lost.
func (e *Engine) schedule(ctx context.Context) {
	t := time.NewTicker(e.tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := e.advanceDue(ctx, time.Now().UTC()); err != nil {
				e.logFailure("advance due schedules", err)
			}
		}
	}
}

// sleep waits for d or ctx cancellation, whichever comes first. It reports
// whether the wait completed or the context ended it.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }
