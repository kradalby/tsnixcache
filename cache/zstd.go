// Copyright (c) 2026 Kristoffer Dalby
// SPDX-License-Identifier: EUPL-1.2

package cache

import (
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kradalby/tsnixcache/nar"
	"github.com/kradalby/tsnixcache/nixbase32"
	"github.com/kradalby/tsnixcache/nixcompress"
	"github.com/kradalby/tsnixcache/store"
)

const (
	zstdOwnerName        = ".tsnixcache.lock"
	zstdPrefix           = "tsnixcache-zstd-"
	zstdSuffix           = ".nar.zstd"
	zstdReservationChunk = 64 << 10
)

var (
	errZstdFull    = errors.New("cache: compressed cache budget exhausted")
	errCacheClosed = errors.New("cache: server closed")
	errZstdDamaged = errors.New("cache: compressed copy does not match its hash")
)

type zstdEntry struct {
	key, path, fileHash string
	size, charged       uint64
	pins                int
	lastUsed            time.Time
	lru                 *list.Element

	// check verifies the file once. Set only on copies from a previous process.
	check func() error
}

type zstdFlight struct {
	done     chan struct{}
	waiters  int
	entry    *zstdEntry
	err      error
	finished bool
}

type zstdLease struct {
	srv   *Server
	entry *zstdEntry
	file  *os.File
	once  sync.Once
}

func (l *zstdLease) Close() {
	l.once.Do(func() {
		if l.file != nil {
			_ = l.file.Close()

			// The mtime carries the last use across a restart. Best effort: a
			// lost update only makes the copy look older.
			now := time.Now()
			_ = os.Chtimes(l.entry.path, now, now)
		}

		l.srv.zstdCacheMu.Lock()
		gone := l.srv.unpinZstdLocked(l.entry)
		l.srv.zstdCacheMu.Unlock()

		if gone {
			l.srv.deleteZstd(l.entry)
		}

		l.srv.zstdLeases.Done()
	})
}

func (srv *Server) initZstdCache() error {
	err := os.MkdirAll(srv.zstdCacheDir, 0o750) // #nosec G301 -- configured service directory.
	if err != nil {
		return fmt.Errorf("cache: create spool: %w", err)
	}

	f, err := os.OpenFile(filepath.Join(srv.zstdCacheDir, zstdOwnerName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("cache: open ownership lock: %w", err)
	}

	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) // #nosec G115 -- OS descriptor fits int.
	if err != nil {
		_ = f.Close()

		return fmt.Errorf("cache: spool directory already owned: %w", err)
	}

	srv.zstdOwner = f

	err = srv.loadZstdCache()
	if err != nil {
		_ = f.Close()

		return fmt.Errorf("cache: load compressed cache: %w", err)
	}

	srv.zstdCtx, srv.zstdCancel = context.WithCancel(context.Background())

	return nil
}

// zstdName is the filename of a finished copy. It holds all a restart needs to
// offer the copy again without reading it. The random part keeps the late
// deletion of an old copy away from its replacement.
func (e *zstdEntry) zstdName() string {
	return fmt.Sprintf("%s%s-%s-%d-%s%s", zstdPrefix, e.key, e.fileHash, e.size, rand.Text(), zstdSuffix)
}

// parseZstdName reverses zstdName. It rejects builds that never finished.
func parseZstdName(name string) (*zstdEntry, bool) {
	rest, isCopy := strings.CutPrefix(name, zstdPrefix)
	rest, finished := strings.CutSuffix(rest, zstdSuffix)

	parts := strings.Split(rest, "-")
	if !isCopy || !finished || len(parts) != 4 {
		return nil, false
	}

	size, err := strconv.ParseUint(parts[2], 10, 64)
	if err != nil {
		return nil, false
	}

	narHash, isSHA256 := strings.CutPrefix(parts[0], "sha256:")
	if !isSHA256 {
		return nil, false
	}

	for _, hash := range []string{narHash, parts[1]} {
		sum, err := nixbase32.DecodeString(hash)
		if err != nil || len(sum) != sha256.Size {
			return nil, false
		}
	}

	return &zstdEntry{key: parts[0], fileHash: parts[1], size: size, charged: zstdCharge(size)}, true
}

