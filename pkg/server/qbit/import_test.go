package qbit

import (
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/pkg/arr"
	debridTypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/manager"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

func TestQBitAddReturnsOKWithNoProviderAndKeepsCategory(t *testing.T) {
	config.Reset()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)
	m := manager.New()
	t.Cleanup(func() {
		if err := m.Stop(); err != nil {
			t.Error(err)
		}
	})
	hash := "0123456789ABCDEF0123456789ABCDEF01234567"
	request := httptest.NewRequest(http.MethodPost, "/api/v2/torrents/add", strings.NewReader("urls=magnet:?xt=urn:btih:"+hash+"&category=movies"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request = request.WithContext(context.WithValue(request.Context(), arrKey, arr.Arr{Name: "radarr"}))
	q := &QBit{manager: m, downloadFolder: t.TempDir(), logger: zerolog.Nop()}
	response := httptest.NewRecorder()
	q.handleTorrentsAdd(response, request)
	if response.Code != http.StatusOK || response.Body.String() != "Ok." {
		t.Fatalf("add response = %d %q", response.Code, response.Body.String())
	}
	entry, err := m.Queue().GetTorrent(hash)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Category != "movies" || entry.SavePath != filepath.Join(q.downloadFolder, "movies") || entry.InfoHash != strings.ToLower(hash) {
		t.Fatalf("entry = %#v", entry)
	}
}

func TestQBitErrorStatusAndHashConversion(t *testing.T) {
	entry := &storage.Entry{InfoHash: "ABCDEF", Status: debridTypes.TorrentStatusError, State: storage.EntryStateDownloading}
	got := convertToQBitTorrentTorrent(entry)
	if got.Hash != "abcdef" || got.State != storage.EntryStateError {
		t.Fatalf("torrent = %#v", got)
	}
}

func TestQBitMissingTorrentFileKeepsTypedInputError(t *testing.T) {
	err := (&QBit{}).addTorrent(t.Context(), &multipart.FileHeader{Filename: "missing.torrent"}, arr.Arr{}, "movies", "", "", "", false, false)
	var typed *customerror.Error
	if !errors.As(err, &typed) || typed.Code != "invalid_torrent" || typed.StatusCode() != http.StatusBadRequest || !typed.IsPermanent() {
		t.Fatalf("input error = %v", err)
	}
}

func TestSetCategoryOnlyUpdatesSelectedHashes(t *testing.T) {
	config.Reset()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)
	m := manager.New()
	t.Cleanup(func() { _ = m.Stop() })
	q := &QBit{manager: m, logger: zerolog.Nop()}
	for _, hash := range []string{"aaa", "bbb", "ccc"} {
		if err := m.Queue().Add(&storage.Entry{InfoHash: hash, Category: "tv"}); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/torrents/setCategory", strings.NewReader("hashes=AAA%7Cbbb&category=movies"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	q.categoryContext(hashesContext(http.HandlerFunc(q.handleSetCategory))).ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("setCategory returned %d: %s", w.Code, w.Body)
	}
	for hash, want := range map[string]string{"aaa": "movies", "bbb": "movies", "ccc": "tv"} {
		item, err := m.Queue().GetTorrent(hash)
		if err != nil || item.Category != want {
			t.Fatalf("expected %s in %s, got %+v, error %v", hash, want, item, err)
		}
	}
}
