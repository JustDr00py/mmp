// Command mmp is the IPTV multiplexer / failover proxy server.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/JustDr00py/mmp/internal/activity"
	"github.com/JustDr00py/mmp/internal/api"
	"github.com/JustDr00py/mmp/internal/audit"
	"github.com/JustDr00py/mmp/internal/auth"
	"github.com/JustDr00py/mmp/internal/backup"
	"github.com/JustDr00py/mmp/internal/channel"
	"github.com/JustDr00py/mmp/internal/config"
	"github.com/JustDr00py/mmp/internal/db"
	"github.com/JustDr00py/mmp/internal/eventroute"
	eventlog "github.com/JustDr00py/mmp/internal/events"
	"github.com/JustDr00py/mmp/internal/gluetun"
	"github.com/JustDr00py/mmp/internal/health"
	"github.com/JustDr00py/mmp/internal/logos"
	"github.com/JustDr00py/mmp/internal/metrics"
	"github.com/JustDr00py/mmp/internal/nameguide"
	"github.com/JustDr00py/mmp/internal/netguard"
	"github.com/JustDr00py/mmp/internal/output"
	"github.com/JustDr00py/mmp/internal/proxy"
	"github.com/JustDr00py/mmp/internal/server"
	"github.com/JustDr00py/mmp/internal/source"
	"github.com/JustDr00py/mmp/internal/vodmeta"
	"github.com/JustDr00py/mmp/internal/web"
)

var version = "dev"

