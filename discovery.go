package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// Discovery protocol: a client multicasts the query to the group, and every
// service in the group answers with a unicast announce from port 47474.
const (
	discoveryPort  = 47474
	query          = "FILEDROP?1"
	queryRounds    = 3
	queryInterval  = 250 * time.Millisecond
	rejoinEvery    = 30 * time.Second
	maxServiceName = 100 // bytes
	localNetsTTL   = 5 * time.Second
)

var groupIP = [4]byte{239, 255, 77, 77}

// announce is a service's reply to a discovery query.
type announce struct {
	V    int    `json:"v"`
	Name string `json:"name"`
	Port int    `json:"port"`
	// ID is random per service start. It tells two services with the same
	// name apart, and one service that answers from several addresses from two.
	ID string `json:"id"`
}

// peer is a discovered service.
type peer struct {
	Name string
	Addr string // ip:port of its HTTP receiver
}

func newInstanceID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// validServiceName rejects names that senders could not see or that would
// garble their terminal.
func validServiceName(s string) error {
	switch {
	case s == "":
		return errors.New("the name is empty")
	case len(s) > maxServiceName:
		return fmt.Errorf("the name is longer than %d bytes", maxServiceName)
	case !utf8.ValidString(s):
		return errors.New("the name is not valid UTF-8")
	case strings.ContainsFunc(s, unicode.IsControl):
		return errors.New("the name contains a control character")
	}
	return nil
}

// parseReply decodes a discovery reply and reports whether it is usable.
func parseReply(data []byte) (announce, bool) {
	var a announce
	if json.Unmarshal(data, &a) != nil || a.V != 1 || a.Port <= 0 || a.Port > 65535 || validServiceName(a.Name) != nil {
		return announce{}, false
	}
	return a, true
}

// peerKey identifies a service across its replies. Services from before the
// id field are told apart by name only.
func peerKey(a announce) string {
	if a.ID != "" {
		return "id\x00" + a.ID
	}
	return "name\x00" + a.Name
}

// ipv4Nets returns the IPv4 networks configured on an interface.
func ipv4Nets(ifi net.Interface) []*net.IPNet {
	addrs, err := ifi.Addrs()
	if err != nil {
		return nil
	}
	var out []*net.IPNet
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
			out = append(out, ipn)
		}
	}
	return out
}

// multicastIfaces lists the interfaces that are up, running, multicast-capable
// and have an IPv4 address. Loopback and point-to-point links (VPN tunnels)
// are skipped: discovery is for the local network only.
func multicastIfaces() ([]net.Interface, error) {
	all, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []net.Interface
	for _, ifi := range all {
		const want = net.FlagUp | net.FlagRunning | net.FlagMulticast
		if ifi.Flags&want != want || ifi.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		if len(ipv4Nets(ifi)) > 0 {
			out = append(out, ifi)
		}
	}
	return out, nil
}

// localNets tells whether an address is on the local network: in the subnet of
// one of the multicastIfaces, or this machine itself. These are the addresses
// discovery can reach, so the service accepts queries and uploads only from
// them. The list is reread every few seconds to follow DHCP changes.
type localNets struct {
	mu   sync.Mutex
	nets []*net.IPNet
	at   time.Time
}

var loopbackNet = &net.IPNet{IP: net.IPv4(127, 0, 0, 0).To4(), Mask: net.CIDRMask(8, 32)}

func (l *localNets) contains(ip net.IP) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.at.IsZero() || time.Since(l.at) > localNetsTTL {
		// On an error the previous list stays in use.
		if ifaces, err := multicastIfaces(); err == nil {
			nets := []*net.IPNet{loopbackNet}
			for _, ifi := range ifaces {
				nets = append(nets, ipv4Nets(ifi)...)
			}
			l.nets = nets
		}
		l.at = time.Now()
	}
	for _, n := range l.nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// setsockopt runs fn on the socket's file descriptor.
func setsockopt(conn *net.UDPConn, fn func(fd int) error) error {
	rc, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) { serr = fn(int(fd)) }); err != nil {
		return err
	}
	return serr
}

// listenDiscovery opens the service socket on 0.0.0.0:47474 with SO_REUSEADDR.
// SO_REUSEPORT is not used: the kernel allows it only among sockets of one UID,
// and services of different users share the port.
func listenDiscovery() (*net.UDPConn, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
		}); err != nil {
			return err
		}
		return serr
	}}
	pc, err := lc.ListenPacket(context.Background(), "udp4", "0.0.0.0:"+strconv.Itoa(discoveryPort))
	if err != nil {
		return nil, err
	}
	return pc.(*net.UDPConn), nil
}

// joinGroup adds the socket to the group on one interface. The interface is
// given by index (struct ip_mreqn), so a DHCP address change does not matter.
func joinGroup(conn *net.UDPConn, ifindex int) error {
	return setsockopt(conn, func(fd int) error {
		mreq := &syscall.IPMreqn{Multiaddr: groupIP, Ifindex: int32(ifindex)}
		return syscall.SetsockoptIPMreqn(fd, syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, mreq)
	})
}

