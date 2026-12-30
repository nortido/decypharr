package link

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"
	debrid "github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

type mintingClient struct {
	debrid.Client
	url     string
	minted  atomic.Int64
	deleted atomic.Int64
}

func (c *mintingClient) GetDownloadLink(context.Context, string, *types.File) (types.DownloadLink, error) {
	c.minted.Add(1)
	return types.DownloadLink{Debrid: "provider", Filename: "file.mkv", Link: "file", DownloadLink: c.url}, nil
}

func (c *mintingClient) DeleteLink(types.DownloadLink) error {
	c.deleted.Add(1)
	return nil
}

func linkEntry() *storage.Entry {
	return &storage.Entry{
		InfoHash:       "hash",
		ActiveProvider: "provider",
		Files:          map[string]*storage.File{"file.mkv": {Name: "file.mkv"}},
		Providers: map[string]*storage.ProviderEntry{
			"provider": {ID: "1", Files: map[string]*storage.ProviderFile{"file.mkv": {Id: "1", Link: "file"}}},
		},
	}
}

func refusingCDN(t *testing.T, status int) (cdn *httptest.Server, healthy *atomic.Bool) {
	healthy = &atomic.Bool{}
	cdn = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(status)
		}
	}))
	t.Cleanup(cdn.Close)
	return cdn, healthy
}

func TestRefusedLinkIsNotRememberedOrReplacedEveryTime(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			cdn, healthy := refusingCDN(t, status)
			client := &mintingClient{url: cdn.URL}
			clients := xsync.NewMap[string, debrid.Client]()
			clients.Store("provider", client)
			service := New(clients, nil, nil, nil, cdn.Client(), 0, zerolog.Nop())

			for range 20 {
				_, err := service.GetLink(t.Context(), linkEntry(), "file.mkv")
				if linkErr := GetLinkError(err); linkErr == nil || !linkErr.IsPermanent() {
					t.Fatalf("GetLink() error = %v, want a permanent link error", err)
				}
			}
			if deleted := client.deleted.Load(); deleted != 1 {
				t.Errorf("replaced the link %d times in 20 reads, want 1", deleted)
			}

			key := "hash:file.mkv"
			service.Clear()
			if _, err := service.GetLink(t.Context(), linkEntry(), "file.mkv"); err == nil || client.deleted.Load() != 1 {
				t.Fatalf("GetLink() after reset = %v, replacements = %d, want refusal without replacement", err, client.deleted.Load())
			}
			service.replaced.Store(key, time.Now().Add(-replaceInterval))
			service.Clear()
			if _, ok := service.replaced.Load(key); ok {
				t.Fatal("nightly reset retained an expired replacement")
			}
			if _, err := service.GetLink(t.Context(), linkEntry(), "file.mkv"); err == nil || client.deleted.Load() != 2 {
				t.Fatalf("GetLink() after cooldown = %v, replacements = %d, want refusal and one new replacement", err, client.deleted.Load())
			}

			// The CDN serves the file again: so does the next read.
			healthy.Store(true)
			if _, err := service.GetLink(t.Context(), linkEntry(), "file.mkv"); err != nil {
				t.Fatalf("GetLink() after recovery error = %v", err)
			}
		})
	}
}

func TestRefusedLinkIsReplacedInTheSameRead(t *testing.T) {
	refused, _ := refusingCDN(t, http.StatusUnauthorized)
	var validated atomic.Int64
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			validated.Add(1)
		}
	}))
	t.Cleanup(fresh.Close)

	client := &replacingClient{mintingClient: mintingClient{url: refused.URL}, next: fresh.URL}
	clients := xsync.NewMap[string, debrid.Client]()
	clients.Store("provider", client)
	service := New(clients, nil, nil, nil, fresh.Client(), 0, zerolog.Nop())

	link, err := service.GetLink(t.Context(), linkEntry(), "file.mkv")
	if err != nil || link.DownloadLink != fresh.URL {
		t.Fatalf("GetLink() = %q, %v, want the new link", link.DownloadLink, err)
	}
	if validated.Load() != 1 || client.minted.Load() != 2 {
		t.Fatalf("validated %d times, fetched %d links, want 1 and 2", validated.Load(), client.minted.Load())
	}
}

type replacingClient struct {
	mintingClient
	next string
}

func (c *replacingClient) DeleteLink(link types.DownloadLink) error {
	c.url = c.next
	return c.mintingClient.DeleteLink(link)
}

func TestOtherPermanentValidationStillExpires(t *testing.T) {
	var healthy atomic.Bool
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.Header().Set("X-Error", "file_not_available")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(cdn.Close)
	client := &mintingClient{url: cdn.URL}
	clients := xsync.NewMap[string, debrid.Client]()
	clients.Store("provider", client)
	service := New(clients, nil, nil, nil, cdn.Client(), 0, zerolog.Nop())

	if _, err := service.GetLink(t.Context(), linkEntry(), "file.mkv"); GetLinkError(err) == nil {
		t.Fatalf("GetLink() error = %v, want provider error", err)
	}
	healthy.Store(true)
	if _, err := service.GetLink(t.Context(), linkEntry(), "file.mkv"); GetLinkError(err) == nil {
		t.Fatalf("GetLink() error = %v, want cached provider error", err)
	}
	cached, ok := service.validated.Load(cdn.URL)
	if !ok {
		t.Fatal("provider error was not cached")
	}
	cached.at = time.Now().Add(-failedValidationTTL)
	service.validated.Store(cdn.URL, cached)
	if _, err := service.GetLink(t.Context(), linkEntry(), "file.mkv"); err != nil {
		t.Fatalf("GetLink() after validation TTL: %v", err)
	}
	if deleted := client.deleted.Load(); deleted != 0 {
		t.Fatalf("replacements = %d, want 0", deleted)
	}
}

func TestStalledHeadBoundedWithoutDeletingOnCancellation(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer cdn.Close()
	client := &mintingClient{url: cdn.URL}
	clients := xsync.NewMap[string, debrid.Client]()
	clients.Store("provider", client)
	s := New(clients, nil, nil, nil, cdn.Client(), 0, zerolog.Nop())
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := s.GetLink(ctx, linkEntry(), "file.mkv"); !errors.Is(err, context.DeadlineExceeded) || client.deleted.Load() != 0 {
		t.Errorf("canceled HEAD: err=%v deleted=%d", err, client.deleted.Load())
	}
	long, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	_, err := s.GetLink(long, linkEntry(), "file.mkv")
	if long.Err() != nil || !errors.Is(err, context.DeadlineExceeded) || client.deleted.Load() != 0 {
		t.Errorf("HEAD timeout: err=%v deleted=%d caller=%v", err, client.deleted.Load(), long.Err())
	}
}
