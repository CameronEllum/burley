package api

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"burley/internal/vault"
)

const (
	defaultBgScanInterval  = 3 * time.Minute
	defaultHotScanInterval = 5 * time.Second
	defaultBgScanPace      = 15 * time.Millisecond
	cachePersistInterval   = 2 * time.Second
)

type treeSyncProgress struct {
	DirsScanned  int    `json:"dirsScanned"`
	DirsTotal    int    `json:"dirsTotal"`
	FilesScanned int    `json:"filesScanned"`
	CurrentDir   string `json:"currentDir,omitempty"`
	Depth        int    `json:"depth"`
	Canceled     bool   `json:"canceled,omitempty"`
}

type treeDelta struct {
	version uint64
	added   []vault.Entry
	updated []vault.Entry
	removed []string
}

// treeState keeps a progressively populated index of the vault. The scanner
// runs in the background; /api/tree returns the current snapshot with a `done`
// flag so the browser can repaint every second while large folders are walked.
type treeState struct {
	mu           sync.Mutex
	files        []vault.Entry
	filesByDir   map[string][]vault.Entry
	dirsByParent map[string]map[string]struct{}
	filesDirty   bool
	done         bool
	scanning     bool
	err          string
	gen          int
	version      uint64
	deltas       []treeDelta
	cancel       context.CancelFunc
	progress     treeSyncProgress

	bgEnabled       bool
	bgLoopStop      context.CancelFunc
	bgScanStop      context.CancelFunc
	bgInterval      time.Duration
	bgPace          time.Duration
	cacheLoaded     bool
	warmedFromCache bool
	cacheEntries    int
	cacheDirty      bool
	lastPersist     time.Time
	persistMu       sync.Mutex
}

type treeCacheVault interface {
	ReadTreeCache(context.Context) ([]vault.Entry, bool, error)
	WriteTreeCache(context.Context, []vault.Entry) error
	TreeCacheStat() (int64, int64, bool)
}

type treeCacheStats struct {
	Entries   int   `json:"entries"`
	Bytes     int64 `json:"bytes"`
	UpdatedAt int64 `json:"updatedAt"`
}

func (s *server) persistTreeCache(files []vault.Entry) {
	cv, ok := s.vault.(treeCacheVault)
	if !ok {
		return
	}
	snapshot := make([]vault.Entry, len(files))
	copy(snapshot, files)
	s.tree.mu.Lock()
	s.tree.cacheEntries = len(snapshot)
	s.tree.mu.Unlock()
	go func() {
		s.tree.persistMu.Lock()
		defer s.tree.persistMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = cv.WriteTreeCache(ctx, snapshot)
	}()
}

func (s *server) rebuildTreeIndexLocked() {
	byDir := make(map[string][]vault.Entry)
	dirsByParent := make(map[string]map[string]struct{})
	for _, f := range s.tree.files {
		pDir := parentRelDir(f.Path)
		byDir[pDir] = append(byDir[pDir], f)
		// Register ancestor directory edges so pruning deleted subdirs is O(1).
		cur := pDir
		for cur != "" {
			parent := parentRelDir(cur)
			set := dirsByParent[parent]
			if set == nil {
				set = make(map[string]struct{})
				dirsByParent[parent] = set
			}
			if _, exists := set[cur]; exists {
				break
			}
			set[cur] = struct{}{}
			cur = parent
		}
	}
	s.tree.filesByDir = byDir
	s.tree.dirsByParent = dirsByParent
	s.tree.filesDirty = false
}

func (s *server) rebuildFilesSliceLocked() {
	if !s.tree.filesDirty {
		return
	}
	total := 0
	for _, list := range s.tree.filesByDir {
		total += len(list)
	}
	flat := make([]vault.Entry, 0, total)
	for _, list := range s.tree.filesByDir {
		flat = append(flat, list...)
	}
	s.tree.files = flat
	s.tree.filesDirty = false
}

func (s *server) currentTreeCacheStats() *treeCacheStats {
	cv, ok := s.vault.(treeCacheVault)
	if !ok {
		return nil
	}
	size, updatedAt, exists := cv.TreeCacheStat()
	if !exists {
		return nil
	}
	s.tree.mu.Lock()
	entries := s.tree.cacheEntries
	if entries == 0 && s.tree.done {
		entries = len(s.tree.files)
	}
	s.tree.mu.Unlock()
	return &treeCacheStats{
		Entries:   entries,
		Bytes:     size,
		UpdatedAt: updatedAt,
	}
}

type flatFile struct {
	Path    string `json:"path"`
	Name    string `json:"name"`
	ModTime int64  `json:"modTime"`
	Size    int64  `json:"size"`
}

// handleTree returns the current tree snapshot. It waits briefly for the first
// batch when a fresh scan starts, then returns immediately on follow-up polls.
func (s *server) handleTree(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh") == "1"
	startedNow := s.startTreeScan(refresh)

	if !refresh {
		if sinceStr := r.URL.Query().Get("since"); sinceStr != "" {
			if since, err := strconv.ParseUint(sinceStr, 10, 64); err == nil && since != 0 {
				if resp, ok := s.treeSinceResponse(since); ok {
					writeJSON(w, http.StatusOK, resp)
					return
				}
			}
		}
	}

	files, done, scanning, errMsg := s.treeSnapshot()
	if (len(files) == 0 || startedNow) && scanning && !done {
		deadline := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
			files, done, scanning, errMsg = s.treeSnapshot()
			if done || !scanning {
				break
			}
		}
	}

	s.writeTreeSnapshot(w, files, done, scanning, errMsg)
}

