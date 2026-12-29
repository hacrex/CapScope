package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// Model the exact schema collision from the v0.6 release and databases
// that have already crossed it. Both need to preserve existing user data.
func TestMigrateReleaseSchemas(t *testing.T) {
	const deploys = 6 // zero-based migration index in current builds
	for _, tc := range []struct {
		name         string
		version      int
		omitDelivery bool
	}{
		{"v0.6", 6, true},
		{"already upgraded without delivery", len(migrations), true},
		{"deploys applied before version bump", 6, false},
		{"current delivery preserved", len(migrations), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "upgrade.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			for i := 0; i < max(tc.version, deploys+1); i++ {
				if tc.omitDelivery && migrations[i] == addAlertDelivery {
					continue
				}
				if _, err := db.ExecContext(t.Context(), migrations[i]); err != nil {
					t.Fatalf("setup migration %d: %v", i, err)
				}
			}
			if _, err := db.ExecContext(t.Context(), fmt.Sprintf(`PRAGMA user_version=%d;
				INSERT INTO deploys(ts,app,version,note) VALUES(1,'web','v1','');
				INSERT INTO alerts(ts,rule,app,kind,message) VALUES(1,'loop','web','restart','before');`, tc.version)); err != nil {
				t.Fatal(err)
			}
			want := ""
			if !tc.omitDelivery {
				want = "sent"
				if _, err := db.ExecContext(t.Context(), "UPDATE alerts SET delivery='sent'"); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for pass := range 2 {
				s, err := Open(path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				var version int
				if err := s.r.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != len(migrations) {
					t.Fatalf("version %d on pass %d, err %v", version, pass, err)
				}
				alerts, err := s.ListAlerts(t.Context(), "web", 10)
				if err != nil || len(alerts) != 1 || alerts[0].Delivery != want || alerts[0].Message != "before" {
					t.Fatalf("alert history after upgrade: %+v %v", alerts, err)
				}
				list, err := s.ListDeploys(t.Context(), "web", 0, 0, 10)
				if err != nil || len(list) != 1 || list[0].Version != "v1" {
					t.Fatalf("deploys after upgrade: %+v %v", list, err)
				}
				if err := s.SetAlertDelivery(alerts[0].ID, "failed"); err != nil {
					t.Fatal(err)
				}
				want = "failed"
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRejectUnknownSchemaBeforeMigration(t *testing.T) {
	for _, version := range []int{-1, len(migrations) + 1} {
		path := filepath.Join(t.TempDir(), "unsupported.db")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if _, err := db.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version=%d", version)); err != nil {
			t.Fatal(err)
		}
		if s, err := Open(path); err == nil {
			_ = s.Close()
			t.Fatalf("opened unsupported schema %d", version)
		}
		var unchanged, objects int
		if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&unchanged); err != nil || unchanged != version {
			t.Fatalf("unsupported version changed to %d: %v", unchanged, err)
		}
		if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master").Scan(&objects); err != nil || objects != 0 {
			t.Fatalf("unexpected schema changes: %d %v", objects, err)
		}
	}
}
