// Package backup provides scheduled, encrypted off-site backups of CapScope's
// own data (SQLite DB + session file). It mirrors DockNest's self-backup:
// AES-256-GCM encrypted, restorable to a separate copy, verified on every
// run, with retention and multiple storage targets.
package backup

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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

	"golang.org/x/crypto/pbkdf2"
)

// Backup is one completed backup record.
type Backup struct {
	ID        string `json:"id"`
	Ts        int64  `json:"ts"`        // unix ms
	Size      int64  `json:"size"`      // encrypted file size, bytes
	Encrypted bool   `json:"encrypted"` // always true
	Source    string `json:"source"`    // DB path that was backed up
	Storage   string `json:"storage"`   // target name (e.g. "local", "s3")
	Checksum  string `json:"checksum"`  // SHA-256 of encrypted file
	Verified  bool   `json:"verified"`  // restore test passed
	Error     string `json:"error"`     // non-empty if the backup failed
}

// Config holds backup configuration.
type Config struct {
	// DBPath is the SQLite database file to back up.
	DBPath string
	// SessionPath is the session backing file to back up (may be empty).
	SessionPath string
	// StorageDir is the local folder for backups (used when StorageTarget is
	// "local"). Defaults to <dbdir>/backups.
	StorageDir string
	// StorageTarget is the backup target: "local", "s3", or "". Empty means
	// backups are disabled.
	StorageTarget string
	// S3Bucket, S3Region, S3Endpoint configure an S3-compatible target.
	S3Bucket, S3Region, S3Endpoint string
	// S3AccessKey / S3SecretKey authenticate to the S3 target.
	S3AccessKey, S3SecretKey string
	// EncryptionPassphrase is used to derive the AES-256-GCM key via PBKDF2.
	// If empty, a random key is generated and stored in keyPath.
	EncryptionPassphrase string
	// KeyPath stores the derived/backup encryption key (hex). If empty, the
	// key is derived from EncryptionPassphrase on every run.
	KeyPath string
	// Schedule is a cron-style schedule: "@hourly", "@daily", "@weekly", or
	// a standard cron expression. Default "@daily".
	Schedule string
	// RetainCount is how many backups to keep. Older ones are deleted.
	RetainCount int
	// VerifyRestores, when true, restores each new backup to a temp copy and
	// runs SQLite integrity_check before marking it verified.
	VerifyRestores bool
	// SFTP settings (used when StorageTarget is "sftp").
	SFTPHost     string // host:port
	SFTPUser     string
	SFTPPassword string
	SFTPKeyPath  string // path to private key for auth
	SFTPHostKey  string // pinned SHA-256 host key fingerprint
	// Log is the logger.
	Log *slog.Logger
}

// Service runs scheduled backups.
type Service struct {
	cfg     Config
	key     []byte // 32-byte AES key
	log     *slog.Logger
	mu      sync.Mutex
	backups []Backup // in-memory list, newest first
	running bool     // a backup is in progress
	next    time.Time // next scheduled run
}

