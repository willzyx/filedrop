package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCleanName(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"a.txt", "a.txt", true},
		{"отчёт 1.pdf", "отчёт 1.pdf", true},
		{"../x", "x", true},
		{"a/b", "b", true},
		{"/etc/passwd", "passwd", true},
		{".bashrc", ".bashrc", true},
		{"", "", false},
		{".", "", false},
		{"..", "", false},
		{"/", "", false},
		{"a\x00b", "", false},
		{strings.Repeat("x", maxNameLen), strings.Repeat("x", maxNameLen), true},
		{strings.Repeat("x", maxNameLen+1), "", false},
	} {
		got, err := cleanName(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("cleanName(%q) = %q, %v; want %q, ok=%v", tc.in, got, err, tc.want, tc.ok)
		}
	}
}

func TestSplitExt(t *testing.T) {
	for _, tc := range []struct{ in, stem, ext string }{
		{"model.stl", "model", ".stl"},
		{"archive.tar.gz", "archive.tar", ".gz"},
		{"README", "README", ""},
		{".bashrc", ".bashrc", ""},
		{".config.json", ".config", ".json"},
	} {
		stem, ext := splitExt(tc.in)
		if stem != tc.stem || ext != tc.ext {
			t.Errorf("splitExt(%q) = %q, %q; want %q, %q", tc.in, stem, ext, tc.stem, tc.ext)
		}
	}
}

func TestPublishUnique(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"model.stl", []string{"model.stl", "model (1).stl", "model (2).stl"}},
		{"README", []string{"README", "README (1)", "README (2)"}},
		{".bashrc", []string{".bashrc", ".bashrc (1)", ".bashrc (2)"}},
		{"a.tar.gz", []string{"a.tar.gz", "a.tar (1).gz", "a.tar (2).gz"}},
	} {
		dir := t.TempDir()
		for i, want := range tc.want {
			content := fmt.Sprint(i)
			final, _, err := receive(dir, tc.name, strings.NewReader(content))
			if err != nil {
				t.Fatal(err)
			}
			if final != want {
				t.Errorf("upload %d of %q stored as %q, want %q", i, tc.name, final, want)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, final)); string(b) != content {
				t.Errorf("%s contains %q, want %q", final, b, content)
			}
		}
		assertNoPart(t, dir)
	}
}

func TestSendReceive(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(newHandler(dir))
	defer srv.Close()

	src := filepath.Join(t.TempDir(), "отчёт #1 a+b.bin")
	data := make([]byte, 3<<20)
	rand.Read(data)
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"отчёт #1 a+b.bin", "отчёт #1 a+b (1).bin"} {
		final, size, err := sendFile(newClient(), srv.URL, src)
		if err != nil {
			t.Fatal(err)
		}
		if final != want || size != int64(len(data)) {
			t.Fatalf("sendFile = %q, %d; want %q, %d", final, size, want, len(data))
		}
		got, err := os.ReadFile(filepath.Join(dir, final))
		if err != nil {
			t.Fatal(err)
		}
		if sha256.Sum256(got) != sha256.Sum256(data) {
			t.Fatalf("%s: sha256 differs from the source", final)
		}
	}
	assertNoPart(t, dir)
}

func TestSendEmptyFile(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(newHandler(dir))
	defer srv.Close()
	src := filepath.Join(t.TempDir(), "empty")
	os.WriteFile(src, nil, 0o644)
	final, size, err := sendFile(newClient(), srv.URL, src)
	if err != nil || final != "empty" || size != 0 {
		t.Fatalf("sendFile = %q, %d, %v", final, size, err)
	}
	if st, err := os.Stat(filepath.Join(dir, "empty")); err != nil || st.Size() != 0 {
		t.Fatalf("stat: %v, %v", st, err)
	}
}

func TestBadRequests(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(newHandler(dir))
	defer srv.Close()
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodPut, "/f/..", http.StatusBadRequest},
		{http.MethodPut, "/f/", http.StatusBadRequest},
		{http.MethodPut, "/f/%00", http.StatusBadRequest},
		{http.MethodGet, "/f/x", http.StatusMethodNotAllowed},
		{http.MethodPut, "/x", http.StatusNotFound},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, strings.NewReader("data"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, resp.StatusCode, tc.status)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("dir is not empty: %v", entries)
	}
}

