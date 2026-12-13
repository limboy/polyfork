package main

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
)

func newTestLibrary(t *testing.T, handler http.HandlerFunc) (*Library, *httptest.Server, string) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	l := NewLibrary()
	dir := t.TempDir()
	l.dirOnce.Do(func() { l.dir = dir })
	l.kitTitles = map[string]string{}
	target, _ := url.Parse(server.URL)
	l.client.Transport = updateTestTransport{target, http.DefaultTransport}
	return l, server, dir
}

func TestSearchPaginationCoverageAndCache(t *testing.T) {
	var hits atomic.Int32
	var failPage2 atomic.Bool
	failPage2.Store(true)

	l, _, _ := newTestLibrary(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/api/assets" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		q := r.URL.Query()
		if q.Get("fields") != "compact" || q.Get("free") != "1" {
			t.Fatalf("unexpected query params: %v", q)
		}
		switch strings.ToLower(q.Get("q")) {
		case "the":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total":    4135,
				"coverage": "poor",
				"assets":   []map[string]string{{"id": "child-base"}},
			})
		case "bird":
			page := q.Get("page")
			if page == "1" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"total":    3,
					"coverage": "ok",
					"assets":   []map[string]string{{"id": "owl-base"}, {"id": "crow-base"}},
				})
				return
			}
			if page == "2" {
				if failPage2.Load() {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"total":    3,
					"coverage": "ok",
					"assets":   []map[string]string{{"id": "crow-base"}, {"id": "duck-base"}},
				})
				return
			}
			t.Fatalf("unexpected page %q", page)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ctx := context.Background()

	// Empty query does not touch network.
	ids, err := l.Search(ctx, "   ")
	if err != nil || len(ids) != 0 || hits.Load() != 0 {
		t.Fatalf("empty search: ids=%v err=%v hits=%d", ids, err, hits.Load())
	}

	// Poor coverage returns empty slice and caches it.
	ids, err = l.Search(ctx, "the")
	if err != nil || len(ids) != 0 {
		t.Fatalf("poor coverage search: ids=%v err=%v", ids, err)
	}
	before := hits.Load()
	ids, err = l.Search(ctx, "THE")
	if err != nil || len(ids) != 0 || hits.Load() != before {
		t.Fatalf("cached poor coverage search hit network: ids=%v err=%v hits=%d->%d", ids, err, before, hits.Load())
	}

	// Partial failure on page 2 must return error and NOT poison cache.
	if _, err := l.Search(ctx, "bird"); err == nil {
		t.Fatal("expected error when page 2 fails")
	}

	failPage2.Store(false)
	ids, err = l.Search(ctx, "Bird")
	if err != nil {
		t.Fatalf("Search(Bird): %v", err)
	}
	want := []string{"owl-base", "crow-base", "duck-base"}
	if !slices.Equal(ids, want) {
		t.Fatalf("Search(Bird) = %v, want %v", ids, want)
	}

	// Mutating returned slice must not corrupt cache; second call hits cache.
	ids[0] = "mutated"
	before = hits.Load()
	ids2, err := l.Search(ctx, "bird")
	if err != nil || !slices.Equal(ids2, want) || hits.Load() != before {
		t.Fatalf("cached search: ids=%v err=%v hits=%d->%d", ids2, err, before, hits.Load())
	}
}

func TestConcurrentCatalogSearchPaginationAndLimit(t *testing.T) {
	l, _, _ := newTestLibrary(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("fields") != "compact" {
			t.Fatalf("expected compact fields in search, got %v", q)
		}
		page := q.Get("page")
		switch page {
		case "1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total":  5,
				"assets": []remoteAsset{{ID: "a1", Title: "A1"}, {ID: "a2", Title: "A2"}},
			})
		case "2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total":  5,
				"assets": []remoteAsset{{ID: "a3", Title: "A3"}, {ID: "a4", Title: "A4"}},
			})
		case "3":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total":  5,
				"assets": []remoteAsset{{ID: "a5", Title: "A5"}},
			})
		default:
			t.Fatalf("unexpected page %q", page)
		}
	})

	ctx := context.Background()
	all, err := l.search(ctx, DownloadOptions{})
	if err != nil || len(all) != 5 {
		t.Fatalf("search all: len=%d err=%v", len(all), err)
	}
	for i, want := range []string{"a1", "a2", "a3", "a4", "a5"} {
		if all[i].ID != want {
			t.Fatalf("all[%d].ID = %q, want %q", i, all[i].ID, want)
		}
	}

	limited, err := l.search(ctx, DownloadOptions{Limit: 3})
	if err != nil || len(limited) != 3 {
		t.Fatalf("search limit 3: len=%d err=%v", len(limited), err)
	}
	if limited[2].ID != "a3" {
		t.Fatalf("limited[2].ID = %q, want a3", limited[2].ID)
	}
}

func TestDoWithRetryBehavior(t *testing.T) {
	var transientHits, permanentHits atomic.Int32
	l, _, _ := newTestLibrary(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flaky":
			if transientHits.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, "ok")
		case "/missing":
			permanentHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ctx := context.Background()
	resp, err := l.get(ctx, "https://polyfork.dev/flaky")
	if err != nil {
		t.Fatalf("expected retry to succeed: %v", err)
	}
	resp.Body.Close()
	if transientHits.Load() != 3 {
		t.Fatalf("transient hits = %d, want 3", transientHits.Load())
	}

	if _, err := l.get(ctx, "https://polyfork.dev/missing"); err == nil {
		t.Fatal("expected 404 error")
	}
	if permanentHits.Load() != 1 {
		t.Fatalf("404 should not retry: hits = %d", permanentHits.Load())
	}
}

