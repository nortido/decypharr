package arr

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCleanupQueueImportsEachDownloadOnce(t *testing.T) {
	// A season pack appears once per episode, all with the same downloadId.
	record := `{"id":%d,"status":"completed","trackedDownloadStatus":"warning","downloadId":"pack-1","statusMessages":[{"title":"Release","messages":["Found matching series via grab history, but release was matched to series by ID. Automatic import is not possible."]}]}`
	records := make([]string, 22)
	for i := range records {
		records[i] = fmt.Sprintf(record, i+1)
	}

	var lookups atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/queue":
			_, _ = fmt.Fprintf(w, `{"totalRecords":%d,"records":[%s]}`, len(records), strings.Join(records, ","))
		case "GET /api/v3/manualimport":
			lookups.Add(1)
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	s := testService(Arr{Host: server.URL, Token: "secret", Type: Sonarr})
	if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
		t.Fatal(err)
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("manual import lookups = %d, want 1", got)
	}
}

func TestCleanupQueueBacksOffWhenNothingIsImportable(t *testing.T) {
	// A partial season pack: every file is imported, but Sonarr keeps the item
	// queued because the pack lacks some episodes it expected.
	queue := `{"totalRecords":1,"records":[{"id":1,"status":"completed","trackedDownloadStatus":"warning","downloadId":"pack-1","statusMessages":[{"title":"Release","messages":["Found matching series via grab history, but release was matched to series by ID. Automatic import is not possible."]}]}]}`
	var queued atomic.Bool
	queued.Store(true)
	var lookups, posts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/queue":
			if queued.Load() {
				_, _ = fmt.Fprint(w, queue)
			} else {
				_, _ = fmt.Fprint(w, `{"totalRecords":0,"records":[]}`)
			}
		case "GET /api/v3/manualimport":
			lookups.Add(1)
			_, _ = fmt.Fprint(w, `[{"path":"/downloads/Pack/S05E01.mkv","series":{"id":7},"episodes":[{"id":1}],"quality":{"quality":{"id":3}},"rejections":[{"reason":"Episode file already imported","type":"permanent"}]}]`)
		case "POST /api/v3/command":
			posts.Add(1)
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	s := testService(Arr{Host: server.URL, Token: "secret", Type: Sonarr})
	for range 3 {
		if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
			t.Fatal(err)
		}
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("manual import lookups = %d, want 1 (backed off after the first)", got)
	}
	if got := posts.Load(); got != 0 {
		t.Fatalf("command submissions = %d, want 0", got)
	}

	// Once the item leaves the queue its backoff is forgotten, so a later
	// re-grab with the same downloadId is tried straight away.
	queued.Store(false)
	if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
		t.Fatal(err)
	}
	queued.Store(true)
	if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
		t.Fatal(err)
	}
	if got := lookups.Load(); got != 2 {
		t.Fatalf("manual import lookups = %d, want 2 after the item left and returned", got)
	}
}

type stuckQueue struct {
	queued      atomic.Bool
	healthy     atomic.Bool
	dropNext    atomic.Bool
	refuseFirst int
	lookups     atomic.Int64
	commands    atomic.Int64
}

func (q *stuckQueue) serve(t *testing.T) *httptest.Server {
	t.Helper()
	record := `{"id":%d,"status":"completed","trackedDownloadStatus":%q,"downloadId":"pack-1","statusMessages":[{"title":"Release","messages":["Found matching series via grab history, but release was matched to series by ID. Automatic import is not possible."]}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/queue":
			if !q.queued.Load() {
				_, _ = fmt.Fprint(w, `{"totalRecords":0,"records":[]}`)
				return
			}
			flag := "warning"
			if q.healthy.Load() {
				flag = "ok"
			}
			_, _ = fmt.Fprintf(w, `{"totalRecords":2,"records":[%s,%s]}`, fmt.Sprintf(record, 1, flag), fmt.Sprintf(record, 2, flag))
		case "GET /api/v3/manualimport":
			q.lookups.Add(1)
			_, _ = fmt.Fprint(w, `[{"path":"/downloads/Show.S01/Show.S01E01.mkv","series":{"id":7},"seasonNumber":1,"episodes":[{"id":101}],"quality":{"quality":{"id":3}}}]`)
		case "POST /api/v3/command":
			attempt := q.commands.Add(1)
			if q.dropNext.CompareAndSwap(true, false) {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
				return
			}
			if attempt == 1 && q.refuseFirst != 0 {
				http.Error(w, http.StatusText(q.refuseFirst), q.refuseFirst)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"id":1,"status":"queued"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestCleanupQueueDoesNotImportTheSameDownloadTwice(t *testing.T) {
	q := &stuckQueue{}
	q.queued.Store(true)
	s := testService(Arr{Host: q.serve(t).URL, Token: "secret", Type: Sonarr})

	// The arr took the import but the download is still in its queue. Importing
	// it again would only replace the same files again.
	for _, healthy := range []bool{false, true, false} {
		q.healthy.Store(healthy)
		if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
			t.Fatal(err)
		}
	}
	if got := q.commands.Load(); got != 1 {
		t.Fatalf("manual import commands = %d, want 1", got)
	}
	if got := q.lookups.Load(); got != 1 {
		t.Fatalf("manual import lookups = %d, want 1", got)
	}

	// Once the download leaves the queue it is forgotten, so a download with
	// the same ID showing up later is imported again.
	q.queued.Store(false)
	if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
		t.Fatal(err)
	}
	q.queued.Store(true)
	if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
		t.Fatal(err)
	}
	if got := q.commands.Load(); got != 2 {
		t.Fatalf("manual import commands after the download came back = %d, want 2", got)
	}
}

func TestCleanupQueueRetriesAnImportTheArrRefused(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			q := &stuckQueue{refuseFirst: status}
			q.queued.Store(true)
			s := testService(Arr{Host: q.serve(t).URL, Token: "secret", Type: Sonarr})

			for cycle, want := range []int64{1, 2, 2} {
				if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
					t.Fatal(err)
				}
				if got := q.commands.Load(); got != want {
					t.Fatalf("manual import commands after cycle %d = %d, want %d", cycle+1, got, want)
				}
			}
		})
	}
}

func TestCleanupQueueDoesNotRepeatAnUnconfirmedImport(t *testing.T) {
	q := &stuckQueue{}
	q.queued.Store(true)
	q.dropNext.Store(true)
	s := testService(Arr{Host: q.serve(t).URL, Token: "secret", Type: Sonarr})
	for range 2 {
		if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
			t.Fatal(err)
		}
	}
	if got := q.commands.Load(); got != 1 {
		t.Fatalf("manual import commands after lost response = %d, want 1", got)
	}
}

func TestCleanupQueueTracksImportsSeparatelyForEachArr(t *testing.T) {
	a, b := &stuckQueue{}, &stuckQueue{}
	a.queued.Store(true)
	b.queued.Store(true)
	s := testService(Arr{Host: a.serve(t).URL, Token: "secret", Type: Sonarr})
	s.AddOrUpdate(Arr{Name: "other", Host: b.serve(t).URL, Token: "secret", Type: Sonarr})
	for _, name := range []string{"arr", "other", "arr", "other"} {
		if err := s.CleanupQueue(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	if x, y := a.commands.Load(), b.commands.Load(); x != 1 || y != 1 {
		t.Fatalf("import commands per Arr = %d, %d, want 1, 1", x, y)
	}
}
