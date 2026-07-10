# varaip — IP-over-VARA network driver

`varaip` is a cross-platform userspace daemon that exposes a virtual network
interface (Linux TUN, macOS utun, Windows Wintun) and tunnels IP packets over a
[VARA](https://rosmodem.wordpress.com/) soft-modem ARQ session, giving you
TCP/IP connectivity between two amateur-radio stations. It works with both
**VARA FM** (VHF/UHF FM) and **VARA HF** (HF SSB): the two modems share the same
TCP command/data protocol, so the same driver drives either. VARA HF adds a
channel-bandwidth command — set it with `--bw` (see the flags table).

It connects to a locally running VARA modem over its TCP command/data ports,
manages the radio ARQ session (connect/listen, flow control, reconnect), and
pumps IP packets between the OS network stack and the radio link. By default it
runs as a **transparent TCP proxy** (`--mode pep`) that keeps the chatty TCP ACK
stream off the half-duplex air; a classic raw `tunnel` mode is also available
(see [Modes](#modes-pep-default-and-tunnel)).

> ⚠️ **No encryption.** Amateur-radio regulations prohibit transmitting
> encrypted content on ham bands. `varaip` deliberately contains no encryption
> and you must not add any. Run only plaintext protocols over this link, and
> only if you are a licensed operator authorised to do so.

## How it works

```
 OS net stack ──► tun ──► framing ──► vara ──► VARA FM/HF modem ─► RF
 (utun/Wintun)     │        │          │        (localhost
                   │        │          │         :8300/:8301)
                   └── read/write   length+CRC   command FSM
                       IP packets   framing      + flow control
```

- **command port** (default `8300`): line protocol (`MYCALL`, `LISTEN`,
  `CONNECT`, `BUFFER`, …), each line terminated with `\r`.
- **data port** (default `8301`): reliable ordered byte stream. Because it has
  no message boundaries, IP packets are wrapped in a length-prefixed,
  CRC-16/CCITT-protected frame (`0xC5 | LEN | payload | CRC`).
- **flow control**: VARA reports its transmit queue depth via `BUFFER <n>`.
  `varaip` gates reads from the TUN device with a high/low watermark so at most
  ~2 packets sit in the modem, keeping RTT bounded on the slow link.

### Modes: `pep` (default) and `tunnel`

`varaip` has two datapaths, selected with `--mode`:

- **`pep` (default) — transparent TCP proxy.** Each TCP connection is
  terminated locally in a userspace network stack ([gVisor
  netstack](https://gvisor.dev/)), so the per-segment TCP ACKs never cross the
  half-duplex radio and stop forcing a link changeover in each direction. The
  far end re-originates the connection to the real destination. Application
  bytes ride a compact **mux** layer (stream `OPEN`/`DATA`/`CREDIT`/`CLOSE`/
  `RESET`) inside the same framing, with per-stream credit flow control. Non-TCP
  traffic (UDP, ICMP, IPv6, fragments) takes a **raw passthrough lane** (`RAW`
  mux message), so `ping` and other tools keep working unchanged. On VARA
  session loss every stream is reset toward the local app, so no sender is ever
  left believing undelivered data crossed the air. `pep` mode requires
  `--peer-ip` (the netstack owns that address). This is the best mode for TCP
  throughput on the half-duplex link.
- **`tunnel` — raw IP passthrough.** Every IP packet is framed and sent
  verbatim (today's classic behaviour), with optional RFC 1144 header
  compression. Use it for a plain L3 bridge or to compare against `pep`.

Both ends must run the **same** `--mode`.

### Gateway mode

By default both stations are equal peers on a point-to-point link (`--role
peer`). `varaip` can instead act as an **gateway**: one station shares
its network connection with the other over the radio, reusing the PEP so no TCP
ACKs cross the air.

- **`--role gateway`** on the station _with_ internet. It dials each connection
  out its own OS network stack (ordinary source NAT) and reaches any
  destination the client asks for. It auto-enables IP forwarding and installs
  the NAT/forwarding rules for you (Linux; see below), reverting them on exit.
- **`--role client`** on the station _without_ internet. Its userspace stack
  terminates TCP to _any_ destination and it installs a default route into the
  tunnel, so all traffic flows to the gateway.

```bash
# Gateway station (has internet), listener
sudo varaip --mycall SP9ABC --listen --role gateway \
    --local-ip 10.44.0.1 --peer-ip 10.44.0.2

# Client station (no internet), caller
sudo varaip --mycall SP9XYZ --connect SP9ABC --role client \
    --local-ip 10.44.0.2 --peer-ip 10.44.0.1
```

> ⚠️ **You are responsible for what you transmit.** Amateur-radio rules prohibit
> transmitting encrypted content to obscure meaning, and most of the web is
> HTTPS/TLS. `varaip` **logs but does not block** traffic — prefer plaintext
> services. See [docs/gateway-mode.md](docs/gateway-mode.md) for the full design,
> the legal notes, UDP/DNS handling (host NAT), and platform support (Linux
> gateway NAT is automated; macOS client routing is automated, macOS/Windows
> gateway NAT is not yet).

## Requirements

- Go 1.26+ to build (pure Go, no cgo).
- A running, registered VARA FM or VARA HF modem reachable over TCP.
- Elevated privileges to create the virtual interface (root / Administrator).

## Build

```bash
go build ./cmd/varaip        # produces ./varaip
```

Cross-compile for the target station:

```bash
GOOS=windows GOARCH=amd64 go build -o varaip.exe ./cmd/varaip
GOOS=linux   GOARCH=amd64 go build -o varaip     ./cmd/varaip
GOOS=darwin  GOARCH=arm64 go build -o varaip     ./cmd/varaip
```

### Windows: wintun.dll

On Windows the interface uses [Wintun](https://www.wintun.net/). Download the
signed build from wintun.net and place the architecture-appropriate
`wintun.dll` **next to `varaip.exe`**. The DLL is intentionally not vendored in
this repository. Run `varaip.exe` from an elevated (Administrator) prompt.

## Usage

Two stations form a point-to-point link. One listens, the other dials.

```bash
# Station A (listener), address 10.44.0.1
sudo varaip --mycall SP9ABC --listen \
    --local-ip 10.44.0.1 --peer-ip 10.44.0.2

# Station B (caller), address 10.44.0.2
sudo varaip --mycall SP9XYZ --connect SP9ABC \
    --local-ip 10.44.0.2 --peer-ip 10.44.0.1
```

Once connected, standard IP tools work across the link:

```bash
ping 10.44.0.1
```

If you omit `--local-ip`/`--peer-ip`, the interface is only brought up and its
name printed; configure addressing yourself.

> **Windows addressing note:** Windows assigns the local address with a `/24`
> mask, so both endpoints must share the same `/24` subnet (e.g. `10.44.0.1`
> and `10.44.0.2`).

### Flags

All flags have `VARAIP_*` environment-variable equivalents (e.g.
`VARAIP_MYCALL`, `VARAIP_VARA_PORT`).

| Flag                      | Default                   | Description                                                                                                                                                                                                                                       |
| ------------------------- | ------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `--vara-host`             | `127.0.0.1`               | VARA FM host                                                                                                                                                                                                                                      |
| `--vara-port`             | `8300`                    | Command port (data = port+1)                                                                                                                                                                                                                      |
| `--mycall`                | _(required)_              | Our callsign                                                                                                                                                                                                                                      |
| `--listen`                | —                         | Accept incoming ARQ connections                                                                                                                                                                                                                   |
| `--connect <CALL>`        | —                         | Dial remote station (mutually exclusive with `--listen`)                                                                                                                                                                                          |
| `--local-ip`, `--peer-ip` | —                         | Point-to-point addresses (`--peer-ip` required in `pep` mode)                                                                                                                                                                                     |
| `--mode <name>`           | `pep`                     | Datapath: `pep` (transparent TCP proxy — no on-air TCP ACKs) or `tunnel` (raw IP passthrough, classic behaviour). Both ends must match.                                                                                                           |
| `--role <name>`           | `peer`                    | Gateway role: `peer` (point-to-point, default), `gateway` (share this station's internet) or `client` (route all traffic through the peer gateway). `gateway`/`client` require `--mode pep`. See [Internet gateway mode](#internet-gateway-mode). |
| `--wan-iface`             | _(auto)_                  | Gateway WAN interface used for NAT. Empty auto-detects from the host's default route.                                                                                                                                                             |
| `--mtu`                   | `400`                     | Interface MTU (128–1500)                                                                                                                                                                                                                          |
| `--bw`                    | _(empty)_                 | VARA **HF** bandwidth, e.g. `BW2300` (or just `2300`). Leave empty for VARA **FM**, which sets its mode in its own GUI.                                                                                                                           |
| `--profile <name>`        | _(none)_                  | Tuning preset: `interactive` (MTU 256, tight watermarks — low latency) or `bulk` (MTU 1500, large watermarks — high throughput). Sets MTU and watermarks unless you override them explicitly.                                                     |
| `--compression`           | `off`                     | Enable VARA's own built-in data compression (legal on the amateur bands; encryption is not).                                                                                                                                                      |
| `--header-compress`       | `off`                     | RFC 1144-style IPv4/TCP header compression. Shrinks the 40-byte TCP/IP header to a few bytes on established connections. Enable on **both** ends. In `pep` mode it applies only to the raw passthrough lane (TCP is already header-free on air).  |
| `--p2p`                   | `off`                     | Request a VARA `P2P SESSION` during handshake (experimental; peer-to-peer without a gateway/hub).                                                                                                                                                 |
| `--high-wm`, `--low-wm`   | `2×MTU` / `1×MTU`         | Flow-control watermarks (bytes)                                                                                                                                                                                                                   |
| `--tun-name`              | `vara0` (`utun` on macOS) | Requested interface name                                                                                                                                                                                                                          |
| `--log-level`             | `info`                    | `debug` logs full command-port traffic (`>>`/`<<`)                                                                                                                                                                                                |

## Nature of the link

VARA is a **half-duplex, single-carrier ARQ** modem. Like PACTOR, only one
station transmits at a time and the link "turns around" (changeover) whenever
the direction of data flow reverses. Every changeover costs real time — keying
delay, sync, and ACK exchange. This shapes everything about how IP behaves over
it:

- **Bulk, one-directional transfers are the best case.** A large file moving
  mostly one way lets VARA keep transmitting, ramp its modulation up, and
  amortise changeovers. Expect steady low-kbps throughput.
- **Chatty, bidirectional, interactive traffic is the worst case.** A protocol
  that ping-pongs small messages forces a changeover in each direction and
  spends most of the airtime turning the link around instead of moving data.
  Interactive latency is measured in **seconds**, not milliseconds.

Practical guidance:

- **Pick a profile for the job.** `--profile bulk` (MTU 1500, large watermarks)
  for file transfer and IP bridging; `--profile interactive` (MTU 256, tight
  watermarks) for a login/keyboard session where you want each small message to
  get on the air quickly rather than sitting behind a big packet.
- **Give TCP very long timeouts.** SYN/connection and retransmit timers tuned
  for the wired internet will fire far too early. On the endpoints, raise TCP
  connect/keepalive/retransmit timeouts to tens of seconds (JNOS/PPP setups on
  VARA use link timeouts around 60 s). Prefer applications that tolerate long,
  variable RTT.
- **Prefer lean protocols.** Raw `netcat`/`socat` streams, small UDP messages,
  or a single-request-per-connection HTTP fetch behave far better than a chatty
  telnet session or a page that opens many parallel connections. In the default
  `pep` mode the receiver's TCP ACKs are absorbed locally and never trigger a
  changeover, which is the single biggest win for interactive TCP; in `tunnel`
  mode, turn on `--header-compress` (both ends) so the 40-byte TCP/IP header
  stops dwarfing small payloads.
- **Enable compression, not encryption.** `--compression` uses VARA's built-in
  data compression, which is legal on the amateur bands. **Encryption is
  prohibited** on ham radio (e.g. FCC Part 97) — do not tunnel encrypted
  traffic to obscure meaning. If you need to _authenticate_ a peer without
  encrypting content, use a time-based one-time-password (TOTP) style scheme
  rather than an encrypted transport.

## systemd unit (Linux)

`/etc/systemd/system/varaip.service`:

```ini
[Unit]
Description=varaip IP-over-VARA link
After=network.target

[Service]
ExecStart=/usr/local/bin/varaip --mycall SP9ABC --listen \
    --local-ip 10.44.0.1 --peer-ip 10.44.0.2
Restart=always
RestartSec=5
AmbientCapabilities=CAP_NET_ADMIN
User=root

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl enable --now varaip
```

## Testing

```bash
go test ./...          # unit + integration tests against the fake modem
go test -race ./...    # race-checked
```

The `test/fakevara` package emulates a VARA FM modem (command/data ports, ARQ
negotiation, rate-limited transmit queue with `BUFFER` reports) so the full
stack can be tested without a radio. The `internal/mux` and `internal/pep`
packages add pure codec/state-machine unit tests and in-process end-to-end PEP
tests (two proxies wired through the fake air). Run the fake modem standalone
for manual experiments:

```bash
go run ./test/fakevara/cmd/fakevara --port 8300 --rate 2000
```

## Manual / RF checklist

With two real stations and VARA FM running on each:

1. Bring up both ends (`--listen` on one, `--connect` on the other). Watch for
   `ARQ session connected` in the logs.
2. `ping -s 64 <peer>` — expect high but stable RTT (seconds, not growing
   without bound; growing RTT indicates flow control is not engaging).
3. Small transfer: `python -m http.server` on one side, fetch a small file from
   the other. Expect throughput in the low-kbps range on a VARA FM wide channel.
4. Watch the 60-second `counters` log line: `pkts_in/out`, `bytes_in/out`,
   drops, and current `buffer` should stay bounded near the high watermark
   under load.
5. **Bulk TCP, `pep` vs `tunnel`.** Run a one-directional bulk TCP transfer
   (e.g. `python -m http.server` on one side, fetch a multi-hundred-kB file
   from the other) first with `--mode pep` on both ends, then repeat with
   `--mode tunnel`. `pep` should finish faster and keep the modem `buffer`
   fuller more steadily, because the receiver's TCP ACKs are absorbed locally
   instead of forcing a link changeover per window. Note the elapsed time and
   average kbps for each mode.

## Project layout

```
cmd/varaip/           CLI, wiring, signal handling, packet pumps + classifier
internal/framing/     pure length+CRC frame encoder/decoder
internal/vara/        VARA command-port FSM, flow control, data pump
internal/mux/         stream-multiplexing codec + state machine (pep mode)
internal/pep/         transparent TCP proxy on gVisor netstack (pep mode)
internal/hdrcomp/     RFC 1144-style IPv4/TCP header compression
internal/tun/         TUN/utun/Wintun device + platform interface config
internal/config/      flag + env parsing and validation
test/fakevara/        in-process fake VARA FM modem for tests
```
