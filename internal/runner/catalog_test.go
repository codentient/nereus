package runner

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// catalogTestClock is a manually advanced clock for TTL tests.
type catalogTestClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *catalogTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *catalogTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newTestCatalog builds a catalog with a fake clock, a short timeout, and a
// negligible backoff; the list seam is supplied per test.
func newTestCatalog(list func(ctx context.Context, provider string) ([]string, error)) (*modelCatalog, *catalogTestClock) {
	clock := &catalogTestClock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	return newCatalog(list, 50*time.Millisecond, time.Millisecond, clock.Now), clock
}

// setGeminiKey marks the gemini provider configured for the test.
func setGeminiKey(t *testing.T) {
	t.Helper()
	t.Setenv("GOOGLE_API_KEY", "test-key")
}

func TestModelsUnknownProvider(t *testing.T) {
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		t.Fatal("list must not run for an unknown provider")
		return nil, nil
	})
	_, err := c.Models(context.Background(), "gpt5")
	require.ErrorIs(t, err, ErrUnknownProvider)
}

func TestModelsKeyMissing(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		t.Fatal("list must not run without a configured key")
		return nil, nil
	})
	_, err := c.Models(context.Background(), ProviderGemini)
	require.ErrorIs(t, err, ErrKeyMissing)
	assert.Contains(t, err.Error(), ProviderGemini)
}

func TestModelsServesFromCache(t *testing.T) {
	setGeminiKey(t)
	var calls int
	c, clock := newTestCatalog(func(context.Context, string) ([]string, error) {
		calls++
		return []string{"gemini-2.5-pro", "gemini-2.0-flash"}, nil
	})
	ctx := context.Background()

	first, err := c.Models(ctx, ProviderGemini)
	require.NoError(t, err)
	second, err := c.Models(ctx, ProviderGemini)
	require.NoError(t, err)

	assert.Equal(t, []string{"gemini-2.5-pro", "gemini-2.0-flash"}, first)
	assert.Equal(t, first, second)
	assert.Equal(t, 1, calls, "the second read must be served from cache")

	clock.Advance(catalogTTL - time.Second)
	_, err = c.Models(ctx, ProviderGemini)
	require.NoError(t, err)
	assert.Equal(t, 1, calls, "a fresh cache entry must not refetch")

	clock.Advance(2 * time.Second)
	_, err = c.Models(ctx, ProviderGemini)
	require.NoError(t, err)
	assert.Equal(t, 2, calls, "an expired entry must refetch")
}

func TestModelsSingleFlight(t *testing.T) {
	setGeminiKey(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls int
	var mu sync.Mutex
	c, _ := newTestCatalog(func(ctx context.Context, provider string) ([]string, error) {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			close(entered)
		}
		<-release
		return []string{"gemini-2.5-pro"}, nil
	})

	const waiters = 4
	results := make([][]string, waiters)
	errs := make([]error, waiters)
	var wg sync.WaitGroup
	for i := range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = c.Models(context.Background(), ProviderGemini)
		}()
		// Ensure the first caller is inside the list seam before the rest
		// arrive, so they join its flight instead of starting their own.
		if i == 0 {
			<-entered
		}
	}
	close(release)
	wg.Wait()

	assert.Equal(t, 1, calls, "concurrent misses must share one fetch")
	for i := range waiters {
		require.NoError(t, errs[i])
		assert.Equal(t, []string{"gemini-2.5-pro"}, results[i])
	}
}

func TestModelsSingleFlightWaiterCancelled(t *testing.T) {
	setGeminiKey(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		close(entered)
		<-release
		return []string{"gemini-2.5-pro"}, nil
	})

	owner := make(chan error, 1)
	go func() {
		_, err := c.Models(context.Background(), ProviderGemini)
		owner <- err
	}()
	<-entered

	waiterCtx, cancel := context.WithCancel(context.Background())
	waiter := make(chan error, 1)
	go func() {
		_, err := c.Models(waiterCtx, ProviderGemini)
		waiter <- err
	}()
	// The waiter reaches the select in pure in-memory steps; 20ms is orders
	// of magnitude more than it needs, so the cancel lands while it is
	// blocked on the flight rather than before it starts.
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-waiter:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	close(release)
	require.NoError(t, <-owner)
}

