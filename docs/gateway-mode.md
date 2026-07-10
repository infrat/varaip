# Gateway mode: using the PEP as an internet gateway

This document specifies an **asymmetric** operating mode for `varaip` in which
one station (the **gateway**) shares its real internet connection with the other
station (the **client**) over the VARA link, reusing the transparent PEP
machinery. It builds directly on the point-to-point PEP described in
[architecture.md](architecture.md) and the [mux protocol](mux-protocol.md); read
those first.

> Status: **design / pre-implementation.** This is the agreed plan.

## Legal note (read this first)

Amateur-radio regulations prohibit transmitting **encrypted content** to obscure
its meaning (e.g. FCC Part 97, and equivalent national rules). The modern web is
overwhelmingly HTTPS/TLS — that is encrypted content. A gateway will _technically_
carry it, but doing so is the **operator's legal responsibility**, not the
software's.

Decided policy for this mode:

- `varaip` **warns and logs** when it starts in a gateway role, and **logs**
  (does not block) TLS-looking flows (TCP to port 443). It does **not** silently
  filter traffic — the operator decides what is lawful to pass.
- The link remains **plaintext on the air** exactly as today: `varaip` adds no
  encryption and must not. The warning exists because the _payload the operator
  chooses to route_ may itself be encrypted, which is the regulated part.

Prefer plaintext services (plain HTTP, SMTP/POP3/IMAP without TLS, DNS, telnet
BBS, APRS-IS, etc.). Treat general HTTPS browsing as out of scope for lawful
operation.

## Why asymmetric roles

The current PEP is **symmetric**: every endpoint both terminates TCP addressed
to the peer IP and re-originates incoming streams _back to its own local host_,
sourced from the peer IP. That is exactly right for a two-known-hosts
point-to-point link, and it is the reason `problem-analysis.md` lists "not a
general-purpose router to the wider internet" as a non-goal.

An internet gateway breaks that symmetry into two distinct roles:

- **`client`** — the station _without_ internet. It routes its **entire** IP
  traffic into the tunnel (a default route via the TUN). Its netstack must
  terminate TCP addressed to **any** destination, not just the peer IP.
- **`gateway`** — the station _with_ internet. It receives each `OPEN` carrying
  a **real destination address** and dials it out over its **host OS network
  stack** (a normal socket), so the operating system performs ordinary source
  NAT. The internet sees a connection from the gateway's public address.

`--role peer` (the default) preserves today's symmetric point-to-point behaviour
unchanged.

The wire protocol already supports this: `OPEN` carries
`dstIP(4) | dstPort(2) | srcPort(2)`, and `mux-protocol.md` explicitly reserved
`dstIP` for "future multi-host use". **No mux message format change is needed.**

## End-to-end flow

```
 App on CLIENT        netstack CLIENT (promisc)     VARA ARQ        varaip GATEWAY            Internet
   │ SYN → 93.184.x:80    │                            │                 │                      │
   ├─────────────────────►│  (answered LOCALLY,        │                 │                      │
   │ SYN-ACK (LOCAL)      │   promiscuous + spoofing)  │                 │                      │
   │◄─────────────────────┤                            │                 │                      │
   │ ACK (LOCAL)          │  OPEN{sid, dst=93.184.x:80,│                 │                      │
   ├─────────────────────►│        srcPort}            │                 │                      │
   │ "GET /..."           ├───────────────────────────►│  OS dial        │                      │
   ├─────────────────────►│  DATA{sid, payload}        ├── net.Dial ────►│  SYN → 93.184.x:80   │
   │                      │                            │  (OS SNAT to    ├─────────────────────►│
   │                      │                            │   gateway IP)   │  ... normal TCP ...  │
   │                      │◄── DATA{sid, response} ─────┤◄────────────────┤◄─────────────────────┤
   │◄── response ─────────┤                            │                 │                      │
```

Across the radio there are still **no TCP/IP headers and no TCP ACKs** — only
`OPEN` / `DATA` / `CREDIT` / `CLOSE` / `RESET`, exactly as in point-to-point PEP.
The only difference is _where the stream is dialed_: the gateway dials the real
internet host instead of looping back to its own local server.

## Component changes

### `internal/config`

- New flag `--role {peer|gateway|client}` (default `peer`), with a `VARAIP_ROLE`
  env fallback like every other flag.
- Validation:
  - `gateway` and `client` require `--mode pep` (the raw `tunnel` mode has no
    stream layer and would need host NAT for everything; out of scope here).
  - Role is **orthogonal** to `--listen` / `--connect`, which continue to select
    the VARA ARQ role and the odd/even stream-id parity. A gateway may be either
    the caller or the listener.
