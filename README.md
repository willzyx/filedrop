# filedrop

File transfer between machines on a local network. A service runs on the receiving machine. The tool on the sending machine finds all running services by itself and sends files to the chosen one.

> Status: implemented.

## Usage

```
$ filedrop ls
anna@printer-pc   192.168.1.20:38211
ivan@laptop       192.168.1.31:45007
ivan@printer-pc   192.168.1.20:40123

$ filedrop send model.stl                     # one receiver: sends at once; several: asks for a number
1) anna@printer-pc   192.168.1.20:38211
2) ivan@laptop       192.168.1.31:45007
3) ivan@printer-pc   192.168.1.20:40123
number: 3
model.stl → ivan@printer-pc (12.3 MB) ok

$ filedrop send -to ivan@printer model.stl part2.stl
model.stl → ivan@printer-pc (12.3 MB) ok as model (1).stl
part2.stl → ivan@printer-pc (4.1 MB) ok
```

Files appear in the receiver's `~/Inbox`. An existing file is never overwritten: the new one gets a suffix, as `model (1).stl` above.

## Requirements

- One static binary `filedrop` for both service and client: Go, `CGO_ENABLED=0`, standard library only. Nothing else needs to be installed on the machines.
- The service uses little memory: the target is under 10 MB RSS. Files are written as a stream, so memory use does not depend on file size.
- Services of several users run on one machine at the same time, all from one shared binary, `/usr/local/bin/filedrop`.
- The service starts at boot as its user: an instance `filedrop@<user>` of a system unit template.
- Ubuntu 22.04, 24.04 and 26.04 on x86_64, each as both service and client. IPv4, one subnet.
- Go rather than Rust, for simplicity: almost everything is in the standard library, including `net/http`. The cost is about 6–8 MB of memory against 1–2 MB for Rust.

## Commands

```
filedrop serve [-dir ~/Inbox] [-name $USER@$HOSTNAME] [-port 0]
filedrop ls    [-timeout 1s]
filedrop send  [-to <name part>] [-timeout 1s] file...
```

- `-port 0`: the kernel picks a free port. A fixed port is needed only if ufw is enabled on the machine.
- Flags go before the files.
- `send`:
  - if one service is found, sends to it;
  - if several are found and `-to` is not given, shows a numbered list and asks for a number;
  - `-to` matches part of a name. An exact name match wins. If several services match partially, it lists them and exits with an error;
  - if one file fails, the others are still sent, and the exit code is 1.

## How it works

### Discovery

A custom protocol over UDP multicast. Avahi is not needed: Ubuntu Server does not have it by default.

- Group `239.255.77.77`, port `47474/udp`, TTL 1.
- Service:
  - opens the socket `0.0.0.0:47474` with `SO_REUSEADDR`. `SO_REUSEPORT` does not fit: the kernel allows it only among sockets of one UID, and the services run as different users;
  - joins the group (`IP_ADD_MEMBERSHIP` with `struct ip_mreqn`, by interface index, so a DHCP address change does not matter) on every IPv4 interface that is up, running and multicast-capable. Loopback and point-to-point links (VPN tunnels) are skipped;
  - repeats the join every 30 s and ignores the "already a member" error. This picks up interfaces that come up after start, for example during boot;
  - Linux delivers a multicast datagram to every socket in the group, so every instance on the machine receives the query, whatever its user;
  - answers `FILEDROP?1` from the same socket (source port 47474) with a unicast datagram to the sender's address:
    `{"v":1,"name":"ivan@printer-pc","user":"ivan","host":"printer-pc","port":40123}`.
    Other datagrams are ignored.
- Client:
  - opens a UDP socket on a random port;
  - sends `FILEDROP?1` to the group through each such interface (`IP_MULTICAST_IF`) 3 times, 250 ms apart, because multicast gets lost over Wi-Fi;
  - collects replies for `-timeout`. The service IP comes from the reply's source address; duplicates are dropped by `name`;
  - multicast loop is on by default, so services on the same machine answer too.

### Transfer

- The service listens on TCP on all addresses. The port comes from `-port`; with `0` the kernel picks it. This port goes into the discovery reply.
- Request: `PUT /f/<file name, URL-encoded>`, the body is the file contents.
- Service:
  - takes the name with `filepath.Base` after decoding, and rejects an empty name, `.`, `..`, NUL and names longer than 200 bytes with `400`;
  - writes to `<dir>/.<name>.<random>.part` with `io.Copy`. The random part keeps concurrent uploads of the same name apart. If the connection breaks, the `.part` file is removed;
  - publishes the file without overwriting existing ones: `os.Link` from the `.part` file to the final name, then removes the `.part` file. If the name is taken, it tries `name (1).ext`, `name (2).ext` and so on;
  - answers `201` with the final name in the body.
- The client ignores HTTP proxy settings (`http_proxy`): the receiver is always on the local network.

## Build (in Docker)

Only Docker is needed on the build machine.

