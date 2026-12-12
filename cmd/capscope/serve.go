package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"capscope/internal/alerts"
	"capscope/internal/api"
	"capscope/internal/appbackup"
	"capscope/internal/auth"
	"capscope/internal/backup"
	"capscope/internal/collector"
	"capscope/internal/config"
	"capscope/internal/docker"
	"capscope/internal/forward"
	"capscope/internal/hub"
	"capscope/internal/hubagent"
	"capscope/internal/cleanup"
	"capscope/internal/hardening"
	"capscope/internal/safeedit"
	"capscope/internal/opentelemetry"
	"capscope/internal/pipeline"
	"capscope/internal/update"
	"capscope/internal/store"

	"golang.org/x/crypto/bcrypt"
)

// levelFromEnv reads LOG_LEVEL for the slog logger.
func levelFromEnv() slog.Level {
	switch strings.ToLower(os.Getenv("LOG_LEVEL")) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	return slog.LevelInfo
}

// serve runs the CapScope web API and UI (default command).
// Docker connection is non-blocking: the HTTP server starts immediately so the
// UI is responsive even when Docker is slow or unreachable. Docker-dependent
// features (log tailing, snapshot collection) retry in the background.
func serve(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.AuthPass == "" {
		if cfg.AuthProvider == "proxy" {
			log.Warn("AUTH_PROVIDER=proxy: trusting the " + cfg.ProxyUserHeader + " header from anyone who reaches this port; publish only the reverse proxy and keep CapScope on an internal network")
		} else {
			log.Warn("authentication is disabled (ALLOW_NO_AUTH=true); anyone who can reach this port can read all container logs")
		}
	}
	if dir := filepath.Dir(cfg.DBPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()

	dk, err := docker.New(cfg.DockerHost)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	h := hub.New(int(cfg.SSERowBuffer))

	// P0.1: Self-backup — encrypted scheduled backups of CapScope's own data.
	// Mirrors DockNest's self-backup: AES-256-GCM encrypted, verified on every
	// run, with retention. Disabled by default (BACKUP_ENABLED="").
	var bk *backup.Service
	if cfg.BackupEnabled != "" {
		bk, err = backup.New(backup.Config{
			DBPath:               cfg.DBPath,
			SessionPath:          cfg.DBPath + ".sessions",
			StorageDir:           cfg.BackupStorageDir,
			StorageTarget:        cfg.BackupEnabled,
			Schedule:             cfg.BackupSchedule,
			RetainCount:          cfg.BackupRetainCount,
			VerifyRestores:       cfg.BackupVerifyRestores,
			KeyPath:              cfg.BackupKeyPath,
			EncryptionPassphrase: cfg.BackupPassphrase,
			Log:                  log,
		})
		if err != nil {
			return fmt.Errorf("backup service: %w", err)
		}
		go bk.RunLoop(ctx)
		log.Info("backup: self-backup enabled", "target", cfg.BackupEnabled, "schedule", cfg.BackupSchedule, "retain", cfg.BackupRetainCount)
	}

	// P0.4: App backup — Docker container/application backups like DockNest.
	var ab *appbackup.Service
	if cfg.AppBackupEnabled != "" {
		ab, err = appbackup.New(appbackup.Config{
			WorkDir:            cfg.AppBackupWorkDir,
			StorageDir:         cfg.AppBackupStorageDir,
			StorageTarget:      cfg.AppBackupEnabled,
			DefaultRetain:      cfg.AppBackupRetain,
			EncryptionPassphrase: cfg.AppBackupPassphrase,
			KeyPath:            cfg.AppBackupKeyPath,
			Docker:             dk,
			Store:              st,
			Log:                log,
		})
		if err != nil {
			return fmt.Errorf("app backup service: %w", err)
		}
		log.Info("appbackup: enabled", "target", cfg.AppBackupEnabled, "schedule", cfg.AppBackupSchedule, "retain", cfg.AppBackupRetain)
	}

	// P3.3: Update center — opt-in update check.
	updChecker := update.New(version, "ghcr.io/hacrex/capscope", cfg.UpdateCheckInterval, log)

	// P3.2: Hardening scorecard scanner.
	hardeningScanner := hardening.New(dk, log)

	// P3.1: Server cleanup scanner.
	cleanupScanner := cleanup.New(dk, log)

	// P2.1: Safe Edit — container configuration changes with auto-rollback.
	safeEditEditor := safeedit.New(dk, ab, bk, log)

	// Alerts (A1 to A7): an engine over the store, fed by hot-reloaded rules
	// and notification channels. Runs independently of Docker connectivity.
	chans := alerts.BuildChannels(cfg.AlertWebhookURL, cfg.AlertTelegramTok, cfg.AlertTelegramChat, cfg.AlertSlackURL, cfg.AlertDiscordURL, cfg.AlertNtfyURL, cfg.AlertNtfyToken, cfg.AlertPagerDutyKey, cfg.AlertOpsgenieKey)
	var engOpts []alerts.Option
	smtpPort := strconv.Itoa(cfg.SMTPPort)
	if cfg.SMTPDigestInterval > 0 && cfg.SMTPHost != "" && cfg.SMTPFrom != "" && cfg.SMTPTo != "" {
		// Digest mode: SMTP is not in chans. It's passed as a separate digest
		// channel that buffers alerts and sends them as a summary email every
		// digestInterval. Non-SMTP channels still fire immediately.
		smtpChan := alerts.NewSMTP(cfg.SMTPHost, smtpPort, cfg.SMTPUser, cfg.SMTPPass, cfg.SMTPFrom, cfg.SMTPTo)
		engOpts = append(engOpts, alerts.WithDigestSMTP(&smtpChan), alerts.WithDigestInterval(cfg.SMTPDigestInterval))
	} else if cfg.SMTPHost != "" && cfg.SMTPFrom != "" && cfg.SMTPTo != "" {
		// Immediate email mode: SMTP is a regular channel, each alert fires
		// its own email right away.
		chans = append(chans, alerts.NewSMTP(cfg.SMTPHost, smtpPort, cfg.SMTPUser, cfg.SMTPPass, cfg.SMTPFrom, cfg.SMTPTo))
	}
	eng := alerts.New(st, cfg.AlertsFile, cfg.AlertsInterval, chans, log, engOpts...)
	go eng.Run(ctx)

	mgr := collector.NewManager(cfg, dk, st, h, log)
	mgr.SetEventSink(eng.FeedEvent) // event rules (A6) fire on live Docker events

	// Phase 2: logs→metrics pipelines. Load pipelines.yaml (hot-reloaded on
	// change) and attach the engine to the manager so every log row is
	// evaluated for rollup metrics.
	if cfg.PipelinesFile != "" {
		pe := pipeline.NewEngine(log)
		if n, err := pe.Load(cfg.PipelinesFile); err != nil {
			log.Warn("pipelines: failed to load", "file", cfg.PipelinesFile, "err", err)
		} else {
			log.Info("pipelines: loaded", "file", cfg.PipelinesFile, "rules", n)
			mgr.SetPipelineEngine(pe)
			// Hot-reload pipelines every 30 seconds.
			go func() {
				ticker := time.NewTicker(30 * time.Second)
				defer ticker.Stop()
				for range ticker.C {
					if ctx.Err() != nil {
						return
					}
					if n, err := pe.MaybeReload(); err != nil {
						log.Debug("pipelines: reload failed", "err", err)
					} else if n > 0 {
						log.Info("pipelines: reloaded", "rules", n)
					}
				}
			}()
		}
	}
	done := make(chan struct{})
	go func() { mgr.Run(ctx); close(done) }()

	// Log forwarding (P3): forward collected rows to Loki and/or
	// Elasticsearch for long-term retention beyond SQLite's size cap.
	if fw := forward.New(h, cfg.ForwardLokiURL, cfg.ForwardESURL, cfg.ForwardESIndex, 100, 5*time.Second, log); fw != nil {
		go fw.Start(ctx)
		log.Info("forward: log forwarding enabled", "loki", cfg.ForwardLokiURL, "es", cfg.ForwardESURL)
	}

	// Phase 4: storage tiering — archive hot SQLite data older than
	// RETENTION_HOT_DAYS to Parquet/JSONL files in ARCHIVE_BUCKET.
	if am := store.NewArchiveManager(st, cfg.ArchiveBucket, cfg.ArchivePrefix, cfg.RetentionHotDays, log); am.Enabled() {
		go func() {
			ticker := time.NewTicker(10 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if n, err := am.Rollup(ctx); err != nil {
						log.Warn("archive: rollup failed", "err", err)
					} else if n > 0 {
						log.Info("archive: rollup complete", "rows", n)
					}
				}
			}
		}()
		log.Info("archive: tiering enabled", "bucket", cfg.ArchiveBucket, "prefix", cfg.ArchivePrefix, "hot_days", cfg.RetentionHotDays)
	}

	// Log clustering (P0): periodically build semantic log clusters from recent
	// log rows for anomaly detection and noise reduction on the dashboard.
	go func() {
		ticker := time.NewTicker(2 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				n, err := st.BuildClusters(ctx, cfg.AgentHostID, 0, 0, 500)
				if err != nil {
					log.Warn("cluster build failed", "err", err)
				} else if n > 0 {
					log.Debug("cluster build complete", "rows", n)
				}
			}
		}
	}()

	// Evidence chain (P0): periodically append tamper-evident hash chain
	// entries covering recent log rows for immutable audit.
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				n, err := st.BuildChain(ctx, cfg.AgentHostID, 0, 0, 1000)
				if err != nil {
					log.Warn("chain build failed", "err", err)
				} else if n > 0 {
					log.Debug("chain build complete", "rows", n)
				}
			}
		}
	}()

	if cfg.UpdateCheck {
		up := alerts.NewUpdater(mgr, func(ctx context.Context, image string) ([]string, error) {
			ii, err := dk.ImageInspect(ctx, image)
			if err != nil {
				return nil, err
			}
			return ii.RepoDigests, nil
		}, log, cfg.UpdateCheckInterval)
		go up.Run(ctx, eng.FeedEvent)
	} else {
		log.Info("update check disabled", "env", "UPDATE_CHECK=false")
	}

	// Local password auth needs a session store; proxy header auth is sessionless.
	// WithDocker gives /api/overview its host block (name/ncpu/disk/reclaimable).
	opts := []func(*api.Server){
		api.WithAlerts(eng),
		api.WithUserStore(st),
		api.WithDocker(dk),
		api.WithIncidents(st),
		api.WithAppBackup(ab),
		api.WithTotp(cfg.AppBackupEnabled != ""),
		api.WithCleanup(cleanupScanner),
		api.WithHardening(hardeningScanner),
		api.WithUpdateCheck(updChecker),
		api.WithSafeEdit(safeEditEditor),
	}
	if cfg.AuthProvider != "proxy" {
		// Sessions persist HMAC-signed next to the DB, so a restart does not
		// log the browser out (Phase 3.1). The file never receives raw tokens.
		opts = append(opts, api.WithAuth(auth.NewPersistentSessionManager(cfg.DBPath+".sessions", log)))
	} else if cfg.AuthPass != "" {
		log.Warn("AUTH_PASS set but ignored: AUTH_PROVIDER=proxy authenticates via " + cfg.ProxyUserHeader)
	}
	// Seed the first user from AUTH_USER/AUTH_PASS if no users exist yet
	// (Phase 3.3). For local auth, hash the password with bcrypt.
	if cfg.AuthProvider == "local" && cfg.AuthPass != "" {
		hash, err := bcrypt.GenerateFromPassword([]byte(cfg.AuthPass), bcrypt.DefaultCost)
		if err != nil {
			return fmt.Errorf("bcrypt: %w", err)
		}
		created, err := st.SeedFirstUser(cfg.AuthUser, string(hash))
		if err != nil {
			return fmt.Errorf("seed first user: %w", err)
		}
		if created {
			log.Info("seeded first user", "user", cfg.AuthUser, "role", "admin")
		}
	}

	s := api.New(cfg, st, mgr, h, log, opts...)
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second, // no WriteTimeout: SSE streams are long-lived
	}
	// OTLP ingestion (Phase 1): when OTEL_LISTEN is set, expose an OTLP HTTP
	// receiver at /v1/logs, /v1/metrics, /v1/traces on a separate listen
	// address. Auth reuses the same session/proxy-header middleware as the
	// REST API (Phase 1 exit criteria).
	if cfg.OTELListen != "" {
		otlpr := opentelemetry.New(mgr.Sink(), log)
		otlpSrv := &http.Server{
			Addr:              cfg.OTELListen,
			Handler:           s.OTELHandler(otlpr.Handler()),
			ReadHeaderTimeout: 10 * time.Second,
		}
		otlpLn, err := net.Listen("tcp", cfg.OTELListen)
		if err != nil {
			return fmt.Errorf("listen OTEL_LISTEN: %w", err)
		}
		go func() {
			<-ctx.Done()
			sctx, c := context.WithTimeout(context.Background(), 5*time.Second)
			defer c()
			_ = otlpSrv.Shutdown(sctx)
		}()
		go func() {
			_ = otlpSrv.Serve(otlpLn)
		}()
		log.Info("otlp: receiver enabled", "listen", cfg.OTELListen, "path", cfg.OTELPath)
	}

	// Agent ingestion (Phase 4.4): accept agent connections over mTLS and
	// ingest their logs/metrics/events tagged by host_id.
	if cfg.AgentHubListen != "" {
		var hubCert, hubKey, caCert []byte
		if cfg.AgentHubCert != "" {
			hubCert, err = os.ReadFile(cfg.AgentHubCert)
			if err != nil {
				return fmt.Errorf("read AGENT_HUB_CERT: %w", err)
			}
		}
		if cfg.AgentHubKey != "" {
			hubKey, err = os.ReadFile(cfg.AgentHubKey)
			if err != nil {
				return fmt.Errorf("read AGENT_HUB_KEY: %w", err)
			}
		}
		if cfg.AgentHubCACert != "" {
			caCert, err = os.ReadFile(cfg.AgentHubCACert)
			if err != nil {
				return fmt.Errorf("read AGENT_HUB_CA_CERT: %w", err)
			}
		}
		pins := strings.Split(cfg.AgentHubPinnedFingerprints, ",")
		hs := hubagent.New(st, h, eng, log, pins...)
		ln, err := net.Listen("tcp", cfg.AgentHubListen)
		if err != nil {
			return fmt.Errorf("listen AGENT_HUB_LISTEN: %w", err)
		}
		// Close the listener on shutdown so Run's accept loop exits instead of
		// blocking forever (and accepting against a closed store).
		go func() {
			<-ctx.Done()
			_ = ln.Close()
		}()
		go func() {
			_ = hs.Run(ctx, ln, string(hubCert), string(hubKey), string(caCert))
		}()
		log.Info("hubagent: agent ingestion enabled", "listen", cfg.AgentHubListen)
	}

	// Background Docker health: retry ping until Docker is reachable.
	// The UI shows "connecting" until the first successful ping, then live-tail
	// and snapshot collection start automatically.
	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if ctx.Err() != nil {
				return
			}
			pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := dk.Ping(pctx)
			cancel()
			if err == nil {
				log.Info("docker connected", "host", cfg.DockerHost)
				return
			}
			log.Debug("docker not yet reachable", "host", cfg.DockerHost, "err", err)
		}
	}()

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		sctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("capscope started", "listen", cfg.Listen, "db", cfg.DBPath, "docker", cfg.DockerHost)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-done // let the writer flush buffered rows
	log.Info("stopped")
	return nil
}
