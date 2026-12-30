package manager

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

func TestDeleteEntryFilesRefusesCategoryDir(t *testing.T) {
	config.Reset()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)

	for _, name := range []string{"", ".", "..", ".." + string(os.PathSeparator) + "downloads-copy", "release" + string(os.PathSeparator) + ".."} {
		t.Run(name, func(t *testing.T) {
			queue, entry, downloadedPath := newQueueDeleteTest(t)
			neighbor := filepath.Join(filepath.Dir(entry.SavePath), "downloads-copy")
			if err := os.Mkdir(neighbor, 0o755); err != nil {
				t.Fatal(err)
			}
			entry.Name = name
			if err := queue.Update(entry); err != nil {
				t.Fatal(err)
			}

			if err := queue.Delete(entry.InfoHash, true, nil); err != nil {
				t.Fatal(err)
			}
			for _, keep := range []string{downloadedPath, neighbor} {
				if _, err := os.Stat(keep); err != nil {
					t.Errorf("unsafe delete removed %q: %v", keep, err)
				}
			}
			if _, err := queue.GetTorrent(entry.InfoHash); err == nil {
				t.Fatal("expected queue entry to be removed")
			}
		})
	}
}

func TestDeleteEntryFilesRefusesIntermediateSymlink(t *testing.T) {
	config.Reset()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)

	for _, outside := range []bool{false, true} {
		label := "inside category"
		if outside {
			label = "outside category"
		}
		t.Run(label, func(t *testing.T) {
			queue, entry, downloadedPath := newQueueDeleteTest(t)
			target := downloadedPath
			if outside {
				target = t.TempDir()
			}
			child := filepath.Join(target, "Season 01")
			if err := os.Mkdir(child, 0o755); err != nil {
				t.Fatal(err)
			}
			parent := filepath.Join(entry.SavePath, "Release")
			if err := os.Symlink(target, parent); err != nil {
				t.Fatal(err)
			}

			entry.Name = filepath.Join("Release", "Season 01")
			if err := queue.Update(entry); err != nil {
				t.Fatal(err)
			}
			if err := queue.Delete(entry.InfoHash, true, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(child); err != nil {
				t.Fatalf("unsafe delete removed %q: %v", child, err)
			}
		})
	}
}

func TestDeleteEntryFilesPreservesNestedSibling(t *testing.T) {
	config.Reset()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)

	queue, entry, downloadedPath := newQueueDeleteTest(t)
	entry.Name = filepath.Join(filepath.Base(downloadedPath), "Season 01")
	child := entry.DownloadPath()
	sibling := filepath.Join(downloadedPath, "Season 02")
	for _, dir := range []string{child, sibling} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := queue.Update(entry); err != nil {
		t.Fatal(err)
	}

	if err := queue.Delete(entry.InfoHash, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(child); !os.IsNotExist(err) {
		t.Fatalf("expected season to be removed, got %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("expected sibling season to remain: %v", err)
	}
}

func TestDeletePersistedSeasonUnderPack(t *testing.T) {
	config.Reset()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)

	for _, redirect := range []string{"none", "inside", "outside"} {
		t.Run(redirect, func(t *testing.T) {
			queue, parent, _ := newQueueDeleteTest(t)
			parent.Protocol = config.ProtocolTorrent
			children := convertToMultiSeason(parent, []SeasonInfo{
				{Name: "Season 01", InfoHash: "1111111111111111"},
				{Name: "Season 02", InfoHash: "2222222222222222"},
			})
			season := children[0]
			if err := queue.Add(season); err != nil {
				t.Fatal(err)
			}
			target := parent.DownloadPath()
			if redirect != "none" {
				if redirect == "inside" {
					target = filepath.Join(parent.SavePath, "Other Pack")
				} else {
					target = t.TempDir()
				}
				if err := os.Rename(parent.DownloadPath(), filepath.Join(parent.SavePath, "Original Pack")); err != nil {
					t.Fatal(err)
				}
				linkTarget := target
				if redirect == "inside" {
					linkTarget = filepath.Base(target)
				}
				if err := os.Symlink(linkTarget, parent.DownloadPath()); err != nil {
					t.Fatal(err)
				}
			}
			child := filepath.Join(target, "Season 01")
			sibling := filepath.Join(target, "Season 02")
			legacy := filepath.Join(parent.SavePath, "Season 01")
			for _, dir := range []string{child, sibling, legacy} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "sentinel"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_ = queue.Delete(parent.InfoHash, false, nil)
			if err := queue.Delete(season.InfoHash, true, nil); err != nil {
				t.Fatal(err)
			}
			remaining := []string{sibling, legacy}
			if redirect != "none" {
				remaining = append(remaining, child)
			} else if _, err := os.Stat(child); !os.IsNotExist(err) {
				t.Errorf("season remains: %v", err)
			}
			for _, dir := range remaining {
				if _, err := os.Stat(filepath.Join(dir, "sentinel")); err != nil {
					t.Errorf("expected sentinel in %q: %v", dir, err)
				}
			}
		})
	}
}

func TestDownloadPathIgnoresUnrelatedContentPath(t *testing.T) {
	savePath := t.TempDir()
	for _, path := range []string{
		"",
		filepath.Join(savePath, "previous-name"),
		filepath.Join(savePath, "Pack", "wrong-child"),
		filepath.Join(savePath, "Pack", "Section", "Season 01"),
		filepath.Join(t.TempDir(), "Pack", "Season 01"),
	} {
		entry := &storage.Entry{Protocol: config.ProtocolTorrent, SavePath: savePath, Name: "Season 01", ContentPath: path}
		if got, want := entry.DownloadPath(), filepath.Join(savePath, "Season 01"); got != want {
			t.Errorf("ContentPath %q: DownloadPath = %q, want %q", path, got, want)
		}
	}
}