// loadZstdCache takes over the copies a previous process finished and removes
// the rest, or all of them when this one does not serve zstd.
func (srv *Server) loadZstdCache() error {
	files, err := os.ReadDir(srv.zstdCacheDir)
	if err != nil {
		return err
	}

	var loaded []*zstdEntry

	for _, file := range files {
		if !file.Type().IsRegular() || !strings.HasPrefix(file.Name(), zstdPrefix) {
			continue
		}

		path := filepath.Join(srv.zstdCacheDir, file.Name())

		// Copies are not synced to disk, so one renamed just before a power
		// loss can come back short.
		e, ok := parseZstdName(file.Name())

		info, err := file.Info()
		if err != nil {
			return err
		}

		keep := ok && srv.serveCompression == compressionZstd &&
			srv.zstdCache[e.key] == nil && uint64(info.Size()) == e.size // #nosec G115 -- file sizes are nonnegative.
		if !keep {
			err = os.Remove(path)
			if err != nil {
				return err
			}

			continue
		}

		e.path, e.lastUsed = path, info.ModTime()
		e.check = sync.OnceValue(func() error { return checkZstd(e) })
		srv.zstdCache[e.key] = e
		srv.zstdCacheBytes += e.charged
		loaded = append(loaded, e)
	}

	slices.SortFunc(loaded, func(a, b *zstdEntry) int { return a.lastUsed.Compare(b.lastUsed) })

	for _, e := range loaded {
		e.lru = srv.zstdLRU.PushBack(e)
	}

	// Evicts down to the budget, which may have shrunk since.
	return srv.reserveZstd(&zstdEntry{}, 0)
}

// Close cancels builds and waits for readers before releasing directory
// ownership. Finished copies stay for the next process.
func (srv *Server) Close() error {
	srv.zstdCacheMu.Lock()
	if srv.zstdClosed {
		srv.zstdCacheMu.Unlock()
		<-srv.zstdCloseDone

		return srv.zstdCloseErr
	}

	srv.zstdClosed = true
	srv.zstdCancel()
	srv.zstdCacheMu.Unlock()
	_ = srv.zstdGroup.Wait()
	srv.zstdRequests.Wait()
	srv.zstdLeases.Wait()
	srv.zstdCloseErr = srv.zstdOwner.Close()
	close(srv.zstdCloseDone)

	return srv.zstdCloseErr
}

func (srv *Server) pinZstdLocked(e *zstdEntry) *zstdLease {
	if e.lru != nil {
		srv.zstdLRU.Remove(e.lru)
		e.lru = nil
	}

	e.pins++

	srv.zstdLeases.Add(1)

	return &zstdLease{srv: srv, entry: e}
}

// unpinZstdLocked reports whether the caller must delete e: it was discarded, and
// this was its last reader.
func (srv *Server) unpinZstdLocked(e *zstdEntry) bool {
	e.pins--
	if e.pins > 0 {
		return false
	}

	if srv.zstdCache[e.key] != e {
		return true
	}

	e.lastUsed = time.Now()
	e.lru = srv.zstdLRU.PushBack(e)

	return false
}

func (srv *Server) acquireZstd(ctx context.Context, pi *store.PathInfo) (*zstdLease, error) {
	for range 2 {
		lease, err := srv.zstdLease(ctx, pi)
		if err != nil {
			return nil, err
		}

		if lease.entry.check != nil {
			err = lease.entry.check()
		}

		if err == nil {
			lease.file, err = os.Open(lease.entry.path) // #nosec G304 G703 -- cache-owned filename.
			if err == nil {
				return lease, nil
			}

			if !errors.Is(err, os.ErrNotExist) {
				lease.Close()

				return nil, err
			}
		}

		slog.Warn("zstd cache: discard unusable copy", "path", lease.entry.path, "err", err)
		srv.discardZstd(lease.entry)
		lease.Close()
	}

	return nil, errZstdBusy
}

