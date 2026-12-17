# filedrop

Send files between Linux machines on a local network. A receiver runs on every machine that accepts files. The sender finds all receivers by itself and uploads to the one you choose.

One static binary serves as both receiver and sender. It has no dependencies and no configuration file.

## Usage

```
$ filedrop ls
anna@printer-pc   192.168.1.20:38211
ivan@laptop       192.168.1.31:45007
ivan@printer-pc   192.168.1.20:40123

$ filedrop send model.stl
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

## Commands

```
filedrop serve [-dir ~/Inbox] [-name $USER@$HOSTNAME] [-port 0] [-min-free 1GB]
filedrop ls    [-timeout 1s]
filedrop send  [-to <name part>] [-timeout 1s] file...
```

Flags go before the files.

`serve` runs the receiver:

- `-dir` is the directory for incoming files. It is created if missing.
- `-name` is the name senders see, up to 100 bytes. Give every receiver its own name: two receivers with the same name are both listed, but only their addresses tell them apart.
- `-port` is the TCP port for uploads. With `0` the kernel picks a free port at every start. A fixed port is needed only behind a firewall.
- `-min-free` is the free disk space to keep. An upload that would leave less is refused. The value is a number of bytes or a size such as `500MB`; `0` turns the check off.

`ls` lists the receivers that answered within `-timeout`. It exits with code 1 if there are none.

`send` uploads the files to one receiver:

- If one receiver is found, it sends to that one.
- If several are found, it shows a numbered list and asks for a number.
- `-to` picks the receiver by part of its name. An exact match wins. If several names match partially, or several receivers have exactly this name, it lists them and exits with an error.
- Only regular files are sent, not directories. The files are checked before anything is sent: a missing file or a directory stops the whole command.
- If an upload fails, the remaining files are still sent, and the exit code is 1.

## Installation

filedrop targets Ubuntu 22.04, 24.04 and 26.04 on x86_64. Build the binary first, as described in [Build](#build).

On the build machine itself, `sudo make install` copies the binary and the unit file and reloads systemd.

On each other machine, once:

```
scp dist/filedrop filedrop@.service user@host:
# on host:
sudo install -m755 filedrop /usr/local/bin/filedrop
sudo install -m644 filedrop@.service /etc/systemd/system/
sudo systemctl daemon-reload
```

A machine that only sends needs just the first `install` line.

Then, for each user who should receive files:

```
sudo systemctl enable --now filedrop@ivan
```

The receiver runs as that user and starts at boot, without anyone logging in. Several users on one machine can each run their own. Only the user can read the received files: the unit sets the umask to 0077.

To change the directory, name or port for one user, override `ExecStart` with `sudo systemctl edit filedrop@ivan`:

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

On the build machine, `make build && sudo make install` does the same.

Use `install`, not `cp`: `cp` over a running binary fails with "Text file busy".

### Removal

One user:

```
sudo systemctl disable --now filedrop@anna
```

Completely:

```
systemctl list-units --all 'filedrop@*'      # which instances exist
sudo systemctl disable --now filedrop@ivan filedrop@anna
sudo rm /etc/systemd/system/filedrop@.service /usr/local/bin/filedrop
sudo systemctl daemon-reload
```

Received files stay in each user's `~/Inbox`.

## Network

Discovery works over IPv4 within one subnet. It does not cross routers.

- **ufw.** It is disabled on Ubuntu by default. If it is enabled:
  - on the receiving machine, run `sudo ufw allow 47474/udp`. Give each user's receiver a fixed `-port N`, as in the `ExecStart` override above, and open it with `sudo ufw allow N/tcp`;
  - on the sending machine, allow the replies: `sudo ufw allow proto udp from any port 47474`.
- **Wi-Fi.** Discovery does not work if the access point isolates clients or drops multicast.
- **VPN.** A VPN client can block multicast. For example, Cloudflare WARP with an organization policy refuses to send to `239.255.77.77`. The fix is to exclude `239.255.77.77/32` from the tunnel in the VPN policy.

### If `ls` finds nothing

- On the receiving machine, `systemctl status filedrop@ivan` shows whether the receiver runs. `journalctl -u filedrop@ivan` shows which interfaces it listens for queries on, and one line per received file.
- Check ufw, Wi-Fi client isolation and VPN, as described above. When the query cannot leave through an interface, `ls` names the interface and the error. For a VPN that is "multicast query blocked by a firewall or VPN policy".
- On a slow Wi-Fi network, give replies more time: `filedrop ls -timeout 3s`.

## Security

filedrop is made for a home network where every device is trusted. It has no authentication and no encryption.

- Any device on the local network can put files into the inbox. It cannot read or overwrite existing files, and it cannot take the free disk space below `-min-free`.
- The receiver answers queries and accepts uploads only over IPv4 and only from the local network: from the subnets of the machine's network interfaces, VPN tunnels excluded, and from the machine itself.
- Receiver names are not verified. Any device on the network can answer under any name, or pose as a running receiver. If it matters, check the address that `ls` shows.
- File names with control characters are refused. Names that start with a dot are accepted, so do not point `-dir` at a directory where hidden files have a meaning, such as the home directory.

## How it works

**Discovery.** The sender sends the datagram `FILEDROP?1` to the multicast group `239.255.77.77`, UDP port `47474`, through every active network interface except loopback and VPN tunnels. It repeats the query 3 times, 250 ms apart, because multicast gets lost over Wi-Fi. Every receiver answers the sender directly:

```
{"v":1,"name":"ivan@printer-pc","port":40123,"id":"5f1c0a9e3b7d2c44"}
```

`port` is the receiver's TCP port. The sender takes the IP address from the source of the reply. `id` is random at every start of a receiver: by it the sender tells two receivers with one name apart, and lists a receiver that answered from several addresses once. Receivers of different users on one machine share the UDP port, and each answers for itself. Avahi is not needed.

**Transfer.** The sender uploads each file with `PUT /f/<URL-encoded file name>` over plain HTTP. The receiver:

- refuses a request whose `Host` header is not an IP address. This stops a web page from uploading through a browser on the network;
- keeps only the last path element of the name and rejects `.`, `..`, names with control characters and names longer than 200 bytes;
- streams the body into a file that has no name yet, so memory use does not depend on file size. The receiver takes about 8 MB of memory;
- drops an upload that sends nothing for 60 seconds, and handles at most 16 uploads at a time;
- flushes the finished file to the disk and gives it the first free name (`name`, `name (1)`, `name (2)`, …), without replacing anything. This needs an inbox file system with hard links, which rules out FAT and exFAT;
- answers `201` with the final name.

An interrupted upload leaves nothing in the inbox, even if the receiver is killed or the power fails. Not every file system can hold a file without a name. On one that cannot, the receiver keeps the upload in a hidden `.part` file and removes it when the connection breaks; only a killed receiver or a power failure leaves that file behind.

## Build

Only Docker is needed on the build machine.

```
make build          # dist/filedrop for linux/amd64
make test           # go vet and go test
sudo make install   # install dist/filedrop on this machine
```

With Go 1.26 or later installed, `CGO_ENABLED=0 go build` and `go test ./...` work too. The code uses only the standard library.

## License

[MIT](LICENSE)
