package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/JustDr00py/mmp/internal/backup"
)

// maxUpload bounds an uploaded backup.
const maxUpload = 4 << 30

func (ui *UI) mountBackups(r chi.Router) {
	r.Get("/backups", ui.backupsPage)
	r.Post("/backups/create", ui.backupCreate)
	r.Post("/backups/schedule", ui.backupSchedule)
	r.Post("/backups/upload", ui.backupUpload)
	r.Post("/backups/b2", ui.backupOffsiteSave)
	r.Get("/backups/remote", ui.backupRemote)
	r.Post("/backups/{name}/send", ui.backupSend)
	r.Post("/backups/{name}/fetch", ui.backupFetch)
	r.Get("/backups/{name}/download", ui.backupDownload)
	r.Post("/backups/{name}/restore", ui.backupRestore)
	r.Post("/backups/{name}/delete", ui.backupDelete)
}

type backupsData struct {
	Dir      string
	Backups  []backup.Info
	Schedule backup.Schedule
	Every    []string
	Next     time.Time
	Status   backup.Status
	Flash    string
	Error    string
	Zone     string

	// Backblaze B2 copies (OffsiteOn: this server can make them).
	OffsiteOn     bool
	Offsite       backup.OffsiteSettings
	KeySaved      bool   // an application key is saved
	KeyHint       string // its last characters, never the key
	OffsiteStatus backup.OffsiteStatus
	OffsiteError  string // shown beside the Backblaze form
}

var backupFlashes = map[string]string{
	"created":  "Backup created.",
	"saved":    "Automatic backup settings saved.",
	"uploaded": "Backup uploaded. Restore it from the list when you are ready.",
	"deleted":  "Backup deleted.",
	"sending":  "Backup created. It is being copied to Backblaze in the background.",
	"b2saved":  "Backblaze settings saved.",
	"sent":     "Backup copied to Backblaze.",
	"fetched":  "Backup copied from Backblaze. Restore it from the list when you are ready.",
}

func (ui *UI) backupsData(r *http.Request) (backupsData, error) {
	d := backupsData{Dir: ui.Backups.Dir, Every: backup.Frequencies, Status: ui.Backups.Scheduler.Status()}
	d.Zone, _ = time.Now().Zone()
	var err error
	if d.Backups, err = ui.Backups.List(); err != nil {
		return d, err
	}
	if d.Schedule, err = backup.LoadSchedule(r.Context(), ui.Backups.Pool); err != nil {
		return d, err
	}
	d.Next = d.Schedule.Next(time.Now())
	if o := ui.Backups.Offsite; o != nil {
		d.OffsiteOn, d.OffsiteStatus = true, o.Status()
		if d.Offsite, err = backup.LoadOffsite(r.Context(), ui.Backups.Pool); err != nil {
			return d, err
		}
		d.KeySaved, d.KeyHint = d.Offsite.AppKey != "", keyHint(d.Offsite.AppKey)
		d.Offsite.AppKey = "" // the page never carries the key
	}
	return d, nil
}

func (ui *UI) backupsPage(w http.ResponseWriter, r *http.Request) {
	if ui.Backups == nil {
		http.NotFound(w, r)
		return
	}
	d, err := ui.backupsData(r)
	if err != nil {
		ui.fail(w, "backups", err)
		return
	}
	d.Flash = backupFlashes[r.URL.Query().Get("msg")]
	ui.render(w, r, http.StatusOK, "backups", "Backups", d)
}

// backupError re-renders the page with a message.
func (ui *UI) backupError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	d, err := ui.backupsData(r)
	if err != nil {
		ui.fail(w, "backups", err)
		return
	}
	d.Error = msg
	ui.render(w, r, status, "backups", "Backups", d)
}

func (ui *UI) backupCreate(w http.ResponseWriter, r *http.Request) {
	if ui.Backups == nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := contextFor(r, 30*time.Minute)
	defer cancel()
	info, err := ui.Backups.Create(ctx, backup.KindManual)
	if err != nil {
		ui.Log.Error("web: backup", "err", err)
		ui.backupError(w, r, http.StatusInternalServerError, "Backup failed: "+err.Error())
		return
	}
	ui.Log.Info("web: backup created", "file", info.Name, "bytes", info.Size)
	if o := ui.Backups.Offsite; o.Enabled(r.Context()) {
		go func() { // in the background: the page need not wait for the upload
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
			defer cancel()
			o.AfterCreate(ctx, info)
		}()
		ui.redirect(w, r, Prefix+"/backups?msg=sending")
		return
	}
	ui.redirect(w, r, Prefix+"/backups?msg=created")
}

