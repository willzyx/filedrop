package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
)

var errNoServices = errors.New("no services found")

// list prints every discovered service as "name  ip:port".
func list(timeout time.Duration) error {
	peers, err := discover(timeout)
	if err != nil {
		return err
	}
	if len(peers) == 0 {
		return errNoServices
	}
	printPeers(os.Stdout, peers, false)
	return nil
}

func printPeers(w io.Writer, peers []peer, numbered bool) {
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	for i, p := range peers {
		if numbered {
			fmt.Fprintf(tw, "%d) ", i+1)
		}
		fmt.Fprintf(tw, "%s\t%s\n", p.Name, p.Addr)
	}
	tw.Flush()
}

// send uploads files to one discovered service. A failed file does not stop
// the others; the error at the end reports how many failed.
func send(files []string, to string, timeout time.Duration) error {
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("%s: not a regular file", f)
		}
	}
	peers, err := discover(timeout)
	if err != nil {
		return err
	}
	target, err := pickPeer(peers, to, os.Stdin, os.Stderr)
	if err != nil {
		return err
	}

	client := newClient()
	failed := 0
	for _, f := range files {
		base := filepath.Base(f)
		final, size, err := sendFile(client, "http://"+target.Addr, f)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s → %s: %v\n", base, target.Name, err)
			failed++
			continue
		}
		line := fmt.Sprintf("%s → %s (%s) ok", base, target.Name, humanSize(size))
		if final != base {
			line += " as " + final
		}
		fmt.Println(line)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d files not sent", failed, len(files))
	}
	return nil
}

// pickPeer chooses the receiver. With to set, an exact name match wins,
// otherwise exactly one name must contain to. Without to, a single service is
// used directly and several are offered as a numbered list read from in.
func pickPeer(peers []peer, to string, in io.Reader, out io.Writer) (peer, error) {
	if len(peers) == 0 {
		return peer{}, errNoServices
	}
	if to != "" {
		var exact, partial []peer
		for _, p := range peers {
			if p.Name == to {
				exact = append(exact, p)
			}
			if strings.Contains(p.Name, to) {
				partial = append(partial, p)
			}
		}
		switch {
		case len(exact) == 1:
			return exact[0], nil
		case len(exact) > 1: // nothing but the address tells them apart
			printPeers(out, exact, false)
			return peer{}, fmt.Errorf("%d services are named %q", len(exact), to)
		case len(partial) == 0:
			return peer{}, fmt.Errorf("no service name contains %q", to)
		case len(partial) == 1:
			return partial[0], nil
		}
		printPeers(out, partial, false)
		return peer{}, fmt.Errorf("%d services match %q", len(partial), to)
	}
	if len(peers) == 1 {
		return peers[0], nil
	}
	printPeers(out, peers, true)
	fmt.Fprint(out, "number: ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return peer{}, errors.New("no number entered")
	}
	n, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || n < 1 || n > len(peers) {
		return peer{}, fmt.Errorf("invalid number %q", strings.TrimSpace(line))
	}
	return peers[n-1], nil
}

// newClient returns an HTTP client without an overall timeout (files can be
// large) and without proxies: the receiver is always on the local network.
func newClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:       nil,
		DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
	}}
}

// sendFile PUTs the file to baseURL/f/<name> and returns the name the
// receiver stored it under and its size.
func sendFile(client *http.Client, baseURL, path string) (final string, size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	var body io.Reader = f
	if st.Size() == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequest(http.MethodPut, baseURL+"/f/"+url.PathEscape(filepath.Base(path)), body)
	if err != nil {
		return "", 0, err
	}
	req.ContentLength = st.Size()
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	text := printable(strings.TrimSpace(string(msg)))
	if resp.StatusCode != http.StatusCreated {
		return "", 0, fmt.Errorf("%s: %s", resp.Status, text)
	}
	return text, st.Size(), nil
}

// printable replaces control characters, so text from the network cannot
// drive the terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
}

// humanSize formats n bytes with decimal units: 12.3 MB.
func humanSize(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d B", n)
	}
	v := float64(n)
	for _, unit := range []string{"KB", "MB", "GB", "TB"} {
		v /= 1000
		if v < 999.95 || unit == "TB" { // 999.95 would round to "1000.0"
			return fmt.Sprintf("%.1f %s", v, unit)
		}
	}
	panic("unreachable")
}