```
make build          # dist/filedrop, linux/amd64
make test           # go vet + go test
```

- The `Dockerfile` has several stages:
  - stage `build` on `golang:1.26-alpine` runs `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w"`;
  - stage `test` runs `go vet ./... && go test ./...`;
  - the final stage, `FROM scratch`, contains only the binary.
- `make build` is `docker build --output dist .`: BuildKit exports the final stage into `dist/`.
- `make test` is `docker build --target test .`.

## Installation

On each machine, once:

```
scp dist/filedrop filedrop@.service user@host:
# on host:
sudo install -m755 filedrop /usr/local/bin/filedrop
sudo install -m644 filedrop@.service /etc/systemd/system/
sudo systemctl daemon-reload
```

Then for each user who should receive files:

```
sudo systemctl enable --now filedrop@ivan
```

The service runs as that user and starts at boot, without anyone logging in. `/usr/local/bin` is in every user's `PATH`, so `filedrop ls` and `filedrop send` work for everyone. A machine that only sends needs just the first `install` line.

`filedrop@.service`:

```
[Unit]
Description=filedrop receiver for %i
After=network.target

[Service]
User=%i
ExecStart=/usr/local/bin/filedrop serve
Restart=always
RestartSec=5
Environment=GOMEMLIMIT=20MiB
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
```

`%i` is the user name. With `User=` systemd sets `$USER` and `$HOME`, so the defaults `-dir ~/Inbox` and `-name $USER@$HOSTNAME` apply. To change them for one user, override `ExecStart` with `sudo systemctl edit filedrop@ivan`:

```
[Service]
ExecStart=
ExecStart=/usr/local/bin/filedrop serve -dir /home/ivan/Downloads
```

### Update

```
sudo install -m755 filedrop /usr/local/bin/filedrop
sudo systemctl restart 'filedrop@*'
```

`install` replaces the file rather than writing into it, so running services do not get in the way. `cp` over a running binary fails with "Text file busy".

### Removal

- One user: `sudo systemctl disable --now filedrop@anna`.
- Completely:
  ```
  systemctl list-units --all 'filedrop@*'      # which instances exist
  sudo systemctl disable --now filedrop@ivan filedrop@anna
  sudo rm /etc/systemd/system/filedrop@.service /usr/local/bin/filedrop
  sudo systemctl daemon-reload
  ```
  Received files stay in each user's `~/Inbox`.

### Network

- Discovery works only within one subnet, because multicast is sent with TTL 1.
- If ufw is enabled (on Ubuntu it is disabled by default):
  - on the service machine: `sudo ufw allow 47474/udp`. Each user's instance also needs a fixed `-port N` (set it as in the `ExecStart` override above), opened with `sudo ufw allow N/tcp`;
  - on the client, allow the incoming replies: `sudo ufw allow proto udp from any port 47474`.
- If the access point isolates Wi-Fi clients or drops multicast, discovery does not work.
- A VPN client can block multicast. For example, Cloudflare WARP with an organization policy lets only `224.0.0.0/24` bypass the tunnel and refuses to send to `239.255.77.77`. `ls` then fails with "multicast query blocked by a firewall or VPN policy". The fix is to exclude `239.255.77.77/32` from the tunnel in the VPN policy.

### If `ls` finds nothing

- `systemctl status filedrop@ivan` shows whether the service runs. `journalctl -u filedrop@ivan` shows which interfaces it joined the group on, and one line per received file.
- Check ufw, Wi-Fi client isolation and VPN, as described in [Network](#network).
- On a slow Wi-Fi network, give replies more time: `filedrop ls -timeout 3s`.

## Security

Any device on the network can put a file into the `~/Inbox` of any user running the service. It cannot overwrite or read existing files. Traffic is not encrypted. This is enough for a home network.

## Project layout

```
go.mod             module filedrop, no dependencies
main.go            subcommands and flags
discovery.go       multicast: group membership, interface choice (syscall), query and reply
serve.go           HTTP receiver, storing files
send.go            ls and send
filedrop_test.go   file name checks and uniqueness, e2e via httptest, multicast discovery
Dockerfile         build and tests
Makefile           wrappers around docker build
filedrop@.service  systemd unit template, one instance per user
```

## Verification

1. `make test`.
2. On one machine:
   - run two services with different `-name` and `-dir`;
   - `filedrop ls` shows both;
   - `send -to <first>`: the sha256 of the received file matches the source;
   - sending the same file again creates `name (1).ext`.
3. Different users on one machine: `sudo systemctl enable --now filedrop@<user1> filedrop@<user2>`. Both must show up in `ls`: this checks the key assumption about `SO_REUSEADDR` across different UIDs.
4. Two machines:
   - install the service as described above and reboot the machine;
   - `systemctl status 'filedrop@*'` shows the instances running;
   - from the other machine, `ls` sees the service and `send` delivers a file;
   - `ps -o rss= -C filedrop` shows less than 10 MB.
