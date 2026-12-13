package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

const apiBase = "https://polyfork.dev/api"

// Rigged characters ship without clips; the site plays these shared Mixamo
// clips on any skeleton with Mixamo bone names.
const (
	clipsURL  = "https://polyfork.dev/anim/clips.json"
	clipsFile = "clips.json"
)

// Library downloads free Polyfork assets and keeps them in a folder with a
// manifest.json that lists them.
type Library struct {
	dirOnce sync.Once
	dir     string
	mu      sync.Mutex
	client  *http.Client

	kitMu     sync.Mutex
	kitTitles map[string]string

	remoteMu   sync.Mutex
	remote     map[string]remoteAsset // the catalogue as CheckUpdates last read it
	justSynced map[string]int64       // asset ID -> GLB modtime UnixNano written by fetchMany

	searchMu    sync.Mutex
	searchCache map[string]searchCacheEntry

	sumMu sync.Mutex
	sums  map[string]fileSum
}

type searchCacheEntry struct {
	ids []string
	at  time.Time
}

const (
	catalogWorkers    = 8
	searchPageWorkers = 6
	maxSearchPages    = 10
	fetchWorkers      = 12
	searchCacheTTL    = 5 * time.Minute
	searchCacheMax    = 128
)

// NewLibrary returns a library stored in the app's user data folder.
func NewLibrary() *Library {
	var transport http.RoundTripper
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr := base.Clone()
		tr.MaxIdleConns = 128
		tr.MaxIdleConnsPerHost = 64
		tr.MaxConnsPerHost = 64
		tr.ForceAttemptHTTP2 = true
		transport = tr
	}
	return &Library{
		client: &http.Client{
			Timeout:   2 * time.Minute,
			Transport: transport,
		},
	}
}

// Asset is a downloaded model.
type Asset struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Class     string `json:"class,omitempty"`
	Kit       string `json:"kit,omitempty"`
	KitTitle  string `json:"kit_title,omitempty"`
	Triangles int    `json:"triangles,omitempty"`
	Size      *Size  `json:"size_m,omitempty"`
	Rigged    bool   `json:"rigged,omitempty"`
	Page      string `json:"page,omitempty"`
	GLB       string `json:"glb"`
	Thumb     string `json:"thumb,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	MD5    string `json:"md5,omitempty"`
	MD5Mod int64  `json:"md5_mod,omitempty"`
	// UpdatedAt is the local GLB's modification time in Unix milliseconds.
	UpdatedAt int64 `json:"updated_at,omitempty"`
	// Meta is the version of the metadata above; entries below metaVersion
	// are brought up to date by Refresh.
	Meta int `json:"meta,omitempty"`
}

const metaVersion = 1

// Size is an asset's bounding box in metres.
type Size struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	Z float64 `json:"z"`
}

// Kit is a Polyfork kit: a set of assets that share a palette and scale.
type Kit struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Parts  int    `json:"parts"`
}

// DownloadOptions selects which assets to download. At least one field
// must be set; All selects the whole free catalogue.
type DownloadOptions struct {
	All   bool   `json:"all,omitempty"`
	Kit   string `json:"kit,omitempty"`
	Query string `json:"query,omitempty"`
	Class string `json:"class,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

// Progress reports a download in progress.
type Progress struct {
	Done   int    `json:"done"`
	Total  int    `json:"total"`
	ID     string `json:"id,omitempty"`
	Title  string `json:"title,omitempty"`
	Error  string `json:"error,omitempty"`
	Cached bool   `json:"cached,omitempty"`
	// Skipped means the source GLB is no longer available (HTTP 404/410).
	Skipped bool `json:"skipped,omitempty"`
}

// Folder returns the folder the models are stored in.
// It is resolved on first use, so that `mygo generate`, which runs main to
// read the bindings, creates no folder.
func (l *Library) Folder() string {
	l.dirOnce.Do(func() {
		base, err := mygo.App.Path(mygo.PathUserData)
		if err != nil {
			log.Fatal(err)
		}
		l.dir = filepath.Join(base, "models")
		if err := os.MkdirAll(l.dir, 0o755); err != nil {
			log.Fatal(err)
		}
	})
	return l.dir
}

// Clips downloads the shared character clips into the library, unless they
// are there already, and returns the file's name in it.
func (l *Library) Clips(ctx context.Context) (string, error) {
	if _, err := l.fetchFile(ctx, clipsURL, clipsFile, false); err != nil {
		return "", err
	}
	return clipsFile, nil
}