func main() {
	configPath := flag.String("config", "", "path to YAML config file (optional; env vars override)")
	migrateOnly := flag.Bool("migrate", false, "run migrations and exit")
	showVersion := flag.Bool("version", false, "print version and exit")
	backupNow := flag.Bool("backup", false, "write a backup to the backup directory and exit")
	restoreFile := flag.String("restore", "", "restore this backup file (replaces all data) and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("mmp", version)
		return
	}

	if *backupNow || *restoreFile != "" {
		if err := runBackupCLI(context.Background(), *configPath, *backupNow, *restoreFile); err != nil {
			fmt.Fprintf(os.Stderr, "mmp: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if err := run(context.Background(), *configPath, *migrateOnly); err != nil {
		fmt.Fprintf(os.Stderr, "mmp: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, configPath string, migrateOnly bool) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	log := newLogger(cfg)
	log.Info("mmp starting", "version", version, "listen", cfg.Listen)
	// Providers choose the URLs MMP fetches: keep those fetches off the local
	// network unless allowlisted.
	allow, _ := cfg.UpstreamAllowPrefixes() // checked by cfg.Validate
	netguard.Enable(allow)

	if err := db.Migrate(ctx, cfg.DB.DSN); err != nil {
		return err
	}
	log.Info("migrations applied")
	if migrateOnly {
		return nil
	}

	pool, err := db.Open(ctx, db.PoolConfig{DSN: cfg.DB.DSN, MaxConns: cfg.DB.MaxConns})
	if err != nil {
		return err
	}
	defer pool.Close()

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Proxy: sessions live under the signal ctx, so SIGTERM ends every
	// stream (viewers get EOF) and graceful HTTP shutdown is not held open.
	events := proxy.NewEventRecorder(db.New(pool), log, 1024)
	eventsDone := make(chan struct{})
	go func() { events.Run(ctx); close(eventsDone) }()
	defer func() { <-eventsDone }() // after streams.Shutdown (defers run LIFO): last events are flushed
	tracker := activity.New(db.New(pool), log, 4096)
	trackerDone := make(chan struct{})
	go func() { tracker.Run(ctx); close(trackerDone) }()
	defer func() { <-trackerDone }() // likewise: viewers ended by the shutdown are recorded
	outcomes := proxy.NewOutcomes(db.New(pool), log)
	outcomesDone := make(chan struct{})
	go func() { outcomes.Run(ctx); close(outcomesDone) }()
	defer func() { <-outcomesDone }() // after streams.Shutdown: the last outcomes are flushed

	pc := cfg.Proxy
	// HTTP-TS or HLS; sessions add ffmpeg for channels with an ffmpeg profile.
	direct := proxy.NewProtocolOpener(pc.ConnectTimeout.Duration, proxy.VariantLimit{
		MaxBandwidth: int64(pc.HLSMaxBandwidthKbps) * 1000,
		MaxHeight:    pc.HLSMaxHeight,
	})
	capacity := proxy.NewCapacity()
	proxyMetrics := proxy.NewMetrics()
	cooldowns := proxy.NewCooldowns(pc.CooldownBase.Duration, pc.CooldownMax.Duration)
	streams := proxy.NewManager(ctx, proxy.ManagerConfig{
		Source: proxy.SortedByHealth(proxy.DBSource(db.New(pool)),
			func() bool { return pc.SortByHealth }),
		Opener:    proxy.NewProfileOpener(direct, pc.FFmpegPath),
		Capacity:  capacity,
		Cooldowns: cooldowns,
		RingSize:  pc.BufferSizeMB << 20,
		// ~1 MiB of buffered stream lets a joining player find a keyframe fast.
		JoinBacklog: 1 << 20,
		IdleGrace:   pc.IdleGrace.Duration,
		Thresholds: proxy.Thresholds{
			StallTimeout:   pc.StallTimeout.Duration,
			LowBitrateKbps: pc.LowBitrateKbps,
			MaxCCErrorRate: pc.MaxCCErrorRate,
			MaxLag:         pc.MaxLag.Duration,
			Window:         max(pc.HealthWindow.Duration, pc.StallTimeout.Duration),
		},
		MaxRetryWindow: pc.MaxRetryWindow.Duration,
		Log:            log,
		OnEvent:        events.Record,
		Metrics:        proxyMetrics,
		Outcomes:       outcomes,
		Probe:          mediaProbe(cfg.Probe.FFprobePath, log),
	})
	defer streams.Shutdown()

	if pr := cfg.Probe; pr.Enabled {
		ffprobe := ""
		if pr.FFprobe {
			ffprobe = cmp.Or(pr.FFprobePath, "ffprobe")
		}
		prober := &health.Prober{Log: log, Store: db.New(pool), Opener: direct,
			Capacity: capacity, Cooldowns: cooldowns, Busy: streams.BusyStreams, Outcomes: outcomes,
			Cfg: health.Config{Interval: pr.Interval.Duration, Recheck: pr.Recheck.Duration,
				Sample: pr.Sample.Duration, Concurrency: pr.Concurrency, FFprobePath: ffprobe}}
		go prober.Run(ctx)
	}

	queries := db.New(pool)
	auditLog := &audit.Recorder{Store: queries, Namer: audit.StoreNamer(queries), Log: log}
	go eventlog.RunPruner(ctx, queries, log, time.Hour) // keep events to their set age
	if err := auth.EnsureAdmin(ctx, queries, log, cfg.Admin.Username, cfg.Admin.Password); err != nil {
		return err
	}
	authn := auth.NewAuthenticator(queries, log, cfg.Auth.SessionTTL.Duration,
		strings.HasPrefix(cfg.BaseURL, "https://"))
	// Shared failure lockout for every password check (admin + customer).
	loginLimit := auth.NewLimiter(cfg.Auth.MaxAttempts, cfg.Auth.Lockout.Duration)
	go func() { // purge expired admin sessions hourly
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if n, err := queries.DeleteExpiredSessions(ctx); err != nil {
					log.Warn("purge sessions", "err", err)
				} else if n > 0 {
					log.Info("purged expired sessions", "count", n)
				}
			}
		}
	}()

	refresher := source.NewRefresher(log, pool, cfg.Refresh.MaxDisablePct)
	matcher := channel.NewService(log, pool)
	// match.* only seeds the first start; then the Settings page decides.
	if err := matcher.SeedMatchSettings(ctx, channel.AutoMatch{Enabled: cfg.Match.Auto, MinProviders: cfg.Match.MinProviders,
		NewChannels: cfg.Match.AutoNewChannels, Group: cfg.Match.AutoGroup, Bouquets: cfg.Match.AutoBouquets}); err != nil {
		return err
	}
	if res, err := matcher.CleanupSlotNames(ctx); err != nil {
		return err
	} else if res.Ran && (res.Unlinked > 0 || len(res.Renamed) > 0) {
		log.Info("match: cleaned up event slots and '+' names", "streams_unlinked", res.Unlinked,
			"channels_renamed", len(res.Renamed), "renames", res.Renamed)
	}
	refresher.Timeout = cfg.Refresh.Timeout.Duration
	router := eventroute.NewRouter(log, pool)
	autoMatch := matcher.AutoMatchHook()
	refresher.AfterRefresh = func(ctx context.Context, p db.Provider) {
		autoMatch(ctx, p)
		router.AfterRefresh(ctx, p) // slot names change with a refresh; after auto-match, which may relink slots
	}
	// VOD library: TMDB lookups after VOD imports (when on in Settings).
	// Finished movie and series lists for customers, dropped whenever the
	// catalog may have changed: VOD imports, TMDB passes, admin changes.
	vodLists := &output.VODLists{}
	vodLibrary := &vodmeta.Matcher{DB: pool, Log: log, AfterRun: vodLists.Invalidate}
	refresher.AfterVODRefresh = func(db.Provider) {
		vodLists.Invalidate()
		vodLibrary.Trigger()
	}
	// Titles stored by an older parser are parsed again (and misses of an
	// older matcher forgotten) in the background, then looked up.
	go func() {
		changed, err := vodmeta.Upgrade(ctx, pool, log)
		if err != nil {
			log.Warn("vod library: upgrading stored titles", "err", err)
		}
		if changed {
			vodLibrary.Trigger()
		}
	}()
	apiEnv := &api.Env{Log: log, Store: db.New(pool), Refresh: refresher, AfterChange: vodLists.Invalidate,
		Match: matcher, Streams: streams, Auth: authn, LoginLimit: loginLimit, Audit: auditLog, DefaultRefresh: cfg.Refresh.Interval.Duration,
		InTx: func(ctx context.Context, fn func(api.Store) error) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return fn(db.New(tx)) })
		}}
	srv := server.New(cfg, log, pool)
	srv.Mux().Route("/api/v1", func(r chi.Router) { api.Mount(r, apiEnv) })

	// Customer outputs: playlists, EPG, Xtream API and live streams.
	access := output.NewAccess(auth.NewCustomers(queries, time.Minute))
	access.OnViewerEnd(func(v output.Viewer, at time.Time) {
		if v.Output == "preview" || v.IsVOD() {
			return // not channel history (VOD playback records its own sessions)
		}
		tracker.Watched(v.UserID, v.ChannelID, v.Addr, v.Output, v.Since, at)
	})
	outputs := &output.Handlers{Access: access, Store: queries, Streams: streams, BaseURL: cfg.BaseURL, Log: log, Activity: tracker,
		Limit: loginLimit}
	// On shutdown, record movie/episode playbacks still held open for a resume.
	context.AfterFunc(ctx, outputs.FlushVOD)
	outputs.VODLibrary = func(ctx context.Context) vodmeta.Settings {
		s, err := vodmeta.LoadSettings(ctx, queries)
		if err != nil {
			log.Warn("vod library settings", "err", err)
		}
		return s
	}
	outputs.NameGuide = func(ctx context.Context) nameguide.Settings {
		s, err := nameguide.Load(ctx, queries)
		if err != nil {
			log.Warn("stream-name guide settings", "err", err)
		}
		return s
	}
	outputs.GroupIcons = func(ctx context.Context) bool {
		s, err := output.LoadGroupIcons(ctx, queries)
		if err != nil {
			log.Warn("group icon settings", "err", err)
		}
		return s.Enabled
	}
	outputs.Slots = capacity // VOD playback shares provider slots with live sessions
	outputs.VOD = &output.VODCatalog{Queries: queries, Refresher: refresher,
		InfoTTL: cfg.VOD.InfoTTL.Duration, EpisodeTTL: cfg.VOD.EpisodeTTL.Duration}
	outputs.VODLists = vodLists
	if hc := cfg.HLS; hc.Enabled {
		outputs.HLS = output.NewHLS(ctx, output.HLSConfig{Segment: hc.Segment.Duration, Window: hc.Window, Backlog: hc.Backlog.Duration, Idle: hc.Idle.Duration},
			streams, access, log)
	}
	outputs.Mount(srv.Mux())
	backups, err := newBackups(pool, cfg, log)
	if err != nil {
		return err
	}
	go backups.Scheduler.Run(ctx)
	// Channel logos: served to players at /logos/, managed in the admin UI.
	logoLib, err := logos.Open(cfg.Logos.Dir, cfg.Logos.ArchiveURL, cfg.BaseURL, netguard.Client(), log)
	if err != nil {
		log.Warn("logo library unavailable", "err", err)
		logoLib = nil
	} else {
		srv.Mux().Handle(logos.URLPrefix+"*", logoLib.Handler())
		go logoLib.RunSchedule(ctx, cfg.Logos.UpdateInterval.Duration)
	}
	// Gluetun (docker-compose.vpn.yml): Settings → VPN, and the location
	// chosen there is set again whenever gluetun loses it.
	var vpn *web.VPN
	source.SetBehindVPN(cfg.Gluetun.URL != "") // providers' VPN URLs apply
	if gc := cfg.Gluetun; gc.URL != "" {
		client := &gluetun.Client{BaseURL: gc.URL, APIKey: gc.APIKey, HealthURL: gc.HealthURL}
		keeper := &gluetun.Keeper{Client: client, Store: queries, Log: log}
		vpn = &web.VPN{Client: client, Keeper: keeper, Servers: &gluetun.ServerList{Path: gc.ServersFile}}
		go keeper.Run(ctx)
	}
	ui, err := web.New(web.Deps{AfterChange: vodLists.Invalidate, VODLibrary: vodLibrary, VPN: vpn, Routes: router, Auth: authn, Store: queries, Refresh: refresher, Match: matcher, Live: streams, Viewers: access,
		Backups: backups, Logos: logoLib, LogoUpdateInterval: cfg.Logos.UpdateInterval.Duration, Restart: func() { restartSelf(log) },
		Slots: capacity.Snapshot, Connections: access.Connections, BaseURL: cfg.BaseURL, Log: log, Version: version, Ctx: ctx,
		DefaultRefresh: cfg.Refresh.Interval.Duration, EpisodeTTL: cfg.VOD.EpisodeTTL.Duration,
		LoginLimit: loginLimit, Audit: auditLog, RootAPI: outputs.RootAPI,
		Preview: &web.Preview{Attach: streams.Attach, Stream: queries.GetPreviewStream, Upstream: direct,
			Capacity: capacity, FFmpeg: previewFFmpeg(pc.FFmpegPath, log), Watch: access.Watch},
		InTx: func(ctx context.Context, fn func(web.Store) error) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return fn(db.New(tx)) })
		}})
	if err != nil {
		return fmt.Errorf("admin ui: %w", err)
	}
	ui.Mount(srv.Mux())
	if cfg.Metrics.Enabled {
		src := metrics.Sources{Channels: streams.Channels, Proxy: proxyMetrics, Slots: capacity.Snapshot,
			Connections: access.Connections, EventsDrop: events.Dropped, Version: version}
		if outputs.HLS != nil {
			src.HLSClients = outputs.HLS.Leases
		}
		srv.Mux().Handle("/metrics", metrics.Handler(src, cfg.Metrics.Token))
	}

	// Background workers.
	go refresher.RefreshOnVPNChange(ctx)
	router.Start(ctx)
	go func() {
		if err := refresher.Start(ctx, time.Minute, cfg.Refresh.EPGInterval.Duration); err != nil {
			log.Error("refresher stopped", "err", err)
		}
	}()

	if err := srv.Run(ctx); err != nil {
		return err
	}
	log.Info("mmp stopped")
	return nil
}

