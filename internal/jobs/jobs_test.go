package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/codentient/nereus/internal/store"
)

func openEngine(t *testing.T, opts ...Option) (*Engine, *sql.DB) {
	t.Helper()
	db, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return New(db, opts...), db
}

// seedAgent creates a company and one active agent: the foreign keys
// schedules and runs hang off.
func seedAgent(t *testing.T, db *sql.DB) (companyID, agentID int64) {
	t.Helper()
	require.NoError(t, db.QueryRowContext(t.Context(),
		`INSERT INTO companies (name, goal) VALUES ('Acme', 'a goal') RETURNING id`).Scan(&companyID))
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO agents (company_id, name, role_title, provider, model, instructions)
		VALUES (?, 'Aria', 'research analyst', 'anthropic', 'claude-sonnet-4-5', 'verify claims')
		RETURNING id`, companyID).Scan(&agentID))
	return companyID, agentID
}

func countJobs(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM jobs`).Scan(&n))
	return n
}

func jobStatus(t *testing.T, db *sql.DB, id int64) (status string, attempts int) {
	t.Helper()
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT status, attempts FROM jobs WHERE id = ?`, id).Scan(&status, &attempts))
	return status, attempts
}

func nextWake(t *testing.T, db *sql.DB, agentID int64) string {
	t.Helper()
	var next string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT next_wake_at FROM schedules WHERE agent_id = ?`, agentID).Scan(&next))
	return next
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), query, args...)
	require.NoError(t, err)
}

func TestCatchUpFiresEachOverdueWakeOnce(t *testing.T) {
	eng, db := openEngine(t)
	companyID, agentID := seedAgent(t, db)
	// Slots at -2.5h, -1.5h, -0.5h, +0.5h: three are due no matter how
	// many milliseconds the test body takes.
	now := time.Now().UTC()
	require.NoError(t, eng.Schedule(t.Context(), Schedule{
		CompanyID: companyID, AgentID: agentID,
		Interval:  time.Hour,
		FirstWake: now.Add(-2*time.Hour - 30*time.Minute),
		Enabled:   true,
	}))

	require.NoError(t, eng.CatchUp(t.Context()))

	require.Equal(t, 3, countJobs(t, db))
	var payload string
	var kind string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT kind, payload FROM jobs LIMIT 1`).Scan(&kind, &payload))
	assert.Equal(t, KindWake, kind)
	var wake WakePayload
	require.NoError(t, json.Unmarshal([]byte(payload), &wake))
	assert.Equal(t, companyID, wake.CompanyID)
	assert.Equal(t, agentID, wake.AgentID)

	// The schedule moved past now with the wakes, so the next slot is
	// future: a second catch-up fires nothing.
	next, err := time.Parse(timeLayout, nextWake(t, db, agentID))
	require.NoError(t, err)
	assert.True(t, next.After(now))
	before := countJobs(t, db)
	require.NoError(t, eng.CatchUp(t.Context()))
	assert.Equal(t, before, countJobs(t, db))
}

// TestCatchUpBoundsHugeBacklog covers the transaction bound: a schedule
// overdue by thousands of slots enqueues at most maxCatchUpSlots wakes in
// one pass and leaves the rest for later passes.
func TestCatchUpBoundsHugeBacklog(t *testing.T) {
	eng, db := openEngine(t)
	companyID, agentID := seedAgent(t, db)
	require.NoError(t, eng.Schedule(t.Context(), Schedule{
		CompanyID: companyID, AgentID: agentID,
		Interval:  time.Hour,
		FirstWake: time.Now().UTC().Add(-2000 * time.Hour),
		Enabled:   true,
	}))

	require.NoError(t, eng.CatchUp(t.Context()))

	assert.Equal(t, maxCatchUpSlots, countJobs(t, db))
	var next string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT next_wake_at FROM schedules`).Scan(&next))
	wake, err := time.Parse(timeLayout, next)
	require.NoError(t, err)
	assert.True(t, wake.After(time.Now().UTC().Add(-1500*time.Hour)),
		"the schedule advanced past the slots it fired")
	assert.True(t, wake.Before(time.Now().UTC()), "the backlog remains for later passes")
}

// TestEnqueueTxJoinsTheTransaction covers the transactional enqueue: a
// committed transaction leaves the job queued, and a rolled-back one
// leaves no trace.
func TestEnqueueTxJoinsTheTransaction(t *testing.T) {
	eng, db := openEngine(t)

	require.NoError(t, store.WithTx(t.Context(), db, func(tx *sql.Tx) error {
		_, err := eng.EnqueueTx(t.Context(), tx, "task", "payload", time.Now().UTC())
		return err
	}))
	assert.Equal(t, 1, countJobs(t, db))

	err := store.WithTx(t.Context(), db, func(tx *sql.Tx) error {
		_, err := eng.EnqueueTx(t.Context(), tx, "task", "payload", time.Now().UTC())
		require.NoError(t, err)
		return assert.AnError
	})
	require.Error(t, err)
	assert.Equal(t, 1, countJobs(t, db), "the rolled-back job left no trace")
}

