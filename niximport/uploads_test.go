// Copyright (c) 2026 Kristoffer Dalby
// SPDX-License-Identifier: EUPL-1.2

package niximport_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/kradalby/tsnixcache/cache"
	"github.com/kradalby/tsnixcache/narinfo"
	"github.com/kradalby/tsnixcache/niximport"
)

// Store paths with the same content share one NAR name. Each client uploads the
// NAR once and retries only the narinfo, so no import may remove the file while
// another path still needs it.
func TestPathsWithSameContentImport(t *testing.T) {
	const paths = 4

	niximport.FakeNixStore(t, "")

	data := niximport.BuildNarFor(t, niximport.StoreFixture(t))

	setup := func(t *testing.T) (func(string, []byte) int, string) {
		t.Helper()

		dir := t.TempDir()
		imp := &niximport.Importer{SpoolDir: dir, Uploads: new(niximport.Uploads)}

		srv, err := cache.New(cache.Config{SpoolDir: dir, StoreDir: "/nix/store", ImportFn: imp.Import, Uploads: imp.Uploads})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, srv.Close()) })

		put := func(path string, body []byte) int {
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPut, path, bytes.NewReader(body)))

			return w.Code
		}

		for range paths {
			require.Equal(t, http.StatusOK, put("/"+niximport.TestNarURL, data))
		}

		return put, filepath.Join(dir, "test.nar")
	}

	putInfo := func(put func(string, []byte) int, ni *narinfo.NarInfo) int {
		hash, _, _ := strings.Cut(filepath.Base(ni.StorePath), "-")

		return put("/"+hash+".narinfo", []byte(ni.Marshal()))
	}

	info := func(i int) *narinfo.NarInfo {
		return niximport.NarInfoFor(niximport.SynthStorePath("same-"+strconv.Itoa(i)), niximport.TestNarURL, data)
	}

	t.Run("one after the other", func(t *testing.T) {
		put, spooled := setup(t)

		for i := range paths {
			require.FileExists(t, spooled)
			require.Equal(t, http.StatusOK, putInfo(put, info(i)))
		}

		require.NoFileExists(t, spooled, "the last import removes the file")
	})

	t.Run("at the same time", func(t *testing.T) {
		put, spooled := setup(t)
		codes := make([]int, paths)

		var group errgroup.Group
		for i := range paths {
			group.Go(func() error {
				codes[i] = putInfo(put, info(i))

				return nil
			})
		}

		require.NoError(t, group.Wait())

		for _, code := range codes {
			require.Equal(t, http.StatusOK, code)
		}

		require.NoFileExists(t, spooled)
	})

	t.Run("a failing path retries", func(t *testing.T) {
		put, _ := setup(t)

		bad := info(0)
		bad.NarHash = "sha256:" + strings.Repeat("0", 52)

		for range paths + 1 {
			require.Equal(t, http.StatusInternalServerError, putInfo(put, bad))
		}

		for i := range paths {
			require.Equal(t, http.StatusOK, putInfo(put, info(i)))
		}
	})
}
