package main

import (
	"bytes"
	"context"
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
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// eachMode runs fn for both kinds of temporary file. newRV returns a receiver
// with a new empty directory.
func eachMode(t *testing.T, fn func(t *testing.T, newRV func() *receiver)) {
	for _, unnamed := range []bool{true, false} {
		name := "part"
		if unnamed {
			name = "unnamed"
		}
		t.Run(name, func(t *testing.T) {
			fn(t, func() *receiver {
				rv := newReceiver(t.TempDir(), 0)
				if unnamed && !rv.unnamed {
					t.Skip("unnamed temporary files do not work in " + rv.dir)
				}
				rv.unnamed = unnamed
				return rv
			})
		})
	}
}

// assertFiles checks that dir holds exactly the named files, hidden ones included.
func assertFiles(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, e := range entries {
		got = append(got, e.Name())
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", dir, got, want)
	}
}

func writeFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// startUpload opens a connection and sends the start of an upload that
// declares more bytes than it sends.
func startUpload(t *testing.T, srv *httptest.Server, name string) net.Conn {
	t.Helper()
	addr := srv.Listener.Addr().String()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	fmt.Fprintf(conn, "PUT /f/%s HTTP/1.1\r\nHost: %s\r\nContent-Length: 1000000\r\n\r\n0123456789", name, addr)
	return conn
}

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
		{"a\nb", "", false},
		{"\x1b[31mred\x1b[0m.txt", "", false},
		{"a\u009bb", "", false}, // C1 control
		{"a\tb/c", "", false},   // in a path element that is dropped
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
	eachMode(t, func(t *testing.T, newRV func() *receiver) {
		for _, tc := range []struct {
			name string
			want []string
		}{
			{"model.stl", []string{"model.stl", "model (1).stl", "model (2).stl"}},
			{"README", []string{"README", "README (1)", "README (2)"}},
			{".bashrc", []string{".bashrc", ".bashrc (1)", ".bashrc (2)"}},
			{"a.tar.gz", []string{"a.tar.gz", "a.tar (1).gz", "a.tar (2).gz"}},
		} {
			rv := newRV()
			for i, want := range tc.want {
				content := fmt.Sprint(i)
				final, _, err := rv.receive(tc.name, strings.NewReader(content))
				if err != nil {
					t.Fatal(err)
				}
				if final != want {
					t.Errorf("upload %d of %q stored as %q, want %q", i, tc.name, final, want)
				}
				if b, _ := os.ReadFile(filepath.Join(rv.dir, final)); string(b) != content {
					t.Errorf("%s contains %q, want %q", final, b, content)
				}
			}
			assertFiles(t, rv.dir, tc.want...)
		}
	})
}

func TestSendReceive(t *testing.T) {
	eachMode(t, func(t *testing.T, newRV func() *receiver) {
		rv := newRV()
		srv := httptest.NewServer(rv)
		defer srv.Close()

		data := make([]byte, 3<<20)
		rand.Read(data)
		src := writeFile(t, "отчёт #1 a+b.bin", data)

		want := []string{"отчёт #1 a+b.bin", "отчёт #1 a+b (1).bin"}
		for _, want := range want {
			final, size, err := sendFile(newClient(), srv.URL, src)
			if err != nil {
				t.Fatal(err)
			}
			if final != want || size != int64(len(data)) {
				t.Fatalf("sendFile = %q, %d; want %q, %d", final, size, want, len(data))
			}
			got, err := os.ReadFile(filepath.Join(rv.dir, final))
			if err != nil {
				t.Fatal(err)
			}
			if sha256.Sum256(got) != sha256.Sum256(data) {
				t.Fatalf("%s: sha256 differs from the source", final)
			}
		}
		assertFiles(t, rv.dir, want...)
	})
}

func TestSendEmptyFile(t *testing.T) {
	rv := newReceiver(t.TempDir(), 0)
	srv := httptest.NewServer(rv)
	defer srv.Close()
	final, size, err := sendFile(newClient(), srv.URL, writeFile(t, "empty", nil))
	if err != nil || final != "empty" || size != 0 {
		t.Fatalf("sendFile = %q, %d, %v", final, size, err)
	}
	if st, err := os.Stat(filepath.Join(rv.dir, "empty")); err != nil || st.Size() != 0 {
		t.Fatalf("stat: %v, %v", st, err)
	}
}