func (s *server) treeSinceResponse(since uint64) (map[string]any, bool) {
	s.tree.mu.Lock()
	curVer, delta, status := s.treeDeltaSinceLocked(since)
	if status == "full" {
		s.tree.mu.Unlock()
		return nil, false
	}
	done := s.tree.done
	scanning := s.tree.scanning
	warmed := s.tree.warmedFromCache && !s.tree.done
	var progress *treeSyncProgress
	if scanning || s.tree.progress.Canceled || s.tree.progress.DirsTotal > 0 {
		p := s.tree.progress
		progress = &p
	}
	s.tree.mu.Unlock()

	var payload map[string]any
	if status == "unchanged" {
		payload = map[string]any{
			"unchanged": true,
			"version":   curVer,
			"done":      done,
			"scanning":  scanning,
			"warmed":    warmed,
		}
	} else {
		payload = map[string]any{
			"delta":    true,
			"version":  curVer,
			"added":    toFlatFiles(delta.added),
			"updated":  toFlatFiles(delta.updated),
			"removed":  delta.removed,
			"done":     done,
			"scanning": scanning,
			"warmed":   warmed,
		}
	}
	if progress != nil {
		payload["progress"] = progress
	}
	if stats := s.currentTreeCacheStats(); stats != nil {
		payload["cache"] = stats
	}
	return payload, true
}

func (s *server) isWarmed() bool {
	s.tree.mu.Lock()
	defer s.tree.mu.Unlock()
	return s.tree.warmedFromCache && !s.tree.done
}

func (s *server) treeProgressSnapshot(scanning bool) *treeSyncProgress {
	s.tree.mu.Lock()
	defer s.tree.mu.Unlock()
	if !scanning && !s.tree.progress.Canceled && s.tree.progress.DirsTotal == 0 {
		return nil
	}
	p := s.tree.progress
	return &p
}

// handleCancelTreeScan interrupts any in-flight vault scan and persists any
// partial index updates collected so far.
func (s *server) handleCancelTreeScan(w http.ResponseWriter, r *http.Request) {
	var toPersist []vault.Entry
	s.tree.mu.Lock()
	if s.tree.cancel != nil {
		s.tree.cancel()
		s.tree.cancel = nil
	}
	if s.tree.bgScanStop != nil {
		s.tree.bgScanStop()
		s.tree.bgScanStop = nil
	}
	if s.tree.scanning {
		s.tree.scanning = false
		s.tree.done = true
		s.tree.progress.Canceled = true
		s.tree.progress.CurrentDir = ""
		s.tree.gen++
	}
	if s.tree.cacheDirty {
		s.rebuildFilesSliceLocked()
		if len(s.tree.files) > 0 {
			toPersist = make([]vault.Entry, len(s.tree.files))
			copy(toPersist, s.tree.files)
			s.tree.cacheDirty = false
			s.tree.lastPersist = time.Now()
		}
	}
	s.tree.mu.Unlock()
	if toPersist != nil {
		s.persistTreeCache(toPersist)
	}
	files, done, scanning, errMsg := s.treeSnapshot()
	s.writeTreeSnapshot(w, files, done, scanning, errMsg)
}

func (s *server) writeTreeSnapshot(w http.ResponseWriter, files []vault.Entry, done, scanning bool, errMsg string) {
	flat := make([]flatFile, len(files))
	for i, file := range files {
		flat[i] = flatFile{Path: file.Path, Name: file.Name, ModTime: file.ModTime, Size: file.Size}
	}
	s.tree.mu.Lock()
	warmed := s.tree.warmedFromCache && !s.tree.done
	ver := s.tree.version
	var progress *treeSyncProgress
	if scanning || s.tree.progress.Canceled || s.tree.progress.DirsTotal > 0 {
		p := s.tree.progress
		progress = &p
	}
	s.tree.mu.Unlock()
	payload := map[string]any{
		"tree":     buildTree(files),
		"files":    flat,
		"root":     s.opts.Root,
		"home":     currentHomeDir(),
		"done":     done,
		"scanning": scanning,
		"warmed":   warmed,
		"scanned":  len(files),
		"version":  ver,
		"error":    errMsg,
	}
	if progress != nil {
		payload["progress"] = progress
	}
	if stats := s.currentTreeCacheStats(); stats != nil {
		payload["cache"] = stats
	}
	writeJSON(w, http.StatusOK, payload)
}

func toFlatFiles(entries []vault.Entry) []flatFile {
	flat := make([]flatFile, len(entries))
	for i, file := range entries {
		flat[i] = flatFile{Path: file.Path, Name: file.Name, ModTime: file.ModTime, Size: file.Size}
	}
	return flat
}

func (s *server) treeVersion() uint64 {
	s.tree.mu.Lock()
	defer s.tree.mu.Unlock()
	return s.tree.version
}

