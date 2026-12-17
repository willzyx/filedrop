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
	"time"
)

const (
	maxNameLen = 200   // leaves room for the ".part" and " (N)" affixes within NAME_MAX
	maxCopies  = 10000 // "name (1).ext" ... "name (10000).ext"
)

var errBadName = errors.New("invalid file name")

// serve runs the receiver until ctx is cancelled.
func serve(ctx context.Context, dir, name string, port int) error {
	log.SetFlags(0) // journald adds timestamps
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return err
	}
	tcpPort := ln.Addr().(*net.TCPAddr).Port

	uc, err := listenDiscovery()
	if err != nil {
		ln.Close()
		return fmt.Errorf("discovery socket: %w", err)
	}
	payload, err := json.Marshal(announce{V: 1, Name: name, User: currentUser(), Host: hostname(), Port: tcpPort})
	if err != nil {
		return err
	}
	go newJoiner(uc).keepJoined(ctx)
	go respond(uc, payload)

	var inflight sync.WaitGroup
	h := newHandler(dir)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inflight.Add(1)
			defer inflight.Done()
			h.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	log.Printf("%s: receiving into %s on tcp :%d, discovery on udp :%d", name, dir, tcpPort, discoveryPort)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err = <-errc:
	case <-ctx.Done():
		log.Printf("stopping")
	}

	// Close aborts uploads in progress; their handlers then remove the .part files.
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

// newHandler accepts PUT /f/<URL-encoded file name> and stores the body in dir.
func newHandler(dir string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		final, n, err := receive(dir, name, r.Body)
		if err != nil {
			log.Printf("%s from %s: %v", name, r.RemoteAddr, err)
			http.Error(w, "could not store the file", http.StatusInternalServerError)
			return
		}
		log.Printf("%s from %s: %d bytes", final, r.RemoteAddr, n)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, final)
	})
}

// cleanName keeps only the last path element of a decoded name and rejects
// names that cannot be a plain file in dir.
func cleanName(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", errBadName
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

// receive streams body into a hidden .part file in dir and then publishes it
// under name without overwriting existing files. The .part file is always removed.
func receive(dir, name string, body io.Reader) (final string, n int64, err error) {
	f, err := createPart(dir, name)
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(f.Name())
	n, err = io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", n, err
	}
	final, err = publish(dir, f.Name(), name)
	return final, n, err
}

// createPart creates ".<name>.<random>.part" in dir. The random part keeps
// concurrent uploads of the same name apart; mode 0666 lets the umask decide.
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

// publish hard-links tmp to name in dir, or to "stem (N).ext" when name is
// taken. os.Link fails instead of replacing an existing file.
func publish(dir, tmp, name string) (string, error) {
	stem, ext := splitExt(name)
	for i := 0; i <= maxCopies; i++ {
		cand := name
		if i > 0 {
			cand = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		err := os.Link(tmp, filepath.Join(dir, cand))
		if err == nil {
			return cand, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("%d files named %q already exist", maxCopies, name)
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
