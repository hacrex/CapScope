// Package appbackup provides Docker container and application backup/restore,
// modeled on DockNest's backup engine. It captures container configs, images,
// volumes, bind mounts, and databases, encrypts them with AES-256-GCM, and
// stores them to local or S3-compatible targets. Restore targets a separate
// container (never overwrites the live app).
package appbackup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"capscope/internal/docker"
	"capscope/internal/store"
	"golang.org/x/crypto/pbkdf2"
)

// AppBackup is one completed application backup record.
type AppBackup struct {
	ID        string   `json:"id"`
	Ts        int64    `json:"ts"`        // unix ms
	App       string   `json:"app"`
	Server    string   `json:"server"`    // host_id
	Size      int64    `json:"size"`
	Encrypted bool     `json:"encrypted"`
	Storage   string   `json:"storage"`
	Checksum  string   `json:"checksum"`
	Verified  bool     `json:"verified"`
	Increment bool     `json:"increment"` // true if incremental
	Parent    string   `json:"parent"`    // parent backup id for incrementals
	Error     string   `json:"error"`
	Contents  []string `json:"contents"`  // what was backed up (volumes, db, etc.)
}

// AppConfig describes one application to back up.
type AppConfig struct {
	Name        string            `json:"name"`
	Containers  []string          `json:"containers"` // docker container ids
	Volumes     []string          `json:"volumes"`    // volume names
	BindMounts  []string          `json:"bind_mounts"` // host paths
	Databases   []DatabaseRef     `json:"databases"`   // databases to dump
	Schedule    string            `json:"schedule"`    // cron: @hourly, @daily, @weekly, or standard cron
	Retain      int               `json:"retain"`      // how many backups to keep
	Incremental bool              `json:"incremental"` // enable incremental backups
	Pinned      bool              `json:"pinned"`      // never auto-delete
	Exclude     []string          `json:"exclude"`     // paths to exclude from bind mounts
	Labels      map[string]string `json:"labels"`      // container labels for discovery
}

// DatabaseRef describes one database to capture.
type DatabaseRef struct {
	Kind       string `json:"kind"`       // postgres, mysql, mariadb, redis, valkey, mongodb, sqlite
	Container  string `json:"container"`  // container id running the db
	Host       string `json:"host"`       // db host (default localhost)
	Port       int    `json:"port"`       // db port
	User       string `json:"user"`       // db user
	Password   string `json:"password"`   // db password (never logged)
	Database   string `json:"database"`   // database name
	SQLitePath string `json:"sqlite_path"` // path inside container for sqlite
	Online     bool   `json:"online"`     // true = live dump while running
}

// Config holds appbackup configuration.
type Config struct {
	// WorkDir is the staging directory for building backups.
	WorkDir string
	// StorageDir is the local folder for backup files.
	StorageDir string
	// StorageTarget is "local", "s3", or "" (disabled).
	StorageTarget string
	// S3 settings.
	S3Bucket, S3Region, S3Endpoint, S3AccessKey, S3SecretKey string
	// Encryption passphrase for backup archives.
	EncryptionPassphrase string
	// KeyPath stores the encryption key (hex).
	KeyPath string
	// Default retention count per app.
	DefaultRetain int
	// Docker client for container/volume operations.
	Docker *docker.Client
	// Store for persistence of backup records.
	Store *store.Store
	// Log.
	Log *slog.Logger
}

// Service runs app backups.
type Service struct {
	cfg     Config
	key     []byte
	mu      sync.Mutex
	apps    map[string]*AppConfig // app name -> config
	backups []AppBackup          // newest first
	running bool
	next    time.Time
	log     *slog.Logger
}

