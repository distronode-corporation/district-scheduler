package handler

import (
	"context"
	"errors"
	"sync"
	"time"
)

// tenantCache holds one lazily-built value per workspace.
//
// It replaces the Set/get singleton pairs that used to sit on shared behind a
// mutex each. The shape is the same — build once, read many, replace on save —
// with a workspace id in front of it.
//
// ⛔ The key is "" in single-tenant mode, not the literal "default". That is
// deliberate: one entry, built the first time it is asked for, replaced by
// SetX exactly as before. A single-tenant instance therefore behaves
// identically and the map never holds more than one entry.
//
// present is separate from entries because nil is a MEANINGFUL value here: a
// workspace with no Stripe credentials caches a nil *stripe.Client, and that
// must not be mistaken for "not built yet" or every request would rebuild it.
type tenantCache[T any] struct {
	mu      sync.RWMutex
	entries map[string]T
	present map[string]bool
	// drops counts the invalidations of each key, so a build that began before one is not
	// stored after it.
	drops map[string]uint64
	// retryAfter is how long a failed build answers for its key before it is tried again; see
	// settingsRetryAfter. Zero tries again on each call.
	retryAfter time.Duration
	failed     map[string]failedBuild[T]
	// building is the build that is under way for a key, which other calls for that key wait for.
	// Only with retryAfter: such a build takes nothing from the call that started it.
	building map[string]*oneBuild[T]
}

// oneBuild is a build and, once done is closed, its answer.
type oneBuild[T any] struct {
	done  chan struct{}
	v     T
	err   error
	drops uint64 // the invalidations of the key before it began
}

// failedBuild is what a build that failed returned, and until when that is the answer.
type failedBuild[T any] struct {
	v     T
	err   error
	until time.Time
}

// settingsRetryAfter keeps a database that is down from getting one more read for each request
// and each email: a failed read of a workspace's settings stands for this long, as the failure it
// is. It is shorter than any wait before an email is sent again.
const settingsRetryAfter = time.Second

// settingsReadTimeout is how long one read of a workspace's settings may take. Calls that share the
// read wait for it, so one that hangs must not hold them all. A variable for the test.
var settingsReadTimeout = 5 * time.Second

func settingsReadContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), settingsReadTimeout)
}

func newTenantCache[T any]() *tenantCache[T] {
	return &tenantCache[T]{entries: map[string]T{}, present: map[string]bool{}, drops: map[string]uint64{},
		failed: map[string]failedBuild[T]{}, building: map[string]*oneBuild[T]{}}
}

// newSettingsCache is newTenantCache with settingsRetryAfter between failed builds.
func newSettingsCache[T any]() *tenantCache[T] {
	c := newTenantCache[T]()
	c.retryAfter = settingsRetryAfter
	return c
}

// get returns the cached value for key, building it with build if absent.
//
// build runs WITHOUT the lock held, because every builder here reads
// server_settings — holding the write lock across a database round trip would
// serialise every tenant behind whichever one was slowest to build. The cost is
// that two concurrent first-requests for the same workspace may both build; the
// first store wins and the loser's value is discarded. Clients are stateless
// value wrappers, so that is waste and not a correctness problem.
func (c *tenantCache[T]) get(key string, build func() T) T {
	v, _ := c.getOrErr(key, func() (T, error) { return build(), nil })
	return v
}

// getOrErr is get for a builder that can fail. A failed build is returned and not
// stored, so the next call after retryAfter tries again; a nil value with no error is stored
// like any other. A value built while its key was invalidated may be from before the change, so it
// serves this call only.
func (c *tenantCache[T]) getOrErr(key string, build func() (T, error)) (T, error) {
	c.mu.Lock()
	if c.present[key] {
		defer c.mu.Unlock()
		return c.entries[key], nil
	}
	if f, ok := c.failed[key]; ok && time.Now().Before(f.until) {
		defer c.mu.Unlock()
		return f.v, f.err
	}
	drops := c.drops[key]
	if c.retryAfter == 0 {
		c.mu.Unlock()
		v, err := build()
		return c.keep(key, drops, v, err)
	}
	if b, ok := c.building[key]; ok && b.drops == drops {
		c.mu.Unlock()
		<-b.done
		return b.v, b.err
	}
	b := &oneBuild[T]{done: make(chan struct{}), err: errBuildEnded, drops: drops}
	c.building[key] = b
	c.mu.Unlock()

	// In a defer, so that a build that panics leaves nobody waiting.
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.building[key] == b {
			delete(c.building, key)
		}
		close(b.done)
	}()
	v, err := build()
	b.v, b.err = c.keep(key, drops, v, err)
	return b.v, b.err
}

// errBuildEnded is what the calls that waited get when the build ended without an answer.
var errBuildEnded = errors.New("the build ended without an answer")

// keep stores what a build answered, begun after drops invalidations of key, and returns what the
// call gets.
func (c *tenantCache[T]) keep(key string, drops uint64, built T, err error) (T, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.present[key] {
		return c.entries[key], nil // another goroutine got there first; keep one
	}
	if c.drops[key] != drops {
		return built, err
	}
	if err != nil {
		if c.retryAfter > 0 {
			c.failed[key] = failedBuild[T]{built, err, time.Now().Add(c.retryAfter)}
		}
		return built, err
	}
	delete(c.failed, key)
	c.entries[key] = built
	c.present[key] = true
	return built, nil
}

// set replaces the value for key. The settings-save handlers call it after a
// successful write, which is both the invalidation and the rebuild.
func (c *tenantCache[T]) set(key string, v T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.failed, key)
	c.entries[key] = v
	c.present[key] = true
}

// invalidate drops the value for key, so the next get rebuilds it from the
// database. For a save path that does not already hold the built client.
func (c *tenantCache[T]) invalidate(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
	delete(c.present, key)
	delete(c.failed, key)
	c.drops[key]++
}

// size reports how many workspaces have a cached value. For tests.
func (c *tenantCache[T]) size() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.present)
}

// cacheKey is the key every per-workspace cache is read and written under.
//
// ⛔ "" in single-tenant mode rather than the workspace id, so that the map holds
// exactly one entry and a single-tenant instance cannot be made to build a second
// one by anything that calls ForWorkspace.
func (h *Handler) cacheKey() string {
	if !h.multiTenant {
		return ""
	}
	return h.Workspace().ID
}
