# Mux protocol: stream multiplexing over the VARA data stream

The PEP carries many concurrent TCP connections over VARA's single reliable
byte stream. This document specifies the multiplexing layer that sits **inside**
the existing `internal/framing` frame.

## Layering

```
  VARA data port : reliable, ordered byte stream (per session)
        └─ framing : 0xC5 | LEN(16) | payload | CRC-16   (internal/framing, unchanged)
              └─ mux message : TYPE | SID | ... | body   (this document)
```

One framing frame carries exactly one mux message. The framing layer already
provides message boundaries, a resync marker (`0xC5`), and a CRC integrity check
over the payload, so the mux layer does **not** repeat length or checksums — it
only needs a type, a stream id, and type-specific fields.

Because VARA guarantees in-order, loss-free delivery within a session, the mux
layer needs **no sequence numbers, no retransmission, and no reordering** of its
own. It is a pure framing/routing layer on top of a reliable pipe. (This is the
same guarantee that makes `internal/hdrcomp` safe.)

## Message header

Every mux message begins with a fixed 3-byte header, followed by a
type-specific body:

```
 +--------+--------+--------+= = = = = = = = =+
 | TYPE   | SID_HI | SID_LO | body (variable) |
 +--------+--------+--------+= = = = = = = = =+
    1 byte     2 bytes (big-endian)   0..N
```

- `TYPE` — message type (below).
- `SID` — 16-bit stream id, big-endian. `0x0000` is reserved for session-level
  control messages that are not tied to a stream.

### Stream id allocation

To avoid a negotiation round-trip on this high-latency link, the id space is
partitioned by **who opened the connection** (not by VARA caller/listener role):

- The endpoint **originating** a stream picks the id.
- The **caller** side (`--connect`) allocates **odd** ids; the **listener** side
  (`--listen`) allocates **even** ids (excluding 0).

This guarantees the two ends never collide when opening streams concurrently,
with no handshake.

## Message types

| TYPE | Name     | SID  | Body | Direction |
|------|----------|------|------|-----------|
| 0x01 | `OPEN`   | new  | `dstIP(4) \| dstPort(2) \| srcPort(2)` | originator → peer |
| 0x02 | `DATA`   | live | raw application bytes | either |
| 0x03 | `CREDIT` | live | `credit_delta(4)` (bytes, big-endian) | either |
| 0x04 | `CLOSE`  | live | *(empty)* — half-close (FIN) | either |
| 0x05 | `RESET`  | live | `reason(1)` | either |
| 0x06 | `RAW`    | 0    | one verbatim IP packet (UDP/ICMP/etc.) | either |
| 0x10 | `PING`   | 0    | `nonce(4)` | either (keepalive) |
| 0x11 | `PONG`   | 0    | `nonce(4)` | either |

Notes:

- `OPEN` carries `dstIP`/`dstPort` so the re-originator knows where to dial, and
  `srcPort` so the re-originated connection can present a stable 4-tuple. `dstIP`
  is included for clarity/robustness even though it is always the peer's IP on a
  point-to-point link; it also leaves room for future multi-host use.
- `DATA` body is opaque application bytes. A zero-length `DATA` is never sent;
  use `CLOSE` to signal end of stream in one direction.
- `CREDIT` is the per-stream flow-control primitive (see
  [flow-control.md](flow-control.md)).
- `RESET` reason codes: `0x00` unspecified, `0x01` connection refused, `0x02`
  dial timeout, `0x03` local RST/abort, `0x04` session teardown.
- `PING`/`PONG` are optional application-level liveness on top of VARA's own
  keepalive; used to detect a wedged peer without forcing frequent turnarounds.
- `RAW` is the **passthrough lane** for non-TCP traffic (UDP, ICMP, IPv6,
  fragments). Its body is one complete IP packet, carried verbatim (optionally
  `hdrcomp`-compressed on that lane, unchanged from today). `SID` is `0` because
  passthrough packets are not part of any PEP stream. This keeps a **single
  framing format** on the VARA data port: every frame is a mux message, and the
  classifier routes by `TYPE` rather than by a separate lane tag.

## Per-stream state machine

Each stream is a bidirectional byte pipe with independent half-close in each
direction, mirroring TCP's FIN semantics so the split preserves end-to-end
close behaviour.

```
                 OPEN sent/recv
   (idle) ───────────────────────────► OPEN
                                          │  re-originator dials dst
                        dial ok ──────────┤────────── dial fail
                                          ▼                     ▼
                                       ESTABLISHED           RESET(reason)
                                          │
             ┌────────────────────────────┼────────────────────────────┐
             │ CLOSE sent (local FIN)      │ CLOSE recv (remote FIN)     │
             ▼                             ▼                             │
        LOCAL_CLOSED  ◄── CLOSE recv ── HALF ── CLOSE sent ──►  REMOTE_CLOSED
             │                                                           │
             └──────────────── both directions closed ──────────────────┘
                                          ▼
                                       CLOSED  (id may be reused after a quiet period)
```

- A `RESET` in any state moves the stream directly to `CLOSED` and aborts the
  corresponding `net.Conn` with an RST toward the local host.
- `OPEN` does **not** wait for an acknowledgement. The originator optimistically
  starts buffering/sending `DATA` immediately; if the remote dial fails it
  replies `RESET`, and the originator tears down the local (already-accepted)
  connection. This avoids a full air round-trip just to start a stream. (The
  local app has already completed its handshake locally, so a late RESET simply
  surfaces as a connection reset — acceptable and standard PEP behaviour.)

## Teardown mapping

| Local TCP event (terminator side) | Mux action |
|-----------------------------------|------------|
| App sends FIN (half-close)        | `CLOSE` on that stream |
| App sends RST / hard abort        | `RESET(0x03)` |
| Re-originated dial refused        | `RESET(0x01)` |
| Re-originated dial times out      | `RESET(0x02)` |
| Both FINs exchanged               | stream → `CLOSED` |

## Session loss

VARA's delivery guarantee holds only **within** a session. When the VARA ARQ
session drops (or the modem connection is lost and `internal/vara` reconnects):

1. All live streams are moved to `CLOSED`.
2. Each corresponding local `net.Conn` is aborted with an RST toward the local
   application, so the app observes a clean connection reset rather than a
   silent stall or falsely-acknowledged data.
3. The mux id allocator and any per-stream state are reset, mirroring how
   `internal/hdrcomp` resets its slot table at the start of every session.

This is the property that makes the PEP safe where in-tunnel ACK spoofing is
not: the PEP never leaves the local sender believing that data was delivered
when the session died before it crossed the air.

## Why no CRC/seq here

- **CRC**: already applied by `internal/framing` over the whole frame payload
  (CRC-16/CCITT-FALSE). Re-adding it per mux message would be redundant overhead
  on a bandwidth-starved link.
- **Sequencing/retransmit**: provided by VARA ARQ within the session; across a
  session boundary we deliberately reset rather than try to resume, so there is
  nothing to sequence at the mux layer.

## Head-of-line blocking (accepted tradeoff)

All streams share one ordered VARA byte stream, so a large `DATA` burst on one
stream delays messages for others until it drains. On a 2–5 kbit/s half-duplex
link a single flow usually dominates anyway, and avoiding a second reliability/
reordering layer keeps the on-air overhead minimal. If interactive-vs-bulk
fairness becomes a problem, a later revision can bound per-message `DATA` size
(a mux-level MTU) so control and small-stream messages interleave — this is a
tuning knob, not a protocol change.
