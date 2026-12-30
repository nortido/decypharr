package share

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/facetfs"
)

func TestHandleKeyPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nfs", "handle.key")

	first, err := loadHandleKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 32 {
		t.Fatalf("key length = %d, want 32", len(first))
	}

	second, err := loadHandleKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("handle key changed between loads — client filehandles would go stale on restart")
	}
}

func TestAllowsFiltersNetworks(t *testing.T) {
	networks, err := parseNetworks([]string{"192.168.0.0/16", "127.0.0.1", "::1/128"})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		ip   string
		want bool
	}{
		{"192.168.4.20", true},
		{"127.0.0.1", true},
		{"::1", true},
		{"10.1.2.3", false},
		{"8.8.8.8", false},
		{"::ffff:192.168.1.1", true}, // 4-in-6 mapped
	}
	for _, tc := range cases {
		addr := &net.TCPAddr{IP: net.ParseIP(tc.ip), Port: 1}
		if got := allows(networks, addr); got != tc.want {
			t.Errorf("allows(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}

func TestParseNetworksRejectsEmpty(t *testing.T) {
	if _, err := parseNetworks([]string{" ", ""}); err == nil {
		t.Fatal("expected an error for an empty network list")
	}
}

func TestNFSImportModeKeepsExportReadOnly(t *testing.T) {
	mgr := testManager(t)
	addEntry(t, mgr, "Movie", map[string]int64{"movie.mkv": 100})
	ctx := t.Context()
	enabled := true
	export, err := NewExport(ctx, mgr, config.ShareCache{Enabled: &enabled, Dir: t.TempDir(), MaxSize: "1GB"})
	if err != nil {
		t.Fatal(err)
	}
	defer export.Close()
	fsys := NewNFS(mgr, export, config.NFS{}).fsys
	const dir = "/__all__/Movie"
	const path = dir + "/movie.mkv"
	d, err := fsys.OpenFile(ctx, dir, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	entries, err := d.Readdir(-1)
	if err != nil || len(entries) != 1 {
		t.Fatalf("readdir: %v, %d entries", err, len(entries))
	}
	if mode := entries[0].Mode(); mode != 0o666 {
		t.Errorf("readdir mode = %v, want 0666", mode)
	}
	if _, err := d.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Readdir(-1); err != nil {
		t.Fatal(err)
	}
	checkMode := func(info fs.FileInfo, err error, want fs.FileMode) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Errorf("%s mode = %v, want %v", info.Name(), info.Mode(), want)
		}
	}
	info, err := fsys.Stat(ctx, path)
	checkMode(info, err, 0o666)
	info, err = fsys.Stat(ctx, dir)
	checkMode(info, err, fs.ModeDir|0o555)
	info, err = export.FileSystem().Stat(ctx, path)
	checkMode(info, err, 0o444)
	f, err := fsys.OpenFile(ctx, path, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err = f.Stat()
	checkMode(info, err, 0o666)
	if _, ok := f.(io.ReaderAt); !ok {
		t.Fatal("NFS lost positioned reads")
	}
	if n, err := f.Write([]byte("x")); n != 0 || err == nil {
		t.Fatalf("read handle write: n=%d err=%v", n, err)
	}
	for _, flag := range []int{os.O_WRONLY, os.O_RDWR, os.O_APPEND, os.O_CREATE, os.O_TRUNC} {
		if _, err := fsys.OpenFile(ctx, path, flag, 0); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("open flag %#x: %v, want permission denied", flag, err)
		}
	}
}

type testReadFS struct {
	facetfs.FileSystem
	handle facetfs.File
}

func (f testReadFS) OpenFile(context.Context, string, int, fs.FileMode) (facetfs.File, error) {
	return f.handle, nil
}

type readAtFunc func([]byte, int64) (int, error)

func (f readAtFunc) ReadAt(p []byte, off int64) (int, error) { return f(p, off) }

func TestNFSReadDeadlineOwnsLateBuffer(t *testing.T) {
	release := make(chan struct{})
	closed := make(chan struct{})
	file := newFile(nil, readAtFunc(func(p []byte, offset int64) (int, error) {
		if offset == 1 {
			return 0, context.DeadlineExceeded
		}
		if offset == 2 {
			return copy(p, "ok"), nil
		}
		<-release
		return copy(p, "late"), nil
	}), func() error { close(closed); return nil })
	server := nfsFilesystem{testReadFS{handle: file}}
	handle, err := server.OpenFile(t.Context(), "file", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	reader := handle.(io.ReaderAt)
	p := []byte("safe")
	if _, err := reader.ReadAt(p, 1); !errors.Is(err, syscall.EIO) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("retryable NFS status: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, err := reader.ReadAt(p, 0); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, syscall.EIO) {
			t.Errorf("stalled read: %v", err)
		}
	case <-time.After(10 * time.Second):
		close(release)
		<-done
		handle.Close()
		t.Fatal("NFS read blocked beyond RPC budget")
	}
	if n, err := reader.ReadAt(p, 2); n != 2 || err != nil {
		t.Errorf("healthy read: %d %v", n, err)
	}
	if err := handle.Close(); err != nil {
		t.Error(err)
	}
	select {
	case <-closed:
		t.Error("closed during background read")
	default:
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("deferred close lost")
	}
	if string(p) != "okfe" {
		t.Fatalf("late write to RPC buffer: %q", p)
	}
}
