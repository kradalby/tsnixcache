// Copyright (c) 2026 Kristoffer Dalby
// SPDX-License-Identifier: EUPL-1.2

// Package db persists watcher discoveries and retry state.
package db

//go:generate sqlc generate -f ../sqlc.yaml
//go:generate gofumpt -w ../gen/dbsqlc
//go:generate goimports -w -local github.com/kradalby/tsnixcache ../gen/dbsqlc

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/juanfont/headscale/hscontrol/db/sqliteconfig"
	"github.com/tailscale/squibble"
	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite" // SQLite driver registration.

	"github.com/kradalby/tsnixcache/gcroot"
	"github.com/kradalby/tsnixcache/gen/dbsqlc"
)

//go:embed schema.sql
var currentSchema string

var schema = &squibble.Schema{
	Current:      currentSchema,
	IgnoreTables: []string{"_litestream_seq", "_litestream_lock"},
}

// ErrBusy means another watcher owns this state database.
var ErrBusy = errors.New("db: watcher state is already in use")

var (
	errPrivateDirectory = errors.New("db: state directory must have mode 0700")
	errEmptyState       = errors.New("db: existing state is empty or uninitialized")
	errBadMarker        = errors.New("db: not a first-start marker")
)

// DB owns a private, single-writer watcher database.
type DB struct {
	*dbsqlc.Queries

	// Created distinguishes a new baseline from damaged existing state. It stays
	// true across restarts until Initialize has recorded the baseline.
	Created bool

	sql    *sql.DB
	lock   *os.File
	marker string
}

