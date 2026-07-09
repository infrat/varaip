# Architecture: transparent PEP on a userspace TCP stack

## Core idea

`varaip` already owns the TUN device and therefore sees every packet the OS
routes toward the peer. Instead of framing those raw IP packets onto the VARA
data port, we terminate TCP **in-process** using a userspace TCP stack bound to
the TUN, and carry only application payload across the radio.

Two properties make this the right fit for the decided constraints:

- **Zero-config / transparent.** Because interception happens inside the stack
  that already reads the TUN fd, there is no need for Linux TPROXY, `NFQUEUE`,
  or any per-OS redirect machinery. Applications are unmodified and unaware.
- **Pure Go, no cgo.** gVisor `netstack` (`gvisor.dev/gvisor/pkg/tcpip`) is a
  production userspace TCP/IP stack in pure Go, matching the project's existing
  "pure Go, no cgo" requirement.

## The two roles each endpoint plays

Let `A = --local-ip` and `B = --peer-ip` on station A (mirrored on B). Each
`varaip` instance runs a `netstack` that does two symmetric things:

1. **Terminator (outbound apps).** It accepts TCP connections addressed to the
   *other* endpoint's IP. When an app on A dials `B:port`, the SYN is answered
   **locally** by netstack; the three-way handshake and all subsequent ACKs stay
   on A. netstack hands `varaip` an accepted `net.Conn` (a byte stream).

2. **Re-originator (inbound streams).** When it receives a stream-open from the
   remote `varaip`, it **dials the real destination**, injecting packets into
   the TUN with the *peer's* source IP spoofed. The local server therefore sees
   an ordinary inbound TCP connection "from" the remote station's address —
   preserving logs, bindings, and address-based ACLs.

Because the topology is point-to-point with two known IPs, no address
translation table or third-party routing is needed: A always re-originates as
`A`'s peer (`B`) and vice-versa.

## End-to-end flow

```
 App on A            netstack A (varaip)      VARA ARQ         netstack B (varaip)        Server on B
   │  SYN → B:80          │                      │                    │                       │
   ├─────────────────────►│                      │                    │                       │
   │  SYN-ACK (LOCAL)     │                      │                    │                       │
   │◄─────────────────────┤                      │                    │                       │
   │  ACK (LOCAL)         │  OPEN{sid, B:80,     │                    │                       │
   ├─────────────────────►│        srcA:p}       │                    │                       │
   │  "GET /..."          ├─────────────────────►│  (A→B on air)      │                       │
   ├─────────────────────►│  DATA{sid, payload}  ├───────────────────►│  SYN → B:80           │
   │                      ├─────────────────────►│                    ├──────────────────────►│
   │                      │                      │                    │  SYN-ACK (LOCAL on B) │
   │                      │                      │                    │◄──────────────────────┤
   │                      │                      │                    │  "GET /..." → server  │
   │                      │                      │                    ├──────────────────────►│
```

Across the radio there are **no TCP/IP headers and no TCP ACKs** — only:

- one small `OPEN` control message per connection,
- `DATA` messages carrying raw application bytes,
- `CLOSE` / `RESET` for teardown,
- flow-control `CREDIT` updates.

The link turns around only when the application has payload to send the other
way.

## Component diagram

```
        ┌──────────────────────────── varaip (one endpoint) ───────────────────────────┐
        │                                                                               │
 OS ───►│ TUN ──► classifier ──┬─► netstack (userspace TCP)  ──► PEP stream manager ──┐ │
 stack ◄│                      │        (terminate / re-originate)                    │ │
        │                      │                                                      ▼ │
        │                      └─► raw IP passthrough (UDP/ICMP) ─┐              mux (sid,│
        │                                                         │              type,len)│
        │                                                         ▼                    │ │
        │                                              framing (0xC5|LEN|CRC) ◄─────────┘ │
        │                                                         │                       │
        │                                              VARA client FSM + flow control     │
        └─────────────────────────────────────────────────────────────┬─────────────────┘
                                                                        ▼
                                                          VARA modem (cmd :8300 / data :8301)
```

- **classifier**: inspects each IP packet read from TUN. TCP → netstack; UDP,
  ICMP, IPv6, fragments, anything else → raw passthrough.
- **netstack**: terminates/re-originates TCP; exposes `net.Conn` byte streams.
- **PEP stream manager**: maps each `net.Conn` to a mux stream id and pumps
  bytes both ways, applying per-stream flow control.
- **mux**: frames stream messages (see [mux-protocol.md](mux-protocol.md)).
- **framing / VARA client**: unchanged transport — the existing
  `internal/framing` frame (`0xC5 | LEN | payload | CRC`) now carries mux
  messages instead of raw IP packets, and `internal/vara` still handles the
  command FSM and `BUFFER` flow-control gate.

## Coexistence with the current raw tunnel

The raw IP path is not thrown away; it becomes the **passthrough lane** for
non-TCP traffic and a fallback mode:

- `--mode tunnel` — today's behaviour: every IP packet is framed and sent
  verbatim (with optional `hdrcomp`). No PEP.
- `--mode pep` — new default target: TCP is terminated locally by the PEP; UDP/
  ICMP fall through the raw framing path so `ping 10.44.0.2` still works.

Keeping both modes lets us A/B test throughput on `test/fakevara` and fall back
if a particular deployment prefers a pure tunnel.

## Why not the alternatives

- **ACK thinning / decimation in the tunnel** (dropping redundant pure ACKs):
  cheap, but only *reduces* turnarounds — it cannot eliminate them, and it
  perturbs TCP's RTT estimation. Useful as a quick measurement baseline, not as
  the solution.
- **Local ACK spoofing (Snoop-style) in the tunnel**: risks acknowledging data
  to the sender that has not actually crossed the air; if the VARA session drops
  mid-flight the sender believes delivered data that was lost. A full PEP avoids
  this because losing the session cleanly **RESETs** the split connections
  (see [mux-protocol.md](mux-protocol.md#session-loss)).
- **OS-level transparent proxy (TPROXY/NFQUEUE/WFP)**: per-OS, not zero-config,
  and hard on macOS/Windows. The userspace-stack-on-TUN approach is uniform
  across all three platforms `varaip` already supports.

## Legal / safety

The PEP carries **plaintext only**; it adds no encryption and must not. Spoofing
the peer's source IP is confined to the local point-to-point link between two
licensed stations and is required for correct application semantics, not for
obscuring identity — every frame still travels under the operators' callsigns at
the VARA layer.