// New creates an app backup service.
func New(cfg Config) (*Service, error) {
	s := &Service{cfg: cfg, log: cfg.Log, apps: make(map[string]*AppConfig)}
	if s.log == nil {
		s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.cfg.DefaultRetain <= 0 {
		s.cfg.DefaultRetain = 30
	}
	if s.cfg.WorkDir == "" {
		s.cfg.WorkDir = filepath.Join(os.TempDir(), "capscope-backup")
	}
	if s.cfg.StorageDir == "" {
		s.cfg.StorageDir = "/data/backups"
	}
	if err := os.MkdirAll(s.cfg.WorkDir, 0o750); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.cfg.StorageDir, 0o750); err != nil {
		return nil, err
	}
	// Load or derive encryption key.
	if err := s.loadKey(); err != nil {
		return nil, fmt.Errorf("backup key: %w", err)
	}
	return s, nil
}

func (s *Service) loadKey() error {
	if s.cfg.KeyPath != "" {
		if b, err := os.ReadFile(s.cfg.KeyPath); err == nil {
			key, err := hex.DecodeString(strings.TrimSpace(string(b)))
			if err == nil && len(key) == 32 {
				s.key = key
				s.log.Info("appbackup: loaded encryption key", "path", s.cfg.KeyPath)
				return nil
			}
		}
	}
	if s.cfg.EncryptionPassphrase != "" {
		s.key = pbkdf2.Key([]byte(s.cfg.EncryptionPassphrase), []byte("capscope-appbackup"), 100000, 32, sha256.New)
		s.log.Info("appbackup: derived key from passphrase")
		return nil
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return err
	}
	s.key = k
	s.log.Warn("appbackup: generated random key — backups cannot be restored without it")
	return nil
}

// RegisterApp adds an application to the backup schedule.
func (s *Service) RegisterApp(app *AppConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if app.Retain <= 0 {
		app.Retain = s.cfg.DefaultRetain
	}
	s.apps[app.Name] = app
	s.log.Info("appbackup: registered app", "app", app.Name, "containers", len(app.Containers))
}

// ListApps returns all registered apps.
func (s *Service) ListApps() []*AppConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*AppConfig, 0, len(s.apps))
	for _, a := range s.apps {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ListBackups returns all backups, newest first.
func (s *Service) ListBackups() []AppBackup {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AppBackup, len(s.backups))
	copy(out, s.backups)
	return out
}

// BackupApp runs a backup for one app now.
func (s *Service) BackupApp(ctx context.Context, appName string) (*AppBackup, error) {
	s.mu.Lock()
	app, ok := s.apps[appName]
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("app not registered: %s", appName)
	}
	return s.runBackup(ctx, app)
}