// Open acquires ownership and applies known schema migrations. Unknown schemas
// and corrupt state are errors; neither may become a fresh discovery baseline.
func Open(ctx context.Context, path string) (_ *DB, retErr error) {
	path, err := preparePath(path)
	if err != nil {
		return nil, err
	}

	// #nosec G304 G703 -- configured path.
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("db: open ownership lock: %w", err)
	}
	defer func() {
		if retErr != nil {
			_ = lock.Close()
		}
	}()

	err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) // #nosec G115 -- OS descriptors fit int.
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return nil, ErrBusy
	}

	if err != nil {
		return nil, fmt.Errorf("db: acquire ownership: %w", err)
	}

	// The marker outlives a first start that stops before Initialize, so the
	// next one does not mistake the unfinished state for damage.
	marker := path + ".init"

	created, err := createState(path, marker)
	if err != nil {
		return nil, err
	}

	// sqliteconfig appends URI parameters without escaping the filesystem path.
	config := sqliteconfig.Default((&url.URL{Path: path}).EscapedPath())
	config.Synchronous = sqliteconfig.SynchronousFull

	uri, err := config.ToURL()
	if err != nil {
		return nil, fmt.Errorf("db: configure state: %w", err)
	}

	sqlDB, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, fmt.Errorf("db: open state: %w", err)
	}

	sqlDB.SetMaxOpenConns(1)

	defer func() {
		if retErr != nil {
			_ = sqlDB.Close()
		}
	}()

	if !created {
		var tables int

		err = sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE name = 'checkpoint'`).Scan(&tables)
		if err != nil {
			return nil, fmt.Errorf("db: inspect existing state: %w", err)
		}

		if tables == 0 {
			return nil, errEmptyState
		}
	}

	err = schema.Apply(ctx, sqlDB)
	if err != nil {
		return nil, fmt.Errorf("db: apply state schema: %w", err)
	}

	d := &DB{Queries: dbsqlc.New(sqlDB), Created: created, sql: sqlDB, lock: lock, marker: marker}

	return d.checkBaseline(ctx)
}

// Initialize records the discovery baseline. From here on, missing state is damage.
func (d *DB) Initialize(ctx context.Context, arg dbsqlc.InitializeParams) error {
	err := d.Queries.Initialize(ctx, arg)
	if err != nil {
		return fmt.Errorf("db: record baseline: %w", err)
	}

	return d.finishCreate()
}

// Close releases ownership only after SQLite has closed its connections.
func (d *DB) Close() error { return errors.Join(d.sql.Close(), d.lock.Close()) }

// Transaction commits a bounded group of queue and checkpoint updates together.
func (d *DB) Transaction(ctx context.Context, update func(*dbsqlc.Queries) error) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin state update: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op.

	err = update(d.WithTx(tx))
	if err != nil {
		return fmt.Errorf("db: update state: %w", err)
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("db: commit state: %w", err)
	}

	return nil
}

// Maintain incrementally reclaims retired queue pages without loading the backlog.
func (d *DB) Maintain(ctx context.Context) error {
	_, err := d.sql.ExecContext(ctx, `PRAGMA incremental_vacuum(256)`)
	if err != nil {
		return fmt.Errorf("db: reclaim state pages: %w", err)
	}

	return nil
}

// checkBaseline finds out whether the first start was finished. It removes a
// marker left by a stop between recording the baseline and finishCreate.
func (d *DB) checkBaseline(ctx context.Context) (*DB, error) {
	_, err := d.Checkpoint(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		// Nothing deletes the checkpoint, so without one and without pending
		// work no baseline was ever recorded. Older versions left no marker.
		pending, err := d.CountPending(ctx)
		if err != nil {
			return nil, fmt.Errorf("db: inspect baseline: %w", err)
		}

		d.Created = d.Created || pending == 0

		return d, nil
	}

	if err != nil {
		return nil, fmt.Errorf("db: inspect baseline: %w", err)
	}

	if d.Created {
		err = d.finishCreate()
		if err != nil {
			return nil, err
		}
	}

	return d, nil
}

func (d *DB) finishCreate() error {
	err := os.Remove(d.marker)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("db: finish creating state: %w", err)
	}

	d.Created = false

	return nil
}

func preparePath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("db: absolute path: %w", err)
	}

	err = os.MkdirAll(filepath.Dir(path), 0o700) // #nosec G703 -- configured state directory.
	if err != nil {
		return "", fmt.Errorf("db: state directory: %w", err)
	}

	info, err := os.Stat(filepath.Dir(path)) // #nosec G703 -- configured state directory.
	if err != nil {
		return "", fmt.Errorf("db: inspect state directory: %w", err)
	}

	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%w: %s is mode %#o", errPrivateDirectory, filepath.Dir(path), info.Mode().Perm())
	}

	return path, nil
}

// createMarker reaches the disk before the state does, or a power loss could keep
// an empty state without it.
func createMarker(marker string) error {
	// #nosec G304 G703 -- configured path.
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}

	err = errors.Join(f.Sync(), f.Close())
	if err != nil {
		return err
	}

	return gcroot.SyncDir(filepath.Dir(marker))
}

func createState(path, marker string) (bool, error) {
	_, err := os.Lstat(path) // #nosec G703 -- configured path.
	if errors.Is(err, os.ErrNotExist) {
		err = createMarker(marker)
	}

	if err != nil {
		return false, fmt.Errorf("db: create state: %w", err)
	}

	info, err := os.Lstat(marker) // #nosec G703 -- configured path.
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("db: create state: %w", err)
	}

	created := err == nil
	if created && (!info.Mode().IsRegular() || info.Size() != 0) {
		return false, fmt.Errorf("%w: %s", errBadMarker, marker)
	}

	// SQLite otherwise creates files using the process umask.
	// #nosec G304 G703 -- configured path.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return false, fmt.Errorf("db: create state: %w", err)
	}

	info, err = f.Stat()
	if err != nil || !created && info.Size() == 0 {
		_ = f.Close()

		return false, errors.Join(errEmptyState, err)
	}

	err = f.Chmod(0o600)

	closeErr := f.Close()

	err = errors.Join(err, closeErr)
	if err != nil {
		return false, fmt.Errorf("db: secure state: %w", err)
	}

	return created, nil
}