// An upload cut short must leave neither the file nor its .part behind.
func TestAbortedUpload(t *testing.T) {
	dir := t.TempDir()
	h := newHandler(dir)
	handled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handled)
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "PUT /f/cut.bin HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n0123456789")
	time.Sleep(100 * time.Millisecond) // let the handler create the .part file
	conn.Close()

	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not finish")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("dir is not empty: %v", entries)
	}
}

func TestAnnounceJSON(t *testing.T) {
	const want = `{"v":1,"name":"ivan@printer-pc","user":"ivan","host":"printer-pc","port":40123}`
	a := announce{V: 1, Name: "ivan@printer-pc", User: "ivan", Host: "printer-pc", Port: 40123}
	b, err := json.Marshal(a)
	if err != nil || string(b) != want {
		t.Fatalf("Marshal = %s, %v; want %s", b, err, want)
	}
	var back announce
	if err := json.Unmarshal([]byte(want), &back); err != nil || back != a {
		t.Fatalf("Unmarshal = %+v, %v", back, err)
	}
}

func TestPickPeer(t *testing.T) {
	peers := []peer{
		{"anna@printer-pc", "192.168.1.20:38211"},
		{"ivan@laptop", "192.168.1.31:45007"},
		{"ivan@printer-pc", "192.168.1.20:40123"},
		{"ivan@printer-pc2", "192.168.1.21:40000"},
	}
	pick := func(peers []peer, to, input string) (string, error) {
		p, err := pickPeer(peers, to, strings.NewReader(input), io.Discard)
		return p.Name, err
	}
	for _, tc := range []struct {
		to, input, want string
		ok              bool
	}{
		{"laptop", "", "ivan@laptop", true},
		{"ivan@printer-pc", "", "ivan@printer-pc", true}, // exact match beats ivan@printer-pc2
		{"ivan@printer", "", "", false},                  // ambiguous
		{"bob", "", "", false},
		{"", "2\n", "ivan@laptop", true},
		{"", "4", "ivan@printer-pc2", true},
		{"", "0\n", "", false},
		{"", "5\n", "", false},
		{"", "x\n", "", false},
		{"", "", "", false},
	} {
		got, err := pick(peers, tc.to, tc.input)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("pickPeer(to=%q, input=%q) = %q, %v; want %q, ok=%v", tc.to, tc.input, got, err, tc.want, tc.ok)
		}
	}
	if got, err := pick(peers[:1], "", ""); err != nil || got != "anna@printer-pc" {
		t.Errorf("single service: %q, %v", got, err)
	}
	if _, err := pick(nil, "", ""); !errors.Is(err, errNoServices) {
		t.Errorf("no services: %v", err)
	}
}

func TestHumanSize(t *testing.T) {
	for n, want := range map[int64]string{
		0:          "0 B",
		999:        "999 B",
		1000:       "1.0 KB",
		12_300_000: "12.3 MB",
		999_960:    "1.0 MB",
		5e12:       "5.0 TB",
	} {
		if got := humanSize(n); got != want {
			t.Errorf("humanSize(%d) = %q, want %q", n, got, want)
		}
	}
}

// TestDiscovery runs a responder on the real port and finds it with discover.
// It needs a multicast-capable interface and is skipped without one.
func TestDiscovery(t *testing.T) {
	ifaces, err := multicastIfaces()
	if err != nil || len(ifaces) == 0 {
		t.Skip("no multicast-capable interface")
	}
	uc, err := listenDiscovery()
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()
	newJoiner(uc).joinAll()

	name := fmt.Sprintf("test-%d@filedrop", time.Now().UnixNano())
	payload, _ := json.Marshal(announce{V: 1, Name: name, User: "test", Host: "filedrop", Port: 12345})
	go respond(uc, payload)

	peers, err := discover(time.Second)
	if errors.Is(err, syscall.EPERM) {
		t.Skip(err) // e.g. a VPN client that only lets 224.0.0.0/24 bypass its tunnel
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range peers {
		if p.Name == name {
			if !strings.HasSuffix(p.Addr, ":12345") {
				t.Errorf("addr %q, want port 12345", p.Addr)
			}
			return
		}
	}
	t.Fatalf("%s not found among %v", name, peers)
}

func assertNoPart(t *testing.T, dir string) {
	t.Helper()
	parts, _ := filepath.Glob(filepath.Join(dir, ".*.part"))
	if len(parts) > 0 {
		t.Errorf("leftover .part files: %v", parts)
	}
}
