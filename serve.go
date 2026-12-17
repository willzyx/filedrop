package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unsafe"
)

const (
	maxNameLen      = 200              // leaves room for the ".part" and " (N)" affixes within NAME_MAX
	maxCopies       = 10000            // "name (1).ext" ... "name (10000).ext"
	maxUploads      = 16               // at the same time
	idleTimeout     = 60 * time.Second // an upload that sends nothing for this long is dropped
	spaceCheckEvery = 16 << 20         // bytes received between free space checks

	// Missing from package syscall.
	oTmpfile        = 0x400000 | syscall.O_DIRECTORY // O_TMPFILE
	atFdcwd         = ^uintptr(99)                   // AT_FDCWD, -100
	atSymlinkFollow = 0x400                          // AT_SYMLINK_FOLLOW
)

var (
	errBadName = errors.New("invalid file name")
	errNoSpace = errors.New("not enough free space")
)

// serve runs the receiver until ctx is cancelled. Uploads that would leave
// less than minFree bytes on the disk are refused.
func serve(ctx context.Context, dir, name string, port int, minFree int64) error {
	log.SetFlags(0) // journald adds timestamps
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// IPv4 only, as discovery is.
	ln, err := net.Listen("tcp4", ":"+strconv.Itoa(port))
	if err != nil {
		return err
	}
	tcpPort := ln.Addr().(*net.TCPAddr).Port

	uc, err := listenDiscovery()
	if err != nil {
		ln.Close()
		return fmt.Errorf("discovery socket: %w", err)
	}
	payload, err := json.Marshal(announce{V: 1, Name: name, Port: tcpPort, ID: newInstanceID()})
	if err != nil {
		return err
	}
	rv := newReceiver(dir, minFree)
	go newJoiner(uc).keepJoined(ctx)
	go respond(uc, payload, rv.allowed)

	var inflight sync.WaitGroup
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inflight.Add(1)
			defer inflight.Done()
			rv.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	log.Printf("%s: receiving into %s on tcp :%d, discovery on udp :%d", name, dir, tcpPort, discoveryPort)
	if !rv.unnamed {
		log.Printf("no unnamed temporary files in %s: uploads in progress are kept as .part files", dir)
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err = <-errc:
	case <-ctx.Done():
		log.Printf("stopping")
	}

	// Close aborts uploads in progress; their handlers then drop the temporary files.
	srv.Close()
	waitTimeout(&inflight, 3*time.Second)
	uc.Close()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

func waitTimeout(wg *sync.WaitGroup, d time.Duration) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// receiver accepts PUT /f/<URL-encoded file name> and stores the body in dir.
type receiver struct {
	dir        string
	minFree    int64         // free space to keep on the disk; 0 means no check
	idle       time.Duration // longest pause in an upload
	checkEvery int64         // bytes received between free space checks
	unnamed    bool          // an upload in progress is an unnamed file, not a .part file
	slots      chan struct{} // one per upload in progress
	allowed    func(net.IP) bool
	freeSpace  func(dir string) (int64, error)
}

// newReceiver returns a receiver for an existing dir.
func newReceiver(dir string, minFree int64) *receiver {
	return &receiver{
		dir:        dir,
		minFree:    minFree,
		idle:       idleTimeout,
		checkEvery: spaceCheckEvery,
		unnamed:    unnamedWorks(dir),
		slots:      make(chan struct{}, maxUploads),
		allowed:    new(localNets).contains,
		freeSpace:  freeSpace,
	}
}

func (rv *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The deadline bounds every read of this request, including the one the
	// server makes to skip the body of a refused upload.
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Now().Add(rv.idle))

	if !rv.fromLocalNet(r.RemoteAddr) {
		http.Error(w, "uploads are accepted from the local network only", http.StatusForbidden)
		return
	}
	// A browser tricked by DNS rebinding sends a domain name here.
	if !hostIsIP(r.Host) {
		http.Error(w, "the Host header must be an IP address", http.StatusForbidden)
		return
	}
	raw, ok := strings.CutPrefix(r.URL.Path, "/f/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name, err := cleanName(raw)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	select {
	case rv.slots <- struct{}{}:
		defer func() { <-rv.slots }()
	default:
		http.Error(w, "too many uploads in progress", http.StatusServiceUnavailable)
		return
	}
	if err := rv.checkSpace(max(r.ContentLength, 0)); err != nil {
		log.Printf("%s from %s: %v", name, r.RemoteAddr, err)
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
		return
	}

	final, n, err := rv.receive(name, &uploadReader{r: r.Body, rv: rv, rc: rc})
	if err != nil {
		log.Printf("%s from %s: %v", name, r.RemoteAddr, err)
		switch {
		case errors.Is(err, errNoSpace):
			http.Error(w, err.Error(), http.StatusInsufficientStorage)
		case errors.Is(err, os.ErrDeadlineExceeded):
			http.Error(w, "the upload stalled", http.StatusRequestTimeout)
		default:
			http.Error(w, "could not store the file", http.StatusInternalServerError)
		}
		return
	}
	log.Printf("%s from %s: %d bytes", final, r.RemoteAddr, n)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	io.WriteString(w, final)
}

func (rv *receiver) fromLocalNet(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && rv.allowed(ip)
}

func hostIsIP(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport // no port
	}
	return net.ParseIP(host) != nil
}