// joiner joins the group on every multicast interface and logs only changes:
// newly joined interfaces and errors that differ from the previous attempt.
type joiner struct {
	conn    *net.UDPConn
	lastErr map[string]string
}

func newJoiner(conn *net.UDPConn) *joiner {
	return &joiner{conn: conn, lastErr: map[string]string{}}
}

func (j *joiner) joinAll() {
	ifaces, err := multicastIfaces()
	if err != nil {
		j.report("interfaces", err)
		return
	}
	for _, ifi := range ifaces {
		err := joinGroup(j.conn, ifi.Index)
		if errors.Is(err, syscall.EADDRINUSE) { // already a member
			continue
		}
		if err == nil {
			log.Printf("joined %s on %s", net.IP(groupIP[:]), ifi.Name)
		}
		j.report(ifi.Name, err)
	}
}

func (j *joiner) report(key string, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if j.lastErr[key] == msg {
		return
	}
	j.lastErr[key] = msg
	if err != nil {
		log.Printf("join %s: %v", key, err)
	}
}

// keepJoined joins now and then every 30 s, so interfaces that come up after
// start (for example during boot) are picked up.
func (j *joiner) keepJoined(ctx context.Context) {
	j.joinAll()
	t := time.NewTicker(rejoinEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			j.joinAll()
		}
	}
}

// respond answers queries from allowed addresses until conn is closed. Linux
// delivers each multicast datagram to every socket in the group, so every
// service on the host sees it.
func respond(conn *net.UDPConn, payload []byte, allowed func(net.IP) bool) {
	buf := make([]byte, 64)
	for {
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if string(buf[:n]) != query || !allowed(src.IP) {
			continue
		}
		if _, err := conn.WriteToUDP(payload, src); err != nil {
			log.Printf("reply to %s: %v", src, err)
		}
	}
}

// queryError says that no service answered and that the query did not go out
// through some interfaces, which is the likely reason.
type queryError struct {
	msg  string
	errs []error
}

func (e *queryError) Error() string   { return e.msg }
func (e *queryError) Unwrap() []error { return e.errs }

// newQueryError builds the error from the send failures by interface name.
func newQueryError(failed map[string]error) error {
	names := make([]string, 0, len(failed))
	for name := range failed {
		names = append(names, name)
	}
	slices.Sort(names)
	e := &queryError{errs: []error{errNoServices}}
	var parts []string
	blocked := false
	for _, name := range names {
		err := failed[name]
		e.errs = append(e.errs, err)
		parts = append(parts, fmt.Sprintf("send query on %s: %v", name, err))
		blocked = blocked || errors.Is(err, syscall.EPERM)
	}
	e.msg = errNoServices.Error() + ": "
	if blocked {
		e.msg += "multicast query blocked by a firewall or VPN policy: "
	}
	e.msg += strings.Join(parts, "; ")
	return e
}

// discover multicasts the query through every interface and collects replies
// for timeout. The service IP is taken from the reply's source address.
func discover(timeout time.Duration) ([]peer, error) {
	ifaces, err := multicastIfaces()
	if err != nil {
		return nil, err
	}
	if len(ifaces) == 0 {
		return nil, errors.New("no IPv4 multicast-capable network interfaces are up")
	}
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	sent := map[string]bool{}    // interfaces the query went out through
	failed := map[string]error{} // the others, with the last error
	wg.Go(func() {
		dst := &net.UDPAddr{IP: net.IP(groupIP[:]), Port: discoveryPort}
		// Multicast over Wi-Fi gets lost, so the query is repeated.
		for round := range queryRounds {
			if round > 0 {
				select {
				case <-done:
					return
				case <-time.After(queryInterval):
				}
			}
			for _, ifi := range ifaces {
				err := setsockopt(conn, func(fd int) error {
					mreq := &syscall.IPMreqn{Ifindex: int32(ifi.Index)}
					return syscall.SetsockoptIPMreqn(fd, syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, mreq)
				})
				if err == nil {
					_, err = conn.WriteToUDP([]byte(query), dst)
				}
				if err == nil {
					sent[ifi.Name] = true
					delete(failed, ifi.Name)
				} else if !sent[ifi.Name] {
					failed[ifi.Name] = err
				}
			}
		}
	})

	seen := map[string]peer{}
	buf := make([]byte, 1500)
	var readErr error
	for {
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				readErr = err
			}
			break
		}
		a, ok := parseReply(buf[:n])
		if !ok {
			continue
		}
		// A service can answer from several addresses: the first one is kept.
		key := peerKey(a)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = peer{Name: a.Name, Addr: net.JoinHostPort(src.IP.String(), strconv.Itoa(a.Port))}
	}
	close(done)
	wg.Wait()

	if readErr != nil {
		return nil, readErr
	}
	if len(seen) == 0 && len(failed) > 0 {
		return nil, newQueryError(failed)
	}
	peers := make([]peer, 0, len(seen))
	for _, p := range seen {
		peers = append(peers, p)
	}
	slices.SortFunc(peers, func(a, b peer) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Addr, b.Addr))
	})
	return peers, nil
}