func (s *server) recordTreeDeltaLocked(delta treeDelta) {
	delta.version = s.tree.version
	const maxDeltas = 2048
	if len(s.tree.deltas) >= maxDeltas {
		copy(s.tree.deltas, s.tree.deltas[1:])
		s.tree.deltas[len(s.tree.deltas)-1] = delta
		return
	}
	s.tree.deltas = append(s.tree.deltas, delta)
}

func (s *server) treeDeltaSince(since uint64) (uint64, treeDelta, string) {
	s.tree.mu.Lock()
	defer s.tree.mu.Unlock()
	return s.treeDeltaSinceLocked(since)
}

func (s *server) treeDeltaSinceLocked(since uint64) (uint64, treeDelta, string) {
	if since == s.tree.version {
		return s.tree.version, treeDelta{}, "unchanged"
	}
	if since > s.tree.version || len(s.tree.deltas) == 0 {
		return s.tree.version, treeDelta{}, "full"
	}
	// Verify we have a contiguous delta chain covering (since, s.tree.version].
	startIdx := -1
	expected := since + 1
	for i, d := range s.tree.deltas {
		if d.version == expected {
			if startIdx == -1 {
				startIdx = i
			}
			expected++
		} else if startIdx != -1 {
			return s.tree.version, treeDelta{}, "full"
		}
	}
	if startIdx == -1 || expected-1 != s.tree.version {
		return s.tree.version, treeDelta{}, "full"
	}

	added := map[string]vault.Entry{}
	updated := map[string]vault.Entry{}
	removed := map[string]bool{}
	for _, d := range s.tree.deltas[startIdx:] {
		for _, p := range d.removed {
			delete(added, p)
			delete(updated, p)
			removed[p] = true
		}
		for _, e := range d.added {
			if removed[e.Path] {
				delete(removed, e.Path)
				updated[e.Path] = e
			} else {
				added[e.Path] = e
			}
		}
		for _, e := range d.updated {
			delete(removed, e.Path)
			if _, isNew := added[e.Path]; isNew {
				added[e.Path] = e
			} else {
				updated[e.Path] = e
			}
		}
	}

	out := treeDelta{version: s.tree.version}
	for _, e := range added {
		out.added = append(out.added, e)
	}
	for _, e := range updated {
		out.updated = append(out.updated, e)
	}
	for p := range removed {
		out.removed = append(out.removed, p)
	}
	sort.Slice(out.added, func(i, j int) bool { return out.added[i].Path < out.added[j].Path })
	sort.Slice(out.updated, func(i, j int) bool { return out.updated[i].Path < out.updated[j].Path })
	sort.Strings(out.removed)
	return s.tree.version, out, "delta"
}

// handleRescanFolder rescans a single folder in place without invalidating or
// re-walking the rest of the vault.
func (s *server) handleRescanFolder(w http.ResponseWriter, r *http.Request) {
	rawPath := r.URL.Query().Get("path")
	clean, err := vault.NormalizeRel(rawPath)
	if err != nil {
		vaultError(w, err)
		return
	}

	scanner, ok := s.vault.(interface {
		ScanFolder(context.Context, string, func(vault.Entry) error) error
	})
	if !ok {
		s.invalidateTree()
		s.startTreeScan(true)
		files, done, scanning, errMsg := s.treeSnapshot()
		s.writeTreeSnapshot(w, files, done, scanning, errMsg)
		return
	}

	var updated []vault.Entry
	err = scanner.ScanFolder(r.Context(), clean, func(entry vault.Entry) error {
		updated = append(updated, entry)
		return nil
	})
	if err != nil {
		if errors.Is(err, vault.ErrNotFound) {
			s.deleteTreeEntries(clean)
			files, done, scanning, errMsg := s.treeSnapshot()
			s.writeTreeSnapshot(w, files, done, scanning, errMsg)
			return
		}
		vaultError(w, err)
		return
	}

	prefix := clean + "/"
	byPath := make(map[string]vault.Entry, len(updated))
	for _, entry := range updated {
		byPath[entry.Path] = entry
	}
	var toPersist []vault.Entry
	s.tree.mu.Lock()
	s.rebuildFilesSliceLocked()
	kept := make([]vault.Entry, 0, len(s.tree.files)+len(updated))
	var delta treeDelta
	for _, cur := range s.tree.files {
		if cur.Path == clean || strings.HasPrefix(cur.Path, prefix) {
			if next, ok := byPath[cur.Path]; ok {
				if next.ModTime != cur.ModTime || next.Size != cur.Size || next.Name != cur.Name {
					kept = append(kept, next)
					delta.updated = append(delta.updated, next)
				} else {
					kept = append(kept, cur)
				}
				delete(byPath, cur.Path)
			} else {
				delta.removed = append(delta.removed, cur.Path)
			}
			continue
		}
		kept = append(kept, cur)
	}
	for _, entry := range byPath {
		kept = append(kept, entry)
		delta.added = append(delta.added, entry)
	}
	if len(delta.added) > 0 || len(delta.updated) > 0 || len(delta.removed) > 0 {
		s.tree.files = kept
		s.rebuildTreeIndexLocked()
		s.tree.version++
		s.recordTreeDeltaLocked(delta)
		s.tree.lastPersist = time.Now()
		s.tree.cacheDirty = false
		toPersist = make([]vault.Entry, len(kept))
		copy(toPersist, kept)
	}
	s.tree.mu.Unlock()
	if toPersist != nil {
		s.persistTreeCache(toPersist)
	}

	files, done, scanning, errMsg := s.treeSnapshot()
	s.writeTreeSnapshot(w, files, done, scanning, errMsg)
}