func TestCatchUpSkipsDisabledAndUnscheduled(t *testing.T) {
	eng, db := openEngine(t)
	companyID, agentID := seedAgent(t, db)

	require.NoError(t, eng.Schedule(t.Context(), Schedule{
		CompanyID: companyID, AgentID: agentID,
		Interval:  time.Hour,
		FirstWake: time.Now().UTC().Add(-2 * time.Hour),
		Enabled:   false,
	}))
	// A schedule without a first wake time is parked, not due.
	mustExec(t, db, `UPDATE schedules SET next_wake_at = NULL`)

	require.NoError(t, eng.CatchUp(t.Context()))
	assert.Equal(t, 0, countJobs(t, db))
}

func TestScheduleUpsertsPerAgent(t *testing.T) {
	eng, db := openEngine(t)
	companyID, agentID := seedAgent(t, db)

	require.NoError(t, eng.Schedule(t.Context(), Schedule{
		CompanyID: companyID, AgentID: agentID,
		Interval: time.Hour, FirstWake: time.Now().UTC(), Enabled: true,
	}))
	require.NoError(t, eng.Schedule(t.Context(), Schedule{
		CompanyID: companyID, AgentID: agentID,
		Interval: 6 * time.Hour, FirstWake: time.Now().UTC().Add(time.Hour), Enabled: false,
	}))

	var n int
	var interval int64
	var enabled bool
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT count(*), max(interval_seconds), enabled FROM schedules`).
		Scan(&n, &interval, &enabled))
	assert.Equal(t, 1, n)
	assert.EqualValues(t, 6*60*60, interval)
	assert.False(t, enabled)
}

func TestScheduleRejectsUnboundedIntervals(t *testing.T) {
	eng, _ := openEngine(t)
	companyID, agentID := seedAgent(t, eng.db)
	future := time.Now().UTC().Add(time.Hour)

	err := eng.Schedule(t.Context(), Schedule{CompanyID: companyID, AgentID: agentID, FirstWake: future})
	assert.ErrorContains(t, err, "interval must be at least 1s")
	err = eng.Schedule(t.Context(), Schedule{
		CompanyID: companyID, AgentID: agentID, Interval: 500 * time.Millisecond, FirstWake: future,
	})
	assert.ErrorContains(t, err, "interval must be at least 1s")
	err = eng.Schedule(t.Context(), Schedule{CompanyID: companyID, AgentID: agentID, Interval: time.Hour})
	assert.ErrorContains(t, err, "first wake must be set")
}

func TestDisablingScheduleStopsFutureWakes(t *testing.T) {
	eng, db := openEngine(t)
	companyID, agentID := seedAgent(t, db)
	past := time.Now().UTC().Add(-90 * time.Minute)

	require.NoError(t, eng.Schedule(t.Context(), Schedule{
		CompanyID: companyID, AgentID: agentID, Interval: time.Hour, FirstWake: past, Enabled: true,
	}))
	require.NoError(t, eng.CatchUp(t.Context()))
	require.Equal(t, 2, countJobs(t, db))

	// Disabling stops future wakes; the ones already queued stay.
	require.NoError(t, eng.Schedule(t.Context(), Schedule{
		CompanyID: companyID, AgentID: agentID, Interval: time.Hour, FirstWake: past, Enabled: false,
	}))
	require.NoError(t, eng.CatchUp(t.Context()))
	assert.Equal(t, 2, countJobs(t, db))
}

func TestEnqueueClaimAndFinish(t *testing.T) {
	eng, db := openEngine(t)
	id, err := eng.Enqueue(t.Context(), KindWake, `{"company_id":1,"agent_id":2}`,
		time.Now().UTC().Add(-time.Minute))
	require.NoError(t, err)

	job, ok, err := eng.claim(t.Context(), time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, id, job.ID)
	assert.Equal(t, KindWake, job.Kind)
	assert.Equal(t, 1, job.Attempts, "first delivery is attempt 1")

	// The lease is held: nothing else is claimable.
	_, ok, err = eng.claim(t.Context(), time.Now().UTC())
	require.NoError(t, err)
	assert.False(t, ok)

	eng.finish(t.Context(), func(context.Context, Job) error { return nil }, job)
	status, attempts := jobStatus(t, db, id)
	assert.Equal(t, StatusDone, status)
	assert.Equal(t, 1, attempts)
}

func TestClaimIsSingleUnderRace(t *testing.T) {
	eng, _ := openEngine(t)
	_, err := eng.Enqueue(t.Context(), "task", "", time.Now().UTC().Add(-time.Minute))
	require.NoError(t, err)

	var wg sync.WaitGroup
	won := make([]bool, 4)
	for i := range won {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := eng.claim(t.Context(), time.Now().UTC())
			require.NoError(t, err)
			won[i] = ok
		}()
	}
	wg.Wait()

	count := 0
	for _, w := range won {
		if w {
			count++
		}
	}
	assert.Equal(t, 1, count, "exactly one claimer wins the lease")
}

func TestClaimReclaimsExpiredLease(t *testing.T) {
	eng, db := openEngine(t)
	id, err := eng.Enqueue(t.Context(), "task", "", time.Now().UTC().Add(-time.Minute))
	require.NoError(t, err)
	mustExec(t, db, `UPDATE jobs SET status = 'leased', lease_owner = 'dead-process-1',
		lease_expires_at = datetime('now', '-1 minute') WHERE id = ?`, id)

	job, ok, err := eng.claim(t.Context(), time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, id, job.ID)

	status, owner := jobLease(t, db, id)
	assert.Equal(t, StatusLeased, status)
	assert.Equal(t, eng.owner, owner)
}

func jobLease(t *testing.T, db *sql.DB, id int64) (status, owner string) {
	t.Helper()
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT status, lease_owner FROM jobs WHERE id = ?`, id).Scan(&status, &owner))
	return status, owner
}