// OpenFolder shows the models folder in Finder.
func (l *Library) OpenFolder() error { return mygo.Shell.OpenPath(l.Folder()) }

// OpenPage opens an asset's page on polyfork.dev in the browser.
func (l *Library) OpenPage(id string) error {
	return mygo.Shell.OpenExternal("https://polyfork.dev/asset/" + url.PathEscape(id))
}

// List returns the downloaded models, sorted by title.
func (l *Library) List() ([]Asset, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	all, err := l.readManifest()
	if err != nil {
		return nil, err
	}
	// File times also cover libraries downloaded before update times were
	// exposed. Cached downloads and metadata refreshes leave these unchanged.
	for i := range all {
		if fi, err := os.Stat(filepath.Join(l.Folder(), all[i].GLB)); err == nil && !fi.IsDir() {
			all[i].UpdatedAt = fi.ModTime().UnixMilli()
		}
	}
	return all, nil
}

// Kits returns the kits on polyfork.dev.
func (l *Library) Kits(ctx context.Context) ([]Kit, error) {
	var res struct {
		Kits []struct {
			ID             string `json:"id"`
			Title          string `json:"title"`
			Status         string `json:"status"`
			PartsPublished int    `json:"parts_published"`
		} `json:"kits"`
	}
	if err := l.getJSON(ctx, apiBase+"/kits", &res); err != nil {
		return nil, err
	}
	kits := make([]Kit, len(res.Kits))
	for i, k := range res.Kits {
		kits[i] = Kit{ID: k.ID, Title: k.Title, Status: k.Status, Parts: k.PartsPublished}
	}
	slices.SortFunc(kits, func(a, b Kit) int { return strings.Compare(a.Title, b.Title) })
	return kits, nil
}

// Download fetches the assets opts selects, sending progress as each one
// finishes, and returns how many are now in the library.
func (l *Library) Download(ctx context.Context, opts DownloadOptions, progress *mygo.Channel[Progress]) (int, error) {
	if !opts.All && opts.Kit == "" && opts.Query == "" && opts.Class == "" && opts.Limit <= 0 {
		return 0, errors.New("choose a kit, a search, a class or a limit, or download everything")
	}
	if opts.All {
		opts = DownloadOptions{All: true}
	}
	remote, err := l.search(ctx, opts)
	if err != nil {
		return 0, err
	}
	if len(remote) == 0 {
		return 0, errors.New("no assets match")
	}

	return l.fetchMany(ctx, remote, false, progress)
}