type shallowDatedVault interface {
	ScanDirShallowDated(context.Context, string) ([]vault.Entry, []vault.DirEntry, error)
}

func scanWorkerCount() int {
	n := runtime.NumCPU()
	if n < 4 {
		return 4
	}
	if n > 8 {
		return 8
	}
	return n
}

func (s *server) startTreeScan(refresh bool) bool {
	var cachedFiles []vault.Entry
	if !refresh {
		if cv, ok := s.vault.(treeCacheVault); ok {
			s.tree.mu.Lock()
			tryCache := len(s.tree.files) == 0 && !s.tree.cacheLoaded && !s.tree.scanning && !s.tree.done
			if tryCache {
				s.tree.cacheLoaded = true
			}
			s.tree.mu.Unlock()
			if tryCache {
				if entries, hit, err := cv.ReadTreeCache(context.Background()); err == nil && hit && len(entries) > 0 {
					cachedFiles = entries
				}
			}
		}
	}

	s.tree.mu.Lock()
	if len(s.tree.files) == 0 && len(cachedFiles) > 0 {
		s.tree.files = cachedFiles
		s.tree.warmedFromCache = true
		s.tree.cacheEntries = len(cachedFiles)
	}
	if s.tree.scanning {
		if !refresh {
			s.tree.mu.Unlock()
			return false
		}
		if s.tree.cancel != nil {
			s.tree.cancel()
		}
	} else if s.tree.done && !refresh {
		s.tree.mu.Unlock()
		return false
	}

	if s.tree.bgScanStop != nil {
		s.tree.bgScanStop()
		s.tree.bgScanStop = nil
	}
	coldStart := len(s.tree.files) == 0 && len(s.tree.filesByDir) == 0
	if coldStart {
		s.tree.files = nil
		s.tree.filesByDir = make(map[string][]vault.Entry)
		s.tree.dirsByParent = make(map[string]map[string]struct{})
		s.tree.filesDirty = false
		s.tree.deltas = nil
		s.tree.version++
	} else {
		s.rebuildFilesSliceLocked()
		s.rebuildTreeIndexLocked()
	}
	s.tree.done = false
	s.tree.scanning = true
	s.tree.err = ""
	s.tree.progress = treeSyncProgress{DirsTotal: 1}
	s.tree.gen++
	gen := s.tree.gen
	ctx, cancel := context.WithCancel(context.Background())
	s.tree.cancel = cancel
	s.tree.mu.Unlock()

	if sv, ok := s.vault.(shallowDatedVault); ok {
		go s.runDatedScan(ctx, sv, gen, false, 0, scanWorkerCount())
		return true
	}

	scanner, ok := s.vault.(interface {
		ScanTree(context.Context, func(vault.Entry) error) error
	})
	if !ok {
		go s.scanFallback(ctx, gen, coldStart)
		return true
	}
	go func() {
		var collected []vault.Entry
		err := scanner.ScanTree(ctx, func(entry vault.Entry) error {
			if coldStart {
				s.tree.mu.Lock()
				if gen == s.tree.gen {
					s.tree.files = append(s.tree.files, entry)
					s.tree.version++
				}
				s.tree.mu.Unlock()
			} else {
				collected = append(collected, entry)
			}
			return nil
		})
		if coldStart {
			s.finishTreeScan(gen, ctx, err)
			return
		}
		s.finishTreeScanDiff(gen, ctx, collected, err)
	}()
	return true
}

func (s *server) runDatedScan(ctx context.Context, sv shallowDatedVault, gen int, isBackground bool, pace time.Duration, workers int) {
	if workers < 1 {
		workers = 1
	}
	currentLevel := []vault.DirEntry{{Path: "", ModTime: 0}}
	depth := 0
	var rootErr error

	for len(currentLevel) > 0 && ctx.Err() == nil {
		var idx atomic.Int64
		var levelMu sync.Mutex
		var nextLevel []vault.DirEntry
		wCount := min(workers, len(currentLevel))

		var wg sync.WaitGroup
		wg.Add(wCount)
		for w := 0; w < wCount; w++ {
			go func() {
				defer wg.Done()
				for {
					if ctx.Err() != nil {
						return
					}
					i := int(idx.Add(1) - 1)
					if i >= len(currentLevel) {
						return
					}
					dir := currentLevel[i]
					if pace > 0 && (depth > 0 || i > 0) {
						t := time.NewTimer(pace)
						select {
						case <-ctx.Done():
							t.Stop()
							return
						case <-t.C:
						}
					}

					dirFiles, subdirs, err := sv.ScanDirShallowDated(ctx, dir.Path)
					if ctx.Err() != nil {
						return
					}
					if err != nil {
						if errors.Is(err, vault.ErrNotFound) && dir.Path != "" {
							s.reconcileScannedDir(gen, isBackground, dir.Path, nil, nil, depth)
						} else if dir.Path == "" {
							levelMu.Lock()
							rootErr = err
							levelMu.Unlock()
						} else if !isBackground {
							s.markSkippedDirScanned(gen, dir.Path, depth)
						}
						continue
					}

					if !s.reconcileScannedDir(gen, isBackground, dir.Path, dirFiles, subdirs, depth) {
						return
					}
					if len(subdirs) > 0 {
						levelMu.Lock()
						nextLevel = append(nextLevel, subdirs...)
						levelMu.Unlock()
					}
				}
			}()
		}
		wg.Wait()

		if ctx.Err() != nil || rootErr != nil {
			break
		}
		sort.Slice(nextLevel, func(i, j int) bool {
			if nextLevel[i].ModTime != nextLevel[j].ModTime {
				return nextLevel[i].ModTime > nextLevel[j].ModTime
			}
			return strings.ToLower(nextLevel[i].Path) < strings.ToLower(nextLevel[j].Path)
		})
		currentLevel = nextLevel
		depth++
	}

	s.finishDatedScan(gen, isBackground, ctx, rootErr)
}