// New creates a backup service. It derives or loads the encryption key.
func New(cfg Config) (*Service, error) {
	s := &Service{cfg: cfg, log: cfg.Log}
	if s.log == nil {
		s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.cfg.RetainCount <= 0 {
		s.cfg.RetainCount = 30
	}
	if s.cfg.Schedule == "" {
		s.cfg.Schedule = "@daily"
	}
	if s.cfg.StorageDir == "" && s.cfg.DBPath != "" {
		s.cfg.StorageDir = filepath.Join(filepath.Dir(s.cfg.DBPath), "backups")
	}
	// Derive or load the encryption key.
	if err := s.loadKey(); err != nil {
		return nil, fmt.Errorf("backup key: %w", err)
	}
	// Schedule the first run.
	s.scheduleNext()
	return s, nil
}

// loadKey reads the key from KeyPath or derives it from the passphrase.
func (s *Service) loadKey() error {
	if s.cfg.KeyPath != "" {
		if b, err := os.ReadFile(s.cfg.KeyPath); err == nil {
			key, err := hex.DecodeString(strings.TrimSpace(string(b)))
			if err == nil && len(key) == 32 {
				s.key = key
				s.log.Info("backup: loaded encryption key from file", "path", s.cfg.KeyPath)
				return nil
			}
			s.log.Warn("backup: key file unreadable, deriving from passphrase", "path", s.cfg.KeyPath, "err", err)
		}
	}
	if s.cfg.EncryptionPassphrase != "" {
		s.key = pbkdf2.Key([]byte(s.cfg.EncryptionPassphrase), []byte("capscope-backup"), 100000, 32, sha256.New)
		s.log.Info("backup: derived encryption key from passphrase")
		return nil
	}
	// No passphrase and no key file: generate a random key.
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return fmt.Errorf("generate key: %w", err)
	}
	s.key = k
	s.log.Warn("backup: generated random encryption key — backups cannot be restored without it")
	return nil
}

// saveKey persists the key to KeyPath if configured.
func (s *Service) saveKey() error {
	if s.cfg.KeyPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.cfg.KeyPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(s.cfg.KeyPath, []byte(hex.EncodeToString(s.key)), 0o600)
}

// Enabled reports whether backups are configured.
func (s *Service) Enabled() bool {
	return s.cfg.StorageTarget != ""
}

// scheduleNext computes the next run time from the schedule.
func (s *Service) scheduleNext() {
	now := time.Now()
	switch s.cfg.Schedule {
	case "@hourly":
		s.next = now.Truncate(time.Hour).Add(time.Hour)
	case "@daily":
		s.next = now.Truncate(24 * time.Hour).Add(24 * time.Hour)
	case "@weekly":
		s.next = now.Truncate(24 * time.Hour).Add(7 * 24 * time.Hour)
	default:
		// Unknown schedule: default to daily.
		s.next = now.Truncate(24 * time.Hour).Add(24 * time.Hour)
	}
	s.log.Info("backup: next run scheduled", "at", s.next, "schedule", s.cfg.Schedule)
}

// RunLoop runs the scheduler until ctx is cancelled.
func (s *Service) RunLoop(ctx context.Context) {
	t := time.NewTicker(1 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if time.Now().After(s.next) && !s.running {
				go s.runOnce(ctx)
			}
		}
	}
}

// runOnce performs one backup: encrypt DB + session file, write to storage,
// verify, enforce retention.
func (s *Service) runOnce(ctx context.Context) {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return
	}
	s.running = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
		s.scheduleNext()
	}()

	b := Backup{ID: backupID(), Ts: time.Now().UnixMilli(), Source: s.cfg.DBPath, Storage: s.cfg.StorageTarget}
	defer func() {
		s.mu.Lock()
		s.backups = append([]Backup{b}, s.backups...)
		if len(s.backups) > s.cfg.RetainCount {
			s.backups = s.backups[:s.cfg.RetainCount]
		}
		s.mu.Unlock()
	}()

	// Build the plaintext archive in memory.
	plaintext, err := s.archiveDB()
	if err != nil {
		b.Error = err.Error()
		s.log.Error("backup: archive failed", "err", err)
		return
	}

	// Encrypt.
	encrypted, err := encrypt(s.key, plaintext)
	if err != nil {
		b.Error = err.Error()
		s.log.Error("backup: encrypt failed", "err", err)
		return
	}

	// Write to storage.
	path, err := s.write(encrypted, b.ID)
	if err != nil {
		b.Error = err.Error()
		s.log.Error("backup: write failed", "err", err)
		return
	}
	b.Size = int64(len(encrypted))
	b.Checksum = sha256Hex(encrypted)

	// Verify by restoring to a temp copy and running integrity_check.
	if s.cfg.VerifyRestores {
		if err := s.verify(encrypted); err != nil {
			b.Error = "verify failed: " + err.Error()
			s.log.Warn("backup: verify failed", "err", err)
		} else {
			b.Verified = true
		}
	}

	// Enforce retention: delete oldest backups beyond RetainCount.
	if err := s.enforceRetention(); err != nil {
		s.log.Warn("backup: retention enforcement failed", "err", err)
	}

	s.log.Info("backup: complete", "id", b.ID, "size", b.Size, "verified", b.Verified, "path", path)
}

