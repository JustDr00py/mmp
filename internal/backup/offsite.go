package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// OffsiteSettings is the Backblaze B2 copy of backups, edited in the admin UI.
// They belong to this machine: a restore keeps them, so a restored copy
// of another server never writes to (or prunes) that server's bucket.
type OffsiteSettings struct {
	Enabled bool   `json:"enabled"`
	KeyID   string `json:"key_id"`
	AppKey  string `json:"app_key"` // never shown again once saved
	Bucket  string `json:"bucket"`
	Prefix  string `json:"prefix"` // folder in the bucket, "" for the top
	Keep    int    `json:"keep"`   // automatic backups kept in the bucket; 0 keeps all
}

// DefaultOffsite: off, into the folder "mmp", keeping 30 automatic backups.
func DefaultOffsite() OffsiteSettings { return OffsiteSettings{Prefix: "mmp", Keep: 30} }

var (
	bucketRe = regexp.MustCompile(`^[A-Za-z0-9-]{6,63}$`)
	prefixRe = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)
)

// Validate checks settings from the form (Prefix already trimmed of slashes).
func (s OffsiteSettings) Validate() error {
	if s.Enabled && (s.KeyID == "" || s.AppKey == "" || s.Bucket == "") {
		return errors.New("enter the key ID, application key and bucket")
	}
	if s.Bucket != "" && !bucketRe.MatchString(s.Bucket) {
		return errors.New("a bucket name is 6 to 63 letters, digits and dashes")
	}
	if s.Prefix != "" && (len(s.Prefix) > 200 || !prefixRe.MatchString(s.Prefix)) {
		return errors.New("the folder may hold letters, digits, dots, dashes, underscores and slashes")
	}
	if s.Keep < 0 || s.Keep > 1000 {
		return errors.New("keep between 0 (all) and 1000 automatic backups in the bucket")
	}
	return nil
}

// dir is the name prefix of backups in the bucket.
func (s OffsiteSettings) dir() string {
	if s.Prefix == "" {
		return ""
	}
	return s.Prefix + "/"
}

// SameTarget reports whether two settings reach the same bucket with the
// same key (otherwise a change is checked with Backblaze before saving).
func (s OffsiteSettings) SameTarget(o OffsiteSettings) bool {
	return s.KeyID == o.KeyID && s.AppKey == o.AppKey && s.Bucket == o.Bucket
}

const offsiteKey = "backup.b2"

// LoadOffsite reads the settings (the default if never saved).
func LoadOffsite(ctx context.Context, pool *pgxpool.Pool) (OffsiteSettings, error) {
	s := DefaultOffsite()
	var raw []byte
	err := pool.QueryRow(ctx, "SELECT value FROM settings WHERE key = $1", offsiteKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("backblaze settings: %w", err)
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return DefaultOffsite(), fmt.Errorf("backblaze settings: %w", err)
	}
	return s, nil
}