// backupOffsiteSave saves the Backblaze settings, checking a new key or
// bucket with Backblaze first.
func (ui *UI) backupOffsiteSave(w http.ResponseWriter, r *http.Request) {
	if ui.Backups == nil || ui.Backups.Offsite == nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	cur, err := backup.LoadOffsite(r.Context(), ui.Backups.Pool)
	if err != nil {
		ui.fail(w, "backblaze settings", err)
		return
	}
	f := r.PostForm
	keep, kerr := strconv.Atoi(strings.TrimSpace(f.Get("keep")))
	if kerr != nil {
		keep = -1
	}
	s := backup.OffsiteSettings{Enabled: f.Get("enabled") != "", KeyID: strings.TrimSpace(f.Get("key_id")),
		AppKey: strings.TrimSpace(f.Get("app_key")), Bucket: strings.TrimSpace(f.Get("bucket")),
		Prefix: strings.Trim(strings.TrimSpace(f.Get("prefix")), "/"), Keep: keep}
	switch {
	case f.Get("clear_key") != "":
		s.AppKey = ""
	case s.AppKey == "": // the field is never filled in: empty keeps the saved key
		s.AppKey = cur.AppKey
	}
	refuse := func(msg string) {
		d, err := ui.backupsData(r)
		if err != nil {
			ui.fail(w, "backups", err)
			return
		}
		keySaved := d.KeySaved
		d.Offsite, d.OffsiteError = s, msg // what was typed, to fix
		d.Offsite.AppKey, d.KeySaved = "", keySaved
		ui.render(w, r, http.StatusUnprocessableEntity, "backups", "Backups", d)
	}
	if err := s.Validate(); err != nil {
		refuse("Backblaze: " + err.Error() + ".")
		return
	}
	if s.Enabled && (!cur.Enabled || !s.SameTarget(cur) || (s.Keep > 0 && cur.Keep == 0)) {
		ctx, cancel := contextFor(r, 30*time.Second)
		defer cancel()
		if err := ui.Backups.Offsite.Check(ctx, s); err != nil {
			ui.Log.Warn("web: backblaze check failed", "bucket", s.Bucket, "err", err)
			refuse("Could not use Backblaze: " + strings.TrimPrefix(err.Error(), "Backblaze: ") + ". Nothing was saved.")
			return
		}
	}
	if err := backup.SaveOffsite(r.Context(), ui.Backups.Pool, s); err != nil {
		ui.fail(w, "backblaze settings", err)
		return
	}
	ui.Log.Info("web: backblaze settings saved", "enabled", s.Enabled, "bucket", s.Bucket, "folder", s.Prefix, "keep", s.Keep)
	ui.redirect(w, r, Prefix+"/backups?msg=b2saved")
}

type remoteData struct {
	Files          []backup.RemoteInfo
	Error          string
	Bucket, Folder string
}

// backupRemote is the list of backups in the bucket (loaded after the
// page, so a slow or unreachable Backblaze never holds the page up).
func (ui *UI) backupRemote(w http.ResponseWriter, r *http.Request) {
	if ui.Backups == nil || ui.Backups.Offsite == nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	s, err := backup.LoadOffsite(ctx, ui.Backups.Pool)
	if err != nil {
		ui.fail(w, "backblaze settings", err)
		return
	}
	d := remoteData{Bucket: s.Bucket, Folder: s.Prefix}
	if d.Files, err = ui.Backups.Offsite.Remote(ctx); err != nil {
		d.Error = err.Error()
	}
	ui.fragment(w, r, "backups", "remote", d)
}

// backupSend copies one stored backup to Backblaze now.
func (ui *UI) backupSend(w http.ResponseWriter, r *http.Request) {
	if ui.Backups == nil || ui.Backups.Offsite == nil {
		http.NotFound(w, r)
		return
	}
	name := chi.URLParam(r, "name")
	if _, err := ui.Backups.Path(name); err != nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := contextFor(r, 2*time.Hour)
	defer cancel()
	if err := ui.Backups.Offsite.Upload(ctx, name); err != nil {
		ui.Log.Error("web: copy to backblaze failed", "file", name, "err", err)
		ui.backupError(w, r, http.StatusBadGateway, "Copying "+name+" to Backblaze failed: "+err.Error()+".")
		return
	}
	ui.redirect(w, r, Prefix+"/backups?msg=sent")
}

// backupFetch copies a backup from Backblaze to this server.
func (ui *UI) backupFetch(w http.ResponseWriter, r *http.Request) {
	if ui.Backups == nil || ui.Backups.Offsite == nil {
		http.NotFound(w, r)
		return
	}
	name := chi.URLParam(r, "name")
	ctx, cancel := contextFor(r, 2*time.Hour)
	defer cancel()
	info, err := ui.Backups.Offsite.Fetch(ctx, name)
	if errors.Is(err, backup.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		ui.Log.Error("web: copy from backblaze failed", "file", name, "err", err)
		ui.backupError(w, r, http.StatusBadGateway, "Copying "+name+" from Backblaze failed: "+err.Error()+".")
		return
	}
	ui.Log.Info("web: backup copied from backblaze", "file", info.Name, "bytes", info.Size)
	ui.redirect(w, r, Prefix+"/backups?msg=fetched")
}

