package events_test

import (
	"sync"
	"testing"
	"time"

	"github.com/codentient/nereus/internal/events"
	"github.com/stretchr/testify/require"
)

// recv waits up to a second for one event, failing the test on timeout.
func recv(t *testing.T, ch <-chan events.Event) events.Event {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for an event")
		return events.Event{}
	}
}

// none asserts no event arrives within a short window.
func none(t *testing.T, ch <-chan events.Event) {
	t.Helper()
	select {
	case e := <-ch:
		t.Fatalf("unexpected event delivered: %+v", e)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestPublishDeliversToWatchingCompany(t *testing.T) {
	bus := events.New()
	ch, cancel := bus.Subscribe(7)
	defer cancel()

	bus.Publish(events.Event{CompanyID: 7, Kind: events.KindTask})
	require.Equal(t, events.Event{CompanyID: 7, Kind: events.KindTask}, recv(t, ch))
}

func TestPublishSkipsOtherCompanies(t *testing.T) {
	bus := events.New()
	ch, cancel := bus.Subscribe(7)
	defer cancel()

	bus.Publish(events.Event{CompanyID: 8, Kind: events.KindTask})
	none(t, ch)
}

func TestSubscribeZeroWatchesEveryCompany(t *testing.T) {
	bus := events.New()
	ch, cancel := bus.Subscribe(0)
	defer cancel()

	bus.Publish(events.Event{CompanyID: 42, Kind: events.KindAudit})
	require.Equal(t, int64(42), recv(t, ch).CompanyID)
}

func TestPublishZeroBroadcastsToAll(t *testing.T) {
	bus := events.New()
	ch, cancel := bus.Subscribe(1)
	defer cancel()

	bus.Publish(events.Event{CompanyID: 0, Kind: events.KindCompany})
	require.Equal(t, events.KindCompany, recv(t, ch).Kind)
}

func TestUnsubscribeStopsDeliveryAndClosesChannel(t *testing.T) {
	bus := events.New()
	ch, cancel := bus.Subscribe(1)
	cancel()

	// Cancel closes the channel, the signal for a ranging reader to stop.
	_, open := <-ch
	require.False(t, open, "channel should be closed after cancel")

	// Publishing afterwards must not panic and must not deliver.
	bus.Publish(events.Event{CompanyID: 1, Kind: events.KindTask})
}

func TestCancelIsIdempotent(t *testing.T) {
	bus := events.New()
	_, cancel := bus.Subscribe(1)
	cancel()
	require.NotPanics(t, func() { cancel() })
}

func TestPublishDoesNotBlockOnFullSubscriber(t *testing.T) {
	bus := events.New()
	// Subscribe but never read: the buffer fills, then Publish must drop
	// rather than block. Overflow the buffer to force the drop branch.
	ch, cancel := bus.Subscribe(1)
	defer cancel()
	for range 2 * 128 {
		bus.Publish(events.Event{CompanyID: 1, Kind: events.KindTask})
	}
	// Reaching this line at all proves Publish did not block; the subscriber
	// still holds the events that fit its buffer.
	require.Greater(t, len(ch), 0)
}

func TestMultipleSubscribersOnSameCompany(t *testing.T) {
	bus := events.New()
	ch1, c1 := bus.Subscribe(3)
	ch2, c2 := bus.Subscribe(3)
	defer c1()
	defer c2()

	bus.Publish(events.Event{CompanyID: 3, Kind: events.KindRun})
	require.Equal(t, events.KindRun, recv(t, ch1).Kind)
	require.Equal(t, events.KindRun, recv(t, ch2).Kind)
}

// TestConcurrentPublishSubscribeCancel hammers the bus from publishers and
// churning subscribers at once; run under -race it proves the mutex makes
// delivery, cancellation, and fan-out safe together.
func TestConcurrentPublishSubscribeCancel(t *testing.T) {
	bus := events.New()
	var wg sync.WaitGroup

	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				bus.Publish(events.Event{CompanyID: 1, Kind: events.KindTask})
				bus.Publish(events.Event{CompanyID: 2, Kind: events.KindAudit})
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				ch, cancel := bus.Subscribe(1)
				cancel()
				select {
				case <-ch:
				default:
				}
			}
		}()
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("concurrent publish/subscribe deadlocked")
	}
}