func TestBadRequests(t *testing.T) {
	rv := newReceiver(t.TempDir(), 0)
	srv := httptest.NewServer(rv)
	defer srv.Close()
	for _, tc := range []struct {
		method, path, host string
		status             int
	}{
		{http.MethodPut, "/f/..", "", http.StatusBadRequest},
		{http.MethodPut, "/f/", "", http.StatusBadRequest},
		{http.MethodPut, "/f/%00", "", http.StatusBadRequest},
		{http.MethodPut, "/f/a%0Ab", "", http.StatusBadRequest},
		{http.MethodPut, "/f/%1B%5B31mred", "", http.StatusBadRequest},
		{http.MethodGet, "/f/x", "", http.StatusMethodNotAllowed},
		{http.MethodOptions, "/f/x", "", http.StatusMethodNotAllowed},
		{http.MethodPut, "/x", "", http.StatusNotFound},
		{http.MethodPut, "/f/x", "evil.example", http.StatusForbidden}, // DNS rebinding
		{http.MethodPut, "/f/x", "evil.example:8080", http.StatusForbidden},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, strings.NewReader("data"))
		if tc.host != "" {
			req.Host = tc.host
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Errorf("%s %s (Host %q): status %d, want %d", tc.method, tc.path, tc.host, resp.StatusCode, tc.status)
		}
	}
	assertFiles(t, rv.dir)
}

// An upload from outside the local network is refused.
func TestForeignAddress(t *testing.T) {
	rv := newReceiver(t.TempDir(), 0)
	rv.allowed = func(net.IP) bool { return false }
	srv := httptest.NewServer(rv)
	defer srv.Close()
	_, _, err := sendFile(newClient(), srv.URL, writeFile(t, "x.txt", []byte("data")))
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("sendFile: %v, want 403", err)
	}
	assertFiles(t, rv.dir)
}

func TestLocalNets(t *testing.T) {
	nets := new(localNets)
	if !nets.contains(net.IPv4(127, 0, 0, 1)) {
		t.Error("127.0.0.1 is not local")
	}
	if nets.contains(net.IPv4(203, 0, 113, 7)) { // TEST-NET-3
		t.Error("203.0.113.7 is local")
	}
	ifaces, _ := multicastIfaces()
	for _, ifi := range ifaces {
		for _, ipn := range ipv4Nets(ifi) {
			if !nets.contains(ipn.IP) {
				t.Errorf("%s, the address of %s, is not local", ipn.IP, ifi.Name)
			}
		}
	}
}

// An upload cut short must leave nothing behind.
func TestAbortedUpload(t *testing.T) {
	eachMode(t, func(t *testing.T, newRV func() *receiver) {
		rv := newRV()
		handled := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(handled)
			rv.ServeHTTP(w, r)
		}))
		defer srv.Close()

		conn := startUpload(t, srv, "cut.bin")
		time.Sleep(100 * time.Millisecond) // let the handler create the temporary file
		conn.Close()

		select {
		case <-handled:
		case <-time.After(5 * time.Second):
			t.Fatal("handler did not finish")
		}
		assertFiles(t, rv.dir)
	})
}

// An upload that stops sending is dropped after the idle timeout.
func TestStalledUpload(t *testing.T) {
	eachMode(t, func(t *testing.T, newRV func() *receiver) {
		rv := newRV()
		rv.idle = 200 * time.Millisecond
		srv := httptest.NewServer(rv)
		defer srv.Close()

		conn := startUpload(t, srv, "stalled.bin")
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		reply, err := io.ReadAll(conn) // until the server closes the connection
		if err != nil {
			t.Fatalf("the server kept the connection open: %v", err)
		}
		if !bytes.HasPrefix(reply, []byte("HTTP/1.1 408 ")) {
			t.Errorf("reply %q, want 408", reply)
		}
		assertFiles(t, rv.dir)
	})
}

// A refused request with an unsent body must not hold its connection either.
func TestStalledRefusedRequest(t *testing.T) {
	rv := newReceiver(t.TempDir(), 0)
	rv.idle = 200 * time.Millisecond
	srv := httptest.NewServer(rv)
	defer srv.Close()

	addr := srv.Listener.Addr().String()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Fewer bytes are missing than the server is willing to skip, so it waits for them.
	fmt.Fprintf(conn, "PUT /f/.. HTTP/1.1\r\nHost: %s\r\nContent-Length: 1000\r\n\r\n0123456789", addr)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	reply, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("the server kept the connection open: %v", err)
	}
	if !bytes.HasPrefix(reply, []byte("HTTP/1.1 400 ")) {
		t.Errorf("reply %q, want 400", reply)
	}
}

