package output

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JustDr00py/mmp/internal/db"
)

// cachedVOD counts the list queries, can hold them until released, and
// lets a test change what a user's bouquets grant (the cache key).
type cachedVOD struct {
	*fakeVOD
	items, series atomic.Int32
	hold          chan struct{} // non-nil: list queries wait for it to close

	mu     sync.Mutex
	grants map[int64][]int64
}

func (c *cachedVOD) wait(ctx context.Context) error {
	if c.hold == nil {
		return nil
	}
	select {
	case <-c.hold:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *cachedVOD) ListUserVODItems(ctx context.Context, a db.ListUserVODItemsParams) ([]db.ListUserVODItemsRow, error) {
	c.items.Add(1)
	if err := c.wait(ctx); err != nil {
		return nil, err
	}
	return c.fakeVOD.ListUserVODItems(ctx, a)
}

func (c *cachedVOD) ListUserSeries(ctx context.Context, a db.ListUserSeriesParams) ([]db.ListUserSeriesRow, error) {
	c.series.Add(1)
	if err := c.wait(ctx); err != nil {
		return nil, err
	}
	return c.fakeVOD.ListUserSeries(ctx, a)
}

func (c *cachedVOD) ListUserVODGrants(ctx context.Context, userID int64) ([]int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if g, ok := c.grants[userID]; ok {
		return g, nil
	}
	return c.fakeVOD.ListUserVODGrants(ctx, userID)
}

func (c *cachedVOD) setGrants(userID int64, g []int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.grants == nil {
		c.grants = map[int64][]int64{}
	}
	c.grants[userID] = g
}

func newCachedVODHandlers(t *testing.T) (http.Handler, *cachedVOD, *VODLists) {
	t.Helper()
	hs, _ := newTestHandlers(t)
	f := &cachedVOD{fakeVOD: &fakeVOD{}}
	hs.VOD = f
	hs.VODLists = &VODLists{RebuildDelay: 10 * time.Millisecond}
	return chiRouter(hs), f, hs.VODLists
}

func getGzip(t *testing.T, h http.Handler, path string) (int, http.Header, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.Bytes()
	if rec.Header().Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("%s: bad gzip: %v", path, err)
		}
		body, _ = io.ReadAll(zr)
	}
	return rec.Code, rec.Header(), string(body)
}

// waitFor polls cond for up to 5 s.
func waitFor(cond func() bool) {
	for deadline := time.Now().Add(5 * time.Second); !cond() && time.Now().Before(deadline); {
		time.Sleep(2 * time.Millisecond)
	}
}

const aliceAPI = "/player_api.php?username=alice&password=alice-pw1"

// Cached lists answer exactly what the uncached ones do, with and without
// gzip.
func TestVODListsCachedMatchGolden(t *testing.T) {
	h, _, _ := newCachedVODHandlers(t)
	const root = "/player_api.php?username=root&password=root-pw1"
	for _, tc := range []struct{ name, path string }{
		{"vod_streams_customer", aliceAPI + "&action=get_vod_streams"},
		{"vod_streams_category", root + "&action=get_vod_streams&category_id=2"},
		{"vod_streams_bad_category", root + "&action=get_vod_streams&category_id=abc"},
		{"series_list", aliceAPI + "&action=get_series"},
	} {
		for range 2 { // built, then from the cache
			code, _, body := get(t, h, tc.path)
			if code != 200 {
				t.Fatalf("%s = %d %s", tc.path, code, body)
			}
			golden(t, tc.name, body)
			code, hdr, body := getGzip(t, h, tc.path)
			if code != 200 || hdr.Get("Content-Encoding") != "gzip" {
				t.Fatalf("%s gzip = %d %v", tc.path, code, hdr)
			}
			golden(t, tc.name, body)
		}
	}
}

func TestVODListsServedFromCache(t *testing.T) {
	h, f, _ := newCachedVODHandlers(t)
	for range 3 {
		get(t, h, aliceAPI+"&action=get_vod_streams")
		get(t, h, aliceAPI+"&action=get_series")
	}
	if f.items.Load() != 1 || f.series.Load() != 1 {
		t.Fatalf("queries = %d movies, %d series; want 1 each", f.items.Load(), f.series.Load())
	}
	// Another category is another list.
	get(t, h, aliceAPI+"&action=get_vod_streams&category_id=1")
	if f.items.Load() != 2 {
		t.Fatalf("movie queries = %d, want 2", f.items.Load())
	}
}

// A user whose bouquets change gets a list for the new grants at once,
// without anything clearing the cache.
func TestVODListsFollowBouquetChanges(t *testing.T) {
	h, f, _ := newCachedVODHandlers(t)
	get(t, h, aliceAPI+"&action=get_vod_streams")
	f.setGrants(1, []int64{5})
	get(t, h, aliceAPI+"&action=get_vod_streams")
	if f.items.Load() != 2 {
		t.Fatalf("new grants must build a new list: queries = %d", f.items.Load())
	}
	f.setGrants(1, []int64{5, 1}) // the first set again, in another order
	get(t, h, aliceAPI+"&action=get_vod_streams")
	if f.items.Load() != 2 {
		t.Fatalf("the first grants again reuse their list: queries = %d", f.items.Load())
	}
}