func (srv *Server) zstdLease(ctx context.Context, pi *store.PathInfo) (*zstdLease, error) {
	err := ctx.Err()
	if err != nil {
		return nil, err
	}

	srv.zstdCacheMu.Lock()
	if srv.zstdClosed {
		srv.zstdCacheMu.Unlock()

		return nil, errCacheClosed
	}

	srv.zstdRequests.Add(1)
	defer srv.zstdRequests.Done()

	if e := srv.zstdCache[pi.NarHash]; e != nil {
		lease := srv.pinZstdLocked(e)
		srv.zstdCacheMu.Unlock()

		return lease, nil
	}

	flight := srv.zstdFlights[pi.NarHash]
	if flight == nil {
		if len(srv.zstdFlights) >= 2*cap(srv.zstdSem) {
			srv.zstdCacheMu.Unlock()

			return nil, errZstdBusy
		}

		flight = &zstdFlight{done: make(chan struct{})}
		srv.zstdFlights[pi.NarHash] = flight
		srv.zstdGroup.Go(func() error { //nolint:contextcheck // Shared builds use the server lifetime.
			srv.buildZstdFlight(pi, flight)

			return nil
		})
	}

	flight.waiters++
	srv.zstdCacheMu.Unlock()

	select {
	case <-ctx.Done():
	case <-flight.done:
	}

	srv.zstdCacheMu.Lock()

	err = ctx.Err()
	if err == nil {
		err = flight.err
	}

	if srv.zstdClosed {
		err = errCacheClosed
	}

	var lease *zstdLease
	if err == nil {
		lease = srv.pinZstdLocked(flight.entry)
	}

	gone := false

	flight.waiters--
	if flight.waiters == 0 && flight.finished {
		gone = flight.entry != nil && srv.unpinZstdLocked(flight.entry)

		delete(srv.zstdFlights, pi.NarHash)
	}
	srv.zstdCacheMu.Unlock()

	if gone {
		srv.deleteZstd(flight.entry)
	}

	return lease, err
}

func (srv *Server) buildZstdFlight(pi *store.PathInfo, flight *zstdFlight) {
	ctx, cancel := context.WithTimeout(srv.zstdCtx, importTimeout)
	defer cancel()

	timer := time.NewTimer(zstdWait)
	defer timer.Stop()

	var (
		entry *zstdEntry
		err   error
	)

	select {
	case srv.zstdSem <- struct{}{}:
		entry, err = srv.compressToZstdCache(ctx, pi)
		<-srv.zstdSem
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = errZstdBusy
	}

	srv.zstdCacheMu.Lock()
	defer srv.zstdCacheMu.Unlock()

	flight.entry, flight.err, flight.finished = entry, err, true
	if entry != nil {
		srv.zstdCache[pi.NarHash] = entry
		if flight.waiters > 0 {
			entry.pins = 1
		} else {
			entry.lastUsed = time.Now()
			entry.lru = srv.zstdLRU.PushBack(entry)
		}
	}

	if flight.waiters == 0 {
		delete(srv.zstdFlights, pi.NarHash)
	}

	close(flight.done)
}

func (srv *Server) getOrCreateZstdCache(ctx context.Context, pi *store.PathInfo) (string, string, uint64, error) {
	lease, err := srv.acquireZstd(ctx, pi)
	if err != nil {
		return "", "", 0, err
	}
	defer lease.Close()

	return lease.entry.path, lease.entry.fileHash, lease.entry.size, nil
}

type zstdWriter struct {
	srv   *Server
	entry *zstdEntry
	file  *os.File
}