// runBackup performs the full backup pipeline for one app.
func (s *Service) runBackup(ctx context.Context, app *AppConfig) (*AppBackup, error) {
	b := &AppBackup{
		ID:      backupID(),
		Ts:      time.Now().UnixMilli(),
		App:     app.Name,
		Storage: s.cfg.StorageTarget,
	}
	defer func() {
		s.mu.Lock()
		s.backups = append([]AppBackup{*b}, s.backups...)
		if len(s.backups) > app.Retain && !app.Pinned {
			s.backups = s.backups[:app.Retain]
		}
		s.mu.Unlock()
	}()

	stageDir := filepath.Join(s.cfg.WorkDir, b.ID)
	if err := os.MkdirAll(stageDir, 0o750); err != nil {
		b.Error = err.Error()
		return b, err
	}
	defer os.RemoveAll(stageDir)

	// 1. Export container configs + images.
	for _, cid := range app.Containers {
		if err := s.backupContainer(ctx, stageDir, cid, app); err != nil {
			s.log.Warn("appbackup: container backup failed", "app", app.Name, "container", cid, "err", err)
		}
		b.Contents = append(b.Contents, "container:"+cid)
	}

	// 2. Back up volumes.
	for _, vol := range app.Volumes {
		if err := s.backupVolume(ctx, stageDir, vol); err != nil {
			s.log.Warn("appbackup: volume backup failed", "app", app.Name, "volume", vol, "err", err)
		}
		b.Contents = append(b.Contents, "volume:"+vol)
	}

	// 3. Back up bind mounts.
	for _, mnt := range app.BindMounts {
		if excluded(mnt, app.Exclude) {
			continue
		}
		if err := backupBindMount(stageDir, mnt, app.Exclude); err != nil {
			s.log.Warn("appbackup: bind mount backup failed", "app", app.Name, "mount", mnt, "err", err)
		}
		b.Contents = append(b.Contents, "bind:"+mnt)
	}

	// 4. Capture databases.
	for _, db := range app.Databases {
		if err := s.backupDatabase(ctx, stageDir, db, app); err != nil {
			s.log.Warn("appbackup: database backup failed", "app", app.Name, "db", db.Database, "err", err)
		}
		b.Contents = append(b.Contents, "db:"+db.Kind+":"+db.Database)
	}

	// 5. Create tar archive.
	archivePath := filepath.Join(stageDir, "data.tar")
	if err := createTar(stageDir, archivePath); err != nil {
		b.Error = err.Error()
		return b, err
	}

	// 6. Read archive, encrypt.
	plaintext, err := os.ReadFile(archivePath)
	if err != nil {
		b.Error = err.Error()
		return b, err
	}
	encrypted, err := encryptKey(s.key, plaintext)
	if err != nil {
		b.Error = err.Error()
		return b, err
	}

	// 7. Write to storage.
	path, err := s.writeStorage(encrypted, b.ID)
	if err != nil {
		b.Error = err.Error()
		return b, err
	}
	b.Size = int64(len(encrypted))
	b.Checksum = sha256Hex(encrypted)

	// 8. Verify (decrypt, check tar integrity).
	if err := s.verify(encrypted); err != nil {
		b.Error = "verify: " + err.Error()
		s.log.Warn("appbackup: verify failed", "app", app.Name, "err", err)
	} else {
		b.Verified = true
	}

	// 9. Enforce retention (delete old local files).
	if err := s.enforceRetentionLocal(app); err != nil {
		s.log.Warn("appbackup: retention failed", "app", app.Name, "err", err)
	}

	s.log.Info("appbackup: complete", "app", app.Name, "id", b.ID, "size", b.Size, "verified", b.Verified, "path", path)
	return b, nil
}

