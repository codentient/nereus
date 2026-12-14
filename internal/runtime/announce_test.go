package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/codentient/nereus/internal/events"
	"github.com/codentient/nereus/internal/jobs"
	"github.com/codentient/nereus/internal/runner"
)

// nextEvent waits up to two seconds for one announced event.
func nextEvent(t *testing.T, feed <-chan events.Event) events.Event {
	t.Helper()
	select {
	case e := <-feed:
		return e
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a bus event")
		return events.Event{}
	}
}

func TestDecideApprovalDenyAnnounces(t *testing.T) {
	h := newHarness(t)
	bus := events.New()
	h.svc = New(h.db, jobs.New(h.db), h.fake, WithEvents(bus))
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerOnDemand, "waiting_approval")
	approvalID := seedApproval(t, h.db, company, runID)

	feed, cancel := bus.Subscribe(company)
	defer cancel()

	require.NoError(t, h.svc.DecideApproval(t.Context(), company, approvalID, DecisionDeny, "not yet"))

	assert.Equal(t, events.Event{CompanyID: company, Kind: events.KindApproval}, nextEvent(t, feed))
	assert.Equal(t, events.Event{CompanyID: company, Kind: events.KindRun}, nextEvent(t, feed))
}

func TestCancelAnnounces(t *testing.T) {
	h := newHarness(t)
	bus := events.New()
	h.svc = New(h.db, jobs.New(h.db), h.fake, WithEvents(bus))
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	runID := seedRun(t, h.db, company, agent.ID, nil, runner.TriggerOnDemand, "running")

	feed, cancel := bus.Subscribe(company)
	defer cancel()

	require.NoError(t, h.svc.Cancel(t.Context(), runID))

	assert.Equal(t, events.Event{CompanyID: company, Kind: events.KindRun}, nextEvent(t, feed))
}

func TestTaskRunAnnounces(t *testing.T) {
	h := newHarness(t)
	bus := events.New()
	h.svc = New(h.db, jobs.New(h.db), h.fake, WithEvents(bus))
	company := seedCompany(t, h.db)
	agent := seedAgent(t, h.db, company)
	seedTask(t, h.db, company, &agent.ID)

	feed, cancel := bus.Subscribe(company)
	defer cancel()

	w := Wake{CompanyID: company, AgentID: agent.ID, TriggerKind: runner.TriggerOnDemand}
	require.NoError(t, h.svc.HandleJob(t.Context(), wakeJob(w)))

	assert.Equal(t, events.Event{CompanyID: company, Kind: events.KindRun}, nextEvent(t, feed))
	assert.Equal(t, events.Event{CompanyID: company, Kind: events.KindTask}, nextEvent(t, feed))
}