// checkSpace fails if writing need more bytes would leave less than minFree
// on the disk.
func (rv *receiver) checkSpace(need int64) error {
	if rv.minFree <= 0 {
		return nil
	}
	free, err := rv.freeSpace(rv.dir)
	if err != nil {
		return nil // unknown: the write itself fails on a full disk
	}
	if free-need < rv.minFree {
		return errNoSpace
	}
	return nil
}

func freeSpace(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// uploadReader reads a request body. It drops an upload that stalls and one
// that eats into the free space reserve.
type uploadReader struct {
	r  io.Reader
	rv *receiver
	rc *http.ResponseController
	n  int64 // bytes since the last free space check
}

func (u *uploadReader) Read(p []byte) (int, error) {
	if u.n >= u.rv.checkEvery {
		u.n = 0
		if err := u.rv.checkSpace(0); err != nil {
			return 0, err
		}
	}
	u.rc.SetReadDeadline(time.Now().Add(u.rv.idle))
	n, err := u.r.Read(p)
	u.n += int64(n)
	if err == io.EOF {
		// The body is complete. Storing the file may take longer than a pause may.
		u.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

// cleanName keeps only the last path element of a decoded name and rejects
// names that cannot be a plain file in dir or that contain control characters.
func cleanName(raw string) (string, error) {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", errors.New("file name contains a control character")
	}
	name := filepath.Base(raw)
	switch name {
	case ".", "..", "/":
		return "", errBadName
	}
	if len(name) > maxNameLen {
		return "", fmt.Errorf("file name longer than %d bytes", maxNameLen)
	}
	return name, nil
}

// receive streams body into a temporary file in dir, flushes it to the disk
// and publishes it under name without overwriting existing files. Nothing is
// left behind on an error.
func (rv *receiver) receive(name string, body io.Reader) (final string, n int64, err error) {
	var f *os.File
	if rv.unnamed {
		f, err = openUnnamed(rv.dir)
	} else {
		f, err = createPart(rv.dir, name)
	}
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	link := func(target string) error { return linkUnnamed(f, target) }
	if !rv.unnamed {
		defer os.Remove(f.Name())
		link = func(target string) error { return os.Link(f.Name(), target) }
	}

	n, err = io.Copy(f, body)
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		return "", n, err
	}
	final, err = publish(rv.dir, name, link)
	if err != nil {
		return "", n, err
	}
	syncDir(rv.dir)
	return final, n, nil
}

// openUnnamed creates a file in dir that has no name. The kernel frees it when
// the process closes it or dies, so an interrupted upload leaves no trace.
// Mode 0666 lets the umask decide.
func openUnnamed(dir string) (*os.File, error) {
	return os.OpenFile(dir, os.O_WRONLY|oTmpfile, 0o666)
}

// linkUnnamed gives a file from openUnnamed a name. Like os.Link it fails
// instead of replacing an existing file.
func linkUnnamed(f *os.File, target string) error {
	old := "/proc/self/fd/" + strconv.Itoa(int(f.Fd()))
	oldp, err := syscall.BytePtrFromString(old)
	if err != nil {
		return err
	}
	newp, err := syscall.BytePtrFromString(target)
	if err != nil {
		return err
	}
	_, _, errno := syscall.Syscall6(syscall.SYS_LINKAT, atFdcwd, uintptr(unsafe.Pointer(oldp)),
		atFdcwd, uintptr(unsafe.Pointer(newp)), atSymlinkFollow, 0)
	if errno != 0 {
		return &os.LinkError{Op: "link", Old: old, New: target, Err: errno}
	}
	return nil
}

// unnamedWorks reports whether dir's file system and the kernel support
// unnamed files and linking them.
func unnamedWorks(dir string) bool {
	f, err := openUnnamed(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	probe := filepath.Join(dir, fmt.Sprintf(".filedrop-probe.%08x", rand.Uint32()))
	if linkUnnamed(f, probe) != nil {
		return false
	}
	os.Remove(probe)
	return true
}

// createPart creates ".<name>.<random>.part" in dir, for file systems without
// unnamed files. The random part keeps concurrent uploads of the same name
// apart; mode 0666 lets the umask decide.
func createPart(dir, name string) (*os.File, error) {
	for range 100 {
		p := filepath.Join(dir, fmt.Sprintf(".%s.%08x.part", name, rand.Uint32()))
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return f, err
	}
	return nil, errors.New("could not create a temporary file")
}

// publish calls link with name in dir, or with "stem (N).ext" when name is
// taken. link must fail with fs.ErrExist instead of replacing a file.
func publish(dir, name string, link func(target string) error) (string, error) {
	stem, ext := splitExt(name)
	for i := 0; i <= maxCopies; i++ {
		cand := name
		if i > 0 {
			cand = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		err := link(filepath.Join(dir, cand))
		if err == nil {
			return cand, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("%d files named %q already exist", maxCopies, name)
}

// syncDir flushes dir, so a published name survives a power failure. Errors
// are ignored: not every file system can flush a directory.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}

// splitExt splits "model.stl" into "model" and ".stl". A dotfile such as
// ".bashrc" has no extension.
func splitExt(name string) (stem, ext string) {
	ext = filepath.Ext(name)
	if ext == name {
		return name, ""
	}
	return strings.TrimSuffix(name, ext), ext
}