func TestFinishRetriesWithBackoff(t *testing.T) {
	eng, db := openEngine(t, WithMaxAttempts(4), WithBackoff(time.Second))
	id, err := eng.Enqueue(t.Context(), "task", "", time.Now().UTC().Add(-time.Minute))
	require.NoError(t, err)
	later := time.Now().UTC().Add(time.Hour)
	failure := func(context.Context, Job) error { return assert.AnError }

	// First failure: back to the queue, one second out.
	job, ok, err := eng.claim(t.Context(), time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)
	eng.finish(t.Context(), failure, job)
	status, attempts := jobStatus(t, db, id)
	assert.Equal(t, StatusQueued, status)
	assert.Equal(t, 1, attempts)
	assert.True(t, availableAfter(t, db, id, time.Now().UTC()))

	// Second failure: backoff doubled.
	job, ok, err = eng.claim(t.Context(), later)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 2, job.Attempts)
	eng.finish(t.Context(), failure, job)
	status, attempts = jobStatus(t, db, id)
	assert.Equal(t, StatusQueued, status)
	assert.Equal(t, 2, attempts)
	assert.True(t, availableAfter(t, db, id, time.Now().UTC().Add(time.Second)))

	// Success settles the job.
	job, ok, err = eng.claim(t.Context(), later)
	require.NoError(t, err)
	require.True(t, ok)
	eng.finish(t.Context(), func(context.Context, Job) error { return nil }, job)
	status, attempts = jobStatus(t, db, id)
	assert.Equal(t, StatusDone, status)
	assert.Equal(t, 3, attempts, "attempts count deliveries, not just failures")
}