// fetchMany downloads remote with a few workers, sending progress as each
// one finishes, records them in the manifest and returns how many models
// the library has. force downloads files that are there already.
func (l *Library) fetchMany(ctx context.Context, remote []remoteAsset, force bool, progress *mygo.Channel[Progress]) (int, error) {
	titles := l.kitNames(ctx)
	var (
		sendMu sync.Mutex
		done   int
		got    []Asset
		synced = map[string]int64{}
		wg     sync.WaitGroup
		jobs   = make(chan remoteAsset)
	)
	progress.Send(Progress{Total: len(remote)})
	for range fetchWorkers {
		wg.Go(func() {
			for r := range jobs {
				a, cached, err := l.fetchAsset(ctx, r, titles, force)
				sendMu.Lock()
				done++
				p := Progress{Done: done, Total: len(remote), ID: r.ID, Title: a.Title, Cached: cached}
				if unavailable(err) {
					p.Skipped = true
				} else if err != nil {
					p.Error = err.Error()
				} else {
					got = append(got, a)
					if !cached && a.MD5Mod != 0 {
						synced[a.ID] = a.MD5Mod
					}
				}
				progress.Send(p)
				sendMu.Unlock()
			}
		})
	}
	for _, r := range remote {
		select {
		case jobs <- r:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()

	l.mu.Lock()
	defer l.mu.Unlock()
	all, err := l.readManifest()
	if err != nil {
		return 0, err
	}
	byID := map[string]Asset{}
	for _, a := range all {
		byID[a.ID] = a
	}
	for _, a := range got {
		byID[a.ID] = a
	}
	if err := l.writeManifest(byID); err != nil {
		return 0, err
	}
	if len(synced) > 0 {
		l.remoteMu.Lock()
		if l.justSynced == nil {
			l.justSynced = make(map[string]int64, len(synced))
		}
		maps.Copy(l.justSynced, synced)
		l.remoteMu.Unlock()
	}
	return len(byID), ctx.Err()
}

// Catalog describes the whole free catalogue on polyfork.dev.
type Catalog struct {
	Total int `json:"total"`
	// Bytes estimates the download from the average size of the models
	// already in the library.
	Bytes int64 `json:"bytes"`
}

// Catalog returns how many free assets polyfork.dev has and about how much
// downloading all of them takes.
func (l *Library) Catalog(ctx context.Context) (Catalog, error) {
	var res struct {
		Total int `json:"total"`
	}
	if err := l.getJSON(ctx, apiBase+"/assets?free=1&per_page=1&fields=compact", &res); err != nil {
		return Catalog{}, err
	}
	avg := int64(1 << 20)
	if all, err := l.List(); err == nil {
		var sum, n int64
		for _, a := range all {
			if a.Bytes == 0 {
				continue
			}
			sum += a.Bytes
			n++
			if a.Thumb != "" {
				if fi, err := os.Stat(filepath.Join(l.Folder(), a.Thumb)); err == nil {
					sum += fi.Size()
				}
			}
		}
		if n > 0 {
			avg = sum / n
		}
	}
	return Catalog{Total: res.Total, Bytes: avg * int64(res.Total)}, nil
}

// Refresh fetches the metadata of downloaded models whose entries are older
// than this version of the app, and returns how many it updated.
func (l *Library) Refresh(ctx context.Context) (int, error) {
	l.mu.Lock()
	all, err := l.readManifest()
	l.mu.Unlock()
	if err != nil {
		return 0, err
	}
	var stale []Asset
	for _, a := range all {
		if a.Meta < metaVersion {
			stale = append(stale, a)
		}
	}
	if len(stale) == 0 {
		return 0, nil
	}
	titles := l.kitNames(ctx)
	fresh := make([]Asset, len(stale))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, a := range stale {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			var r remoteAsset
			if err := l.getJSON(ctx, apiBase+"/assets/"+url.PathEscape(a.ID), &r); err != nil || r.ID != a.ID {
				return
			}
			n := r.asset(titles)
			n.GLB, n.Thumb, n.Bytes, n.MD5, n.MD5Mod = a.GLB, a.Thumb, a.Bytes, a.MD5, a.MD5Mod
			if n.Bytes == 0 {
				if fi, err := os.Stat(filepath.Join(l.Folder(), a.GLB)); err == nil {
					n.Bytes = fi.Size()
				}
			}
			fresh[i] = n
		})
	}
	wg.Wait()

	l.mu.Lock()
	defer l.mu.Unlock()
	all, err = l.readManifest()
	if err != nil {
		return 0, err
	}
	byID := map[string]Asset{}
	for _, a := range all {
		byID[a.ID] = a
	}
	updated := 0
	for _, n := range fresh {
		if _, ok := byID[n.ID]; ok && n.ID != "" {
			byID[n.ID] = n
			updated++
		}
	}
	return updated, l.writeManifest(byID)
}

// kitNames maps kit ids to their titles, fetched once; it is empty when the
// kits cannot be read.
func (l *Library) kitNames(ctx context.Context) map[string]string {
	l.kitMu.Lock()
	defer l.kitMu.Unlock()
	if l.kitTitles == nil {
		kits, err := l.Kits(ctx)
		if err != nil {
			return map[string]string{}
		}
		l.kitTitles = map[string]string{}
		for _, k := range kits {
			l.kitTitles[k.ID] = k.Title
		}
	}
	return l.kitTitles
}

// Remove deletes a downloaded model.
func (l *Library) Remove(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	all, err := l.readManifest()
	if err != nil {
		return err
	}
	byID := map[string]Asset{}
	for _, a := range all {
		if a.ID == id {
			os.Remove(filepath.Join(l.Folder(), a.GLB))
			if a.Thumb != "" {
				os.Remove(filepath.Join(l.Folder(), a.Thumb))
			}
			continue
		}
		byID[a.ID] = a
	}
	return l.writeManifest(byID)
}

type remoteAsset struct {
	needsDetails bool

	ID        string `json:"id"`
	Title     string `json:"title"`
	Class     string `json:"class"`
	Kit       string `json:"kit"`
	Triangles int    `json:"triangles"`
	Size      *Size  `json:"size_m"`
	HasRig    bool   `json:"has_rig"`
	Page      string `json:"page"`
	Thumbnail string `json:"thumbnail"`
	Download  struct {
		GLB string `json:"glb"`
	} `json:"download"`
}