func newLogger(cfg config.Config) *slog.Logger {
	level := slog.LevelInfo
	switch cfg.Log.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(cfg.Log.Format, "json") {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}

// newBackups builds the backup service over the backup directory.
func newBackups(pool *pgxpool.Pool, cfg config.Config, log *slog.Logger) (*backup.Service, error) {
	latest, err := db.LatestMigration()
	if err != nil {
		return nil, err
	}
	store := &backup.Store{Dir: cfg.Backup.Dir, Pool: pool, Version: version}
	offsite := &backup.Offsite{Store: store, Log: log}
	return &backup.Service{Store: store, Scheduler: &backup.Scheduler{Store: store, Offsite: offsite, Log: log},
		Offsite: offsite, Migrator: db.Migrator{DSN: cfg.DB.DSN}, Latest: latest}, nil
}

// runBackupCLI handles -backup and -restore (for when the admin UI is not
// usable): migrate, do the one thing, exit.
func runBackupCLI(ctx context.Context, configPath string, create bool, restore string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	log := newLogger(cfg)
	if err := db.Migrate(ctx, cfg.DB.DSN); err != nil {
		return err
	}
	pool, err := db.Open(ctx, db.PoolConfig{DSN: cfg.DB.DSN, MaxConns: cfg.DB.MaxConns})
	if err != nil {
		return err
	}
	defer pool.Close()
	svc, err := newBackups(pool, cfg, log)
	if err != nil {
		return err
	}
	if create {
		info, err := svc.Create(ctx, backup.KindManual)
		if err != nil {
			return err
		}
		fmt.Printf("backup written: %s (%d bytes, %d rows)\n", filepath.Join(cfg.Backup.Dir, info.Name), info.Size, info.Manifest.Rows())
		switch err := svc.Offsite.Upload(ctx, info.Name); {
		case errors.Is(err, backup.ErrOffsiteOff):
		case err != nil:
			return fmt.Errorf("backup written, but copying it to Backblaze failed: %w", err)
		default:
			fmt.Println("copied to Backblaze")
		}
		return nil
	}
	m, safety, err := svc.RestoreFile(ctx, restore)
	if safety != "" {
		fmt.Printf("data before the restore saved as %s\n", filepath.Join(cfg.Backup.Dir, safety))
	}
	if err != nil {
		return err
	}
	fmt.Printf("restored %d rows from %s (MMP %s); restart MMP if it is running\n", m.Rows(), restore, m.Version)
	return nil
}

// restartSelf replaces the process with a fresh copy of itself, so a
// restore leaves nothing stale in memory. Listening sockets close on exec
// (Go opens them close-on-exec) and the new process binds them again.
func restartSelf(log *slog.Logger) {
	exe, err := os.Executable()
	if err != nil {
		log.Error("restart after restore failed; restart MMP by hand", "err", err)
		return
	}
	log.Info("restarting after restore")
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
		log.Error("restart after restore failed; restart MMP by hand", "err", err)
	}
}

// previewFFmpeg is the ffmpeg the admin preview player converts audio with,
// or "" when it is not installed.
func previewFFmpeg(path string, log *slog.Logger) string {
	p, err := exec.LookPath(cmp.Or(path, "ffmpeg"))
	if err != nil {
		log.Info("ffmpeg not found: previews play streams as they are (AC-3 audio stays silent)", "path", cmp.Or(path, "ffmpeg"))
		return ""
	}
	return p
}

// mediaProbe runs ffprobe for the dashboard's stream details (resolution,
// frame rate, audio layout) when it is installed; without it the dashboard
// shows the codecs only.
func mediaProbe(path string, log *slog.Logger) proxy.MediaProbe {
	p, err := exec.LookPath(cmp.Or(path, "ffprobe"))
	if err != nil {
		log.Info("ffprobe not found: the dashboard shows codecs only", "path", cmp.Or(path, "ffprobe"))
		return nil
	}
	return proxy.FFprobe(p)
}