func (s *server) markSkippedDirScanned(gen int, relDir string, depth int) {
	s.tree.mu.Lock()
	if gen == s.tree.gen {
		s.tree.progress.DirsScanned++
		s.tree.progress.CurrentDir = relDir
		s.tree.progress.Depth = depth
	}
	s.tree.mu.Unlock()
}

func (s *server) reconcileScannedDir(gen int, isBackground bool, relDir string, dirFiles []vault.Entry, subdirs []vault.DirEntry, depth int) bool {
	subdirSet := make(map[string]struct{}, len(subdirs))
	for _, sub := range subdirs {
		subdirSet[sub.Path] = struct{}{}
	}
	dirFileByPath := make(map[string]vault.Entry, len(dirFiles))
	for _, f := range dirFiles {
		dirFileByPath[f.Path] = f
	}

	var toPersist []vault.Entry
	s.tree.mu.Lock()
	if gen != s.tree.gen {
		s.tree.mu.Unlock()
		return false
	}
	if isBackground && (!s.tree.bgEnabled || s.tree.scanning || !s.tree.done) {
		s.tree.mu.Unlock()
		return false
	}
	if s.tree.filesByDir == nil {
		s.rebuildTreeIndexLocked()
	}

	var delta treeDelta
	existingDirFiles := s.tree.filesByDir[relDir]
	nextDirFiles := make([]vault.Entry, 0, len(dirFiles))
	for _, cur := range existingDirFiles {
		if next, ok := dirFileByPath[cur.Path]; ok {
			if next.ModTime != cur.ModTime || next.Size != cur.Size || next.Name != cur.Name {
				nextDirFiles = append(nextDirFiles, next)
				delta.updated = append(delta.updated, next)
			} else {
				nextDirFiles = append(nextDirFiles, cur)
			}
			delete(dirFileByPath, cur.Path)
		} else {
			delta.removed = append(delta.removed, cur.Path)
		}
	}
	for _, added := range dirFileByPath {
		nextDirFiles = append(nextDirFiles, added)
		delta.added = append(delta.added, added)
	}
	if len(nextDirFiles) == 0 {
		delete(s.tree.filesByDir, relDir)
	} else {
		s.tree.filesByDir[relDir] = nextDirFiles
	}

	// Prune any previously-cached child subdirectories that no longer exist on disk.
	if prevChildren := s.tree.dirsByParent[relDir]; len(prevChildren) > 0 {
		for childDir := range prevChildren {
			if _, exists := subdirSet[childDir]; !exists {
				s.pruneSubtreeLocked(childDir, &delta)
				delete(prevChildren, childDir)
			}
		}
		if len(prevChildren) == 0 {
			delete(s.tree.dirsByParent, relDir)
		}
	}
	if len(subdirSet) > 0 {
		curSet := s.tree.dirsByParent[relDir]
		if curSet == nil {
			curSet = make(map[string]struct{}, len(subdirSet))
			s.tree.dirsByParent[relDir] = curSet
		}
		for sub := range subdirSet {
			curSet[sub] = struct{}{}
		}
	}

	if len(delta.added) > 0 || len(delta.updated) > 0 || len(delta.removed) > 0 {
		s.tree.filesDirty = true
		s.tree.version++
		s.recordTreeDeltaLocked(delta)
		s.tree.cacheDirty = true
	}

	if !isBackground {
		s.tree.progress.DirsScanned++
		s.tree.progress.DirsTotal += len(subdirs)
		s.tree.progress.FilesScanned += len(dirFiles)
		s.tree.progress.CurrentDir = relDir
		s.tree.progress.Depth = depth
	}

	if s.tree.cacheDirty && time.Since(s.tree.lastPersist) >= cachePersistInterval {
		s.rebuildFilesSliceLocked()
		toPersist = make([]vault.Entry, len(s.tree.files))
		copy(toPersist, s.tree.files)
		s.tree.cacheDirty = false
		s.tree.lastPersist = time.Now()
	}
	s.tree.mu.Unlock()

	if toPersist != nil {
		s.persistTreeCache(toPersist)
	}
	return true
}

func (s *server) pruneSubtreeLocked(dir string, delta *treeDelta) {
	if files := s.tree.filesByDir[dir]; len(files) > 0 {
		for _, f := range files {
			delta.removed = append(delta.removed, f.Path)
		}
		delete(s.tree.filesByDir, dir)
	}
	if children := s.tree.dirsByParent[dir]; len(children) > 0 {
		for child := range children {
			s.pruneSubtreeLocked(child, delta)
		}
		delete(s.tree.dirsByParent, dir)
	}
}

