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

// zstdFlight is one build of a copy, shared by all requests for it. Readers
// follow it while it is written, so a cold download starts at once.
type zstdFlight struct {
	started  chan struct{} // Closed once file is set or the build has ended.
	grew     chan struct{} // Closed and replaced when written or finished changes.
	file     *os.File
	written  int64
	waiters  int
	entry    *zstdEntry
	err      error
	finished bool
}

func (f *zstdFlight) signalLocked() {
	close(f.grew)
	f.grew = make(chan struct{})
}

// zstdLease is a reader's hold on a copy: a finished one (entry and file), or
// one still being built (flight).
type zstdLease struct {
	srv    *Server
	entry  *zstdEntry
	file   *os.File
	flight *zstdFlight
	once   sync.Once
}

func (l *zstdLease) Close() {
	l.once.Do(func() {
		if l.file != nil {
			_ = l.file.Close()
		}

		l.srv.zstdCacheMu.Lock()

		var (
			e    = l.entry
			gone bool
		)

		if l.flight != nil {
			e, gone = l.flight.entry, l.srv.leaveFlightLocked(l.flight)
		} else {
			gone = l.srv.unpinZstdLocked(e)
		}
		l.srv.zstdCacheMu.Unlock()

		switch {
		case gone:
			l.srv.deleteZstd(e)
		case e != nil:
			// The mtime carries the last use across a restart. Best effort: a
			// lost update only makes the copy look older.
			now := time.Now()
			_ = os.Chtimes(e.path, now, now)
		}

		l.srv.zstdLeases.Done()
	})
}

// copyTo sends the copy to w, following it when it is still being built.
func (l *zstdLease) copyTo(ctx context.Context, w io.Writer, flush func() error) error {
	if l.flight == nil {
		_, err := io.Copy(w, l.file)

		return err
	}

	var off int64

	buf := make([]byte, narDeadlineChunk)

	for {
		l.srv.zstdCacheMu.Lock()
		written, grew := l.flight.written, l.flight.grew
		finished, buildErr := l.flight.finished, l.flight.err
		l.srv.zstdCacheMu.Unlock()

		// Before every chunk: a failed build must not look complete, nor hold its
		// disk space for a slow reader.
		if buildErr != nil {
			return buildErr
		}

		if off < written {
			n, err := l.flight.file.ReadAt(buf[:min(int64(len(buf)), written-off)], off)
			if n == 0 && err != nil {
				return err
			}

			_, err = w.Write(buf[:n])
			if err != nil {
				return err
			}

			off += int64(n)

			continue
		}

		if finished {
			return nil
		}

		err := flush()
		if err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-grew:
		}
	}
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

// zstdInfo returns the file hash and size of a finished copy.
func (srv *Server) zstdInfo(narHash string) (string, uint64, bool) {
	srv.zstdCacheMu.Lock()
	defer srv.zstdCacheMu.Unlock()

	e := srv.zstdCache[narHash]
	if e == nil {
		return "", 0, false
	}

	return e.fileHash, e.size, true
}

// zstdBusy reports whether a client is better off with the uncompressed NAR: a
// copy would have to queue, might not fit, or could not be written just now.
func (srv *Server) zstdBusy(narHash string, narSize uint64) bool {
	avail := srv.zstdAvail()

	srv.zstdCacheMu.Lock()
	defer srv.zstdCacheMu.Unlock()

	limit := min(srv.zstdCacheLimit, avail)
	pinnedFull := srv.zstdLRU.Len() == 0 && srv.zstdCacheBytes+zstdReservationChunk > limit

	// What reserveZstd could grant after evicting everything.
	room := min(srv.zstdCacheLimit, (avail+srv.zstdCacheBytes)/2)

	return pinnedFull || narSize > room || time.Now().Before(srv.zstdBrokenUntil) ||
		srv.zstdFlights[narHash] == nil && len(srv.zstdFlights) >= cap(srv.zstdSem)
}

// zstdBroken notes that copies cannot be written, so that narinfos offer
// uncompressed NARs until the next try. It returns err.
func (srv *Server) zstdBroken(err error) error {
	if errors.Is(err, errCacheClosed) {
		return err
	}

	slog.Warn("zstd cache: cannot write, offering uncompressed NARs", "for", zstdRetry, "err", err)

	srv.zstdCacheMu.Lock()
	defer srv.zstdCacheMu.Unlock()

	srv.zstdBrokenUntil = time.Now().Add(zstdRetry)

	return err
}

