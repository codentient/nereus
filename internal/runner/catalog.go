package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// Sentinel errors the model catalog returns, wrapped into the final error,
// so the web layer can render the right note for each failure (design D4).
var (
	// ErrUnknownProvider names a provider the runner does not support.
	ErrUnknownProvider = errors.New("unknown provider")
	// ErrKeyMissing reports that this process holds no API key for the
	// provider; runs using it will fail until one is set.
	ErrKeyMissing = errors.New("no API key configured")
	// ErrKeyRejected reports that the provider refused this process's API
	// key with a 401 or 403.
	ErrKeyRejected = errors.New("provider rejected the API key")
)

// ModelCatalog lists the models a provider offers. The web layer consumes
// the interface when it renders the model field; the SDK-backed adapter
// lives in this package (design D1).
type ModelCatalog interface {
	// Models returns the provider's model names. The provider must be one
	// of KnownProviders and its API key must be configured, else the error
	// wraps ErrKeyMissing. The returned slice is a copy the caller may
	// freely modify. Results — and failures — may be served from a brief
	// in-memory cache and are never persisted (design D3).
	Models(ctx context.Context, provider string) ([]string, error)
}

// Catalog tuning (designs D3 and D8).
const (
	catalogTTL         = 5 * time.Minute
	catalogMaxPages    = 5 // pagination cap per provider fetch
	catalogMaxModels   = 500
	catalogDefaultTime = 5 * time.Second

	// negativeTTL bounds how long a failed fetch is remembered: long
	// enough that a page of forms does not re-hammer an outaged provider,
	// short enough that recovery is quick.
	negativeTTL = 30 * time.Second
)

// modelCatalog is the SDK-backed ModelCatalog: an injectable list seam, an
// in-memory TTL cache, and single-flight so concurrent misses for one
// provider share a single fetch (design D3).
type modelCatalog struct {
	// list fetches one provider's model names through its SDK; tests swap
	// in a fake or an httptest-backed implementation.
	list func(ctx context.Context, provider string) ([]string, error)

	// timeout bounds one list attempt; backoff separates the single retry.
	// Both are fields so tests can shorten them; production uses the
	// defaults from NewModelCatalog.
	timeout time.Duration
	backoff time.Duration

	now func() time.Time

	mu     sync.Mutex
	cache  map[string]catalogEntry
	flight map[string]*catalogFlight
}

// catalogEntry is one cached provider outcome — models or the failure —
// with its expiry.
type catalogEntry struct {
	models []string
	err    error
	expiry time.Time
}

// catalogFlight is one in-flight fetch: waiters block on done and then read
// the settled result.
type catalogFlight struct {
	done   chan struct{}
	models []string
	err    error
}

// NewModelCatalog builds the production catalog over the provider SDKs.
func NewModelCatalog() ModelCatalog {
	return newCatalog(listModels, catalogDefaultTime, 500*time.Millisecond, time.Now)
}

// newCatalog builds a catalog over an injectable list seam; tests shorten
// the timeout and backoff and swap the clock.
func newCatalog(list func(ctx context.Context, provider string) ([]string, error), timeout, backoff time.Duration, now func() time.Time) *modelCatalog {
	return &modelCatalog{
		list:    list,
		timeout: timeout,
		backoff: backoff,
		now:     now,
		cache:   map[string]catalogEntry{},
		flight:  map[string]*catalogFlight{},
	}
}