func (s *server) finishDatedScan(gen int, isBackground bool, ctx context.Context, err error) {
	var toPersist []vault.Entry
	s.tree.mu.Lock()
	if gen != s.tree.gen {
		s.tree.mu.Unlock()
		return
	}
	if isBackground {
		if s.tree.bgEnabled && !s.tree.scanning && s.tree.done && s.tree.cacheDirty {
			s.rebuildFilesSliceLocked()
			toPersist = make([]vault.Entry, len(s.tree.files))
			copy(toPersist, s.tree.files)
			s.tree.cacheDirty = false
			s.tree.lastPersist = time.Now()
		}
		s.tree.mu.Unlock()
		if toPersist != nil {
			s.persistTreeCache(toPersist)
		}
		return
	}

	s.tree.scanning = false
	s.tree.cancel = nil
	if ctx.Err() != nil {
		s.tree.done = true
		s.tree.progress.Canceled = true
		s.tree.progress.CurrentDir = ""
	} else if err != nil {
		s.tree.done = false
		s.tree.err = err.Error()
		s.tree.progress.CurrentDir = ""
	} else {
		s.tree.done = true
		s.tree.warmedFromCache = false
		s.tree.progress.Canceled = false
		s.tree.progress.CurrentDir = ""
	}

	s.rebuildFilesSliceLocked()
	if s.tree.cacheDirty || (ctx.Err() == nil && err == nil && s.tree.cacheEntries == 0 && len(s.tree.files) > 0) {
		toPersist = make([]vault.Entry, len(s.tree.files))
		copy(toPersist, s.tree.files)
		s.tree.cacheDirty = false
		s.tree.lastPersist = time.Now()
	}
	s.tree.mu.Unlock()
	if toPersist != nil {
		s.persistTreeCache(toPersist)
	}
}

func (s *server) scanFallback(ctx context.Context, gen int, coldStart bool) {
	entries, err := s.vault.Tree(ctx)
	files := []vault.Entry{}
	var flatten func([]vault.Entry)
	flatten = func(nodes []vault.Entry) {
		for _, node := range nodes {
			if node.IsDir {
				flatten(node.Children)
				continue
			}
			files = append(files, node)
		}
	}
	flatten(entries)

	if coldStart {
		s.tree.mu.Lock()
		if gen == s.tree.gen {
			s.tree.files = files
		}
		s.tree.mu.Unlock()
		s.finishTreeScan(gen, ctx, err)
		return
	}
	s.finishTreeScanDiff(gen, ctx, files, err)
}

func (s *server) finishTreeScanDiff(gen int, ctx context.Context, collected []vault.Entry, err error) {
	var toPersist []vault.Entry
	s.tree.mu.Lock()
	if gen != s.tree.gen {
		s.tree.mu.Unlock()
		return // superseded by a newer scan
	}
	s.tree.scanning = false
	ok := err == nil && ctx.Err() == nil
	s.tree.done = ok
	s.tree.cancel = nil
	if ok {
		s.tree.warmedFromCache = false
		if merged, delta, changed := mergeTreeDiff(s.tree.files, collected); changed {
			s.tree.files = merged
			s.tree.version++
			s.recordTreeDeltaLocked(delta)
			toPersist = s.tree.files
		} else {
			s.tree.version++
		}
	} else {
		s.tree.version++
		if err != nil && ctx.Err() == nil {
			s.tree.err = err.Error()
		}
	}
	s.tree.mu.Unlock()
	if toPersist != nil {
		s.persistTreeCache(toPersist)
	}
}

func (s *server) finishTreeScan(gen int, ctx context.Context, err error) {
	var toPersist []vault.Entry
	s.tree.mu.Lock()
	if gen != s.tree.gen {
		s.tree.mu.Unlock()
		return // superseded by a newer scan
	}
	s.tree.scanning = false
	s.tree.done = err == nil && ctx.Err() == nil
	if s.tree.done {
		s.tree.warmedFromCache = false
	}
	s.tree.version++
	s.tree.cancel = nil
	if err != nil && ctx.Err() == nil {
		s.tree.err = err.Error()
	} else if s.tree.done {
		toPersist = s.tree.files
	}
	s.tree.mu.Unlock()
	if toPersist != nil {
		s.persistTreeCache(toPersist)
	}
}

func (s *server) treeSnapshot() ([]vault.Entry, bool, bool, string) {
	s.tree.mu.Lock()
	defer s.tree.mu.Unlock()
	s.rebuildFilesSliceLocked()
	files := make([]vault.Entry, len(s.tree.files))
	copy(files, s.tree.files)
	sort.Slice(files, func(i, j int) bool {
		return strings.ToLower(files[i].Path) < strings.ToLower(files[j].Path)
	})
	return files, s.tree.done, s.tree.scanning, s.tree.err
}

// invalidateTree marks the cached index stale; the next /api/tree rescans.
func (s *server) invalidateTree() {
	s.tree.mu.Lock()
	s.tree.done = false
	s.tree.gen++
	s.tree.deltas = nil
	if s.tree.bgScanStop != nil {
		s.tree.bgScanStop()
		s.tree.bgScanStop = nil
	}
	s.tree.mu.Unlock()
}