- Startup **warning** emitted for `gateway`/`client` roles (the legal note).

### `internal/pep/netstack.go` — client role

- In `client` role, enable promiscuous and spoofing on the NIC:
  - `stack.SetPromiscuousMode(nicID, true)` so the TCP forwarder receives SYNs
    addressed to **any** destination, not only the one `/32` we added.
  - `stack.SetSpoofing(nicID, true)` so netstack may source reply packets from
    the **real destination address** the app connected to (e.g. `93.184.x`),
    which is what makes the returning bytes look like a normal inbound response
    to the local app.
- The existing default route (`header.IPv4EmptySubnet → nicID`) already sends
  every outbound packet at the NIC. `newNetStack` takes the role so it can skip
  binding a single peer `/32` in client mode and turn on promiscuous instead.
- `peer` and `gateway` roles keep the current single-`/32` behaviour.

### `internal/pep/terminator.go` — no change

`onForward` already builds the `OPEN` from `id.LocalAddress` / `id.LocalPort`.
Under promiscuous mode `id.LocalAddress` **is** the real internet destination,
so the correct `OPEN` is produced with no code change. This is the cleanest part
of the design: the terminator was already destination-agnostic.

### `internal/pep/reoriginator.go` — gateway role

Today `dialAndAttach` dials **through the netstack** with the peer IP bound as
the source (`gonet.DialTCPWithBind`), which loops the connection back to the
local host. The gateway needs the opposite: dial **out through the host OS**.

- Branch on role:
  - `peer` (current): `gonet.DialTCPWithBind` through netstack, source = peer IP
    (unchanged).
  - `gateway`: dial with a real OS socket —
    `(&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(dstIP, dstPort))`.
    The OS routes it to the internet and performs source NAT automatically. The
    returned `net.Conn` is attached and pumped exactly as before.
- `dialReason` / RESET mapping is unchanged (refused / timeout / etc.).
- This is a **full NAT to any host**: the gateway dials whatever `dstIP:dstPort`
  arrives in the `OPEN`, so the client reaches the whole internet, not a single
  known peer. The internet sees the gateway's public address (ordinary SNAT),
  and the client's private address never leaves the RF link.

### UDP / ICMP — host-level NAT (variant A)

DNS is UDP and is mandatory for any real use, so the non-TCP path must reach the
internet too. `varaip` already carries UDP/ICMP verbatim on the **raw
passthrough lane** (`RAW` mux, `SID 0`); on the gateway, `PEP.Inbound` writes
those packets straight to the gateway's TUN.

Decided approach (**variant A — host NAT**, applied automatically by `varaip`):