func availableAfter(t *testing.T, db *sql.DB, id int64, at time.Time) bool {
	t.Helper()
	var available string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT available_at FROM jobs WHERE id = ?`, id).Scan(&available))
	parsed, err := time.Parse(timeLayout, available)
	require.NoError(t, err)
	return parsed.After(at)
}

func TestFinishFailsAtMaxAttempts(t *testing.T) {
	eng, db := openEngine(t, WithMaxAttempts(2), WithBackoff(time.Second))
	id, err := eng.Enqueue(t.Context(), "task", "", time.Now().UTC().Add(-time.Minute))
	require.NoError(t, err)
	later := time.Now().UTC().Add(time.Hour)
	failure := func(context.Context, Job) error { return assert.AnError }

	job, ok, err := eng.claim(t.Context(), time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)
	eng.finish(t.Context(), failure, job)

	job, ok, err = eng.claim(t.Context(), later)
	require.NoError(t, err)
	require.True(t, ok)
	eng.finish(t.Context(), failure, job)

	status, attempts := jobStatus(t, db, id)
	assert.Equal(t, StatusFailed, status)
	assert.Equal(t, 2, attempts)
}

// TestFinishRespectsLeaseOwner covers the ownership guard: a worker
// whose lease expired and whose job another worker re-claimed must not
// settle that worker's live job.
func TestFinishRespectsLeaseOwner(t *testing.T) {
	eng, db := openEngine(t)
	_, err := eng.Enqueue(t.Context(), "task", "", time.Now().UTC().Add(-time.Minute))
	require.NoError(t, err)
	job, ok, err := eng.claim(t.Context(), time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)
	// The lease expires and a second worker takes over.
	mustExec(t, db, `UPDATE jobs SET lease_owner = 'worker-2',
		lease_expires_at = datetime('now', '+5 minutes') WHERE id = ?`, job.ID)

	eng.finish(t.Context(), func(context.Context, Job) error { return nil }, job)

	status, owner := jobLease(t, db, job.ID)
	assert.Equal(t, StatusLeased, status, "the stale worker cannot settle the live lease")
	assert.Equal(t, "worker-2", owner)
}

func TestReapMarksRunningRunsInterrupted(t *testing.T) {
	eng, db := openEngine(t)
	companyID, agentID := seedAgent(t, db)
	mustExec(t, db, `
		INSERT INTO runs (company_id, agent_id, trigger_kind) VALUES (?, ?, 'heartbeat')`,
		companyID, agentID)
	mustExec(t, db, `
		INSERT INTO runs (company_id, agent_id, trigger_kind, status, outcome, ended_at)
		VALUES (?, ?, 'on_demand', 'done', 'finished', datetime('now'))`, companyID, agentID)

	require.NoError(t, eng.Reap(t.Context()))

	var status, outcome string
	var ended sql.NullString
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT status, outcome, ended_at FROM runs WHERE trigger_kind = 'heartbeat'`).
		Scan(&status, &outcome, &ended))
	assert.Equal(t, runStatusInterrupted, status)
	assert.Equal(t, reapOutcome, outcome)
	assert.True(t, ended.Valid)

	status, outcome, _ = "", "", ""
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT status, outcome FROM runs WHERE trigger_kind = 'on_demand'`).
		Scan(&status, &outcome))
	assert.Equal(t, "done", status)
	assert.Equal(t, "finished", outcome)
}

func TestRestartContinuity(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	companyID, agentID := seedAgent(t, db)

	// The crash state: a run in flight, a wake that came due during the
	// downtime, and work queued for after the restart.
	mustExec(t, db, `INSERT INTO runs (company_id, agent_id, trigger_kind) VALUES (?, ?, 'heartbeat')`,
		companyID, agentID)
	first := &Engine{db: db, owner: "first"}
	require.NoError(t, first.Schedule(t.Context(), Schedule{
		CompanyID: companyID, AgentID: agentID,
		Interval:  time.Hour,
		FirstWake: time.Now().UTC().Add(-30 * time.Minute),
		Enabled:   true,
	}))
	queued, err := first.Enqueue(t.Context(), "task", "work", time.Now().UTC())
	require.NoError(t, err)

	// The restart.
	eng := New(db, WithWorkers(2))
	eng.idle = time.Millisecond
	eng.tick = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var mu sync.Mutex
	var handled []int64
	require.NoError(t, eng.Start(ctx, func(_ context.Context, job Job) error {
		mu.Lock()
		handled = append(handled, job.ID)
		mu.Unlock()
		return nil
	}))

	// Both the caught-up wake and the queued job run exactly once.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(handled) == 2
	}, 10*time.Second, 5*time.Millisecond)
	mu.Lock()
	assert.ElementsMatch(t, []int64{queued, queued + 1}, handled)
	mu.Unlock()

	// The in-flight run was reaped with a readable reason.
	var status string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT status FROM runs LIMIT 1`).Scan(&status))
	assert.Equal(t, runStatusInterrupted, status)

	// The wake fired once: only one wake job exists.
	var wakes int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM jobs WHERE kind = 'wake'`).Scan(&wakes))
	assert.Equal(t, 1, wakes)
}

func TestWorkSurvivesClaimErrors(t *testing.T) {
	eng, db := openEngine(t)
	eng.idle = time.Millisecond
	eng.tick = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	require.NoError(t, eng.Start(ctx, func(context.Context, Job) error { return nil }))
	mustExec(t, db, `DROP TABLE jobs`)
	// Workers keep retrying their claims against the broken table.
	time.Sleep(50 * time.Millisecond)
	cancel()
	time.Sleep(20 * time.Millisecond)
}

func TestEngineSurfacesDatabaseErrors(t *testing.T) {
	eng, db := openEngine(t)
	companyID, agentID := seedAgent(t, db)
	ctx := t.Context()

	// A corrupt wake time fails catch-up loudly, before anything queues.
	mustExec(t, db, `
		INSERT INTO schedules (company_id, agent_id, interval_seconds, next_wake_at, enabled)
		VALUES (?, ?, 3600, '!', 1)`, companyID, agentID)
	assert.ErrorContains(t, eng.CatchUp(ctx), "parse schedule")

	// With the jobs table gone, catch-up fails at the first wake, and
	// enqueue and claim fail too: nothing half-applies.
	mustExec(t, db, `DELETE FROM schedules WHERE next_wake_at = '!'`)
	mustExec(t, db, `
		INSERT INTO schedules (company_id, agent_id, interval_seconds, next_wake_at, enabled)
		VALUES (?, ?, 3600, datetime('now', '-1 hour'), 1)`, companyID, agentID)
	mustExec(t, db, `DROP TABLE jobs`)

	_, err := eng.Enqueue(ctx, "task", "", time.Now().UTC())
	assert.ErrorContains(t, err, "enqueue task job")
	_, _, err = eng.claim(ctx, time.Now().UTC())
	assert.ErrorContains(t, err, "select job to claim")
	assert.ErrorContains(t, eng.CatchUp(ctx), "enqueue wake")

	// The runs table is intact: the reaper works regardless.
	assert.NoError(t, eng.Reap(ctx))

	// A job whose settlement UPDATE fails keeps its lease; finish must
	// not panic — the next restart reclaims the job.
	job := Job{ID: 1, Kind: "task", Attempts: 1}
	eng.finish(ctx, func(context.Context, Job) error { return nil }, job)
	eng.finish(ctx, func(context.Context, Job) error { return assert.AnError }, job)
}

func TestNewAppliesOptions(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	eng := New(db,
		WithWorkers(7), WithMaxAttempts(9), WithBackoff(3*time.Second),
		WithLease(4*time.Second), WithTick(5*time.Second))
	assert.Equal(t, 7, eng.workers)
	assert.Equal(t, 9, eng.maxAttempts)
	assert.Equal(t, 3*time.Second, eng.backoff)
	assert.Equal(t, 4*time.Second, eng.lease)
	assert.Equal(t, 5*time.Second, eng.tick)
	assert.NotEmpty(t, eng.owner)
}

func TestStartFailsOnBrokenSchema(t *testing.T) {
	eng, db := openEngine(t)
	ctx := t.Context()

	// The reaper runs first: a broken runs table stops the start.
	mustExec(t, db, `DROP TABLE runs`)
	assert.ErrorContains(t, eng.Start(ctx, func(context.Context, Job) error { return nil }), "reap")

	// With runs intact but a due schedule and no jobs table, catch-up
	// fails before any worker starts.
	db2, err := store.Open(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db2.Close() })
	companyID, agentID := seedAgent(t, db2)
	mustExec(t, db2, `
		INSERT INTO schedules (company_id, agent_id, interval_seconds, next_wake_at, enabled)
		VALUES (?, ?, 3600, datetime('now', '-1 hour'), 1)`, companyID, agentID)
	mustExec(t, db2, `DROP TABLE jobs`)
	eng2 := New(db2)
	assert.ErrorContains(t, eng2.Start(ctx, func(context.Context, Job) error { return nil }), "enqueue wake")
}

func TestScheduleSurfacesDatabaseErrors(t *testing.T) {
	eng, db := openEngine(t)
	companyID, agentID := seedAgent(t, db)
	ctx := t.Context()

	mustExec(t, db, `DROP TABLE schedules`)
	err := eng.Schedule(ctx, Schedule{
		CompanyID: companyID, AgentID: agentID,
		Interval: time.Hour, FirstWake: time.Now().UTC(), Enabled: true,
	})
	assert.ErrorContains(t, err, "schedule agent")
}

func TestCatchUpFailsWhenScheduleAdvanceFails(t *testing.T) {
	eng, db := openEngine(t)
	companyID, agentID := seedAgent(t, db)
	mustExec(t, db, `
		INSERT INTO schedules (company_id, agent_id, interval_seconds, next_wake_at, enabled)
		VALUES (?, ?, 3600, datetime('now', '-1 hour'), 1)`, companyID, agentID)
	// The wake would queue, but the schedule cannot move forward: the
	// whole catch-up must roll back, so the wake is not lost or doubled.
	mustExec(t, db, `
		CREATE TRIGGER block_advance BEFORE UPDATE ON schedules
		BEGIN SELECT RAISE(ABORT, 'blocked'); END`)

	assert.ErrorContains(t, eng.CatchUp(t.Context()), "advance schedule")
	assert.Equal(t, 0, countJobs(t, db))
}