// zstdCharge is what a copy of size bytes counts against the budget.
func zstdCharge(size uint64) uint64 {
	return (size + zstdReservationChunk - 1) / zstdReservationChunk * zstdReservationChunk
}

func (w *zstdWriter) Write(p []byte) (int, error) {
	charged := zstdCharge(w.entry.size + uint64(len(p)))

	err := w.srv.reserveZstd(w.entry, charged-w.entry.charged)
	if err != nil {
		return 0, err
	}

	n, err := w.file.Write(p)
	w.entry.size += uint64(n) // #nosec G115 -- Write returns a nonnegative count.

	return n, err
}

// reserveZstd charges e for more bytes, evicting idle copies to make room. Free
// disk space counts too: the cache never holds more than it leaves free, so that
// uploads to the same spool still fit.
func (srv *Server) reserveZstd(e *zstdEntry, more uint64) error {
	for {
		limit := min(srv.zstdCacheLimit, srv.zstdAvail())

		srv.zstdCacheMu.Lock()
		if srv.zstdClosed {
			srv.zstdCacheMu.Unlock()

			return errCacheClosed
		}

		if more <= limit && srv.zstdCacheBytes <= limit-more {
			srv.zstdCacheBytes += more
			e.charged += more
			srv.zstdCacheMu.Unlock()

			return nil
		}

		front := srv.zstdLRU.Front()
		if front == nil || more > srv.zstdCacheLimit {
			srv.zstdCacheMu.Unlock()

			return errZstdFull
		}

		victim := front.Value.(*zstdEntry)
		srv.retireZstdLocked(victim)
		srv.zstdCacheMu.Unlock()
		srv.deleteZstd(victim)
	}
}

func (srv *Server) retireZstdLocked(e *zstdEntry) {
	delete(srv.zstdCache, e.key)

	if e.lru != nil {
		srv.zstdLRU.Remove(e.lru)
		e.lru = nil
	}
}

func (srv *Server) deleteZstd(e *zstdEntry) bool {
	err := os.Remove(e.path) // #nosec G703 -- cache-owned filename.

	srv.zstdCacheMu.Lock()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		srv.zstdFailed[e.path] = e
		srv.zstdCacheMu.Unlock()
		slog.Warn("zstd cache: cleanup failed", "path", e.path, "err", err)

		return false
	}

	srv.zstdCacheBytes -= e.charged
	e.charged = 0
	delete(srv.zstdFailed, e.path)
	srv.zstdCacheMu.Unlock()

	return true
}

// discardZstd takes a pinned copy out of use, so that the next request builds a
// new one. The last reader to leave deletes the file.
func (srv *Server) discardZstd(e *zstdEntry) {
	srv.zstdCacheMu.Lock()
	defer srv.zstdCacheMu.Unlock()

	if srv.zstdCache[e.key] == e {
		srv.retireZstdLocked(e)
	}
}

func checkZstd(e *zstdEntry) error {
	f, err := os.Open(e.path)
	if err != nil {
		return err
	}
	defer f.Close()

	hasher := sha256.New()

	_, err = io.Copy(hasher, f)
	if err != nil {
		return err
	}

	if nixbase32.EncodeToString(hasher.Sum(nil)) != e.fileHash {
		return errZstdDamaged
	}

	return nil
}

// SweepZstdCache reclaims idle, unpinned files and retries failed cleanup once.
func (srv *Server) SweepZstdCache(maxIdle time.Duration) int {
	srv.zstdCacheMu.Lock()
	victims := slices.Collect(maps.Values(srv.zstdFailed))
	clear(srv.zstdFailed)

	cutoff := time.Now().Add(-maxIdle)

	for front := srv.zstdLRU.Front(); front != nil; front = srv.zstdLRU.Front() {
		e := front.Value.(*zstdEntry)
		if e.lastUsed.After(cutoff) {
			break
		}

		srv.retireZstdLocked(e)
		victims = append(victims, e)
	}
	srv.zstdCacheMu.Unlock()

	removed := 0

	for _, e := range victims {
		if srv.deleteZstd(e) {
			removed++
		}
	}

	return removed
}

