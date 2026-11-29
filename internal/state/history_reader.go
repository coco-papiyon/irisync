package state

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// OpenHistory opens an existing controller database without migration or writes.
func OpenHistory(ctx context.Context, path string) (*Store, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(absolute)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("history requires an existing regular database file")
	}
	name := filepath.ToSlash(absolute)
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	dsn := url.URL{Scheme: "file", Path: name, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var id, version int
	if err := db.QueryRowContext(ctx, "SELECT application_id,user_version FROM pragma_application_id(),pragma_user_version()").Scan(&id, &version); err != nil {
		db.Close()
		return nil, err
	}
	if id != applicationID || version != schemaVersion {
		db.Close()
		return nil, errors.New("database does not contain the supported Irisync history schema")
	}
	return &Store{db: db}, nil
}