// configureBackgroundScan enables or disables the very-low-priority periodic
// vault scan. When disabled, any in-flight background scan is canceled immediately.
func (s *server) configureBackgroundScan(enabled bool) {
	s.tree.mu.Lock()
	if s.tree.bgEnabled == enabled {
		s.tree.mu.Unlock()
		return
	}
	s.tree.bgEnabled = enabled
	if !enabled {
		if s.tree.bgLoopStop != nil {
			s.tree.bgLoopStop()
			s.tree.bgLoopStop = nil
		}
		if s.tree.bgScanStop != nil {
			s.tree.bgScanStop()
			s.tree.bgScanStop = nil
		}
		s.tree.mu.Unlock()
		return
	}
	if s.tree.bgInterval <= 0 {
		s.tree.bgInterval = defaultBgScanInterval
	}
	if s.tree.bgPace <= 0 {
		s.tree.bgPace = defaultBgScanPace
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.tree.bgLoopStop = cancel
	interval := s.tree.bgInterval
	pace := s.tree.bgPace
	s.tree.mu.Unlock()

	go s.backgroundScanLoop(ctx, interval, pace)
}

func (s *server) backgroundScanLoop(ctx context.Context, interval, pace time.Duration) {
	hotInterval := defaultHotScanInterval
	if interval < hotInterval {
		hotInterval = interval
	}
	timer := time.NewTimer(interval)
	hotTicker := time.NewTicker(hotInterval)
	defer timer.Stop()
	defer hotTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-hotTicker.C:
			s.runHotFolderScan()
		case <-timer.C:
			s.runBackgroundScanOnce(ctx, pace)
			timer.Reset(interval)
		}
	}
}

func (s *server) runHotFolderScan() {
	s.tree.mu.Lock()
	enabled := s.tree.bgEnabled && !s.tree.scanning && s.tree.done
	s.tree.mu.Unlock()
	if !enabled {
		return
	}
	dirs := []string{""}
	if s.watcher != nil {
		if watched := s.watcher.watchedDirs(); len(watched) > 0 {
			dirs = watched
		}
	}
	for _, dir := range dirs {
		s.refreshWatchedDir(dir)
	}
}

func (s *server) runBackgroundScanOnce(loopCtx context.Context, pace time.Duration) {
	s.tree.mu.Lock()
	if !s.tree.bgEnabled || s.tree.scanning || !s.tree.done {
		s.tree.mu.Unlock()
		return
	}
	gen := s.tree.gen
	scanCtx, cancel := context.WithCancel(loopCtx)
	s.tree.bgScanStop = cancel
	s.tree.mu.Unlock()

	defer func() {
		cancel()
		s.tree.mu.Lock()
		s.tree.bgScanStop = nil
		s.tree.mu.Unlock()
	}()

	if sv, ok := s.vault.(shallowDatedVault); ok {
		s.runDatedScan(scanCtx, sv, gen, true, pace, 1)
		return
	}

	var collected []vault.Entry
	var err error
	if scanner, ok := s.vault.(interface {
		ScanTree(context.Context, func(vault.Entry) error) error
	}); ok {
		err = scanner.ScanTree(scanCtx, func(entry vault.Entry) error {
			collected = append(collected, entry)
			runtime.Gosched()
			if pace > 0 {
				t := time.NewTimer(pace)
				select {
				case <-scanCtx.Done():
					t.Stop()
					return scanCtx.Err()
				case <-t.C:
				}
			}
			return nil
		})
	} else {
		var entries []vault.Entry
		entries, err = s.vault.Tree(scanCtx)
		if err == nil {
			var flatten func([]vault.Entry)
			flatten = func(nodes []vault.Entry) {
				for _, node := range nodes {
					if node.IsDir {
						flatten(node.Children)
						continue
					}
					collected = append(collected, node)
				}
			}
			flatten(entries)
		}
	}
	if err != nil || scanCtx.Err() != nil {
		return
	}

	var toPersist []vault.Entry
	s.tree.mu.Lock()
	if s.tree.bgEnabled && s.tree.gen == gen && !s.tree.scanning && s.tree.done {
		if merged, delta, changed := mergeTreeDiff(s.tree.files, collected); changed {
			s.tree.files = merged
			s.tree.version++
			s.recordTreeDeltaLocked(delta)
			toPersist = s.tree.files
		}
	}
	s.tree.mu.Unlock()
	if toPersist != nil {
		s.persistTreeCache(toPersist)
	}
}

// mergeTreeDiff reconciles an existing file list against a fresh scan, keeping
// unchanged entries intact and returning the exact added/updated/removed delta.
func mergeTreeDiff(existing, collected []vault.Entry) ([]vault.Entry, treeDelta, bool) {
	byPath := make(map[string]vault.Entry, len(collected))
	for _, entry := range collected {
		byPath[entry.Path] = entry
	}
	merged := make([]vault.Entry, 0, len(collected))
	var delta treeDelta
	for _, cur := range existing {
		next, ok := byPath[cur.Path]
		if !ok {
			delta.removed = append(delta.removed, cur.Path)
			continue
		}
		if next.ModTime != cur.ModTime || next.Size != cur.Size || next.Name != cur.Name {
			merged = append(merged, next)
			delta.updated = append(delta.updated, next)
		} else {
			merged = append(merged, cur)
		}
		delete(byPath, cur.Path)
	}
	for _, entry := range byPath {
		merged = append(merged, entry)
		delta.added = append(delta.added, entry)
	}
	changed := len(delta.added) > 0 || len(delta.updated) > 0 || len(delta.removed) > 0
	if !changed {
		return existing, treeDelta{}, false
	}
	return merged, delta, true
}

