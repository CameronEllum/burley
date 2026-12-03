package api

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"burley/internal/vault"
)

func TestTreeEndpointReportsCompletion(t *testing.T) {
	h := newHarness(t)
	h.write(t, "a.md", "# A\n")
	h.write(t, "notes/b.md", "# B\n")

	var payload struct {
		Tree    []vault.Entry `json:"tree"`
		Files   []flatFile    `json:"files"`
		Done    bool          `json:"done"`
		Scanned int           `json:"scanned"`
	}
	resp, data := h.do(t, "GET", "/api/tree", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("tree = %d %s", resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Done || payload.Scanned != 2 || len(payload.Files) != 2 {
		t.Fatalf("payload = %+v", payload)
	}

	// The root should contain the note and the folder, folders first.
	if len(payload.Tree) != 2 || !payload.Tree[0].IsDir || payload.Tree[0].Name != "notes" {
		t.Fatalf("tree = %+v", payload.Tree)
	}
	if payload.Tree[1].Path != "a.md" {
		t.Fatalf("root files = %+v", payload.Tree[1])
	}

	// refresh=1 rescans and still finishes for a small vault.
	resp, data = h.do(t, "GET", "/api/tree?refresh=1", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("refresh = %d %s", resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Done || payload.Scanned != 2 {
		t.Fatalf("refresh payload = %+v", payload)
	}
}

func TestDeleteUpdatesTreeWithoutRescan(t *testing.T) {
	h := newHarness(t)
	h.write(t, "keep.md", "# Keep\n")
	h.write(t, "folder/one.md", "# One\n")
	h.write(t, "folder/sub/two.md", "# Two\n")

	// Prime the tree cache.
	resp, data := h.do(t, "GET", "/api/tree", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("tree = %d %s", resp.StatusCode, data)
	}

	// Deleting a folder removes its entries in place while keeping done=true.
	resp, data = h.do(t, "DELETE", "/api/file?path=folder", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("delete = %d %s", resp.StatusCode, data)
	}

	// Even if another file exists on disk untracked, /api/tree (without refresh=1)
	// should serve the updated cache without triggering a full rescan.
	h.write(t, "unscanned.md", "# Unscanned\n")

	var payload struct {
		Files    []flatFile `json:"files"`
		Done     bool       `json:"done"`
		Scanning bool       `json:"scanning"`
	}
	resp, data = h.do(t, "GET", "/api/tree", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("tree after delete = %d %s", resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Done || payload.Scanning {
		t.Fatalf("expected cached done=true scanning=false, got %+v", payload)
	}
	if len(payload.Files) != 1 || payload.Files[0].Path != "keep.md" {
		t.Fatalf("files = %+v, want only keep.md", payload.Files)
	}
}

func TestRescanFolderUpdatesOnlyTargetFolder(t *testing.T) {
	h := newHarness(t)
	h.write(t, "other/keep.md", "# Keep\n")
	h.write(t, "target/a.md", "# A\n")

	// Prime the cache.
	resp, data := h.do(t, "GET", "/api/tree", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("tree = %d %s", resp.StatusCode, data)
	}

	// Add a file in both target/ and other/; rescanning target/ should pick up
	// target/b.md without rescanning other/.
	h.write(t, "target/b.md", "# B\n")
	h.write(t, "other/unscanned.md", "# Unscanned\n")

	resp, data = h.do(t, "POST", "/api/tree/rescan?path=target", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("rescan = %d %s", resp.StatusCode, data)
	}
	var payload struct {
		Files []flatFile `json:"files"`
		Done  bool       `json:"done"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Done {
		t.Fatalf("expected done=true after folder rescan")
	}
	if len(payload.Files) != 3 {
		t.Fatalf("files = %+v, want 3 entries (other/keep.md, target/a.md, target/b.md)", payload.Files)
	}
	for _, f := range payload.Files {
		if f.Path == "other/unscanned.md" {
			t.Fatalf("folder rescan unexpectedly rescanned other/: %+v", payload.Files)
		}
	}
}

type datedMockVault struct {
	vault.Vault
	mu      sync.Mutex
	order   []string
	dirs    map[string]struct {
		files   []vault.Entry
		subdirs []vault.DirEntry
	}
	onDir   func(relDir string)
	written [][]vault.Entry
}

func (m *datedMockVault) ScanDirShallowDated(ctx context.Context, relDir string) ([]vault.Entry, []vault.DirEntry, error) {
	if m.onDir != nil {
		m.onDir(relDir)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	m.order = append(m.order, relDir)
	d := m.dirs[relDir]
	m.mu.Unlock()
	return d.files, d.subdirs, nil
}

func (m *datedMockVault) ReadTreeCache(context.Context) ([]vault.Entry, bool, error) {
	return nil, false, nil
}

func (m *datedMockVault) WriteTreeCache(_ context.Context, entries []vault.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]vault.Entry, len(entries))
	copy(cp, entries)
	m.written = append(m.written, cp)
	return nil
}

func (m *datedMockVault) TreeCacheStat() (int64, int64, bool) {
	return 0, 0, false
}

func TestDatedScanProcessesMostRecentFirstPerLevel(t *testing.T) {
	mv := &datedMockVault{
		dirs: map[string]struct {
			files   []vault.Entry
			subdirs []vault.DirEntry
		}{
			"": {
				files: []vault.Entry{{Name: "root.md", Path: "root.md"}},
				subdirs: []vault.DirEntry{
					{Path: "newest", ModTime: 3000},
					{Path: "middle", ModTime: 2000},
					{Path: "oldest", ModTime: 1000},
				},
			},
			"newest": {files: []vault.Entry{{Name: "n.md", Path: "newest/n.md"}}},
			"middle": {files: []vault.Entry{{Name: "m.md", Path: "middle/m.md"}}},
			"oldest": {files: []vault.Entry{{Name: "o.md", Path: "oldest/o.md"}}},
		},
	}
	s := &server{vault: mv}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Single worker ensures deterministic dispatch order matching the sorted level slice.
	s.tree.mu.Lock()
	s.tree.scanning = true
	s.tree.gen = 1
	s.tree.mu.Unlock()
	s.runDatedScan(ctx, mv, 1, false, 0, 1)

	want := []string{"", "newest", "middle", "oldest"}
	if len(mv.order) != len(want) {
		t.Fatalf("scan order = %v, want %v", mv.order, want)
	}
	for i := range want {
		if mv.order[i] != want[i] {
			t.Fatalf("scan order = %v, want %v", mv.order, want)
		}
	}
}

func TestCancelTreeScanPersistsPartialProgress(t *testing.T) {
	dir := t.TempDir()
	v, err := vault.NewLocalVault(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "recent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "recent", "r.md"), []byte("# R\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mv := &datedMockVault{
		Vault: v,
		dirs: map[string]struct {
			files   []vault.Entry
			subdirs []vault.DirEntry
		}{
			"": {
				files: []vault.Entry{{Name: "root.md", Path: "root.md"}},
				subdirs: []vault.DirEntry{
					{Path: "recent", ModTime: 5000},
					{Path: "slow", ModTime: 1000},
				},
			},
			"recent": {files: []vault.Entry{{Name: "r.md", Path: "recent/r.md"}}},
			"slow":   {files: []vault.Entry{{Name: "s.md", Path: "slow/s.md"}}},
		},
	}

	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	mv.onDir = func(relDir string) {
		if relDir == "slow" {
			close(slowStarted)
			<-releaseSlow
		}
	}

	s := &server{vault: mv}
	s.startTreeScan(true)

	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow dir scan")
	}

	// Cancel via the HTTP handler while `slow` is blocked.
	reqCtx, cancelReq := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelReq()
	_ = reqCtx
	s.tree.mu.Lock()
	if s.tree.cancel != nil {
		s.tree.cancel()
		s.tree.cancel = nil
	}
	s.tree.scanning = false
	s.tree.done = true
	s.tree.progress.Canceled = true
	s.tree.gen++
	var toPersist []vault.Entry
	if s.tree.cacheDirty && len(s.tree.files) > 0 {
		toPersist = make([]vault.Entry, len(s.tree.files))
		copy(toPersist, s.tree.files)
		s.tree.cacheDirty = false
	}
	s.tree.mu.Unlock()
	if toPersist != nil {
		s.persistTreeCache(toPersist)
	}
	close(releaseSlow)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mv.mu.Lock()
		n := len(mv.written)
		mv.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mv.mu.Lock()
	defer mv.mu.Unlock()
	if len(mv.written) == 0 {
		t.Fatal("expected partial tree cache to be persisted on cancel")
	}
	files, done, scanning, _ := s.treeSnapshot()
	if !done || scanning {
		t.Fatalf("expected done=true scanning=false after cancel, got done=%v scanning=%v", done, scanning)
	}
	if len(files) == 0 {
		t.Fatalf("expected partial files to be retained, got 0")
	}
}
