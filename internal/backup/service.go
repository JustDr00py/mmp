package backup

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Service is what the admin UI and the command line use.
type Service struct {
	*Store
	Scheduler *Scheduler
	Offsite   *Offsite // nil: no Backblaze copies
	Migrator  Migrator
	Latest    int64 // newest migration this MMP has
}

// Create makes a backup now (waits for any running backup or restore).
func (s *Service) Create(ctx context.Context, kind string) (Info, error) {
	defer s.Scheduler.Lock()()
	return s.Store.Create(ctx, kind)
}

// Restore restores a stored backup by name, taking a safety backup first.
// It returns the safety backup's name too, so a bad restore can be undone.
func (s *Service) Restore(ctx context.Context, name string) (Manifest, string, error) {
	path, err := s.Path(name)
	if err != nil {
		return Manifest{}, "", err
	}
	return s.RestoreFile(ctx, path)
}

// RestoreFile restores a backup file from any path (mmp -restore).
func (s *Service) RestoreFile(ctx context.Context, path string) (Manifest, string, error) {
	defer s.Scheduler.Lock()()
	f, err := os.Open(path)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("restore: %w", err)
	}
	defer f.Close()
	// Refuse unusable files before touching anything.
	m, err := ReadManifest(f)
	if err != nil {
		return m, "", err
	}
	if m.Schema > s.Latest {
		return m, "", fmt.Errorf("this backup was made by a newer MMP (%s, schema %d); upgrade MMP to restore it", m.Version, m.Schema)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return m, "", err
	}
	safety, err := s.Store.Create(ctx, KindPreRestore)
	if err != nil {
		return m, "", fmt.Errorf("restore: safety backup first: %w", err)
	}
	// The backup schedule and Backblaze copies belong to this machine, not
	// to the data: keep them.
	local, localErr := loadLocalSettings(ctx, s.Pool)
	m, err = Restore(ctx, s.Pool, f, s.Migrator, s.Latest, s.Dir)
	if err == nil && localErr == nil {
		if serr := local.save(ctx, s.Pool); serr != nil {
			return m, safety.Name, fmt.Errorf("restored, but the backup settings could not be kept: %w", serr)
		}
	}
	return m, safety.Name, err
}

// localSettingKeys are the settings rows a restore leaves as they were.
var localSettingKeys = []string{scheduleKey, offsiteKey}

type localSettings map[string][]byte // key → value; a missing key had no row

func loadLocalSettings(ctx context.Context, pool *pgxpool.Pool) (localSettings, error) {
	rows, err := pool.Query(ctx, "SELECT key, value FROM settings WHERE key = ANY($1)", localSettingKeys)
	if err != nil {
		return nil, fmt.Errorf("backup settings: %w", err)
	}
	out := localSettings{}
	for rows.Next() {
		var k string
		var v []byte
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return nil, fmt.Errorf("backup settings: %w", err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("backup settings: %w", err)
	}
	return out, nil
}

// save puts the rows back as they were: a key this machine had no row
// for loses the restored one.
func (l localSettings) save(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // after commit
	if _, err := tx.Exec(ctx, "DELETE FROM settings WHERE key = ANY($1)", localSettingKeys); err != nil {
		return err
	}
	for k, v := range l {
		if _, err := tx.Exec(ctx, "INSERT INTO settings (key, value) VALUES ($1, $2)", k, v); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
