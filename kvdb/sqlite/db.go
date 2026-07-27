//go:build kvdb_sqlite && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64))

package sqlite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/kvdb/sqlbase"
	_ "modernc.org/sqlite" // Register relevant drivers.
)

const (
	// sqliteOptionPrefix is the string prefix sqlite uses to set various
	// options. This is used in the following format:
	//   * sqliteOptionPrefix || option_name = option_value.
	sqliteOptionPrefix = "_pragma"

	// sqliteTxLockImmediate is a dsn option used to ensure that write
	// transactions are started immediately.
	sqliteTxLockImmediate = "_txlock=immediate"

	// sqliteFormatWAL is the SQLite database header file-format version
	// byte value indicating Write-Ahead Logging (WAL) mode.
	sqliteFormatWAL = 2
)

// sqliteHeaderMagic is the 16-byte magic header prefix of a SQLite 3 database
// file.
var sqliteHeaderMagic = []byte("SQLite format 3\x00")

// pragmaOption holds a key-value pair for a SQLite pragma setting.
type pragmaOption struct {
	name  string
	value string
}

// NewSqliteBackend returns a db object initialized with the passed backend
// config. If a sqlite connection cannot be established, then an error is
// returned.
func NewSqliteBackend(ctx context.Context, cfg *Config, dbPath, fileName,
	prefix string) (walletdb.DB, error) {

	// First, we add a set of mandatory pragma options to the query.
	pragmaOptions := []pragmaOption{
		{
			name: "busy_timeout",
			value: fmt.Sprintf(
				"%d", cfg.BusyTimeout.Milliseconds(),
			),
		},
		{
			name:  "foreign_keys",
			value: "on",
		},
		{
			name:  "journal_mode",
			value: "WAL",
		},
		{
			name:  "auto_vacuum",
			value: "incremental",
		},
	}

	sqliteOptions := make(url.Values)
	for _, option := range pragmaOptions {
		sqliteOptions.Add(
			sqliteOptionPrefix,
			fmt.Sprintf("%v=%v", option.name, option.value),
		)
	}

	// Then we add any user specified pragma options. Note that these can
	// be of the form: "key=value", "key(N)" or "key".
	for _, option := range cfg.PragmaOptions {
		sqliteOptions.Add(sqliteOptionPrefix, option)
	}

	// Construct the DSN which is just the database file name, appended
	// with the series of pragma options as a query URL string. For more
	// details on the formatting here, see the modernc.org/sqlite docs:
	// https://pkg.go.dev/modernc.org/sqlite#Driver.Open.
	dsn := fmt.Sprintf(
		"%v?%v&%v", filepath.Join(dbPath, fileName),
		sqliteOptions.Encode(), sqliteTxLockImmediate,
	)
	sqlCfg := &sqlbase.Config{
		DriverName:      "sqlite",
		Dsn:             dsn,
		Timeout:         cfg.Timeout,
		TableNamePrefix: prefix,
		Quit:            cfg.Quit,
	}

	return sqlbase.NewSqlBackend(ctx, sqlCfg)
}

// newReadOnlySQLBaseConfig builds a read-only sqlbase configuration for
// metadata discovery on an existing SQLite file without applying write-locking
// journal, vacuum, or transaction-lock pragmas.
func newReadOnlySQLBaseConfig(cfg *Config, dbPath, fileName,
	prefix string) (*sqlbase.Config, error) {

	resolvedPath, err := filepath.EvalSymlinks(
		filepath.Join(dbPath, fileName),
	)
	if err != nil {
		return nil, err
	}

	absPath, err := filepath.Abs(resolvedPath)
	if err != nil {
		return nil, err
	}

	uriPath := filepath.ToSlash(absPath)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}

	sqliteOptions := make(url.Values)
	sqliteOptions.Set("mode", "ro")

	// A checkpointed WAL database whose last connection unlinked its -wal
	// sidecar still carries WAL format bytes in its header, causing SQLite
	// mode=ro opens to create -wal/-shm sidecars and fail in read-only
	// directories. Open that stable snapshot with immutable=1 while keeping
	// normal mode=ro whenever a live -wal file exists on disk.
	closedWAL, err := isClosedWALDatabase(absPath)
	if err != nil {
		return nil, err
	}
	if closedWAL {
		sqliteOptions.Set("immutable", "1")
	}

	sqliteOptions.Add(
		sqliteOptionPrefix,
		fmt.Sprintf(
			"busy_timeout=%d", cfg.BusyTimeout.Milliseconds(),
		),
	)

	dsn := (&url.URL{
		Scheme:   "file",
		Path:     uriPath,
		RawQuery: sqliteOptions.Encode(),
	}).String()

	return &sqlbase.Config{
		DriverName:      "sqlite",
		Dsn:             dsn,
		Timeout:         cfg.Timeout,
		TableNamePrefix: prefix,
	}, nil
}

// isClosedWALDatabase reports whether absPath is a SQLite 3 database file
// marked for WAL journal mode with no companion -wal file on disk.
func isClosedWALDatabase(absPath string) (bool, error) {
	_, err := os.Stat(absPath + "-wal")
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}

	f, err := os.Open(absPath)
	if err != nil {
		return false, err
	}
	defer func() {
		_ = f.Close()
	}()

	var hdr [20]byte
	_, err = io.ReadFull(f, hdr[:])
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !bytes.Equal(hdr[:len(sqliteHeaderMagic)], sqliteHeaderMagic) {
		return false, nil
	}

	return hdr[18] == sqliteFormatWAL || hdr[19] == sqliteFormatWAL, nil
}

// HasRootBucket reports whether the SQLite KV table for prefix exists inside
// fileName and contains the given top-level bucket without creating files or
// tables on disk.
func HasRootBucket(ctx context.Context, cfg *Config, dbPath, fileName,
	prefix string, bucketKey []byte) (bool, error) {

	// Check file existence before opening SQLite so probing a fresh node
	// directory never materializes an empty database file on disk.
	_, err := os.Stat(filepath.Join(dbPath, fileName))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	probeCfg, err := newReadOnlySQLBaseConfig(cfg, dbPath, fileName, prefix)
	if err != nil {
		return false, err
	}

	return sqlbase.HasRootBucket(ctx, probeCfg, bucketKey)
}