// acquireZstd returns a copy to read, starting a build when there is none. It
// returns as soon as there is something to follow.
func (srv *Server) acquireZstd(ctx context.Context, pi *store.PathInfo) (*zstdLease, error) {
	for range 2 {
		lease, err := srv.zstdLease(ctx, pi)
		if err != nil || lease.flight != nil {
			return lease, err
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
		if narSize(pi.NarSize) > srv.zstdCacheLimit {
			srv.zstdCacheMu.Unlock()

			return nil, errZstdFull
		}

		if len(srv.zstdFlights) >= zstdMaxPending {
			srv.zstdCacheMu.Unlock()

			return nil, errZstdBusy
		}

		flight = &zstdFlight{started: make(chan struct{}), grew: make(chan struct{}), waiters: 1}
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
	case <-flight.started:
	}

	srv.zstdCacheMu.Lock()

	err = ctx.Err()
	if err == nil {
		err = flight.err
	}

	if srv.zstdClosed {
		err = errCacheClosed
	}

	if err != nil {
		gone := srv.leaveFlightLocked(flight)
		srv.zstdCacheMu.Unlock()

		if gone {
			srv.deleteZstd(flight.entry)
		}

		return nil, err
	}

	srv.zstdLeases.Add(1)
	srv.zstdCacheMu.Unlock()

	return &zstdLease{srv: srv, flight: flight}, nil
}

// leaveFlightLocked drops one reader. The last one to leave a finished build
// releases it, and must delete its entry when this reports true. A failed build
// keeps its charge until then: readers hold its file open, so the disk space is
// still in use.
func (srv *Server) leaveFlightLocked(flight *zstdFlight) bool {
	flight.waiters--
	if flight.waiters > 0 || !flight.finished {
		return false
	}

	if flight.file != nil {
		_ = flight.file.Close()
	}

	return flight.entry != nil && srv.unpinZstdLocked(flight.entry)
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
		entry, err = srv.compressToZstdCache(ctx, pi, flight)
		<-srv.zstdSem
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = errZstdBusy
	}

	srv.zstdCacheMu.Lock()

	flight.entry, flight.err, flight.finished = entry, err, true
	if entry != nil {
		entry.pins = 1
	}

	if err == nil {
		srv.zstdCache[pi.NarHash] = entry
	}

	// Off the list now, not when the last reader leaves: slow readers of a
	// finished build must not count as pending builds.
	delete(srv.zstdFlights, pi.NarHash)

	if flight.file == nil {
		close(flight.started)
	}

	flight.signalLocked()

	// The build itself counted as a reader until here.
	gone := srv.leaveFlightLocked(flight)
	srv.zstdCacheMu.Unlock()

	if gone {
		srv.deleteZstd(entry)
	}
}

type zstdWriter struct {
	srv   *Server
	entry *zstdEntry
	file  *os.File

	flight *zstdFlight
}

// zstdCharge is what a copy of size bytes counts against the budget.
func zstdCharge(size uint64) uint64 {
	return (size + zstdReservationChunk - 1) / zstdReservationChunk * zstdReservationChunk
}

func (w *zstdWriter) Write(p []byte) (int, error) {
	charged := zstdCharge(w.entry.size + uint64(len(p)))

	err := w.srv.reserveZstd(w.entry, charged-w.entry.charged)
	if err != nil {
		return 0, w.srv.zstdBroken(err)
	}

	n, err := w.file.Write(p)
	w.entry.size += uint64(n) // #nosec G115 -- Write returns a nonnegative count.

	if err != nil {
		return n, w.srv.zstdBroken(err)
	}

	// Only this goroutine sets the file, so it can look without the lock.
	file := w.flight.file
	if file == nil {
		file, err = os.Open(w.entry.path)
		if err != nil {
			return n, w.srv.zstdBroken(err)
		}
	}

	w.srv.zstdCacheMu.Lock()
	defer w.srv.zstdCacheMu.Unlock()

	// Readers join only once there is a byte to send, so a build that fails
	// before that can still answer with an error status.
	if w.flight.file == nil {
		w.flight.file = file
		close(w.flight.started)
	}

	w.flight.written += int64(n)
	w.flight.signalLocked()

	return n, nil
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

// compressToZstdCache builds the copy. An entry returned with an error is a
// partial one, for the caller to delete.
func (srv *Server) compressToZstdCache(
	ctx context.Context,
	pi *store.PathInfo,
	flight *zstdFlight,
) (*zstdEntry, error) {
	tmp, err := os.CreateTemp(srv.zstdCacheDir, zstdPrefix+"*.tmp")
	if err != nil {
		return nil, srv.zstdBroken(err)
	}
	defer tmp.Close()

	e := &zstdEntry{key: pi.NarHash, path: tmp.Name()}
	hasher := sha256.New()
	writer := &zstdWriter{srv: srv, entry: e, file: tmp, flight: flight}

	enc, err := nixcompress.Encoder(ctx, io.MultiWriter(writer, hasher), compressionZstd, false)
	if err != nil {
		return e, err
	}

	writeErr := nar.Write(enc, filepath.Join(srv.storeRoot, pi.StorePath))

	err = errors.Join(writeErr, enc.Close(), ctx.Err())
	if err != nil {
		return e, err
	}

	err = tmp.Close()
	if err != nil {
		return e, srv.zstdBroken(err)
	}

	e.fileHash = nixbase32.EncodeToString(hasher.Sum(nil))

	path := filepath.Join(srv.zstdCacheDir, e.zstdName())

	err = os.Rename(e.path, path)
	if err != nil {
		return e, srv.zstdBroken(err)
	}

	e.path = path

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