// Models returns the provider's model names, from cache when the entry is
// fresh. Failures are logged once, when the fetch fails, and returned
// wrapped in one of the catalog's sentinel errors when the UI must say
// something specific (design D8).
func (c *modelCatalog) Models(ctx context.Context, provider string) ([]string, error) {
	if !knownProvider(provider) {
		return nil, fmt.Errorf("runner: %w %q", ErrUnknownProvider, provider)
	}
	if !providerConfigured(provider) {
		return nil, fmt.Errorf("runner: %s: %w", provider, ErrKeyMissing)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if models, err, ok := c.cached(provider); ok {
		if err != nil {
			return nil, err
		}
		return slices.Clone(models), nil
	}
	models, err := c.shared(ctx, provider)
	if err != nil {
		return nil, err
	}
	return slices.Clone(models), nil
}

// cached returns the provider's fresh cache entry — models or failure — if
// one exists.
func (c *modelCatalog) cached(provider string) ([]string, error, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.cache[provider]
	if !ok || !c.now().Before(e.expiry) {
		return nil, nil, false
	}
	return e.models, e.err, true
}

// shared runs the fetch for provider, joining an in-flight one when a
// concurrent caller is already fetching it (single-flight), and caches the
// outcome either way: a rejected key cannot self-heal without a restart and
// an outage should not be re-fetched per request, so failures are remembered
// too — briefly, unless the key was rejected (design D3).
func (c *modelCatalog) shared(ctx context.Context, provider string) ([]string, error) {
	c.mu.Lock()
	if f, ok := c.flight[provider]; ok {
		c.mu.Unlock()
		select {
		case <-f.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if f.err != nil {
			return nil, f.err
		}
		return f.models, nil
	}
	f := &catalogFlight{done: make(chan struct{})}
	c.flight[provider] = f
	c.mu.Unlock()

	// The fetch outlives the request that started it: HTMX clients abort
	// routinely, and the outcome is useful to every waiter and to the cache
	// even when that caller is gone. The work stays bounded by the
	// per-attempt timeouts inside fetch.
	models, err := c.fetch(context.WithoutCancel(ctx), provider)
	if err != nil {
		slog.Error("model list fetch failed", "provider", provider, "err", err)
	}

	c.mu.Lock()
	c.cache[provider] = catalogEntry{models: models, err: err, expiry: c.now().Add(cacheTTLFor(err))}
	delete(c.flight, provider)
	f.models, f.err = models, err
	close(f.done)
	c.mu.Unlock()
	return models, err
}

// cacheTTLFor picks the cache lifetime for a fetch outcome: success and a
// rejected key last the full window — a key cannot change without a
// restart — while any other failure is remembered only briefly.
func cacheTTLFor(err error) time.Duration {
	if err != nil && !errors.Is(err, ErrKeyRejected) {
		return negativeTTL
	}
	return catalogTTL
}

// fetch runs the list seam under an explicit timeout, retrying once after a
// short backoff when the failure looks transient. Auth rejections and other
// client errors are never retried: a second identical request would only
// repeat the answer (design D8).
func (c *modelCatalog) fetch(ctx context.Context, provider string) (models []string, err error) {
	// A panic inside the list seam — a malformed provider response, a bug
	// in an SDK — must not abandon the flight: settle it as an error so
	// waiters wake and the provider is not bricked until restart. The
	// named returns keep the panic from settling as a nil-list success.
	defer func() {
		if r := recover(); r != nil {
			models, err = nil, fmt.Errorf("runner: list models for %s: panic: %v", provider, r)
		}
	}()
	for attempt := range 2 {
		attemptCtx, cancel := context.WithTimeout(ctx, c.timeout)
		listed, listErr := c.list(attemptCtx, provider)
		cancel()
		if listErr == nil {
			return listed, nil
		}
		err = listErr
		if !transientError(listErr) || attempt == 1 {
			break
		}
		// The fetch runs detached from any request (WithoutCancel), so the
		// backoff needs no interruption path: it is bounded by its own
		// duration and the attempt timeouts.
		time.Sleep(c.backoff)
	}
	return nil, mapFetchError(provider, err)
}

// mapFetchError wraps a fetch failure for the UI: a 401 or 403 means the
// key was rejected, everything else is a plain failure.
func mapFetchError(provider string, err error) error {
	if status, ok := errorStatus(err); ok && (status == 401 || status == 403) {
		return fmt.Errorf("runner: list models for %s: %w: %w", provider, ErrKeyRejected, err)
	}
	return fmt.Errorf("runner: list models for %s: %w", provider, err)
}

// transientError reports whether a list failure looks transient — a server
// error, a rate limit, a request timeout, or no HTTP status at all (a
// network fault the SDK does not classify) — and is worth one retry.
func transientError(err error) bool {
	status, ok := errorStatus(err)
	if !ok {
		return true
	}
	return status >= 500 || status == 429 || status == 408
}