- On the **gateway host**, IP forwarding and masquerading are enabled so packets
  the raw lane injects (dst = internet, src = client's private IP) egress and get
  their source rewritten to the gateway's address. `varaip` installs these rules
  itself at start-up in `gateway` role and removes them on exit (see
  [Host routing](#host-routing-varaip-configures-it)). The equivalent Linux
  commands it runs are:

  ```bash
  sysctl -w net.ipv4.ip_forward=1
  iptables -t nat -A POSTROUTING -o <wan-iface> -j MASQUERADE
  iptables -A FORWARD -i <tun> -o <wan-iface> -j ACCEPT
  iptables -A FORWARD -i <wan-iface> -o <tun> \
       -m state --state RELATED,ESTABLISHED -j ACCEPT
  ```

  Return datagrams are forwarded back to the TUN (dst = client IP), read by
  `tunReaderPEP`, classified as non-TCP by `forwardableRaw`, and sent to the
  client over the raw lane. Standard "subnet over a point-to-point link" NAT.

- **TCP does not use this path** — it goes through the userspace PEP dial, whose
  real socket is SNAT'd by the OS on the way out with no forwarding rule needed.
  So variant A's host NAT is only carrying UDP/ICMP.

A future **variant B** (userspace UDP NAT inside the gateway, using real
`net.UDPConn` flows with an idle-timeout table) would remove the host-config
dependency and make the mode cross-platform and zero-config, mirroring how TCP
is handled. It is deliberately **out of scope for the first cut** and can be
added later without a wire change (UDP could reuse the raw lane or gain its own
mux types).

### `cmd/varaip/main.go`

- Pass the role into `pep.New` / `setupPEP`.
- Emit the gateway/client startup warning.
- Log (not block) TCP flows to port 443 as "likely TLS" once per stream, so the
  operator has an audit trail. This is a small check in `originate`/`onForward`
  or the classifier, gated on the gateway role to avoid noise in `peer` mode.

## Host routing (`varaip` configures it)

`varaip` installs the role-specific routing and NAT itself at start-up and
**reverts every change on exit**, so the operator does not run manual `ip` /
`iptables` / `route` commands. This extends `internal/tun`, which already shells
out per-platform to configure the interface (`configureInterface`), with a
role-aware step that runs after the interface is addressed. The daemon must
already run with elevated privileges to create the TUN, so no new privilege
requirement is introduced.

To keep the change reversible and auditable, the setup follows these rules:

- **Record-and-restore.** Before changing anything, capture the prior state it
  will touch (e.g. the existing default route on the client, the current
  `net.ipv4.ip_forward` value on the gateway) and restore it on shutdown. Rules
  `varaip` adds are removed by the exact inverse command.
- **Idempotent and best-effort cleanup.** Cleanup runs on the normal shutdown
  path (the existing signal-driven context cancel in `cmd/varaip`) and tolerates
  partial state, so a second run or a crash-then-restart does not accumulate
  duplicate rules.
- **Fail loudly, not silently.** If a routing/NAT command fails, `varaip` logs
  it clearly and aborts start-up rather than running half-configured.

What it configures per role:

- **Client** — replace the default route so all traffic enters the tunnel, and
  keep a more-specific host route to the VARA modem if it is not on `localhost`
  (so the modem's own command/data TCP ports are not pulled into the tunnel and
  deadlock the link). Linux: `ip route`; macOS: `route`.
- **Gateway** — enable `net.ipv4.ip_forward` and install the `MASQUERADE` +
  `FORWARD` rules shown under [UDP / ICMP](#udp--icmp--host-level-nat-variant-a).
  Linux: `iptables`; macOS: `pfctl` + `sysctl net.inet.ip.forwarding`.

The WAN interface is auto-detected from the host's current default route, with a
flag override (e.g. `--wan-iface`) for multi-homed gateways.

> **Platform scope.** Linux and macOS are covered by the shell-out approach the
> project already uses. Windows route/NAT automation (`netsh` /
> `New-NetNat`) can follow the same record-and-restore pattern; it is a separate
> platform task since the current `config_windows.go` only addresses the
> interface.

## Interaction with existing flow control

Nothing changes. The two-level flow control from
[flow-control.md](flow-control.md) still applies: per-stream `CREDIT` windows
bound each connection, and the aggregate `BUFFER` watermark gate bounds total
in-flight bytes in the modem. The gateway's OS-dialed `net.Conn` drains at
internet speed, so on the gateway the radio (not the socket) remains the
bottleneck, and credit backpressure flows toward the client exactly as in
point-to-point mode.

## Session loss

Unchanged from [mux-protocol.md](mux-protocol.md#session-loss). On VARA session
loss every stream is RESET toward its local side. On the gateway that aborts the
real OS socket to the internet host (a normal connection reset the far server
handles); on the client the local app sees a clean reset. No sender is left
believing undelivered data crossed the air.

## What is explicitly not in this mode

- **No encryption**, ever — same rule as the rest of the project.
- **No TLS/HTTPS enabling or MITM.** TLS flows are logged, not decrypted and not
  blocked; lawfulness is the operator's call.
- **No userspace UDP NAT yet** (variant B) — UDP/ICMP rely on host NAT for now
  (which `varaip` sets up automatically; see above).
- **IPv6 is not routed** — consistent with the current IPv4-only point-to-point
  link.

## Summary of changes

| Area                           | Change                                                                                                    | Size                 |
| ------------------------------ | --------------------------------------------------------------------------------------------------------- | -------------------- |
| `internal/config`              | `--role {peer,gateway,client}` + validation + warning                                                     | small                |
| `internal/pep/netstack.go`     | promiscuous + spoofing in `client` role                                                                   | small                |
| `internal/pep/terminator.go`   | none (already destination-agnostic)                                                                       | none                 |
| `internal/pep/reoriginator.go` | OS-socket dial in `gateway` role                                                                          | small                |
| `cmd/varaip`                   | wire role, startup warning, TLS-flow logging                                                              | small                |
| `internal/tun`                 | role-aware route + NAT setup with record-and-restore (Linux/macOS)                                        | medium               |
| UDP/ICMP                       | carried on the raw lane; egress via the auto-installed host NAT                                           | none                 |
| Host routing                   | `varaip` installs/reverts default route (client) and forward+MASQUERADE (gateway); `--wan-iface` override | (see `internal/tun`) |

The mux wire format, the framing layer, the VARA transport, and the flow-control
design are all untouched — gateway mode is a routing/role change layered on the
existing PEP, not a protocol change.