func TestTooManyUploads(t *testing.T) {
	rv := newReceiver(t.TempDir(), 0)
	rv.slots = make(chan struct{}, 1)
	srv := httptest.NewServer(rv)
	defer srv.Close()

	conn := startUpload(t, srv, "first.bin")
	for i := 0; len(rv.slots) == 0; i++ {
		if i == 200 {
			t.Fatal("the first upload did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	src := writeFile(t, "second.txt", []byte("data"))
	if _, _, err := sendFile(newClient(), srv.URL, src); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("second upload: %v, want 503", err)
	}

	conn.Close()
	for i := 0; len(rv.slots) > 0; i++ {
		if i == 200 {
			t.Fatal("the first upload did not release its slot")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, err := sendFile(newClient(), srv.URL, src); err != nil {
		t.Fatalf("upload after the slot was released: %v", err)
	}
	assertFiles(t, rv.dir, "second.txt")
}

func TestMinFree(t *testing.T) {
	t.Run("declared size", func(t *testing.T) {
		rv := newReceiver(t.TempDir(), 1000)
		rv.freeSpace = func(string) (int64, error) { return 1500, nil }
		srv := httptest.NewServer(rv)
		defer srv.Close()

		_, _, err := sendFile(newClient(), srv.URL, writeFile(t, "big.bin", make([]byte, 600)))
		if err == nil || !strings.Contains(err.Error(), "507") {
			t.Fatalf("600 bytes with 1500 free and 1000 reserved: %v, want 507", err)
		}
		if _, _, err := sendFile(newClient(), srv.URL, writeFile(t, "small.bin", make([]byte, 400))); err != nil {
			t.Fatalf("400 bytes with 1500 free and 1000 reserved: %v", err)
		}
		assertFiles(t, rv.dir, "small.bin")
	})

	// The size is unknown in advance, and the disk fills up during the upload.
	t.Run("during upload", func(t *testing.T) {
		eachMode(t, func(t *testing.T, newRV func() *receiver) {
			rv := newRV()
			rv.minFree = 1000
			rv.checkEvery = 1024
			var calls atomic.Int32
			rv.freeSpace = func(string) (int64, error) {
				if calls.Add(1) == 1 {
					return 1 << 40, nil
				}
				return 0, nil
			}
			srv := httptest.NewServer(rv)
			defer srv.Close()

			body := struct{ io.Reader }{bytes.NewReader(make([]byte, 100<<10))} // hides the length
			req, _ := http.NewRequest(http.MethodPut, srv.URL+"/f/chunked.bin", body)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusInsufficientStorage {
				t.Errorf("status %d, want 507", resp.StatusCode)
			}
			assertFiles(t, rv.dir)
		})
	})

	t.Run("off", func(t *testing.T) {
		rv := newReceiver(t.TempDir(), 0)
		rv.freeSpace = func(string) (int64, error) { return 0, nil }
		srv := httptest.NewServer(rv)
		defer srv.Close()
		if _, _, err := sendFile(newClient(), srv.URL, writeFile(t, "x.bin", make([]byte, 100))); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFreeSpace(t *testing.T) {
	free, err := freeSpace(t.TempDir())
	if err != nil || free <= 0 {
		t.Fatalf("freeSpace = %d, %v", free, err)
	}
}

func TestParseSize(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int64
		ok   bool
	}{
		{"0", 0, true},
		{"1500", 1500, true},
		{"10B", 10, true},
		{"2KB", 2000, true},
		{"500MB", 500e6, true},
		{"1GB", 1e9, true},
		{"1gb", 1e9, true},
		{" 3 TB ", 3e12, true},
		{"", 0, false},
		{"GB", 0, false},
		{"-1GB", 0, false},
		{"1.5GB", 0, false},
		{"1GiB", 0, false},
		{"99999999999TB", 0, false},
	} {
		got, err := parseSize(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("parseSize(%q) = %d, %v; want %d, ok=%v", tc.in, got, err, tc.want, tc.ok)
		}
	}
}

func TestPrintable(t *testing.T) {
	for in, want := range map[string]string{
		"model (1).stl":       "model (1).stl",
		"отчёт.pdf":           "отчёт.pdf",
		"\x1b[31mred\x1b[0m":  "?[31mred?[0m",
		"a\nb\rc\x00d\u009be": "a?b?c?d?e",
	} {
		if got := printable(in); got != want {
			t.Errorf("printable(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidServiceName(t *testing.T) {
	for name, ok := range map[string]bool{
		"ivan@printer-pc":                     true,
		"принтер в гараже":                    true,
		strings.Repeat("x", maxServiceName):   true,
		"":                                    false,
		strings.Repeat("x", maxServiceName+1): false,
		"a\nb":                                false,
		"\x1b[2Jcleared":                      false,
		"bad\xff":                             false,
	} {
		if err := validServiceName(name); (err == nil) != ok {
			t.Errorf("validServiceName(%q) = %v, want ok=%v", name, err, ok)
		}
	}
}

func TestAnnounceJSON(t *testing.T) {
	const want = `{"v":1,"name":"ivan@printer-pc","port":40123,"id":"0123456789abcdef"}`
	a := announce{V: 1, Name: "ivan@printer-pc", Port: 40123, ID: "0123456789abcdef"}
	b, err := json.Marshal(a)
	if err != nil || string(b) != want {
		t.Fatalf("Marshal = %s, %v; want %s", b, err, want)
	}
	if back, ok := parseReply([]byte(want)); !ok || back != a {
		t.Fatalf("parseReply = %+v, %v", back, ok)
	}
	if a, b := newInstanceID(), newInstanceID(); len(a) != 16 || a == b {
		t.Errorf("newInstanceID: %q, %q", a, b)
	}
}

func TestParseReply(t *testing.T) {
	// A reply of a service from before the id field.
	old := `{"v":1,"name":"ivan@printer-pc","user":"ivan","host":"printer-pc","port":40123}`
	if a, ok := parseReply([]byte(old)); !ok || a != (announce{V: 1, Name: "ivan@printer-pc", Port: 40123}) {
		t.Errorf("parseReply(old format) = %+v, %v", a, ok)
	}
	for _, bad := range []string{
		``,
		`FILEDROP?1`,
		`{"v":2,"name":"a","port":1}`,
		`{"v":1,"name":"","port":1}`,
		`{"v":1,"name":"a","port":0}`,
		`{"v":1,"name":"a","port":70000}`,
		`{"v":1,"name":"a\nb","port":1}`,
		`{"v":1,"name":"\u001b[2J","port":1}`,
		`{"v":1,"name":"` + strings.Repeat("x", maxServiceName+1) + `","port":1}`,
	} {
		if a, ok := parseReply([]byte(bad)); ok {
			t.Errorf("parseReply(%q) = %+v, want a refusal", bad, a)
		}
	}
}

func TestPeerKey(t *testing.T) {
	a1 := announce{Name: "ivan@laptop", ID: "aaaa"}
	a2 := announce{Name: "ivan@laptop", ID: "bbbb"}
	old := announce{Name: "ivan@laptop"}
	if peerKey(a1) == peerKey(a2) {
		t.Error("two services with one name share a key")
	}
	if peerKey(a1) != peerKey(announce{Name: "ivan@laptop", ID: "aaaa", Port: 1}) {
		t.Error("replies of one service have different keys")
	}
	if peerKey(old) != peerKey(announce{Name: "ivan@laptop", Port: 2}) {
		t.Error("replies of one old service have different keys")
	}
	if peerKey(old) == peerKey(a1) || peerKey(old) == peerKey(announce{Name: "x", ID: "ivan@laptop"}) {
		t.Error("an old and a new service share a key")
	}
}

func TestQueryError(t *testing.T) {
	blocked := &net.OpError{Op: "write", Err: os.NewSyscallError("sendto", syscall.EPERM)}
	err := newQueryError(map[string]error{"wlan0": blocked, "eth0": errors.New("boom")})
	if !errors.Is(err, errNoServices) || !errors.Is(err, syscall.EPERM) {
		t.Errorf("%v does not wrap errNoServices and EPERM", err)
	}
	const want = "no services found: multicast query blocked by a firewall or VPN policy: " +
		"send query on eth0: boom; send query on wlan0: write: sendto: operation not permitted"
	if err.Error() != want {
		t.Errorf("message:\n got %s\nwant %s", err, want)
	}
	err = newQueryError(map[string]error{"eth0": errors.New("boom")})
	if err.Error() != "no services found: send query on eth0: boom" {
		t.Errorf("message without EPERM: %s", err)
	}
}

func TestPickPeer(t *testing.T) {
	peers := []peer{
		{"anna@printer-pc", "192.168.1.20:38211"},
		{"ivan@laptop", "192.168.1.31:45007"},
		{"ivan@printer-pc", "192.168.1.20:40123"},
		{"ivan@printer-pc2", "192.168.1.21:40000"},
		{"twin@pc", "192.168.1.40:40000"},
		{"twin@pc", "192.168.1.41:40000"},
	}
	pick := func(peers []peer, to, input string) (string, error) {
		p, err := pickPeer(peers, to, strings.NewReader(input), io.Discard)
		return p.Addr, err
	}
	for _, tc := range []struct {
		to, input, want string
		ok              bool
	}{
		{"laptop", "", "192.168.1.31:45007", true},
		{"ivan@printer-pc", "", "192.168.1.20:40123", true}, // exact match beats ivan@printer-pc2
		{"ivan@printer", "", "", false},                     // ambiguous
		{"bob", "", "", false},
		{"twin@pc", "", "", false}, // two services with this very name
		{"twin", "", "", false},
		{"", "2\n", "192.168.1.31:45007", true},
		{"", "4", "192.168.1.21:40000", true},
		{"", "6\n", "192.168.1.41:40000", true}, // the second of the twins
		{"", "0\n", "", false},
		{"", "7\n", "", false},
		{"", "x\n", "", false},
		{"", "", "", false},
	} {
		got, err := pick(peers, tc.to, tc.input)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("pickPeer(to=%q, input=%q) = %q, %v; want %q, ok=%v", tc.to, tc.input, got, err, tc.want, tc.ok)
		}
	}
	if got, err := pick(peers[:1], "", ""); err != nil || got != "192.168.1.20:38211" {
		t.Errorf("single service: %q, %v", got, err)
	}
	if _, err := pick(nil, "", ""); !errors.Is(err, errNoServices) {
		t.Errorf("no services: %v", err)
	}

	var out strings.Builder
	if _, err := pickPeer(peers, "twin@pc", strings.NewReader(""), &out); err == nil ||
		!strings.Contains(out.String(), "192.168.1.40:40000") || !strings.Contains(out.String(), "192.168.1.41:40000") {
		t.Errorf("twins: error %v, listed %q", err, out.String())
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

// respond answers the query, and only to allowed addresses.
func TestRespond(t *testing.T) {
	srv, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	var allow atomic.Bool
	go respond(srv, []byte("reply"), func(net.IP) bool { return allow.Load() })

	cli, err := net.DialUDP("udp4", nil, srv.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ask := func(q string) string {
		cli.Write([]byte(q))
		cli.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		buf := make([]byte, 100)
		n, _ := cli.Read(buf)
		return string(buf[:n])
	}

	allow.Store(true)
	if got := ask(query); got != "reply" {
		t.Errorf("allowed address: reply %q", got)
	}
	if got := ask("HELLO"); got != "" {
		t.Errorf("not a query: reply %q", got)
	}
	allow.Store(false)
	if got := ask(query); got != "" {
		t.Errorf("foreign address: reply %q", got)
	}
}

// TestDiscovery runs two responders with one name on the real port and finds
// both with discover, each once, however many interfaces the query went
// through. It needs a multicast-capable interface and is skipped without one.
func TestDiscovery(t *testing.T) {
	ifaces, err := multicastIfaces()
	if err != nil || len(ifaces) == 0 {
		t.Skip("no multicast-capable interface")
	}
	name := fmt.Sprintf("test-%d@filedrop", time.Now().UnixNano())
	for _, port := range []int{12345, 12346} {
		uc, err := listenDiscovery()
		if err != nil {
			t.Fatal(err)
		}
		defer uc.Close()
		newJoiner(uc).joinAll()
		payload, _ := json.Marshal(announce{V: 1, Name: name, Port: port, ID: newInstanceID()})
		go respond(uc, payload, new(localNets).contains)
	}

	peers, err := discover(time.Second)
	if errors.Is(err, syscall.EPERM) {
		t.Skip(err) // e.g. a VPN client that only lets 224.0.0.0/24 bypass its tunnel
	}
	if err != nil {
		t.Fatal(err)
	}
	var ports []string
	for _, p := range peers {
		if p.Name == name {
			_, port, _ := net.SplitHostPort(p.Addr)
			ports = append(ports, port)
		}
	}
	slices.Sort(ports)
	if !slices.Equal(ports, []string{"12345", "12346"}) {
		t.Fatalf("found %s on ports %v, want 12345 and 12346; all peers: %v", name, ports, peers)
	}
}

// TestServe starts the whole service, sends it a file and stops it.
func TestServe(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	dir := filepath.Join(t.TempDir(), "inbox") // serve creates it
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, dir, "test@serve", port, 0) }()

	src := writeFile(t, "hello.txt", []byte("hello"))
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	for i := 0; ; i++ {
		_, _, err = sendFile(newClient(), "http://"+addr, src)
		if err == nil {
			break
		}
		if i == 50 {
			t.Fatalf("upload: %v", err)
		}
		select {
		case err := <-done:
			t.Fatalf("serve stopped: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	if _, err := net.DialTimeout("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)), time.Second); err == nil {
		t.Error("the service listens on IPv6")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop")
	}
	if conn, err := net.DialTimeout("tcp4", addr, time.Second); err == nil {
		conn.Close()
		t.Error("the port is still open after the stop")
	}
	assertFiles(t, dir, "hello.txt")
}