func TestSyncPersistsMD5SkipsJustSyncedAndAvoidsOrphanThumb(t *testing.T) {
	const modelBytes = "glb-payload-v1"
	const legacyBytes = "legacy-payload"
	modelETag := fmt.Sprintf(`"%x"`, md5.Sum([]byte(modelBytes)))
	legacyETag := fmt.Sprintf(`"%x"`, md5.Sum([]byte(legacyBytes)))

	var headNew, headLegacy atomic.Int32
	l, _, dir := newTestLibrary(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/assets":
			_ = json.NewEncoder(w).Encode(struct {
				Total  int           `json:"total"`
				Assets []remoteAsset `json:"assets"`
			}{
				Total: 2,
				Assets: []remoteAsset{
					{ID: "new-model", Title: "New Model"},
					{ID: "legacy-model", Title: "Legacy Model"},
				},
			})
		case "/cdn/new-model.glb":
			if r.Method == http.MethodHead {
				headNew.Add(1)
			}
			w.Header().Set("ETag", modelETag)
			if r.Method != http.MethodHead {
				fmt.Fprint(w, modelBytes)
			}
		case "/cdn/legacy-model.glb":
			if r.Method == http.MethodHead {
				headLegacy.Add(1)
			}
			w.Header().Set("ETag", legacyETag)
			if r.Method != http.MethodHead {
				fmt.Fprint(w, legacyBytes)
			}
		case "/cdn/broken-new.glb":
			w.WriteHeader(http.StatusNotFound)
		case "/files/new-model/renders/hero.png", "/files/broken-new/renders/hero.png":
			fmt.Fprint(w, "png-bytes")
		case "/anim/clips.json":
			fmt.Fprint(w, "{}")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// Seed one legacy model without MD5/MD5Mod in manifest.
	legacyTime := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	legacyPath := filepath.Join(dir, "legacy-model.glb")
	if err := os.WriteFile(legacyPath, []byte(legacyBytes), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(legacyPath, legacyTime, legacyTime); err != nil {
		t.Fatal(err)
	}
	if err := l.writeManifest(map[string]Asset{
		"legacy-model": {ID: "legacy-model", Title: "Legacy Model", GLB: "legacy-model.glb"},
	}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	u, err := l.CheckUpdates(ctx)
	if err != nil || len(u.New) != 1 || u.New[0].ID != "new-model" {
		t.Fatalf("CheckUpdates: %+v, %v", u, err)
	}

	// Update new-model and a 404 model in one batch.
	n, err := l.Update(ctx, []string{"new-model", "broken-new"}, &mygo.Channel[Progress]{})
	if err != nil || n != 2 {
		t.Fatalf("Update: %d, %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "broken-new.png")); !os.IsNotExist(err) {
		t.Fatalf("orphan thumbnail should be removed for failed new model, got %v", err)
	}

	// Verify manifest stored MD5 and MD5Mod for new-model.
	all, err := l.List()
	if err != nil || len(all) != 2 {
		t.Fatalf("List: %+v, %v", all, err)
	}
	byID := map[string]Asset{}
	for _, a := range all {
		byID[a.ID] = a
	}
	if nm := byID["new-model"]; nm.MD5 == "" || nm.MD5Mod == 0 || nm.Bytes != int64(len(modelBytes)) {
		t.Fatalf("new-model missing persisted hash metadata: %+v", nm)
	}

	// CheckChanged immediately after Update should skip new-model (justSynced)
	// and check legacy-model, persisting legacy-model's MD5/MD5Mod without altering its mtime.
	changed, err := l.CheckChanged(ctx, &mygo.Channel[CheckProgress]{})
	if err != nil || len(changed) != 0 {
		t.Fatalf("CheckChanged: %+v, %v", changed, err)
	}
	if headNew.Load() != 0 {
		t.Fatalf("new-model should be skipped by justSynced, HEAD count=%d", headNew.Load())
	}
	if headLegacy.Load() != 1 {
		t.Fatalf("legacy-model HEAD count=%d, want 1", headLegacy.Load())
	}

	all, _ = l.List()
	for _, a := range all {
		if a.ID == "legacy-model" {
			if a.MD5 == "" || a.MD5Mod == 0 || a.Bytes != int64(len(legacyBytes)) {
				t.Fatalf("CheckChanged did not persist legacy-model hash: %+v", a)
			}
			if a.UpdatedAt != legacyTime.UnixMilli() {
				t.Fatalf("CheckChanged modified legacy-model UpdatedAt: %d != %d", a.UpdatedAt, legacyTime.UnixMilli())
			}
		}
	}

	// Next CheckUpdates clears justSynced, so CheckChanged checks new-model via HEAD,
	// and uses persisted MD5 (clear in-memory sums to prove disk isn't hashed again).
	l.sumMu.Lock()
	l.sums = nil
	l.sumMu.Unlock()

	if _, err := l.CheckUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	changed, err = l.CheckChanged(ctx, &mygo.Channel[CheckProgress]{})
	if err != nil || len(changed) != 0 {
		t.Fatalf("second CheckChanged: %+v, %v", changed, err)
	}
	if headNew.Load() != 1 {
		t.Fatalf("after CheckUpdates, new-model should be checked once: HEAD count=%d", headNew.Load())
	}
	l.sumMu.Lock()
	rehashedCount := len(l.sums)
	l.sumMu.Unlock()
	if rehashedCount != 0 {
		t.Fatalf("expected CheckChanged to reuse persisted MD5 without reading disk, rehashed %d files", rehashedCount)
	}
}