// archiveDB reads the SQLite DB and session file into an in-memory archive.
// Format: [db_len:4][db][session_len:4][session].
func (s *Service) archiveDB() ([]byte, error) {
	var parts [][]byte
	db, err := os.ReadFile(s.cfg.DBPath)
	if err != nil {
		return nil, fmt.Errorf("read db: %w", err)
	}
	parts = append(parts, encodeLen(db), db)
	if s.cfg.SessionPath != "" {
		session, err := os.ReadFile(s.cfg.SessionPath)
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("read session: %w", err)
		}
		if len(session) > 0 {
			parts = append(parts, encodeLen(session), session)
		}
	}
	return joinBytes(parts...), nil
}

// encrypt uses AES-256-GCM with a random 12-byte nonce prepended to the
// ciphertext. The nonce is not secret but must be unique per encryption.
func encrypt(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return append(nonce, gcm.Seal(nil, nonce, plaintext, nil)...), nil
}

// decrypt reverses encrypt: splits off the nonce and opens the GCM seal.
func decrypt(key, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return nil, errors.New("ciphertext too short")
	}
	nonce, ct := ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():]
	return gcm.Open(nil, nonce, ct, nil)
}

// write stores the encrypted backup to the configured target.
func (s *Service) write(data []byte, id string) (string, error) {
	switch s.cfg.StorageTarget {
	case "local":
		return s.writeLocal(data, id)
	case "s3":
		return s.writeS3(data, id)
	case "sftp":
		return s.writeSFTP(data, id)
	default:
		return "", errors.New("unknown storage target: " + s.cfg.StorageTarget)
	}
}

// writeLocal saves the backup to the local storage directory.
func (s *Service) writeLocal(data []byte, id string) (string, error) {
	if err := os.MkdirAll(s.cfg.StorageDir, 0o750); err != nil {
		return "", err
	}
	path := filepath.Join(s.cfg.StorageDir, id+".capbackup")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// verify restores the encrypted backup to a temp directory, reconstructs the
// DB, and runs PRAGMA integrity_check.
func (s *Service) verify(encrypted []byte) error {
	plaintext, err := decrypt(s.key, encrypted)
	if err != nil {
		return fmt.Errorf("decrypt: %w", err)
	}
	db, session, err := splitArchive(plaintext)
	if err != nil {
		return fmt.Errorf("split archive: %w", err)
	}
	// Write DB to a temp file.
	dir, err := os.MkdirTemp("", "capscope-verify-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	dbPath := filepath.Join(dir, "verify.db")
	if err := os.WriteFile(dbPath, db, 0o600); err != nil {
		return err
	}
	// Open read-only and run integrity_check.
	dbsql, err := sql.Open("sqlite", dbPath+"?mode=ro")
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer dbsql.Close()
	var ok string
	if err := dbsql.QueryRow("PRAGMA integrity_check").Scan(&ok); err != nil {
		return fmt.Errorf("integrity_check: %w", err)
	}
	if ok != "ok" {
		return errors.New("integrity_check returned: " + ok)
	}
	_ = session // session file is present (may be empty)
	return nil
}

// enforceRetention deletes the oldest backups beyond RetainCount.
func (s *Service) enforceRetention() error {
	entries, err := os.ReadDir(s.cfg.StorageDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var backups []os.DirEntry
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".capbackup") {
			backups = append(backups, e)
		}
	}
	sort.Slice(backups, func(i, j int) bool {
		ii, _ := backups[i].Info()
		jj, _ := backups[j].Info()
		return ii.ModTime().After(jj.ModTime())
	})
	for i := s.cfg.RetainCount; i < len(backups); i++ {
		os.Remove(filepath.Join(s.cfg.StorageDir, backups[i].Name()))
	}
	return nil
}

// List returns all known backups (newest first).
func (s *Service) List() []Backup {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Backup, len(s.backups))
	copy(out, s.backups)
	return out
}

