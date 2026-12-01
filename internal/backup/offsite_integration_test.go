//go:build integration

package backup

import (
	"context"
	"crypto/sha1" //nolint:gosec // B2's checksum
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/JustDr00py/mmp/internal/db"
)

// fakeB2 is enough of the B2 API for the offsite code.
type fakeB2 struct {
	mu        sync.Mutex
	files     map[string]fakeFile // by name
	clock     int64
	failNext  int // upload calls to answer 503
	uploads   int
	caps      []string
	bucket    string
	keyBucket string // non-empty: the key is limited to this bucket
}

type fakeFile struct {
	id   string
	data []byte
	ts   int64
}

func newFakeB2(t *testing.T) (*fakeB2, *httptest.Server) {
	f := &fakeB2{files: map[string]fakeFile{}, bucket: "mmp-bucket",
		caps: []string{"listBuckets", "listFiles", "readFiles", "writeFiles", "deleteFiles"}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeB2) fail(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"status": status, "code": code, "message": code})
}

func (f *fakeB2) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeB2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	base := "http://" + r.Host
	if r.URL.Path == "/b2api/v2/b2_authorize_account" {
		if id, key, _ := r.BasicAuth(); id != "kid" || key != "secret" {
			f.fail(w, 401, "bad_auth_token")
			return
		}
		allowed := map[string]any{"capabilities": f.caps, "bucketId": nil, "bucketName": nil}
		if f.keyBucket != "" {
			allowed["bucketId"], allowed["bucketName"] = "b-"+f.keyBucket, f.keyBucket
		}
		json.NewEncoder(w).Encode(map[string]any{"accountId": "acc", "authorizationToken": "tok", "apiUrl": base,
			"downloadUrl": base, "allowed": allowed})
		return
	}
	if r.Header.Get("Authorization") == "" {
		f.fail(w, 401, "unauthorized")
		return
	}
	var in map[string]any
	if r.Method == http.MethodPost && r.URL.Path != "/upload" {
		json.NewDecoder(r.Body).Decode(&in)
	}
	switch {
	case r.URL.Path == "/b2api/v2/b2_list_buckets":
		bs := []map[string]string{}
		if in["bucketName"] == f.bucket {
			bs = append(bs, map[string]string{"bucketId": "b-" + f.bucket, "bucketName": f.bucket})
		}
		json.NewEncoder(w).Encode(map[string]any{"buckets": bs})
	case r.URL.Path == "/b2api/v2/b2_get_upload_url":
		json.NewEncoder(w).Encode(map[string]string{"uploadUrl": base + "/upload", "authorizationToken": "up"})
	case r.URL.Path == "/upload":
		f.uploads++
		data, _ := io.ReadAll(r.Body)
		if f.failNext > 0 {
			f.failNext--
			f.fail(w, 503, "service_unavailable")
			return
		}
		sum := sha1.Sum(data) //nolint:gosec
		if r.Header.Get("X-Bz-Content-Sha1") != hex.EncodeToString(sum[:]) || r.ContentLength != int64(len(data)) {
			f.fail(w, 400, "bad_request")
			return
		}
		f.clock++
		name := r.Header.Get("X-Bz-File-Name")
		f.files[name] = fakeFile{id: "id-" + name, data: data, ts: f.clock}
		json.NewEncoder(w).Encode(map[string]string{"fileId": "id-" + name, "fileName": name})
	case r.URL.Path == "/b2api/v2/b2_list_file_names":
		prefix, _ := in["prefix"].(string)
		var names []string
		for n := range f.files {
			if strings.HasPrefix(n, prefix) {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		out := []map[string]any{}
		for _, n := range names {
			out = append(out, map[string]any{"fileId": f.files[n].id, "fileName": n, "contentLength": len(f.files[n].data),
				"uploadTimestamp": f.files[n].ts, "action": "upload"})
		}
		json.NewEncoder(w).Encode(map[string]any{"files": out, "nextFileName": nil})
	case r.URL.Path == "/b2api/v2/b2_delete_file_version":
		delete(f.files, in["fileName"].(string))
		json.NewEncoder(w).Encode(map[string]string{})
	case strings.HasPrefix(r.URL.Path, "/file/"+f.bucket+"/"):
		file, ok := f.files[strings.TrimPrefix(r.URL.Path, "/file/"+f.bucket+"/")]
		if !ok {
			f.fail(w, 404, "not_found")
			return
		}
		w.Write(file.data)
	default:
		f.fail(w, 404, "not_found")
	}
}

func (f *fakeB2) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for n := range f.files {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func TestOffsite(t *testing.T) {
	pool, _, dsn := freshDB(t, 0)
	ctx := context.Background()
	fake, srv := newFakeB2(t)
	store := &Store{Dir: t.TempDir(), Pool: pool, Version: "v-test"}
	o := &Offsite{Store: store, Log: slog.New(slog.DiscardHandler), API: srv.URL, HTTP: srv.Client()}
	good := OffsiteSettings{Enabled: true, KeyID: "kid", AppKey: "secret", Bucket: "mmp-bucket", Prefix: "srv1", Keep: 2}

	// Checking settings.
	bad := good
	bad.AppKey = "wrong"
	if err := o.Check(ctx, bad); !errors.Is(err, ErrB2Auth) {
		t.Errorf("wrong key = %v", err)
	}
	bad = good
	bad.Bucket = "other-bucket"
	if err := o.Check(ctx, bad); err == nil || !strings.Contains(err.Error(), "no bucket") {
		t.Errorf("unknown bucket = %v", err)
	}
	if err := o.Check(ctx, good); err != nil {
		t.Errorf("good settings = %v", err)
	}
	fake.set(func() { fake.keyBucket = "another-bucket" })
	if err := o.Check(ctx, good); err == nil || !strings.Contains(err.Error(), "only works with") {
		t.Errorf("key for another bucket = %v", err)
	}
	fake.set(func() { fake.keyBucket, fake.caps = "mmp-bucket", []string{"listFiles", "readFiles", "writeFiles"} })
	if err := o.Check(ctx, good); err == nil || !strings.Contains(err.Error(), "deleteFiles") {
		t.Errorf("key that cannot delete = %v", err)
	}
	fake.set(func() { fake.caps = append(fake.caps, "deleteFiles") })

	// Off: nothing is sent.
	info, err := store.Create(ctx, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Upload(ctx, info.Name); !errors.Is(err, ErrOffsiteOff) {
		t.Errorf("upload while off = %v", err)
	}
	o.AfterCreate(ctx, info)
	if len(fake.names()) != 0 {
		t.Fatalf("sent while off: %v", fake.names())
	}

	// On: manual and automatic backups go; old automatic ones are pruned
	// to Keep, the manual one stays. A busy upload URL is retried.
	if err := SaveOffsite(ctx, pool, good); err != nil {
		t.Fatal(err)
	}
	fake.set(func() { fake.failNext = 1 })
	o.AfterCreate(ctx, info)
	if st := o.Status(); st.Error != "" || st.Name != info.Name || fake.uploads != 2 {
		t.Fatalf("status = %+v, uploads = %d", st, fake.uploads)
	}
	var autos []string
	for range 3 {
		a, err := store.Create(ctx, KindAuto)
		if err != nil {
			t.Fatal(err)
		}
		autos = append(autos, a.Name)
		o.AfterCreate(ctx, a)
	}
	want := []string{"srv1/" + autos[1], "srv1/" + autos[2], "srv1/" + info.Name}
	sort.Strings(want)
	if got := fake.names(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("bucket = %v, want %v", got, want)
	}

	// Safety backups only go by hand.
	pre, _ := store.Create(ctx, KindPreRestore)
	o.AfterCreate(ctx, pre)
	if len(fake.names()) != 3 {
		t.Errorf("safety backup sent automatically: %v", fake.names())
	}

	// The bucket list ignores other files, and knows what is local.
	fake.set(func() {
		fake.files["srv1/notes.txt"] = fakeFile{id: "n", data: []byte("x")}
		fake.files["srv1/old/"+autos[0]] = fakeFile{id: "o", data: []byte("x")}
	})
	if err := os.Remove(filepath.Join(store.Dir, autos[1])); err != nil {
		t.Fatal(err)
	}
	remote, err := o.Remote(ctx)
	if err != nil || len(remote) != 3 {
		t.Fatalf("remote = %+v %v", remote, err)
	}
	for _, r := range remote {
		if r.Local != (r.Name != autos[1]) {
			t.Errorf("%s local = %v", r.Name, r.Local)
		}
	}

	// Copy back: same name, a valid backup; refused when already here.
	got, err := o.Fetch(ctx, autos[1])
	if err != nil || got.Name != autos[1] {
		t.Fatalf("fetch = %+v %v", got, err)
	}
	if p, err := store.Path(autos[1]); err != nil {
		t.Errorf("fetched file missing: %v", err)
	} else if fh, _ := os.Open(p); fh != nil {
		if m, err := ReadManifest(fh); err != nil || m.Version != "v-test" {
			t.Errorf("fetched manifest = %+v %v", m, err)
		}
		fh.Close()
	}
	if _, err := o.Fetch(ctx, autos[1]); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("second fetch = %v", err)
	}
	if _, err := o.Fetch(ctx, "../etc/passwd"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bad name = %v", err)
	}
	if _, err := o.Fetch(ctx, "mmp-auto-20000101-000000.tar.gz"); err == nil || !strings.Contains(err.Error(), "not_found") {
		t.Errorf("missing remote = %v", err)
	}
	if _, err := store.Path("mmp-auto-20000101-000000.tar.gz"); err == nil {
		t.Error("a failed fetch left a file")
	}

	// A restore keeps this machine's Backblaze settings, whatever the backup holds.
	latest, _ := db.LatestMigration()
	svc := &Service{Store: store, Scheduler: &Scheduler{Store: store, Log: o.Log}, Offsite: o,
		Migrator: db.Migrator{DSN: dsn}, Latest: latest}
	withB2, err := store.Create(ctx, KindManual) // holds the settings above
	if err != nil {
		t.Fatal(err)
	}
	other := good
	other.Bucket, other.Prefix = "second-bucket", "srv2"
	if err := SaveOffsite(ctx, pool, other); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Restore(ctx, withB2.Name); err != nil {
		t.Fatal(err)
	}
	if s, _ := LoadOffsite(ctx, pool); s.Bucket != "second-bucket" || s.Prefix != "srv2" {
		t.Errorf("settings after restore = %+v", s)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM settings WHERE key = $1", offsiteKey); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Restore(ctx, withB2.Name); err != nil {
		t.Fatal(err)
	}
	if s, _ := LoadOffsite(ctx, pool); s.Enabled {
		t.Errorf("a machine without Backblaze got the backup's settings: %+v", s)
	}
}
