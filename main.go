// Command filedrop transfers files between machines on a local network.
//
// A receiving machine runs "filedrop serve". The sender discovers running
// services over UDP multicast and uploads files to one of them with HTTP PUT.
package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const usage = `filedrop serve [-dir ~/Inbox] [-name $USER@$HOSTNAME] [-port 0] [-min-free 1GB]
filedrop ls    [-timeout 1s]
filedrop send  [-to <name part>] [-timeout 1s] file...
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "serve":
		err = cmdServe(args)
	case "ls":
		err = cmdLs(args)
	case "send":
		err = cmdSend(args)
	case "help", "-h", "-help", "--help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "filedrop: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "filedrop:", err)
		os.Exit(1)
	}
}

// newFlagSet returns a subcommand flag set that prints the common usage
// and exits with status 2 on a parse error.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), usage)
		fs.PrintDefaults()
	}
	return fs
}

func badUsage(fs *flag.FlagSet, msg string) {
	fmt.Fprintf(os.Stderr, "filedrop %s: %s\n\n", fs.Name(), msg)
	fs.Usage()
	os.Exit(2)
}

func cmdServe(args []string) error {
	fs := newFlagSet("serve")
	dir := fs.String("dir", "~/Inbox", "directory for incoming files")
	name := fs.String("name", currentUser()+"@"+hostname(), "service name shown to senders")
	port := fs.Int("port", 0, "TCP port; 0 lets the kernel pick a free one")
	minFree := fs.String("min-free", "1GB", "refuse uploads that would leave less free disk space; 0 turns the check off")
	fs.Parse(args)
	if fs.NArg() > 0 {
		badUsage(fs, "unexpected arguments")
	}
	if *port < 0 || *port > 65535 {
		badUsage(fs, "invalid -port")
	}
	if err := validServiceName(*name); err != nil {
		badUsage(fs, "invalid -name: "+err.Error())
	}
	reserve, err := parseSize(*minFree)
	if err != nil {
		badUsage(fs, "invalid -min-free: use a number of bytes or a size such as 500MB")
	}
	d, err := expandHome(*dir)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, d, *name, *port, reserve)
}

func cmdLs(args []string) error {
	fs := newFlagSet("ls")
	timeout := fs.Duration("timeout", time.Second, "how long to wait for replies")
	fs.Parse(args)
	if fs.NArg() > 0 {
		badUsage(fs, "unexpected arguments")
	}
	if *timeout <= 0 {
		badUsage(fs, "invalid -timeout")
	}
	return list(*timeout)
}

func cmdSend(args []string) error {
	fs := newFlagSet("send")
	to := fs.String("to", "", "part of the receiver's name")
	timeout := fs.Duration("timeout", time.Second, "how long to wait for replies")
	fs.Parse(args)
	if fs.NArg() == 0 {
		badUsage(fs, "no files given")
	}
	if *timeout <= 0 {
		badUsage(fs, "invalid -timeout")
	}
	return send(fs.Args(), *to, *timeout)
}

// parseSize reads a number of bytes with an optional decimal unit: "500MB".
func parseSize(s string) (int64, error) {
	num, mult := strings.ToUpper(strings.TrimSpace(s)), int64(1)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12}, {"B", 1}} {
		if rest, ok := strings.CutSuffix(num, u.suffix); ok {
			num, mult = strings.TrimSpace(rest), u.mult
			break
		}
	}
	v, err := strconv.ParseInt(num, 10, 64)
	if err != nil || v < 0 || v > math.MaxInt64/mult {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return v * mult, nil
}

// currentUser returns $USER, falling back to /etc/passwd when it is empty.
func currentUser() string {
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return "unknown"
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "unknown"
	}
	return h
}

// expandHome expands a leading "~/": neither systemd nor flag defaults do it.
func expandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, p[1:]), nil
}