func TestModelsSingleFlightWaiterSucceeds(t *testing.T) {
	setGeminiKey(t)
	var calls int
	// The fake is slow enough that the owner is still inside it when the
	// second caller arrives: the flight cannot have settled, so the second
	// call must take the join path and receive the shared result.
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		calls++
		time.Sleep(50 * time.Millisecond)
		return []string{"gemini-2.5-pro"}, nil
	})

	owner := make(chan error, 1)
	go func() {
		_, err := c.Models(context.Background(), ProviderGemini)
		owner <- err
	}()
	time.Sleep(10 * time.Millisecond) // the owner is inside the slow fake

	models, err := c.Models(context.Background(), ProviderGemini)
	require.NoError(t, err)
	assert.Equal(t, []string{"gemini-2.5-pro"}, models)
	require.NoError(t, <-owner)
	assert.Equal(t, 1, calls, "the waiter must join the flight, not refetch")
}

func TestModelsSingleFlightSharesFailure(t *testing.T) {
	setGeminiKey(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		once.Do(func() { close(entered) })
		<-release
		return nil, errors.New("boom")
	})

	owner := make(chan error, 1)
	go func() {
		_, err := c.Models(context.Background(), ProviderGemini)
		owner <- err
	}()
	<-entered

	waiter := make(chan error, 1)
	go func() {
		_, err := c.Models(context.Background(), ProviderGemini)
		waiter <- err
	}()
	close(release)

	require.Error(t, <-owner)
	assert.Error(t, <-waiter, "a joined waiter receives the same failure")
}

func TestModelsRetriesTransientOnce(t *testing.T) {
	setGeminiKey(t)
	var calls int
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("connection reset")
		}
		return []string{"gemini-2.5-pro"}, nil
	})
	models, err := c.Models(context.Background(), ProviderGemini)
	require.NoError(t, err)
	assert.Equal(t, []string{"gemini-2.5-pro"}, models)
	assert.Equal(t, 2, calls, "a transient failure is retried once")
}

func TestModelsGivesUpAfterOneRetry(t *testing.T) {
	setGeminiKey(t)
	var calls int
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		calls++
		return nil, errors.New("connection reset")
	})
	_, err := c.Models(context.Background(), ProviderGemini)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrKeyRejected)
	assert.Equal(t, 2, calls, "the retry happens exactly once")
}

func TestModelsRetriesServerErrorAndRateLimit(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{"server error", 500},
		{"bad gateway", 502},
		{"rate limited", 429},
		{"request timeout", 408},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setGeminiKey(t)
			var calls int
			c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
				calls++
				return nil, &openai.Error{StatusCode: tt.status, Message: "later"}
			})
			_, err := c.Models(context.Background(), ProviderGemini)
			require.Error(t, err)
			assert.Equal(t, 2, calls, "a transient status is retried once")
			assert.NotErrorIs(t, err, ErrKeyRejected)
		})
	}
}

func TestModelsAuthRejectionNotRetried(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{"unauthorized", 401},
		{"forbidden", 403},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setGeminiKey(t)
			var calls int
			c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
				calls++
				return nil, &openai.Error{StatusCode: tt.status, Message: "key invalid"}
			})
			_, err := c.Models(context.Background(), ProviderGemini)
			require.ErrorIs(t, err, ErrKeyRejected)
			assert.Equal(t, 1, calls, "an auth rejection is never retried")
		})
	}
}

func TestModelsClientErrorNotRetried(t *testing.T) {
	setGeminiKey(t)
	var calls int
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		calls++
		return nil, &openai.Error{StatusCode: 400, Message: "bad request"}
	})
	_, err := c.Models(context.Background(), ProviderGemini)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrKeyRejected)
	assert.Equal(t, 1, calls, "a client error is not retried")
}

func TestModelsRespectsCancelledContext(t *testing.T) {
	setGeminiKey(t)
	var calls int
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		calls++
		return nil, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.Models(ctx, ProviderGemini)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 0, calls, "a cancelled request starts no fetch")
}