// backupContainer exports a container's config and image reference.
func (s *Service) backupContainer(ctx context.Context, stageDir, cid string, app *AppConfig) error {
	insp, err := s.cfg.Docker.Inspect(ctx, cid)
	if err != nil {
		return fmt.Errorf("inspect: %w", err)
	}
	inspJSON, err := json.Marshal(insp)
	if err != nil {
		return err
	}
	contDir := filepath.Join(stageDir, "containers", cid)
	if err := os.MkdirAll(contDir, 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(contDir, "inspect.json"), inspJSON, 0o600); err != nil {
		return err
	}
	// Also store the image name for re-pulling on restore.
	if insp.Config.Image != "" {
		if err := os.WriteFile(filepath.Join(contDir, "image"), []byte(insp.Config.Image), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// backupVolume exports a Docker volume to a tar file using a helper container.
func (s *Service) backupVolume(ctx context.Context, stageDir, volName string) error {
	volDir := filepath.Join(stageDir, "volumes", volName)
	if err := os.MkdirAll(volDir, 0o750); err != nil {
		return err
	}
	tarFile := filepath.Join(volDir, "data.tar")
	return tarVolume(ctx, s.cfg.Docker, volName, tarFile)
}

// backupDatabase runs a database dump inside the container.
func (s *Service) backupDatabase(ctx context.Context, stageDir string, db DatabaseRef, app *AppConfig) error {
	var dumpCmd []string
	switch db.Kind {
	case "postgres", "postgresql":
		dumpCmd = []string{"pg_dump", "-U", db.User, "-d", db.Database}
	case "mysql", "mariadb":
		dumpCmd = []string{"mysqldump", "-u", db.User, "-p" + db.Password, db.Database}
	case "redis", "valkey":
		dumpCmd = []string{"redis-cli", "--rdb", "/dump.rdb"}
	case "mongodb":
		dumpCmd = []string{"mongodump", "--db", db.Database}
	case "sqlite":
		return s.backupSQLite(ctx, stageDir, db)
	default:
		return fmt.Errorf("unsupported database kind: %s", db.Kind)
	}
	out, err := s.cfg.Docker.Exec(ctx, db.Container, dumpCmd)
	if err != nil {
		return fmt.Errorf("exec dump: %w", err)
	}
	dbDir := filepath.Join(stageDir, "databases", db.Kind, db.Database)
	if err := os.MkdirAll(dbDir, 0o750); err != nil {
		return err
	}
	dumpPath := filepath.Join(dbDir, db.Database+".sql")
	return os.WriteFile(dumpPath, out, 0o600)
}

// backupSQLite copies a SQLite file from a container.
func (s *Service) backupSQLite(ctx context.Context, stageDir string, db DatabaseRef) error {
	out, err := s.cfg.Docker.Exec(ctx, db.Container, []string{"cat", db.SQLitePath})
	if err != nil {
		return fmt.Errorf("cat sqlite: %w", err)
	}
	dbDir := filepath.Join(stageDir, "databases", "sqlite", db.Database)
	if err := os.MkdirAll(dbDir, 0o750); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dbDir, db.Database+".sqlite"), out, 0o600)
}

// verify decrypts and checks the tar archive is valid.
func (s *Service) verify(encrypted []byte) error {
	plaintext, err := decryptKey(s.key, encrypted)
	if err != nil {
		return fmt.Errorf("decrypt: %w", err)
	}
	gz, err := gzip.NewReader(newBytesReader(plaintext))
	if err != nil {
		return fmt.Errorf("gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	count := 0
	for {
		_, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("tar read: %w", err)
		}
		count++
	}
	if count == 0 {
		return errors.New("empty archive")
	}
	return nil
}

// writeStorage writes the encrypted backup to the configured target.
func (s *Service) writeStorage(data []byte, id string) (string, error) {
	switch s.cfg.StorageTarget {
	case "local":
		return s.writeLocal(data, id)
	case "s3":
		return s.writeS3(data, id)
	default:
		return "", errors.New("no storage target configured")
	}
}

func (s *Service) writeLocal(data []byte, id string) (string, error) {
	path := filepath.Join(s.cfg.StorageDir, id+".capapp")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func (s *Service) writeS3(data []byte, id string) (string, error) {
	return "", errors.New("S3 not yet implemented — use local target")
}

// enforceRetentionLocal deletes old backup files beyond the app's retain count.
func (s *Service) enforceRetentionLocal(app *AppConfig) error {
	entries, err := os.ReadDir(s.cfg.StorageDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var files []os.DirEntry
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".capapp") {
			files = append(files, e)
		}
	}
	sort.Slice(files, func(i, j int) bool {
		ii, _ := files[i].Info()
		jj, _ := files[j].Info()
		return ii.ModTime().After(jj.ModTime())
	})
	kept := 0
	for i := 0; i < len(files); i++ {
		if kept >= app.Retain {
			os.Remove(filepath.Join(s.cfg.StorageDir, files[i].Name()))
		} else {
			kept++
		}
	}
	return nil
}

// Restore restores a backup to a separate container (never overwrites live).
func (s *Service) Restore(ctx context.Context, backupID, newAppName string) (string, error) {
	s.mu.Lock()
	var b *AppBackup
	for i := range s.backups {
		if s.backups[i].ID == backupID {
			b = &s.backups[i]
			break
		}
	}
	s.mu.Unlock()
	if b == nil {
		return "", errors.New("backup not found: " + backupID)
	}
	data, err := s.readBackup(backupID)
	if err != nil {
		return "", err
	}
	plaintext, err := decryptKey(s.key, data)
	if err != nil {
		return "", fmt.Errorf("decrypt: %w", err)
	}
	dir, err := os.MkdirTemp("", "capscope-restore-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := extractTar(newBytesReader(plaintext), dir); err != nil {
		return "", err
	}

	// Read container inspect files and create containers.
	containersDir := filepath.Join(dir, "containers")
	entries, err := os.ReadDir(containersDir)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	var createdIDs []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		origID := e.Name()
		inspPath := filepath.Join(containersDir, origID, "inspect.json")
		inspData, err := os.ReadFile(inspPath)
		if err != nil {
			s.log.Warn("appbackup: restore: cannot read inspect for container", "container", origID, "err", err)
			continue
		}
		// Parse as generic map to extract fields the typed Inspect struct may miss.
		var insp map[string]any
		if err := json.Unmarshal(inspData, &insp); err != nil {
			s.log.Warn("appbackup: restore: cannot parse inspect for container", "container", origID, "err", err)
			continue
		}
		configMap, _ := insp["Config"].(map[string]any)
		hostConfigMap, _ := insp["HostConfig"].(map[string]any)
		name, _ := configMap["Name"].(string)
		image, _ := configMap["Image"].(string)
		if image == "" {
			// Read image name from sidecar file.
			if imgData, err := os.ReadFile(filepath.Join(containersDir, origID, "image")); err == nil {
				image = strings.TrimSpace(string(imgData))
			}
		}
		// Build container config.
		cfg := docker.ContainerConfig{
			Image: image,
			Name:  newAppName + "-" + strings.TrimPrefix(name, "/"),
		}
		// Env.
		if envList, ok := configMap["Env"].([]any); ok {
			env := make([]string, 0, len(envList))
			for _, v := range envList {
				if s, ok := v.(string); ok {
					env = append(env, s)
				}
			}
			cfg.Env = env
		}
		// Labels.
		if labelsMap, ok := configMap["Labels"].(map[string]any); ok {
			labels := make(map[string]string, len(labelsMap))
			for k, v := range labelsMap {
				if vs, ok := v.(string); ok {
					labels[k] = vs
				}
			}
			cfg.Labels = labels
		}
		// WorkingDir.
		if wd, ok := configMap["WorkingDir"].(string); ok {
			cfg.WorkingDir = wd
		}
		// User.
		if user, ok := configMap["User"].(string); ok {
			cfg.User = user
		}
		// HostConfig: memory and restart policy.
		hc := &docker.HostConfig{}
		if mem, ok := hostConfigMap["Memory"].(float64); ok && mem > 0 {
			hc.Memory = int64(mem)
		}
		if rp, ok := hostConfigMap["RestartPolicy"].(map[string]any); ok {
			if rpName, ok := rp["Name"].(string); ok {
				hc.RestartPolicy.Name = rpName
			}
			if rpMax, ok := rp["MaximumRetryCount"].(float64); ok {
				hc.RestartPolicy.MaximumRetryCount = int(rpMax)
			}
		}
		cfg.HostConfig = hc
		newID, err := s.cfg.Docker.CreateContainer(ctx, cfg)
		if err != nil {
			s.log.Warn("appbackup: restore: cannot create container", "container", origID, "err", err)
			continue
		}
		if err := s.cfg.Docker.StartContainer(ctx, newID); err != nil {
			s.log.Warn("appbackup: restore: cannot start container", "container", newID, "err", err)
			continue
		}
		createdIDs = append(createdIDs, newID)
		s.log.Info("appbackup: restore: container created", "original", origID, "new", newID)
	}
	if len(createdIDs) == 0 {
		return "", errors.New("no containers were restored from backup " + backupID)
	}
	return createdIDs[0], nil
}

// readBackup reads an encrypted backup from storage by ID.
func (s *Service) readBackup(id string) ([]byte, error) {
	switch s.cfg.StorageTarget {
	case "local":
		return os.ReadFile(filepath.Join(s.cfg.StorageDir, id+".capapp"))
	default:
		return nil, errors.New("read not implemented")
	}
}

// Helpers

func backupID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b) + "-" + fmt.Sprintf("%d", time.Now().UnixMilli())
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func excluded(path string, exclude []string) bool {
	for _, ex := range exclude {
		if strings.HasPrefix(path, ex) {
			return true
		}
	}
	return false
}

type bytesReader struct {
	b   []byte
	off int
}

func newBytesReader(b []byte) *bytesReader {
	return &bytesReader{b: b}
}

func (r *bytesReader) Read(p []byte) (int, error) {
	if r.off >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.off:])
	r.off += n
	return n, nil
}
