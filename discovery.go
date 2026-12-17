package main

import (
	"context"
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
)

// Discovery protocol: a client multicasts the query to the group, and every
// service in the group answers with a unicast announce from port 47474.
const (
	discoveryPort = 47474
	query         = "FILEDROP?1"
	queryRounds   = 3
	queryInterval = 250 * time.Millisecond
	rejoinEvery   = 30 * time.Second
)

var groupIP = [4]byte{239, 255, 77, 77}

// announce is a service's reply to a discovery query.
type announce struct {
	V    int    `json:"v"`
	Name string `json:"name"`
	User string `json:"user"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

// peer is a discovered service.
type peer struct {
	Name string
	Addr string // ip:port of its HTTP receiver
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
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
				out = append(out, ifi)
				break
			}
		}
	}
	return out, nil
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

// respond answers queries until conn is closed. Linux delivers each multicast
// datagram to every socket in the group, so every service on the host sees it.
func respond(conn *net.UDPConn, payload []byte) {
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
		if string(buf[:n]) != query {
			continue
		}
		if _, err := conn.WriteToUDP(payload, src); err != nil {
			log.Printf("reply to %s: %v", src, err)
		}
	}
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
	var (
		wg      sync.WaitGroup
		sent    int
		sendErr error
	)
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
				if err != nil {
					sendErr = fmt.Errorf("send query on %s: %w", ifi.Name, err)
					continue
				}
				sent++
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
		var a announce
		if json.Unmarshal(buf[:n], &a) != nil || a.V != 1 || a.Name == "" || a.Port <= 0 || a.Port > 65535 {
			continue
		}
		if _, dup := seen[a.Name]; dup {
			continue
		}
		seen[a.Name] = peer{Name: a.Name, Addr: net.JoinHostPort(src.IP.String(), strconv.Itoa(a.Port))}
	}
	close(done)
	wg.Wait()

	if readErr != nil {
		return nil, readErr
	}
	if len(seen) == 0 && sent == 0 && sendErr != nil {
		if errors.Is(sendErr, syscall.EPERM) {
			return nil, fmt.Errorf("multicast query blocked by a firewall or VPN policy: %w", sendErr)
		}
		return nil, sendErr
	}
	peers := make([]peer, 0, len(seen))
	for _, p := range seen {
		peers = append(peers, p)
	}
	slices.SortFunc(peers, func(a, b peer) int { return strings.Compare(a.Name, b.Name) })
	return peers, nil
}
