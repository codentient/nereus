// Package events provides Nereus's in-process change feed (design D5).
//
// Services and HTTP handlers announce committed mutations through the
// Publisher port; the SSE handler subscribes and streams those announcements
// to the browser, where the htmx SSE extension swaps the affected fragment.
// The only implementation is Bus, an in-process fan-out hub. Keeping the seam
// a pair of small interfaces lets a future cross-process backend drop in for
// multi-node deployments without touching a single caller.
package events

import "sync"

// Kind names one area of the operator surface a change affects. The browser
// refreshes the fragment registered for the kind, so a kind groups the views
// that should re-render together.
type Kind string

// The change kinds the operator surface watches. They mirror the fragment
// endpoints and the views each one refreshes.
const (
	// KindCompany is the company record and its settings.
	KindCompany Kind = "company"
	// KindOrg is the org chart: hiring, reporting lines, terminations.
	KindOrg Kind = "org"
	// KindTask is the task board and task detail.
	KindTask Kind = "task"
	// KindRun is an agent's run history and live run state.
	KindRun Kind = "run"
	// KindApproval is a pending or just-decided approval.
	KindApproval Kind = "approval"
	// KindLedger is the budget ledger and its totals.
	KindLedger Kind = "ledger"
	// KindAudit is the append-only audit trail.
	KindAudit Kind = "audit"
)

// Event announces that one company's data changed. It carries no payload:
// subscribers re-read their own fragment, so an event only needs to say what
// changed and for which company.
type Event struct {
	// CompanyID scopes the event to one company. Zero broadcasts to every
	// subscriber regardless of the company it watches.
	CompanyID int64
	// Kind names the area that changed.
	Kind Kind
}

// Publisher is the port services and handlers announce changes through.
type Publisher interface {
	// Publish delivers e to interested subscribers. It never blocks the
	// caller: announcing a change is a side effect of a committed mutation,
	// never part of it.
	Publish(Event)
}

// Subscriber is the port the SSE handler receives changes through.
type Subscriber interface {
	// Subscribe returns a channel of events for companyID (zero watches
	// every company) and the function that ends the subscription.
	Subscribe(companyID int64) (events <-chan Event, cancel func())
}

// subBuffer is how many undelivered events one subscriber may hold before
// Publish starts dropping for it. It is generous relative to the event rate
// of a single-operator localhost deployment, so drops only happen once a
// client has genuinely stopped reading.
const subBuffer = 128

// Bus is an in-process Publisher and Subscriber: a fan-out hub that delivers
// each event to every subscriber watching its company.
//
// Delivery never blocks Publish. A subscriber whose buffer is full — a
// stalled or half-open SSE connection the handler has not torn down yet —
// drops that copy of the event instead of stalling the mutation that produced
// it. The trade-off is right for v0: the affected view stays stale only until
// that company's next event, and a disconnected client is cleaned up when its
// handler observes the broken response and cancels its subscription.
type Bus struct {
	mu   sync.Mutex
	subs map[chan Event]int64
}

// Compile-time proof that Bus satisfies both ports.
var (
	_ Publisher  = (*Bus)(nil)
	_ Subscriber = (*Bus)(nil)
)

// New returns a ready Bus with no subscribers.
func New() *Bus {
	return &Bus{subs: make(map[chan Event]int64)}
}

// Publish delivers e to every subscriber watching e.CompanyID, or to all of
// them when e.CompanyID is zero. Holding the subscriber mutex across the
// whole fan-out makes delivery and cancellation mutually exclusive, so Publish
// can never send on a channel a concurrent cancel has already closed.
func (b *Bus) Publish(e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch, company := range b.subs {
		// Deliver when the subscriber watches every company, when the event
		// is a broadcast (zero company), or when the companies match. Skip
		// only when both sides name a company and they differ.
		if company != 0 && e.CompanyID != 0 && company != e.CompanyID {
			continue
		}
		select {
		case ch <- e:
		default:
			// Buffer full: this subscriber is not keeping up. Drop its copy
			// rather than block the mutation that is announcing.
		}
	}
}

// Subscribe registers a watcher for companyID (zero for every company) and
// returns its event channel plus the cancel function. The channel is buffered
// and is closed by cancel, which is the signal for a reader ranging over it to
// stop. Cancel is idempotent and safe to call from any goroutine.
func (b *Bus) Subscribe(companyID int64) (<-chan Event, func()) {
	ch := make(chan Event, subBuffer)
	b.mu.Lock()
	b.subs[ch] = companyID
	b.mu.Unlock()
	var closeOnce sync.Once
	cancel := func() {
		closeOnce.Do(func() {
			b.mu.Lock()
			delete(b.subs, ch)
			b.mu.Unlock()
			close(ch)
		})
	}
	return ch, cancel
}
