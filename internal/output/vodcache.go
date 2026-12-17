package output

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The full movie and series lists are large (hundreds of thousands of
// titles, tens of MB of JSON) and their query is slow whenever its data is
// not in Postgres's memory. VODLists keeps each finished list gzipped, so
// players get it in a second or two instead of waiting on the database.
//
// A list is kept per set of categories the user's bouquets grant (plus the
// clean-titles setting), never per user: users who may see the same
// categories share one list, and a user whose bouquets change gets another
// list at once. Changes to the catalog itself (VOD refreshes, TMDB passes,
// admin changes) clear the cache through InvalidateVOD; the full lists that
// were in use are then built again in the background.

const (
	// vodListMaxAge is how old a list gets before it is built again in the
	// background (it is still served meanwhile). Changes MMP knows about
	// clear the cache at once; this only bounds what it might miss.
	vodListMaxAge = 30 * time.Minute
	// vodListMaxBytes bounds the gzipped lists kept; the least recently
	// used go first.
	vodListMaxBytes = 256 << 20
	// vodListRebuildDelay is how long after the last change the lists in
	// use are built again, so a run of changes costs one rebuild.
	vodListRebuildDelay = 20 * time.Second
	// vodListRebuildIdle: a list not asked for in this long is not built
	// again after a change (it is built the next time it is asked for).
	vodListRebuildIdle = 24 * time.Hour
	// vodListBuildTimeout bounds one build, which goes on when the player
	// that asked for it hangs up (its retry then gets the finished list).
	vodListBuildTimeout = 10 * time.Minute
)

// vodListSpec is what a list is built from.
type vodListSpec struct {
	Kind     string // "movie" or "series"
	Category *int64 // nil: every category
	UserID   int64  // a user it is built for (any user with the same key)
	Admin    bool
}

type vodListEntry struct {
	gz    []byte // gzipped JSON
	built time.Time
	spec  vodListSpec
	used  atomic.Int64 // unix nanos of the last request
}

type vodListFlight struct {
	done  chan struct{}
	entry *vodListEntry
	err   error
}

// VODLists caches finished movie and series lists; the zero value is
// ready to use.
type VODLists struct {
	// Now is the clock (nil = time.Now); tests set it.
	Now func() time.Time
	// MaxAge, MaxBytes and RebuildDelay override the defaults (tests).
	MaxAge       time.Duration
	MaxBytes     int64
	RebuildDelay time.Duration

	mu      sync.Mutex
	gen     uint64 // bumped by each invalidate
	entries map[string]*vodListEntry
	flights map[string]*vodListFlight
	bytes   int64
	timer   *time.Timer
	pending []vodListSpec // full lists to build again after a change
	rebuild func([]vodListSpec)
}

func (c *VODLists) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func orDefault[T int64 | time.Duration](v, def T) T {
	if v > 0 {
		return v
	}
	return def
}

// get returns the list under key, building it with build if there is none
// (one build at a time per key; others wait for it). A build outlives ctx:
// a waiter whose ctx ends gets ctx's error, and the build finishes for the
// next request. A list past its age is served while a new one is built.
func (c *VODLists) get(ctx context.Context, key string, spec vodListSpec, build func(context.Context) ([]byte, error)) (*vodListEntry, error) {
	c.mu.Lock()
	if e := c.entries[key]; e != nil {
		e.used.Store(c.now().UnixNano())
		if c.now().Sub(e.built) > orDefault(c.MaxAge, vodListMaxAge) && c.flights[key] == nil {
			c.startLocked(ctx, key, spec, build)
		}
		c.mu.Unlock()
		return e, nil
	}
	f := c.flights[key]
	if f == nil {
		f = c.startLocked(ctx, key, spec, build)
	}
	c.mu.Unlock()
	select {
	case <-f.done:
		return f.entry, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// startLocked starts building key's list in the background; c.mu is held.
func (c *VODLists) startLocked(ctx context.Context, key string, spec vodListSpec, build func(context.Context) ([]byte, error)) *vodListFlight {
	if c.flights == nil {
		c.flights = map[string]*vodListFlight{}
	}
	f := &vodListFlight{done: make(chan struct{})}
	c.flights[key] = f
	gen := c.gen
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), vodListBuildTimeout)
	go func() {
		defer cancel()
		defer close(f.done)
		raw, err := build(bctx)
		var gz []byte
		if err == nil {
			gz, err = gzipBytes(raw)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.flights[key] == f {
			delete(c.flights, key)
		}
		if err != nil {
			f.err = err
			return
		}
		e := &vodListEntry{gz: gz, built: c.now(), spec: spec}
		e.used.Store(c.now().UnixNano())
		f.entry = e
		if gen != c.gen {
			// The catalog changed while this was built: those waiting
			// get it, but it is not kept.
			return
		}
		c.putLocked(key, e)
	}()
	return f
}

func (c *VODLists) putLocked(key string, e *vodListEntry) {
	if c.entries == nil {
		c.entries = map[string]*vodListEntry{}
	}
	if old := c.entries[key]; old != nil {
		c.bytes -= int64(len(old.gz))
	}
	c.entries[key] = e
	c.bytes += int64(len(e.gz))
	for c.bytes > orDefault(c.MaxBytes, vodListMaxBytes) && len(c.entries) > 1 {
		var oldest string
		var at int64
		for k, v := range c.entries {
			if k == key {
				continue
			}
			if u := v.used.Load(); oldest == "" || u < at {
				oldest, at = k, u
			}
		}
		c.bytes -= int64(len(c.entries[oldest].gz))
		delete(c.entries, oldest)
	}
}

// Invalidate drops every list after a change to the catalog (builds under
// way are not kept). The full lists that were in use are built again once
// changes have stopped for RebuildDelay. Safe to call at any time, before
// the handlers are mounted included.
func (c *VODLists) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	rebuild := c.rebuild
	c.gen++
	// Builds under way finish for those waiting on them; the next request
	// starts a fresh one.
	c.flights = nil
	entries := c.entries
	c.entries, c.bytes = nil, 0
	if rebuild == nil {
		return
	}
	idle := c.now().Add(-vodListRebuildIdle).UnixNano()
	for _, e := range entries {
		if e.spec.Category == nil && e.used.Load() >= idle {
			c.pending = append(c.pending, e.spec)
		}
	}
	if c.timer != nil {
		c.timer.Stop()
	}
	c.timer = time.AfterFunc(orDefault(c.RebuildDelay, vodListRebuildDelay), func() {
		c.mu.Lock()
		specs := c.pending
		c.pending, c.timer = nil, nil
		c.mu.Unlock()
		if len(specs) > 0 {
			rebuild(specs)
		}
	})
}

func gzipBytes(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(len(raw)/6 + 64)
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// encodeXtream is writeXtream's encoding, as bytes.
func encodeXtream(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeGzipped writes a gzipped JSON body as is, or unzipped for a client
// that does not accept gzip.
func writeGzipped(w http.ResponseWriter, r *http.Request, gz []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Add("Vary", "Accept-Encoding")
	if acceptsGzip(r.Header.Get("Accept-Encoding")) {
		h.Set("Content-Encoding", "gzip")
		h.Set("Content-Length", strconv.Itoa(len(gz)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(gz)
		}
		return
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = io.Copy(w, zr)
}

// vodListKey is the cache key for spec: the kind, the category asked for,
// the clean-titles setting, and the categories the user may see.
func (h *Handlers) vodListKey(ctx context.Context, spec vodListSpec) (string, error) {
	var b strings.Builder
	b.WriteString(spec.Kind)
	b.WriteString("|c=")
	if spec.Category != nil {
		b.WriteString(strconv.FormatInt(*spec.Category, 10))
	}
	b.WriteString("|clean=")
	b.WriteString(strconv.FormatBool(h.vodSettings(ctx).CleanTitles))
	if spec.Admin {
		b.WriteString("|admin")
		return b.String(), nil
	}
	grants, err := h.VOD.ListUserVODGrants(ctx, spec.UserID)
	if err != nil {
		return "", err
	}
	slices.Sort(grants)
	sum := sha256.New()
	for _, id := range grants {
		sum.Write(strconv.AppendInt(nil, id, 10))
		sum.Write([]byte{','})
	}
	b.WriteString("|g=")
	b.WriteString(hex.EncodeToString(sum.Sum(nil)[:16]))
	return b.String(), nil
}

// serveVODList answers a movie or series list from the cache, building it
// if needed.
func (h *Handlers) serveVODList(w http.ResponseWriter, r *http.Request, spec vodListSpec) error {
	ctx := r.Context()
	key, err := h.vodListKey(ctx, spec)
	if err != nil {
		return err
	}
	e, err := h.VODLists.get(ctx, key, spec, func(ctx context.Context) ([]byte, error) {
		return h.buildVODList(ctx, spec)
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil // the player hung up; the build goes on for its retry
		}
		return err
	}
	writeGzipped(w, r, e.gz)
	return nil
}

// buildVODList is spec's list as JSON.
func (h *Handlers) buildVODList(ctx context.Context, spec vodListSpec) ([]byte, error) {
	start := time.Now()
	var v any
	var err error
	if spec.Kind == "series" {
		v, err = h.seriesRows(ctx, spec)
	} else {
		v, err = h.vodRows(ctx, spec)
	}
	if err != nil {
		return nil, err
	}
	raw, err := encodeXtream(v)
	if err == nil && spec.Category == nil {
		h.logger().Info("output: built vod list", "kind", spec.Kind, "bytes", len(raw),
			"took", time.Since(start).Round(time.Millisecond))
	}
	return raw, err
}

func (c *VODLists) setRebuild(fn func([]vodListSpec)) {
	c.mu.Lock()
	c.rebuild = fn
	c.mu.Unlock()
}

func (h *Handlers) rebuildVODLists(specs []vodListSpec) {
	ctx, cancel := context.WithTimeout(context.Background(), vodListBuildTimeout)
	defer cancel()
	seen := map[string]bool{}
	for _, spec := range specs {
		key, err := h.vodListKey(ctx, spec)
		if err != nil {
			h.logger().Warn("output: rebuilding vod lists", "err", err)
			return
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, err := h.VODLists.get(ctx, key, spec, func(ctx context.Context) ([]byte, error) {
			return h.buildVODList(ctx, spec)
		}); err != nil {
			h.logger().Warn("output: rebuilding vod list", "kind", spec.Kind, "err", err)
		}
	}
}

func (h *Handlers) logger() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}