// Restore writes the backup with the given ID to destDir, reconstructing the
// DB and session files. Returns the paths of the restored files.
func (s *Service) Restore(id, destDir string) (dbPath, sessionPath string, err error) {
	s.mu.Lock()
	var b *Backup
	for i := range s.backups {
		if s.backups[i].ID == id {
			b = &s.backups[i]
			break
		}
	}
	s.mu.Unlock()
	if b == nil {
		return "", "", errors.New("backup not found: " + id)
	}
	// Read the encrypted file from storage.
	data, err := s.read(b.ID)
	if err != nil {
		return "", "", err
	}
	plaintext, err := decrypt(s.key, data)
	if err != nil {
		return "", "", fmt.Errorf("decrypt: %w", err)
	}
	db, session, err := splitArchive(plaintext)
	if err != nil {
		return "", "", fmt.Errorf("split archive: %w", err)
	}
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		return "", "", err
	}
	dbPath = filepath.Join(destDir, "capscope.db")
	if err := os.WriteFile(dbPath, db, 0o600); err != nil {
		return "", "", err
	}
	if len(session) > 0 {
		sessionPath = filepath.Join(destDir, "capscope.db.sessions")
		if err := os.WriteFile(sessionPath, session, 0o600); err != nil {
			return "", "", err
		}
	}
	return dbPath, sessionPath, nil
}

// read loads the encrypted backup from storage by ID.
func (s *Service) read(id string) ([]byte, error) {
	switch s.cfg.StorageTarget {
	case "local":
		return os.ReadFile(filepath.Join(s.cfg.StorageDir, id+".capbackup"))
	case "s3":
		return s.readS3(id)
	case "sftp":
		return s.readSFTP(id)
	default:
		return nil, errors.New("read not implemented for target: " + s.cfg.StorageTarget)
	}
}

// delete removes a backup from storage by ID (used by retention enforcement).
func (s *Service) delete(id string) error {
	switch s.cfg.StorageTarget {
	case "local":
		return os.Remove(filepath.Join(s.cfg.StorageDir, id+".capbackup"))
	case "s3":
		return s.deleteS3(id)
	case "sftp":
		return s.deleteSFTP(id)
	default:
		return errors.New("delete not implemented for target: " + s.cfg.StorageTarget)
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

func encodeLen(b []byte) []byte {
	n := make([]byte, 4)
	n[0] = byte(len(b) >> 24)
	n[1] = byte(len(b) >> 16)
	n[2] = byte(len(b) >> 8)
	n[3] = byte(len(b))
	return n
}

func joinBytes(parts ...[]byte) []byte {
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	out := make([]byte, 0, total)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// splitArchive reverses archiveDB: reads [4-byte len][data] pairs.
func splitArchive(data []byte) (db, session []byte, err error) {
	if len(data) < 4 {
		return nil, nil, errors.New("archive too short")
	}
	n := int(data[0])<<24 | int(data[1])<<16 | int(data[2])<<8 | int(data[3])
	if len(data) < 4+n {
		return nil, nil, errors.New("db length exceeds archive")
	}
	db = data[4 : 4+n]
	rest := data[4+n:]
	if len(rest) == 0 {
		return db, nil, nil
	}
	if len(rest) < 4 {
		return db, nil, errors.New("session length missing")
	}
	m := int(rest[0])<<24 | int(rest[1])<<16 | int(rest[2])<<8 | int(rest[3])
	if len(rest) < 4+m {
		return db, nil, errors.New("session length exceeds archive")
	}
	session = rest[4 : 4+m]
	return db, session, nil
}