func (l *Library) searchPage(ctx context.Context, opts DownloadOptions, page int) (int, []remoteAsset, error) {
	q := url.Values{"free": {"1"}, "fields": {"compact"}, "per_page": {"100"}, "page": {fmt.Sprint(page)}}
	if opts.Kit != "" {
		q.Set("kit", opts.Kit)
	}
	if opts.Query != "" {
		q.Set("q", opts.Query)
	}
	if opts.Class != "" {
		q.Set("class", opts.Class)
	}
	var res struct {
		Total  int           `json:"total"`
		Assets []remoteAsset `json:"assets"`
	}
	if err := l.getJSON(ctx, apiBase+"/assets?"+q.Encode(), &res); err != nil {
		return 0, nil, err
	}
	return res.Total, res.Assets, nil
}

func (l *Library) search(ctx context.Context, opts DownloadOptions) ([]remoteAsset, error) {
	total, first, err := l.searchPage(ctx, opts, 1)
	if err != nil {
		return nil, err
	}
	if len(first) == 0 {
		return nil, nil
	}
	target := total
	if opts.Limit > 0 && (target == 0 || opts.Limit < target) {
		target = opts.Limit
	}
	if len(first) >= target {
		return dedupRemoteAssets([][]remoteAsset{first}, opts.Limit), nil
	}

	perPage := len(first)
	pages := (target + perPage - 1) / perPage
	byPage := make([][]remoteAsset, pages)
	byPage[0] = first

	pctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg      sync.WaitGroup
		errMu   sync.Mutex
		firstEr error
		jobs    = make(chan int)
	)
	workers := min(catalogWorkers, pages-1)
	for range workers {
		wg.Go(func() {
			for page := range jobs {
				if pctx.Err() != nil {
					continue
				}
				_, assets, err := l.searchPage(pctx, opts, page)
				if err != nil {
					errMu.Lock()
					if firstEr == nil {
						firstEr = err
						cancel()
					}
					errMu.Unlock()
					continue
				}
				byPage[page-1] = assets
			}
		})
	}
	for page := 2; page <= pages; page++ {
		select {
		case jobs <- page:
		case <-pctx.Done():
		}
		if pctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	if firstEr != nil {
		return nil, firstEr
	}
	return dedupRemoteAssets(byPage, opts.Limit), nil
}

func dedupRemoteAssets(byPage [][]remoteAsset, limit int) []remoteAsset {
	seen := map[string]struct{}{}
	var all []remoteAsset
	for _, assets := range byPage {
		for _, r := range assets {
			if _, ok := seen[r.ID]; ok {
				continue
			}
			seen[r.ID] = struct{}{}
			all = append(all, r)
			if limit > 0 && len(all) >= limit {
				return all
			}
		}
	}
	return all
}

