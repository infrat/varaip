# Flow control: two levels

The PEP has to reconcile two very different rate domains:

- **Local TCP** (loopback/kernel speed) between the app and netstack — fast,
  low latency.
- **The radio** (a few kbit/s, half-duplex, bursty due to changeovers).

If netstack accepts data from the local app as fast as the app can send, it will
buffer far more than the radio can drain, defeating the bounded-latency goal.
The design uses **two cooperating levels** of flow control.

## Level 1 — aggregate: the existing `BUFFER` watermark gate

`internal/vara/flowcontrol.go` already gates the whole data path on VARA's
reported transmit-queue depth (`BUFFER <n>`) with high/low watermarks and
hysteresis. This stays exactly as is and remains the **aggregate** backpressure
signal: when the modem's queue is above the high watermark, the mux stops
writing frames to the VARA data port until it drains below the low watermark.

This bounds bufferbloat *in the modem* and keeps on-air latency bounded
regardless of how many streams are active. It is the ultimate throttle: nothing
the PEP does may write past a closed `BUFFER` gate.

## Level 2 — per-stream: credit windows in the mux

The aggregate gate alone cannot prevent one greedy stream from monopolising the
shared pipe or from making netstack buffer unboundedly for a single connection.
So each stream carries a **credit window**, expressed in bytes, in the mux
`CREDIT` message:

- A receiver grants credit for a stream: "I can accept up to N more bytes of
  `DATA` for this stream." Credit is what it has *drained* into the local
  `net.Conn` (i.e. what the local destination has actually accepted).
- The sender may only emit `DATA` for a stream while it holds positive credit,
  decrementing by each `DATA` body's length.
- As the receiver's local `net.Conn` write drains, it emits `CREDIT` deltas to
  reopen the window.

This couples the on-air send rate of each stream to how fast the **remote local
application** is actually consuming it — end-to-end backpressure — while the
`BUFFER` gate independently bounds total in-flight bytes on the air.

### Initial credit

Each `OPEN` implies an initial credit of `INITIAL_CREDIT` bytes so the
originator can start sending immediately without waiting an air round-trip for
the first `CREDIT`. Choose it small enough that a stalled remote reader cannot
bloat the modem queue beyond the `BUFFER` high watermark, and large enough to
keep a bulk transfer flowing between credit updates.

**Decided (no new flags): credit is derived from the existing `BUFFER`
watermarks, not configured independently.** Concretely:

- `INITIAL_CREDIT` (per stream) = the `--high-wm` value.
- netstack advertised receive window ≈ `INITIAL_CREDIT`.
- `CREDIT` refill threshold (hysteresis) = ½ × `INITIAL_CREDIT`.

Because `--high-wm` already scales with `--profile` (tight for `interactive`,
large for `bulk`) and with `--mtu`, the per-stream credit scales automatically
with the profile — no `--stream-credit` / `--stream-window` flags are added. A
single stream may therefore fill the pipe up to the high watermark but not
beyond it, and the aggregate `BUFFER` gate still bounds total in-flight bytes
across all streams. Explicit flags can be added later only if measurements show
the derived values are insufficient.

## netstack receive window

The terminator side advertises a **modest TCP receive window** to the local app
so the app's kernel does not dump megabytes into netstack that then sit in RAM
waiting for the radio. The advertised window should be on the order of the
per-stream credit so the three backpressure signals — app→netstack (TCP window),
netstack→peer (mux credit), and PEP→modem (`BUFFER` gate) — are consistent and
none of them hides a large hidden buffer.

## Interaction with changeovers

Credit updates are themselves reverse-direction mux messages, so naively sending
a `CREDIT` for every few bytes drained would reintroduce the very turnaround
storm the PEP exists to avoid. Mitigations:

- **Piggyback**: when a stream is bidirectional, carry `CREDIT` in the same
  transmit window as outbound `DATA` rather than forcing a standalone turnaround.
- **Batch / hysteresis**: only emit a `CREDIT` when the reopened window crosses a
  threshold (e.g. ≥ half the initial credit), not on every drained byte —
  mirroring the watermark hysteresis already used for `BUFFER`.
- **Coalesce**: multiple pending `CREDIT`s and small control messages waiting for
  the next reverse transmit window are sent together.

The guiding principle: **the link should turn around because the application has
something to say, not because flow-control bookkeeping demands it.**

## Summary

| Level | Mechanism | Scope | Bounds |
|-------|-----------|-------|--------|
| Aggregate | `BUFFER` high/low watermark gate (existing) | whole link | bytes queued in the modem |
| Per-stream | mux `CREDIT` window | one connection | bytes in flight for that stream, tied to remote app drain rate |
| App-facing | netstack TCP receive window | app ↔ netstack | bytes buffered in netstack per connection |
