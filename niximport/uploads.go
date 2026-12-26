// Copyright (c) 2026 Kristoffer Dalby
// SPDX-License-Identifier: EUPL-1.2

package niximport

import (
	"os"
	"sync"
)

// Uploads counts the finished uploads of each spool file that no import has used
// yet. Store paths with the same content share one file: every client uploads it,
// then sends its own narinfo, so only the last import may remove it.
type Uploads struct {
	mu     sync.Mutex
	unused map[string]int
}

// Add runs place, which moves a finished upload to path, and counts it. An import
// cannot remove the file in between.
func (u *Uploads) Add(path string, place func() error) error {
	u.mu.Lock()
	defer u.mu.Unlock()

	err := place()
	if err != nil {
		return err
	}

	if u.unused == nil {
		u.unused = make(map[string]int)
	}

	u.unused[path]++

	return nil
}

// Remove deletes the file at path and forgets its uploads.
func (u *Uploads) Remove(path string) error {
	u.mu.Lock()
	defer u.mu.Unlock()

	err := os.Remove(path)
	if err == nil {
		delete(u.unused, path)
	}

	return err
}

// finish ends one import of the file at path. A failed import uses up no upload
// while others remain: its client may retry the narinfo alone, and must not take
// the file from the other paths. What that leaves behind goes to SweepSpool.
func (u *Uploads) finish(path string, verified os.FileInfo, imported bool) {
	if u == nil {
		dropSpool(path, verified)

		return
	}

	u.mu.Lock()
	defer u.mu.Unlock()

	if u.unused[path] > 1 {
		if imported {
			u.unused[path]--
		}

		return
	}

	delete(u.unused, path)
	dropSpool(path, verified)
}