// Search queries polyfork.dev's catalogue and returns matching free asset IDs
// in relevance order. Queries with poor search coverage return an empty slice.
func (l *Library) Search(ctx context.Context, query string) ([]string, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []string{}, nil
	}
	key := strings.ToLower(q)
	if ids, ok := l.cachedSearch(key); ok {
		return ids, nil
	}

	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	total, coverage, first, err := l.searchQueryPage(sctx, q, 1)
	if err != nil {
		return nil, err
	}
	if coverage == "poor" || len(first) == 0 {
		l.storeSearch(key, []string{})
		return []string{}, nil
	}

	perPage := len(first)
	pages := (total + perPage - 1) / perPage
	if pages < 1 {
		pages = 1
	}
	pages = min(maxSearchPages, pages)
	byPage := make([][]string, pages)
	byPage[0] = first

	if pages > 1 {
		pctx, pcancel := context.WithCancel(sctx)
		defer pcancel()
		var (
			wg      sync.WaitGroup
			errMu   sync.Mutex
			firstEr error
			jobs    = make(chan int)
		)
		workers := min(searchPageWorkers, pages-1)
		for range workers {
			wg.Go(func() {
				for page := range jobs {
					if pctx.Err() != nil {
						continue
					}
					_, _, ids, err := l.searchQueryPage(pctx, q, page)
					if err != nil {
						errMu.Lock()
						if firstEr == nil {
							firstEr = err
							pcancel()
						}
						errMu.Unlock()
						continue
					}
					byPage[page-1] = ids
				}
			})
		}
		for page := 2; page <= pages; page++ {
			select {
			case jobs <- page:
			case <-pctx.Done():
			}
			if pctx.Err() != nil {
				break
			}
		}
		close(jobs)
		wg.Wait()
		if firstEr != nil {
			return nil, firstEr
		}
	}

	seen := map[string]struct{}{}
	ids := make([]string, 0, len(first))
	for _, pageIDs := range byPage {
		for _, id := range pageIDs {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	l.storeSearch(key, ids)
	return slices.Clone(ids), nil
}

func (l *Library) searchQueryPage(ctx context.Context, query string, page int) (int, string, []string, error) {
	q := url.Values{
		"free":     {"1"},
		"fields":   {"compact"},
		"per_page": {"100"},
		"page":     {fmt.Sprint(page)},
		"q":        {query},
	}
	var res struct {
		Total    int    `json:"total"`
		Coverage string `json:"coverage"`
		Assets   []struct {
			ID string `json:"id"`
		} `json:"assets"`
	}
	if err := l.getJSON(ctx, apiBase+"/assets?"+q.Encode(), &res); err != nil {
		return 0, "", nil, err
	}
	ids := make([]string, len(res.Assets))
	for i, a := range res.Assets {
		ids[i] = a.ID
	}
	return res.Total, res.Coverage, ids, nil
}

func (l *Library) cachedSearch(key string) ([]string, bool) {
	now := time.Now()
	l.searchMu.Lock()
	defer l.searchMu.Unlock()
	if l.searchCache == nil {
		return nil, false
	}
	entry, ok := l.searchCache[key]
	if !ok {
		return nil, false
	}
	if now.Sub(entry.at) > searchCacheTTL {
		delete(l.searchCache, key)
		return nil, false
	}
	if len(entry.ids) == 0 {
		return []string{}, true
	}
	return slices.Clone(entry.ids), true
}

func (l *Library) storeSearch(key string, ids []string) {
	now := time.Now()
	l.searchMu.Lock()
	defer l.searchMu.Unlock()
	if l.searchCache == nil {
		l.searchCache = map[string]searchCacheEntry{}
	}
	if _, exists := l.searchCache[key]; !exists && len(l.searchCache) >= searchCacheMax {
		for k, v := range l.searchCache {
			if now.Sub(v.at) > searchCacheTTL {
				delete(l.searchCache, k)
			}
		}
		if len(l.searchCache) >= searchCacheMax {
			var oldestKey string
			var oldestAt time.Time
			for k, v := range l.searchCache {
				if oldestKey == "" || v.at.Before(oldestAt) {
					oldestKey, oldestAt = k, v.at
				}
			}
			if oldestKey != "" {
				delete(l.searchCache, oldestKey)
			}
		}
	}
	stored := []string{}
	if len(ids) > 0 {
		stored = slices.Clone(ids)
	}
	l.searchCache[key] = searchCacheEntry{ids: stored, at: now}
}

func (r remoteAsset) asset(titles map[string]string) Asset {
	return Asset{
		ID: r.ID, Title: r.Title, Class: r.Class, Kit: r.Kit, KitTitle: titles[r.Kit], Triangles: r.Triangles,
		Size: r.Size, Rigged: r.HasRig, Page: r.Page, GLB: r.ID + ".glb", Meta: metaVersion,
	}
}

func (l *Library) fetchAsset(ctx context.Context, r remoteAsset, titles map[string]string, force bool) (Asset, bool, error) {
	if r.needsDetails {
		var resolved remoteAsset
		if err := l.getJSON(ctx, apiBase+"/assets/"+url.PathEscape(r.ID), &resolved); err != nil {
			return r.asset(titles), false, err
		}
		if resolved.ID != r.ID {
			return r.asset(titles), false, fmt.Errorf("asset %q: catalogue returned %q", r.ID, resolved.ID)
		}
		r = resolved
	}
	glbURL := r.Download.GLB
	if glbURL == "" {
		glbURL = "https://polyfork.dev/cdn/" + url.PathEscape(r.ID) + ".glb"
	}
	thumbURL := r.Thumbnail
	if thumbURL == "" {
		thumbURL = "https://polyfork.dev/files/" + url.PathEscape(r.ID) + "/renders/hero.png"
	}
	a := r.asset(titles)
	var (
		wg          sync.WaitGroup
		cached      bool
		glbSum      string
		err         error
		thumbCached bool
		thumbErr    error
	)
	wg.Go(func() {
		cached, glbSum, err = l.fetchFileHash(ctx, glbURL, a.GLB, force)
	})
	wg.Go(func() {
		thumbCached, _, thumbErr = l.fetchFileHash(ctx, thumbURL, r.ID+".png", force)
	})
	wg.Wait()
	if err != nil {
		if thumbErr == nil && !thumbCached {
			if _, statErr := os.Stat(filepath.Join(l.Folder(), a.GLB)); errors.Is(statErr, os.ErrNotExist) {
				_ = os.Remove(filepath.Join(l.Folder(), r.ID+".png"))
			}
		}
		return a, false, err
	}
	if thumbErr == nil {
		a.Thumb = r.ID + ".png"
	}
	glbPath := filepath.Join(l.Folder(), a.GLB)
	if fi, statErr := os.Stat(glbPath); statErr == nil {
		a.Bytes = fi.Size()
		a.MD5Mod = fi.ModTime().UnixNano()
		if glbSum != "" {
			a.MD5 = glbSum
		} else if sum, md5Err := l.md5(glbPath); md5Err == nil {
			a.MD5 = sum
		}
	}
	return a, cached, nil
}

// fetchFile downloads src to name in the library, unless it is there
// already and force is false.
func (l *Library) fetchFile(ctx context.Context, src, name string, force bool) (cached bool, err error) {
	cached, _, err = l.fetchFileHash(ctx, src, name, force)
	return cached, err
}

func (l *Library) fetchFileHash(ctx context.Context, src, name string, force bool) (cached bool, sum string, err error) {
	dest := filepath.Join(l.Folder(), name)
	if fi, err := os.Stat(dest); err == nil && fi.Size() > 0 && !force {
		return true, "", nil
	}
	resp, err := l.doWithRetry(ctx, http.MethodGet, src)
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()
	tmp := dest + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return false, "", err
	}
	h := md5.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return false, "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return false, "", err
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return false, "", err
	}
	sum = hex.EncodeToString(h.Sum(nil))
	if fi, err := os.Stat(dest); err == nil {
		l.sumMu.Lock()
		if l.sums == nil {
			l.sums = map[string]fileSum{}
		}
		l.sums[dest] = fileSum{fi.Size(), fi.ModTime(), sum}
		l.sumMu.Unlock()
	}
	return false, sum, nil
}

