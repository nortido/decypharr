package manager

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/pkg/debrid/common"
	debridTypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

type blockedImportClient struct {
	common.Client
	release <-chan struct{}
	calls   atomic.Int64
}

func (c *blockedImportClient) Config() config.Debrid {
	return config.Debrid{Name: "blocked", Provider: "realdebrid"}
}

func (c *blockedImportClient) Logger() zerolog.Logger { return zerolog.Nop() }

func (c *blockedImportClient) SubmitMagnet(*debridTypes.Torrent) (*debridTypes.Torrent, error) {
	c.calls.Add(1)
	if c.release != nil {
		<-c.release
	}
	return nil, customerror.TorrentBlockedError
}

func TestQBitImportQueuesBeforeBlockedProviderAndKeepsError(t *testing.T) {
	config.Reset()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	client := &blockedImportClient{release: release}
	m := &Manager{queue: newQueue(store, ""), logger: zerolog.Nop(), clients: xsync.NewMap[string, common.Client](), torrentSubmissions: newTorrentSubmissionGate(torrentSubmissionDedupWindow)}
	m.clients.Store("blocked", client)
	done := make(chan struct{}, 16)
	m.jobQueue = NewJobQueue(t.Context(), 1, func(ctx context.Context, job *Job) { m.processJob(ctx, job); done <- struct{}{} })
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }); m.jobQueue.Close() })
	results := make(chan error, 16)
	for range 16 {
		go func() {
			var req ImportRequest
			if err := json.Unmarshal([]byte(`{"type":"qbit","arr":{"name":"radarr"},"category":"movies","downloadFolder":"downloads","magnet":{"InfoHash":"ABCDEF","Name":"film","Link":"magnet:?xt=urn:btih:ABCDEF"}}`), &req); err != nil {
				results <- err
				return
			}
			results <- m.AddNewTorrent(t.Context(), &req)
		}()
	}
	for range 16 {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("add: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("add waited for provider")
		}
	}
	entry, err := m.queue.GetTorrent("ABCDEF")
	if err != nil {
		t.Fatal(err)
	}
	if entry.InfoHash != "abcdef" || entry.Category != "movies" || entry.SavePath != filepath.Join("downloads", "movies") || entry.Status != debridTypes.TorrentStatusQueued {
		t.Fatalf("queued entry = %#v", entry)
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not finish")
	}
	entry, err = m.queue.GetTorrent("abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if entry.State != storage.EntryStateError || entry.Status != debridTypes.TorrentStatusError || !strings.Contains(entry.LastError, customerror.TorrentBlockedError.Error()) {
		t.Fatalf("blocked entry = %#v", entry)
	}
	if client.calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want 1", client.calls.Load())
	}
	if err := m.queue.Delete(entry.InfoHash, false, nil); err != nil {
		t.Fatal(err)
	}
	var retry ImportRequest
	if err := json.Unmarshal([]byte(`{"type":"qbit","arr":{"name":"radarr"},"magnet":{"InfoHash":"ABCDEF"}}`), &retry); err != nil {
		t.Fatal(err)
	}
	if err := m.AddNewTorrent(t.Context(), &retry); err != nil {
		t.Fatal(err)
	}
	if _, err := m.queue.GetTorrent("abcdef"); err != nil {
		t.Fatalf("re-add did not create a queue entry: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("re-add worker did not finish")
	}
	if client.calls.Load() != 2 {
		t.Fatalf("provider calls after re-add = %d, want 2", client.calls.Load())
	}
	var req ImportRequest
	if err := json.Unmarshal([]byte(`{"type":"api","arr":{"name":"radarr"},"magnet":{"InfoHash":"OTHER"}}`), &req); err != nil {
		t.Fatal(err)
	}
	if err := m.AddNewTorrent(t.Context(), &req); !errors.Is(err, customerror.TorrentBlockedError) {
		t.Fatalf("API add = %v, want blocked error", err)
	}
	if _, err := m.queue.GetTorrent("OTHER"); err == nil {
		t.Fatal("failed API import entered queue")
	}
}

func TestQBitQueueFiltersAndCategoryFallback(t *testing.T) {
	var req ImportRequest
	if err := json.Unmarshal([]byte(`{"arr":{"name":"radarr"},"downloadFolder":"downloads","magnet":{"InfoHash":"ABCDEF"}}`), &req); err != nil {
		t.Fatal(err)
	}
	entry := newTorrentQueueEntry(&req, debridTypes.TorrentStatusQueued)
	if entry.InfoHash != "abcdef" || entry.Category != "radarr" || entry.SavePath != filepath.Join("downloads", "radarr") {
		t.Fatalf("entry = %#v", entry)
	}
	tests := []struct {
		filter   string
		state    storage.TorrentState
		progress float64
		want     bool
	}{
		{"all", storage.EntryStateError, 0, true},
		{"completed", storage.EntryStateDownloading, 1, true},
		{"completed", storage.EntryStateDownloading, 0.5, false},
		{"downloading", storage.EntryStateDownloading, 0.5, true},
		{"downloading", storage.EntryStateError, 0, false},
		{"errored", storage.EntryStateError, 0, true},
		{"error", storage.EntryStateError, 0, true},
		{"paused", storage.EntryStatePausedDL, 0, true},
		{"paused", storage.EntryStatePausedUP, 1, true},
		{"paused", storage.EntryStateDownloading, 0, false},
	}
	q := &Queue{}
	for _, test := range tests {
		entry.State, entry.Progress = test.state, test.progress
		if got := q.ListFilterFunc("", config.ProtocolTorrent, storage.TorrentState(test.filter), nil)(entry); got != test.want {
			t.Errorf("filter %q state %q progress %v = %v", test.filter, test.state, test.progress, got)
		}
	}
	if !q.ListFilterFunc("other", config.ProtocolTorrent, "", []string{"ABCDEF"})(entry) {
		t.Fatal("hash must take priority over category")
	}
	if q.ListFilterFunc("other", config.ProtocolTorrent, "", nil)(entry) {
		t.Fatal("category filter ignored without hashes")
	}
}

func TestQueueFiltersKeepInternalAndNZBSemantics(t *testing.T) {
	q := &Queue{}
	entry := &storage.Entry{Protocol: config.ProtocolTorrent, InfoHash: "abcdef", Category: "movies", State: storage.EntryStatePausedDL, Progress: 0.25}
	filter := q.ListFilterFunc("", config.ProtocolAll, storage.EntryStateDownloading, nil)
	if filter(entry) {
		t.Error("internal downloading filter matched paused torrent")
	}
	entry.State, entry.Progress = storage.EntryStateDownloading, 1
	if !filter(entry) {
		t.Error("internal downloading filter excluded active post-download work")
	}
	entry.Protocol, entry.State, entry.Progress = config.ProtocolNZB, storage.EntryStatePausedUP, 0.25
	if q.ListFilterFunc("", config.ProtocolNZB, storage.EntryStateDownloading, nil)(entry) {
		t.Error("NZB downloading filter matched completed entry")
	}
	if q.ListFilterFunc("other", config.ProtocolNZB, "", []string{"ABCDEF"})(entry) {
		t.Error("NZB hashes bypassed category filter")
	}
	if !q.ListFilterFunc("movies", config.ProtocolNZB, "", []string{"ABCDEF"})(entry) {
		t.Error("NZB category and hash match excluded")
	}
}