func TestModelsFetchOutlivesCallerCancel(t *testing.T) {
	setGeminiKey(t)
	entered := make(chan struct{})
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		close(entered)
		time.Sleep(20 * time.Millisecond)
		return []string{"gemini-2.5-pro"}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		// The fake has started, so the entry context check has passed;
		// this cancel lands strictly inside the fetch.
		<-entered
		cancel()
	}()
	models, err := c.Models(ctx, ProviderGemini)
	require.NoError(t, err, "the detached fetch completes for later callers")
	assert.Equal(t, []string{"gemini-2.5-pro"}, models)
}

func TestModelsPanicSettlesFlight(t *testing.T) {
	setGeminiKey(t)
	c, clock := newTestCatalog(func(context.Context, string) ([]string, error) {
		panic("sdk exploded")
	})
	_, err := c.Models(context.Background(), ProviderGemini)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "panic")

	// The provider is not bricked: after the negative window the next fetch
	// runs and succeeds.
	clock.Advance(negativeTTL + time.Second)
	c.list = func(context.Context, string) ([]string, error) {
		return []string{"gemini-2.5-pro"}, nil
	}
	models, err := c.Models(context.Background(), ProviderGemini)
	require.NoError(t, err)
	assert.Equal(t, []string{"gemini-2.5-pro"}, models)
}

func TestModelsCachesKeyRejection(t *testing.T) {
	setGeminiKey(t)
	var calls int
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		calls++
		return nil, &openai.Error{StatusCode: 401, Message: "invalid"}
	})
	_, err := c.Models(context.Background(), ProviderGemini)
	require.ErrorIs(t, err, ErrKeyRejected)
	_, err = c.Models(context.Background(), ProviderGemini)
	require.ErrorIs(t, err, ErrKeyRejected)
	assert.Equal(t, 1, calls, "a rejected key cannot self-heal; it is cached for the full window")
}

func TestModelsCachesFailureBriefly(t *testing.T) {
	setGeminiKey(t)
	var calls int
	c, clock := newTestCatalog(func(context.Context, string) ([]string, error) {
		calls++
		return nil, errors.New("connection reset")
	})
	_, err := c.Models(context.Background(), ProviderGemini)
	require.Error(t, err)
	assert.Equal(t, 2, calls, "the transient failure is retried once")

	_, err = c.Models(context.Background(), ProviderGemini)
	require.Error(t, err)
	assert.Equal(t, 2, calls, "the failure is remembered for the negative window")

	clock.Advance(negativeTTL + time.Second)
	c.list = func(context.Context, string) ([]string, error) {
		return []string{"gemini-2.5-pro"}, nil
	}
	models, err := c.Models(context.Background(), ProviderGemini)
	require.NoError(t, err)
	assert.Equal(t, []string{"gemini-2.5-pro"}, models)
}

func TestModelsReturnsACopy(t *testing.T) {
	setGeminiKey(t)
	c, _ := newTestCatalog(func(context.Context, string) ([]string, error) {
		return []string{"gemini-2.5-pro", "gemini-2.0-flash"}, nil
	})
	first, err := c.Models(context.Background(), ProviderGemini)
	require.NoError(t, err)
	first[0] = "mutated"

	second, err := c.Models(context.Background(), ProviderGemini)
	require.NoError(t, err)
	assert.Equal(t, []string{"gemini-2.5-pro", "gemini-2.0-flash"}, second,
		"the cache must not observe caller mutations")
}

func TestModelsAttemptTimeout(t *testing.T) {
	setGeminiKey(t)
	c, _ := newTestCatalog(func(ctx context.Context, provider string) ([]string, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	_, err := c.Models(context.Background(), ProviderGemini)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrKeyRejected)
}

func TestListModelsUnknownProvider(t *testing.T) {
	_, err := listModels(context.Background(), "gpt5")
	require.ErrorIs(t, err, ErrUnknownProvider)
}

func TestErrorStatus(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
		ok   bool
	}{
		{"openai error", &openai.Error{StatusCode: 429}, 429, true},
		{"wrapped openai error", errors.Join(errors.New("ctx"), &openai.Error{StatusCode: 503}), 503, true},
		{"plain error", errors.New("network"), 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, ok := errorStatus(tt.err)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, status)
		})
	}
}