func (l *Library) get(ctx context.Context, u string) (*http.Response, error) {
	return l.doWithRetry(ctx, http.MethodGet, u)
}

func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= http.StatusInternalServerError
}

func (l *Library) doWithRetry(ctx context.Context, method, u string) (*http.Response, error) {
	backoffs := [...]time.Duration{150 * time.Millisecond, 400 * time.Millisecond}
	for attempt := 0; ; attempt++ {
		resp, err := l.do(ctx, method, u)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil || attempt >= len(backoffs) {
			return nil, err
		}
		var status *httpStatusError
		if errors.As(err, &status) && !retryableStatus(status.Code) {
			return nil, err
		}
		timer := time.NewTimer(backoffs[attempt])
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
}

func (l *Library) do(ctx context.Context, method, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "polyfork-local-viewer/1.0")
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &httpStatusError{URL: u, Status: resp.Status, Code: resp.StatusCode}
	}
	return resp, nil
}

type httpStatusError struct {
	URL    string
	Status string
	Code   int
}

func (e *httpStatusError) Error() string { return fmt.Sprintf("%s: %s", e.URL, e.Status) }

// A catalogue entry can outlive its source file. Treat that as unavailable,
// rather than a failed update; other HTTP and filesystem errors stay errors.
func unavailable(err error) bool {
	var status *httpStatusError
	return errors.As(err, &status) && (status.Code == http.StatusNotFound || status.Code == http.StatusGone)
}

func (l *Library) getJSON(ctx context.Context, u string, v any) error {
	resp, err := l.get(ctx, u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(v)
}

func (l *Library) manifestPath() string { return filepath.Join(l.Folder(), "manifest.json") }

// readManifest and writeManifest are called with l.mu held.
func (l *Library) readManifest() ([]Asset, error) {
	b, err := os.ReadFile(l.manifestPath())
	if errors.Is(err, os.ErrNotExist) {
		return []Asset{}, nil
	}
	if err != nil {
		return nil, err
	}
	var all []Asset
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, fmt.Errorf("manifest.json: %w", err)
	}
	return all, nil
}

func (l *Library) writeManifest(byID map[string]Asset) error {
	all := make([]Asset, 0, len(byID))
	for _, a := range byID {
		all = append(all, a)
	}
	slices.SortFunc(all, func(a, b Asset) int {
		return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
	})
	b, err := json.MarshalIndent(all, "", " ")
	if err != nil {
		return err
	}
	tmp := l.manifestPath() + ".part"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, l.manifestPath())
}