// renameTreeEntries updates cached paths in place so renames do not trigger a
// full vault rescan.
func (s *server) renameTreeEntries(fromPath, toPath string) {
	fromClean, err := vault.NormalizeRel(fromPath)
	if err != nil {
		return
	}
	toClean, err := vault.NormalizeRel(toPath)
	if err != nil {
		return
	}

	var toPersist []vault.Entry
	s.tree.mu.Lock()
	s.rebuildFilesSliceLocked()
	if len(s.tree.files) == 0 {
		s.tree.mu.Unlock()
		return
	}
	prefix := fromClean + "/"
	var delta treeDelta
	for i := range s.tree.files {
		p := s.tree.files[i].Path
		if p == fromClean {
			delta.removed = append(delta.removed, p)
			s.tree.files[i].Path = toClean
			if slash := strings.LastIndex(toClean, "/"); slash >= 0 {
				s.tree.files[i].Name = toClean[slash+1:]
			} else {
				s.tree.files[i].Name = toClean
			}
			delta.added = append(delta.added, s.tree.files[i])
		} else if strings.HasPrefix(p, prefix) {
			delta.removed = append(delta.removed, p)
			s.tree.files[i].Path = toClean + p[len(fromClean):]
			delta.added = append(delta.added, s.tree.files[i])
		}
	}
	if len(delta.added) > 0 || len(delta.removed) > 0 {
		s.rebuildTreeIndexLocked()
		s.tree.version++
		s.recordTreeDeltaLocked(delta)
		s.tree.lastPersist = time.Now()
		s.tree.cacheDirty = false
		toPersist = make([]vault.Entry, len(s.tree.files))
		copy(toPersist, s.tree.files)
	}
	s.tree.mu.Unlock()
	if toPersist != nil {
		s.persistTreeCache(toPersist)
	}
}

// deleteTreeEntries removes deleted file or folder entries from the cached
// index in place so deletions do not trigger a full vault rescan.
func (s *server) deleteTreeEntries(targetPath string) {
	clean, err := vault.NormalizeRel(targetPath)
	if err != nil {
		return
	}

	var toPersist []vault.Entry
	s.tree.mu.Lock()
	s.rebuildFilesSliceLocked()
	if len(s.tree.files) == 0 {
		s.tree.mu.Unlock()
		return
	}
	prefix := clean + "/"
	kept := s.tree.files[:0]
	var delta treeDelta
	for _, entry := range s.tree.files {
		if entry.Path == clean || strings.HasPrefix(entry.Path, prefix) {
			delta.removed = append(delta.removed, entry.Path)
			continue
		}
		kept = append(kept, entry)
	}
	s.tree.files = kept
	if len(delta.removed) > 0 {
		s.rebuildTreeIndexLocked()
		s.tree.version++
		s.recordTreeDeltaLocked(delta)
		s.tree.lastPersist = time.Now()
		s.tree.cacheDirty = false
		toPersist = make([]vault.Entry, len(s.tree.files))
		copy(toPersist, s.tree.files)
	}
	s.tree.mu.Unlock()
	if toPersist != nil {
		s.persistTreeCache(toPersist)
	}
}

type treeNode struct {
	entry    vault.Entry
	children []*treeNode
}

// buildTree turns a flat list of Markdown files into the nested folder tree.
// Only folders that contain at least one Markdown file are included, matching
// the blocking walker's behaviour.
func buildTree(files []vault.Entry) []vault.Entry {
	root := &treeNode{entry: vault.Entry{IsDir: true}}
	dirs := map[string]*treeNode{"": root}

	for _, file := range files {
		parts := strings.Split(file.Path, "/")
		if len(parts) == 0 {
			continue
		}
		parent := root
		prefix := ""
		for i := 0; i < len(parts)-1; i++ {
			if prefix == "" {
				prefix = parts[i]
			} else {
				prefix += "/" + parts[i]
			}
			node := dirs[prefix]
			if node == nil {
				node = &treeNode{entry: vault.Entry{Name: parts[i], Path: prefix, IsDir: true}}
				dirs[prefix] = node
				parent.children = append(parent.children, node)
			}
			parent = node
		}
		parent.children = append(parent.children, &treeNode{entry: file})
	}

	result := make([]vault.Entry, 0, len(root.children))
	for _, child := range root.children {
		result = append(result, finalizeTreeNode(child))
	}
	sortEntries(result)
	return result
}

func finalizeTreeNode(node *treeNode) vault.Entry {
	entry := node.entry
	if node.children != nil {
		entry.Children = make([]vault.Entry, 0, len(node.children))
		for _, child := range node.children {
			entry.Children = append(entry.Children, finalizeTreeNode(child))
		}
		sortEntries(entry.Children)
	}
	return entry
}

func sortEntries(entries []vault.Entry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
}
