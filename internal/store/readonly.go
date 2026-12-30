package store

import (
	"context"
	"database/sql"
	"net/url"
	"path/filepath"
)

// OpenReadOnly attaches to an existing CapScope database without migrations.
func OpenReadOnly(path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	var legacy int
	if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM pragma_table_info('logs') WHERE name='container'").Scan(&legacy); err != nil {
		_ = db.Close()
		return nil, err
	}
	st := &Store{r: db, w: db}
	st.normalized.Store(legacy == 0)
	return st, nil
}