func (srv *Server) compressToZstdCache(ctx context.Context, pi *store.PathInfo) (*zstdEntry, error) {
	tmp, err := os.CreateTemp(srv.zstdCacheDir, zstdPrefix+"*.tmp")
	if err != nil {
		return nil, err
	}

	e := &zstdEntry{key: pi.NarHash, path: tmp.Name()}
	complete := false

	defer func() {
		_ = tmp.Close()

		if !complete {
			srv.deleteZstd(e)
		}
	}()

	hasher := sha256.New()
	writer := &zstdWriter{srv: srv, entry: e, file: tmp}

	enc, err := nixcompress.Encoder(ctx, io.MultiWriter(writer, hasher), compressionZstd, false)
	if err != nil {
		return nil, err
	}

	writeErr := nar.Write(enc, filepath.Join(srv.storeRoot, pi.StorePath))

	err = errors.Join(writeErr, enc.Close(), ctx.Err())
	if err != nil {
		return nil, err
	}

	err = tmp.Close()
	if err != nil {
		return nil, err
	}

	e.fileHash = nixbase32.EncodeToString(hasher.Sum(nil))

	path := filepath.Join(srv.zstdCacheDir, e.zstdName())

	err = os.Rename(e.path, path)
	if err != nil {
		return nil, err
	}

	e.path = path
	complete = true

	return e, nil
}

type narDeadlineWriter struct {
	w       http.ResponseWriter
	timeout time.Duration
}

// Write renews the deadline per narDeadlineChunk: nar.Write flushes a buffer
// several chunks long in one call.
func (w *narDeadlineWriter) Write(p []byte) (int, error) {
	var total int

	for len(p) > 0 {
		err := w.deadline()
		if err != nil {
			return total, err
		}

		n, err := w.w.Write(p[:min(len(p), narDeadlineChunk)])

		total += n
		if err != nil {
			return total, err
		}

		p = p[n:]
	}

	return total, nil
}

// narDeadlineChunk is what one deadline must cover. The deadline is there to
// drop a reader that has stalled, so a reader fails only below one chunk per
// narWriteTimeout: small enough to spare a slow one, large enough that a file
// copy stays a handful of sendfile calls per megabyte.
const narDeadlineChunk = 64 << 10

// ReadFrom retains sendfile while renewing the deadline between bounded transfers.
func (w *narDeadlineWriter) ReadFrom(r io.Reader) (int64, error) {
	// A limit on top of the caller's limit hides the file from sendfile, so
	// bound each chunk by narrowing the caller's own.
	src, limited := r.(*io.LimitedReader)
	if !limited {
		src = &io.LimitedReader{R: r, N: math.MaxInt64}
	}

	var total int64

	for src.N > 0 {
		err := w.deadline()
		if err != nil {
			return total, err
		}

		limit := min(src.N, narDeadlineChunk)
		n, err := readFrom(w.w, &io.LimitedReader{R: src.R, N: limit})

		total += n
		src.N -= n

		if err != nil {
			return total, err
		}

		// Only an empty transfer is the end of the source: sendfile may come
		// back short on some platforms, and stopping there truncates the NAR
		// without an error.
		if n == 0 {
			break
		}
	}

	return total, nil
}

func (w *narDeadlineWriter) deadline() error {
	if w.timeout == 0 {
		return nil
	}

	err := http.NewResponseController(w.w).SetWriteDeadline(time.Now().Add(w.timeout))
	if err != nil {
		return fmt.Errorf("cache: NAR write deadline: %w", err)
	}

	return nil
}

// SetNarWriteTimeoutForTesting permits deterministic transport tests.
func (srv *Server) SetNarWriteTimeoutForTesting(timeout time.Duration) { srv.narWriteTimeout = timeout }