func (ui *UI) backupSchedule(w http.ResponseWriter, r *http.Request) {
	if ui.Backups == nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	cur, err := backup.LoadSchedule(r.Context(), ui.Backups.Pool)
	if err != nil {
		ui.fail(w, "backup schedule", err)
		return
	}
	keep, _ := strconv.Atoi(strings.TrimSpace(r.PostForm.Get("keep")))
	s := backup.Schedule{Enabled: r.PostForm.Get("enabled") != "", Every: r.PostForm.Get("every"),
		At: strings.TrimSpace(r.PostForm.Get("at")), Keep: keep, EnabledAt: cur.EnabledAt}
	if err := s.Validate(); err != nil {
		ui.backupError(w, r, http.StatusUnprocessableEntity, "Automatic backups: "+err.Error()+".")
		return
	}
	if s.Enabled && !cur.Enabled {
		s.EnabledAt = time.Now()
	}
	if err := backup.SaveSchedule(r.Context(), ui.Backups.Pool, s); err != nil {
		ui.fail(w, "backup schedule", err)
		return
	}
	ui.Log.Info("web: backup schedule saved", "enabled", s.Enabled, "every", s.Every, "at", s.At, "keep", s.Keep)
	ui.redirect(w, r, Prefix+"/backups?msg=saved")
}

func (ui *UI) backupUpload(w http.ResponseWriter, r *http.Request) {
	if ui.Backups == nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
	mr, err := r.MultipartReader()
	if err != nil {
		ui.backupError(w, r, http.StatusBadRequest, "Choose a backup file to upload.")
		return
	}
	for {
		part, err := mr.NextPart()
		if err != nil {
			ui.backupError(w, r, http.StatusBadRequest, "Choose a backup file to upload.")
			return
		}
		if part.FormName() != "file" {
			continue
		}
		info, err := ui.Backups.Import(part)
		if err != nil {
			ui.backupError(w, r, http.StatusUnprocessableEntity, "Upload refused: "+err.Error()+".")
			return
		}
		ui.Log.Info("web: backup uploaded", "file", info.Name, "bytes", info.Size)
		ui.redirect(w, r, Prefix+"/backups?msg=uploaded")
		return
	}
}

func (ui *UI) backupDownload(w http.ResponseWriter, r *http.Request) {
	if ui.Backups == nil {
		http.NotFound(w, r)
		return
	}
	name := chi.URLParam(r, "name")
	path, err := ui.Backups.Path(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	http.ServeFile(w, r, path)
}

func (ui *UI) backupDelete(w http.ResponseWriter, r *http.Request) {
	if ui.Backups == nil {
		http.NotFound(w, r)
		return
	}
	if err := ui.Backups.Delete(chi.URLParam(r, "name")); errors.Is(err, backup.ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		ui.fail(w, "delete backup", err)
		return
	}
	ui.redirect(w, r, Prefix+"/backups?msg=deleted")
}

type restoredData struct {
	Name, Safety string
	Manifest     backup.Manifest
}

// backupRestore replaces all data with a backup. The admin must type
// RESTORE; a safety backup is taken first, and MMP restarts afterwards so
// nothing stale stays in memory.
func (ui *UI) backupRestore(w http.ResponseWriter, r *http.Request) {
	if ui.Backups == nil {
		http.NotFound(w, r)
		return
	}
	name := chi.URLParam(r, "name")
	if _, err := ui.Backups.Path(name); err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(r.PostForm.Get("confirm")) != "RESTORE" {
		ui.backupError(w, r, http.StatusUnprocessableEntity, "Type RESTORE to confirm restoring "+name+".")
		return
	}
	ctx, cancel := contextFor(r, 60*time.Minute)
	defer cancel()
	m, safety, err := ui.Backups.Restore(ctx, name)
	if err != nil {
		ui.Log.Error("web: restore failed", "file", name, "safety", safety, "err", err)
		msg := "Restore failed: " + err.Error() + "."
		if safety != "" {
			msg += " Your data from before the attempt is in " + safety + "."
		}
		ui.backupError(w, r, http.StatusInternalServerError, msg)
		return
	}
	ui.Log.Info("web: restored backup", "file", name, "rows", m.Rows(), "safety", safety)
	ui.render(w, r, http.StatusOK, "backup_restored", "Restored", restoredData{Name: name, Safety: safety, Manifest: m})
	if ui.Restart != nil {
		go func() {
			time.Sleep(time.Second) // let the page reach the browser
			ui.Restart()
		}()
	}
}
