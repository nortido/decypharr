package manager

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/arr"
	"github.com/sirrobot01/decypharr/pkg/notifications"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

func TestCreateSymlinksSkipsMatchingDirectoryName(t *testing.T) {
	config.SetConfigPath(t.TempDir())
	mountPath := t.TempDir()
	symlinkDir := t.TempDir()
	fileName := "release.mkv"

	nestedDir := filepath.Join(mountPath, fileName)
	if err := os.Mkdir(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wantTarget := filepath.Join(nestedDir, fileName)
	if err := os.WriteFile(wantTarget, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := &Downloader{logger: zerolog.Nop()}
	entry := &storage.Entry{Name: "release"}
	files := []*storage.File{{Name: fileName}}

	paths, err := d.createSymlinksWhenMountFilesAppear(context.Background(), entry, files, mountPath, symlinkDir)
	if err != nil {
		t.Fatalf("create symlinks: %v", err)
	}
	if len(paths) != 1 {
		t.Fatalf("created %d symlinks, want 1", len(paths))
	}

	gotTarget, err := os.Readlink(paths[0])
	if err != nil {
		t.Fatalf("read symlink: %v", err)
	}
	if gotTarget != wantTarget {
		t.Fatalf("symlink target = %q, want nested file %q", gotTarget, wantTarget)
	}
	info, err := os.Stat(paths[0])
	if err != nil {
		t.Fatalf("stat symlink target: %v", err)
	}
	if info.IsDir() {
		t.Fatal("symlink target is a directory, want file")
	}
}

func TestNFSCatalogSymlinks(t *testing.T) {
	config.Reset()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)
	cfg := config.Get()
	cfg.Mount.Type = config.MountTypeNone
	cfg.Mount.MountPath = filepath.Join(t.TempDir(), "client-only")
	cfg.NFS.Enabled = true
	cfg.FolderNaming = config.WebDavUseOriginalNameNoExt
	store, err := storage.NewStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	m := &Manager{
		config: cfg, storage: store, queue: newQueue(store, ""), arr: arr.New(),
		logger: zerolog.Nop(), Notifications: notifications.New(&cfg.Notifications, zerolog.Nop()),
	}
	m.initEntryCache()
	d := NewDownloadManager(m)
	const hash = "0123456789012345678901234567890123456789"
	entry := &storage.Entry{
		Name: "Show.S01-S02", OriginalFilename: "Provider folder.mkv", InfoHash: hash,
		Protocol: config.ProtocolTorrent, Action: config.DownloadActionSymlink, SavePath: t.TempDir(),
		Files: map[string]*storage.File{
			"Show.S01E01.mkv":    {Name: "Show.S01E01.mkv", InfoHash: hash, Size: 42},
			"Show.S02E01.mkv":    {Name: "Show.S02E01.mkv", InfoHash: hash, Size: 43},
			"Extras/Trailer.mkv": {Name: "Extras/Trailer.mkv", InfoHash: hash, Size: 44},
			"deleted.mkv":        {Name: "deleted.mkv", InfoHash: hash, Deleted: true},
		},
	}
	if err := store.AddOrUpdate(entry); err != nil {
		t.Fatal(err)
	}
	if err := m.queue.Add(entry); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	entry.SkipMultiSeason = true
	for range 2 {
		if err := d.download(ctx, entry); err != nil {
			t.Fatalf("download without server mount: %v", err)
		}
	}
	checkLink := func(dir, file string) {
		t.Helper()
		link := filepath.Join(entry.SavePath, dir, file)
		target, err := os.Readlink(link)
		want := filepath.Join(cfg.Mount.MountPath, "__all__", "Provider folder", file)
		if err != nil || target != want {
			t.Fatalf("%s points to %q, want %q: %v", link, target, want, err)
		}
	}
	checkLink(entry.Name, "Show.S01E01.mkv")
	checkLink(entry.Name, "Show.S02E01.mkv")
	checkLink(entry.Name, "Extras/Trailer.mkv")
	if _, err := os.Lstat(filepath.Join(entry.DownloadPath(), "deleted.mkv")); !os.IsNotExist(err) {
		t.Fatal("created a link for a deleted file")
	}
	if saved, err := m.queue.GetTorrent(hash); err != nil || !saved.IsComplete {
		t.Fatalf("queue did not complete: %v", err)
	}
	entry.SkipMultiSeason = false
	if err := d.download(ctx, entry); err != nil {
		t.Fatal(err)
	}
	checkLink(filepath.Join(entry.Name, "Show.S01"), "Show.S01E01.mkv")
	checkLink(filepath.Join(entry.Name, "Show.S02"), "Show.S02E01.mkv")

	mount := m.GetTorrentMountPath(entry)
	_, seasons := d.detectMultiSeason(entry)
	for _, candidate := range convertToMultiSeason(entry, seasons) {
		if candidate.Name != "Show.S01" {
			continue
		}
		legacy := filepath.Join(entry.SavePath, candidate.Name)
		if err := os.Rename(candidate.DownloadPath(), legacy); err != nil {
			t.Fatal(err)
		}
		old, err := m.queue.GetTorrent(candidate.InfoHash)
		if err != nil {
			t.Fatal(err)
		}
		old.MarkAsCompleted(legacy)
		if err := m.queue.Update(old); err != nil {
			t.Fatal(err)
		}
		if err := d.download(ctx, entry); err != nil {
			t.Fatal(err)
		}
		checkLink("Show.S01", "Show.S01E01.mkv")
		if _, err := os.Stat(candidate.DownloadPath()); !os.IsNotExist(err) {
			t.Fatalf("legacy season was recreated under the pack: %v", err)
		}
	}

	t.Run("reject redirected pack directory", func(t *testing.T) {
		pack := *entry
		pack.SavePath = t.TempDir()
		pack.ContentPath = ""
		season := convertToMultiSeason(&pack, seasons)[0]
		redirect := filepath.Join(pack.SavePath, "Other Pack")
		if err := os.Mkdir(redirect, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Base(redirect), pack.DownloadPath()); err != nil {
			t.Fatal(err)
		}
		if err := d.createNFSSymlinks(ctx, season, season.GetActiveFiles(), mount); err == nil {
			t.Error("created symlinks under a redirected pack directory")
		}
		if _, err := os.Stat(filepath.Join(redirect, season.Name)); !os.IsNotExist(err) {
			t.Errorf("wrote to another pack: %v", err)
		}
	})
	entry.SkipMultiSeason = true
	stopped, stop := context.WithCancel(ctx)
	stop()
	if err := d.processSymlink(stopped, entry, mount); err != context.Canceled {
		t.Fatalf("cancelled import returned %v", err)
	}
	cfg.Mount.Type = config.MountTypeDFS
	wait, end := context.WithTimeout(ctx, 40*time.Millisecond)
	defer end()
	if err := d.processSymlink(wait, entry, mount); err != context.DeadlineExceeded {
		t.Fatalf("DFS must still wait for the local mount, got %v", err)
	}
	cfg.Mount.Type = config.MountTypeNone
	entry.SavePath = t.TempDir()
	path := filepath.Join(entry.DownloadPath(), "Show.S01E01.mkv")
	if err := os.MkdirAll(entry.DownloadPath(), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/another/release", path); err != nil {
		t.Fatal(err)
	}
	if err := d.processSymlink(ctx, entry, mount); err == nil {
		t.Fatal("accepted a conflicting existing link")
	}
	if target, err := os.Readlink(path); err != nil || target != "/another/release" {
		t.Fatal("changed the existing link")
	}
	other := &storage.Entry{
		Name: "Other", OriginalFilename: entry.OriginalFilename, InfoHash: "other",
		Files: map[string]*storage.File{"Extras": {Name: "Extras", InfoHash: "other", Size: 80}},
	}
	if err := store.AddOrUpdate(other); err != nil {
		t.Fatal(err)
	}
	entry.SavePath = t.TempDir()
	if err := d.processSymlink(ctx, entry, mount); err == nil || ctx.Err() != nil {
		t.Fatalf("accepted Extras/Trailer.mkv below a regular file in the shared catalog: %v", err)
	}
	for _, name := range []string{"missing.mkv", "deleted.mkv", "../outside.mkv", "Show.S01E01.mkv"} {
		entry.SavePath = t.TempDir()
		entry.Files = map[string]*storage.File{name: {Name: name, InfoHash: hash, Size: 42}}
		if name == "Show.S01E01.mkv" {
			entry.Files[name].InfoHash = "other"
		}
		if name == "../outside.mkv" {
			if err := store.UpdateEntryItem(entry); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.processSymlink(ctx, entry, mount); err == nil || ctx.Err() != nil {
			t.Fatalf("expected immediate catalog rejection for %q, got %v", name, err)
		}
	}
}