// Users with other grants (here a customer and an admin) never share a
// list.
func TestVODListsKeyedByGrants(t *testing.T) {
	h, f, _ := newCachedVODHandlers(t)
	_, _, alice := get(t, h, aliceAPI+"&action=get_vod_streams")
	_, _, admin := get(t, h, "/player_api.php?username=root&password=root-pw1&action=get_vod_streams")
	if !strings.Contains(admin, "Cars") || strings.Contains(alice, "Cars") {
		t.Fatalf("alice and admin must get their own lists:\nalice %s\nadmin %s", alice, admin)
	}
	if f.items.Load() != 2 {
		t.Fatalf("queries = %d, want 2", f.items.Load())
	}
}

func TestVODListsInvalidateRebuilds(t *testing.T) {
	h, f, c := newCachedVODHandlers(t)
	get(t, h, aliceAPI+"&action=get_vod_streams")
	get(t, h, aliceAPI+"&action=get_vod_streams&category_id=1")
	c.Invalidate()
	// The full list in use is built again in the background; the
	// per-category one waits for a request.
	waitFor(func() bool { return f.items.Load() >= 3 })
	time.Sleep(30 * time.Millisecond)
	if n := f.items.Load(); n != 3 {
		t.Fatalf("queries after invalidate = %d, want 3", n)
	}
	waitFor(func() bool { c.mu.Lock(); defer c.mu.Unlock(); return len(c.entries) == 1 })
	get(t, h, aliceAPI+"&action=get_vod_streams")
	if n := f.items.Load(); n != 3 {
		t.Fatalf("rebuilt list not served from the cache: queries = %d", n)
	}
}

// A player that hangs up during a slow build does not cancel it: its retry
// gets the finished list, and players asking meanwhile share one build.
func TestVODListsBuildOutlivesClient(t *testing.T) {
	h, f, _ := newCachedVODHandlers(t)
	f.hold = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, aliceAPI+"&action=get_vod_streams", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	waitFor(func() bool { return f.items.Load() > 0 })
	cancel()
	<-done
	second := make(chan string)
	go func() {
		_, _, body := get(t, h, aliceAPI+"&action=get_vod_streams")
		second <- body
	}()
	time.Sleep(20 * time.Millisecond)
	close(f.hold)
	if body := <-second; !strings.Contains(body, "Die Hard") {
		t.Fatalf("retry = %s", body)
	}
	if n := f.items.Load(); n != 1 {
		t.Fatalf("queries = %d, want 1 (the build was not shared or was cancelled)", n)
	}
}

// A list built while the catalog changed is given to those waiting but not
// kept.
func TestVODListsBuildDuringChangeNotKept(t *testing.T) {
	h, f, c := newCachedVODHandlers(t)
	c.RebuildDelay = time.Hour // no background rebuild in this test
	f.hold = make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, _, body := get(t, h, aliceAPI+"&action=get_vod_streams"); !strings.Contains(body, "Die Hard") {
			t.Errorf("waiting player got %s", body)
		}
	}()
	waitFor(func() bool { return f.items.Load() > 0 })
	c.Invalidate()
	close(f.hold)
	<-done
	get(t, h, aliceAPI+"&action=get_vod_streams")
	if n := f.items.Load(); n != 2 {
		t.Fatalf("queries = %d, want 2", n)
	}
}

func TestVODListsStaleServedWhileRebuilt(t *testing.T) {
	h, f, c := newCachedVODHandlers(t)
	var mu sync.Mutex
	now := time.Unix(1_800_000_000, 0)
	c.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	get(t, h, aliceAPI+"&action=get_vod_streams")
	mu.Lock()
	now = now.Add(vodListMaxAge + time.Minute)
	mu.Unlock()
	if _, _, body := get(t, h, aliceAPI+"&action=get_vod_streams"); !strings.Contains(body, "Die Hard") {
		t.Fatalf("stale list not served: %s", body)
	}
	waitFor(func() bool { return f.items.Load() >= 2 })
	if n := f.items.Load(); n != 2 {
		t.Fatalf("queries = %d, want 2 (a background rebuild)", n)
	}
}

func TestVODListsEvictLeastUsed(t *testing.T) {
	c := &VODLists{MaxBytes: 1}
	build := func(s string) func(context.Context) ([]byte, error) {
		return func(context.Context) ([]byte, error) { return []byte(s), nil }
	}
	for _, k := range []string{"a", "b"} {
		if _, err := c.get(context.Background(), k, vodListSpec{}, build(k)); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	_, a := c.entries["a"]
	_, b := c.entries["b"]
	c.mu.Unlock()
	if a || !b {
		t.Fatalf("entries a=%v b=%v; want only the newest", a, b)
	}
}

func TestPlayerAPIGzipsJSON(t *testing.T) {
	h, _ := newVODHandlers(t) // no list cache: gzipped on the fly
	code, hdr, body := getGzip(t, h, aliceAPI+"&action=get_vod_categories")
	if code != 200 || hdr.Get("Content-Encoding") != "gzip" || !strings.Contains(hdr.Get("Vary"), "Accept-Encoding") {
		t.Fatalf("= %d %v", code, hdr)
	}
	golden(t, "vod_categories_customer", body)
	code, hdr, body = get(t, h, aliceAPI+"&action=get_vod_categories")
	if code != 200 || hdr.Get("Content-Encoding") != "" {
		t.Fatalf("plain = %d %v", code, hdr)
	}
	golden(t, "vod_categories_customer", body)
	// The cached lists come gzipped already and are not zipped twice.
	h2, _, _ := newCachedVODHandlers(t)
	if _, hdr, body := getGzip(t, h2, aliceAPI+"&action=get_vod_streams"); hdr.Get("Content-Encoding") != "gzip" {
		t.Fatalf("cached list headers = %v", hdr)
	} else {
		golden(t, "vod_streams_customer", body)
	}
}