// SaveOffsite stores the settings.
func SaveOffsite(ctx context.Context, pool *pgxpool.Pool, s OffsiteSettings) error {
	raw, _ := json.Marshal(s)
	_, err := pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`, offsiteKey, raw)
	if err != nil {
		return fmt.Errorf("backblaze settings: %w", err)
	}
	return nil
}

// ErrOffsiteOff is returned when copying to Backblaze is not turned on.
var ErrOffsiteOff = errors.New("copying backups to Backblaze is off")

// OffsiteStatus is the latest upload, and the one running now.
type OffsiteStatus struct {
	At      time.Time
	Name    string
	Error   string
	Sending string // the backup being uploaded now
}

// RemoteInfo is one backup in the bucket.
type RemoteInfo struct {
	Name    string
	Kind    string
	Size    int64
	Created time.Time
	Local   bool // also on this server
}

// Offsite copies backups to a Backblaze B2 bucket.
type Offsite struct {
	Store *Store
	Log   *slog.Logger
	API   string       // tests; empty is Backblaze
	HTTP  *http.Client // tests; nil is a default client

	run    sync.Mutex // one upload at a time
	mu     sync.Mutex
	status OffsiteStatus
}

// Status is the latest upload.
func (o *Offsite) Status() OffsiteStatus {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.status
}

func (o *Offsite) setStatus(f func(*OffsiteStatus)) {
	o.mu.Lock()
	f(&o.status)
	o.mu.Unlock()
}

// defaultB2Client has no overall timeout: uploads take as long as they
// take, bounded by the caller's context.
var defaultB2Client = &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment,
	TLSHandshakeTimeout: 20 * time.Second, ResponseHeaderTimeout: 2 * time.Minute}}

func (o *Offsite) client() *http.Client {
	if o.HTTP != nil {
		return o.HTTP
	}
	return defaultB2Client
}

// open authorizes with B2 and finds the bucket.
func (o *Offsite) open(ctx context.Context, s OffsiteSettings) (*b2Session, string, error) {
	sess, err := b2Authorize(ctx, o.client(), o.API, s.KeyID, s.AppKey)
	if err != nil {
		return nil, "", err
	}
	id, err := sess.bucketID(ctx, s.Bucket)
	if err != nil {
		return nil, "", err
	}
	return sess, id, nil
}

// Check tries the settings: the key works, reaches the bucket and may do
// what MMP needs.
func (o *Offsite) Check(ctx context.Context, s OffsiteSettings) error {
	sess, _, err := o.open(ctx, s)
	if err != nil {
		return err
	}
	need := []string{"writeFiles", "listFiles", "readFiles"}
	if s.Keep > 0 {
		need = append(need, "deleteFiles")
	}
	var missing []string
	for _, c := range need {
		if !sess.can(c) {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("this key lacks %s; make a key with read and write access to the bucket", strings.Join(missing, ", "))
	}
	return nil
}

// AfterCreate uploads a backup just made by the schedule or "Back up now",
// when copying is on. Failures are logged and shown in the status.
func (o *Offsite) AfterCreate(ctx context.Context, info Info) {
	if o == nil || (info.Kind != KindAuto && info.Kind != KindManual) {
		return
	}
	if err := o.Upload(ctx, info.Name); err != nil && !errors.Is(err, ErrOffsiteOff) {
		o.Log.Error("backup: upload to Backblaze failed", "file", info.Name, "err", err)
	}
}

// Enabled reports whether copying to Backblaze is on.
func (o *Offsite) Enabled(ctx context.Context) bool {
	if o == nil {
		return false
	}
	s, err := LoadOffsite(ctx, o.Store.Pool)
	return err == nil && s.Enabled
}

// Upload copies a stored backup to the bucket, then prunes old automatic
// backups there beyond the keep setting.
func (o *Offsite) Upload(ctx context.Context, name string) error {
	s, err := LoadOffsite(ctx, o.Store.Pool)
	if err != nil {
		return err
	}
	if !s.Enabled {
		return ErrOffsiteOff
	}
	p, err := o.Store.Path(name)
	if err != nil {
		return err
	}
	o.run.Lock()
	defer o.run.Unlock()
	o.setStatus(func(st *OffsiteStatus) { st.Sending = name })
	err = o.upload(ctx, s, name, p)
	o.setStatus(func(st *OffsiteStatus) {
		*st = OffsiteStatus{At: time.Now(), Name: name}
		if err != nil {
			st.Error = err.Error()
		}
	})
	return err
}

func (o *Offsite) upload(ctx context.Context, s OffsiteSettings, name, p string) error {
	sess, bucketID, err := o.open(ctx, s)
	if err != nil {
		return err
	}
	if err := sess.upload(ctx, bucketID, s.dir()+name, p); err != nil {
		return err
	}
	o.Log.Info("backup: copied to Backblaze", "file", name, "bucket", s.Bucket, "folder", s.Prefix)
	if s.Keep <= 0 {
		return nil
	}
	removed, err := o.prune(ctx, sess, bucketID, s)
	if err != nil {
		// The upload worked; a failed cleanup must not read as a failed backup.
		o.Log.Warn("backup: prune Backblaze copies", "err", err)
	} else if removed > 0 {
		o.Log.Info("backup: pruned Backblaze copies", "removed", removed)
	}
	return nil
}

// prune deletes the oldest automatic backups in the folder beyond Keep.
// Other kinds are only deleted by hand.
func (o *Offsite) prune(ctx context.Context, sess *b2Session, bucketID string, s OffsiteSettings) (int, error) {
	files, err := sess.list(ctx, bucketID, s.dir())
	if err != nil {
		return 0, err
	}
	var auto []b2File
	for _, f := range files {
		if m := fileRe.FindStringSubmatch(strings.TrimPrefix(f.FileName, s.dir())); m != nil && m[1] == KindAuto {
			auto = append(auto, f)
		}
	}
	sort.Slice(auto, func(i, j int) bool { return auto[i].UploadTimestamp > auto[j].UploadTimestamp })
	removed := 0
	for _, f := range auto[min(len(auto), s.Keep):] {
		if err := sess.remove(ctx, f); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// Remote lists the backups in the bucket folder, newest first.
func (o *Offsite) Remote(ctx context.Context) ([]RemoteInfo, error) {
	s, err := LoadOffsite(ctx, o.Store.Pool)
	if err != nil {
		return nil, err
	}
	if !s.Enabled {
		return nil, ErrOffsiteOff
	}
	sess, bucketID, err := o.open(ctx, s)
	if err != nil {
		return nil, err
	}
	files, err := sess.list(ctx, bucketID, s.dir())
	if err != nil {
		return nil, err
	}
	var out []RemoteInfo
	for _, f := range files {
		name := strings.TrimPrefix(f.FileName, s.dir())
		m := fileRe.FindStringSubmatch(name)
		if m == nil {
			continue // not a backup, or in a sub-folder
		}
		ri := RemoteInfo{Name: name, Kind: m[1], Size: f.ContentLength, Created: time.UnixMilli(f.UploadTimestamp).UTC()}
		if t, err := time.Parse("20060102-150405", m[2]); err == nil {
			ri.Created = t
		}
		_, err := o.Store.Path(name)
		ri.Local = err == nil
		out = append(out, ri)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// Fetch copies a backup from the bucket to this server, under its name.
func (o *Offsite) Fetch(ctx context.Context, name string) (Info, error) {
	if !fileRe.MatchString(name) {
		return Info{}, ErrNotFound
	}
	s, err := LoadOffsite(ctx, o.Store.Pool)
	if err != nil {
		return Info{}, err
	}
	if !s.Enabled {
		return Info{}, ErrOffsiteOff
	}
	if _, err := o.Store.Path(name); err == nil {
		return Info{}, fmt.Errorf("%s is already on this server", name)
	}
	sess, _, err := o.open(ctx, s)
	if err != nil {
		return Info{}, err
	}
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := sess.download(ctx, s.Bucket, s.dir()+name, pw)
		pw.CloseWithError(err)
		done <- err
	}()
	info, err := o.Store.importAs(name, pr)
	pr.Close() // unblocks the download if the import stopped early
	if derr := <-done; derr != nil && !errors.Is(derr, io.ErrClosedPipe) {
		return Info{}, derr // the download's own error says more than the import's
	}
	return info, err
}
