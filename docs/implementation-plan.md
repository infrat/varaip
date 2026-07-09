# Implementation plan

Phased plan to add the transparent PEP without destabilising the existing raw
tunnel. Each phase is independently testable against `test/fakevara`.

> No code has been written yet. This is the build order we follow next.

## Package layout (proposed)

```
internal/
  mux/         # mux message codec + per-stream state machine (pure, no I/O)
  pep/         # netstack wiring, terminator + re-originator, stream manager
  framing/     # unchanged — now carries mux messages instead of raw IP
  vara/        # unchanged transport (command FSM, BUFFER flow control)
  hdrcomp/     # unchanged — still used on the raw passthrough lane
  tun/         # unchanged
  config/      # add --mode and PEP tuning flags
cmd/varaip/    # wire classifier: TCP → pep, non-TCP → raw framing
```

Keep `internal/mux` **pure** (no sockets, no netstack) so it can be exhaustively
unit-tested like `internal/framing` and `internal/hdrcomp` already are.

## Phase 0 — measurement baseline (optional, cheap)

Before the big change, add a temporary counter of reverse-direction pure-ACK
packets and changeover-inducing reversals on the current tunnel, measured on
`fakevara`. This gives a concrete before/after number to justify the PEP and to
detect regressions.

## Phase 1 — mux codec + state machine (`internal/mux`)

- Implement encode/decode for all message types in
  [mux-protocol.md](mux-protocol.md).
- Implement the per-stream state machine (idle → OPEN → ESTABLISHED →
  half-close → CLOSED) as a pure, table-driven type.
- Implement the odd/even stream-id allocator.
- **Tests**: round-trip codec fuzz; state-machine transition table; id
  allocation never collides. No I/O required.

## Phase 2 — netstack integration (`internal/pep`)

- Add the gVisor `netstack` dependency; bind it to a memory endpoint fed by the
  packets the classifier hands it (TCP only).
- **Terminator**: accept connections addressed to the peer IP; expose accepted
  `net.Conn`s.
- **Re-originator**: on `OPEN`, dial the destination with the peer's spoofed
  source address, injecting into the TUN.
- Wire a stream manager that binds each `net.Conn` to a mux stream id and pumps
  bytes both ways.
- **Tests**: with `fakevara` in the loop, open a TCP connection between two
  in-process `varaip` instances and transfer a payload; assert byte-for-byte
  integrity and that no TCP ACKs traverse the fake radio.

## Phase 3 — flow control (`internal/mux` + `internal/pep`)

- Implement per-stream `CREDIT` windows with initial credit and batching/
  hysteresis per [flow-control.md](flow-control.md).
- Tie netstack's advertised receive window to the per-stream credit.
- Keep the existing `BUFFER` watermark gate as the aggregate throttle.
- **Tests**: a slow remote reader must throttle the sender without unbounded
  buffering; assert modem queue stays near the `BUFFER` high watermark under
  load (reuse the existing counters check from the RF checklist).

## Phase 4 — classifier + mode wiring (`cmd/varaip`, `internal/config`) ✅ DONE

- Add `--mode {tunnel,pep}` (default `pep`; `tunnel` = today's behaviour).
- Classifier: TCP → PEP; UDP/ICMP/IPv6/fragments → existing raw framing path
  (with optional `hdrcomp` unchanged), so `ping 10.44.0.2` still works.
- Ensure a single VARA data stream multiplexes both lanes cleanly (mux messages
  and raw-IP frames share the framing layer; distinguish them by a reserved mux
  `TYPE` or a dedicated lane tag — decide in Phase 4 design).
- **Tests**: mixed workload (a TCP transfer plus concurrent `ping`) over
  `fakevara`.

Implemented: `--mode` flag (`internal/config`, default `pep`, requires
`--peer-ip`); `pep.Outbound`/`pep.Inbound` classifier + RAW passthrough lane
(reserved mux `TYPE 0x06`, `SID=0`); `vara.Client.SendFrame` / `Config.OnFrame`
transport hooks so the framing layer carries mux messages in pep mode; the mux
link gates on the aggregate `BUFFER` watermark. `cmd/varaip` wires the PEP,
netstack drain, and classifier reader. Tests: `TestIsTCPv4`,
`TestPEPMixedTCPAndRaw` (TCP echo + concurrent raw datagram over one link).

## Phase 5 — teardown, session loss, robustness ✅ DONE

- Map FIN/RST both ways ([mux-protocol.md](mux-protocol.md#teardown-mapping)).
- On VARA session loss, RESET all streams and abort local `net.Conn`s.
- Reset mux id allocator and state on new session (mirroring `hdrcomp` reset).
- **Tests**: kill the fake modem mid-transfer; assert local connections reset
  cleanly and a new session starts fresh with no leaked stream state.

Implemented: the pump now maps a clean local EOF to `CLOSE` and any other read
error (local RST / conn closed under it) to `RESET`; `vara.Client` fires
`OnSessionUp`/`OnSessionDown` around each ARQ session and `SendFrame` returns
`ErrNotConnected` when the session is down (so a mid-pump `DATA`/`OPEN` write
aborts its stream instead of dropping silently); `pep.ResetSession` tears down
every live stream (RST toward the local app) and restarts the id allocator,
wired to both session hooks in `cmd/varaip`; stream-id allocation moved under
the registry lock (`nextID`). Test: `TestPEPSessionResetAbortsStreams`.

## Phase 6 — docs, flags, README ✅ DONE

- Update the top-level `README.md`: new `--mode` flag, PEP tuning flags
  (initial credit, per-stream window), and a note that `--header-compress` now
  applies only to the raw passthrough lane.
- Add a manual RF checklist step for a bulk TCP transfer in `pep` mode,
  comparing throughput against `tunnel` mode.

Implemented in `README.md`: a "Modes: pep (default) and tunnel" section, the
`--mode` flag row (and `--peer-ip` required in pep), the `--header-compress`
note scoping it to the raw lane in pep mode, an intro mention of the transparent
proxy default, RF checklist step 5 (bulk TCP `pep` vs `tunnel` throughput
comparison), and updated project layout (`internal/mux`, `internal/pep`,
`internal/hdrcomp`). Per-stream credit derives from `--high-wm` with no new
tuning flags (see the Phase 3 decision), so none were added.

All six phases complete: the transparent PEP is implemented, wired, tested
(`go test ./... -race`), and documented.

## Open decisions to settle before Phase 4

1. ~~**Lane discrimination**~~ **DECIDED**: raw IP passthrough uses a reserved
   mux `TYPE` (`0x06 RAW`, `SID=0`), keeping a single framing format on the
   data port. See [mux-protocol.md](mux-protocol.md#message-types).
2. ~~**Initial credit / window sizes**~~ **DECIDED**: per-stream credit is
   derived from the existing `BUFFER` watermarks (initial credit = `--high-wm`,
   refill threshold = ½×), so it scales with `--profile` and `--mtu` with no new
   flags. See [flow-control.md](flow-control.md#initial-credit).
3. ~~**gVisor netstack version pinning**~~ **DECIDED**: depend on gVisor via its
   `go`-buildable branch (`go get gvisor.dev/gvisor@go`), which pins to a
   pseudo-version (verified: `v0.0.0-20260707220614-138036330864`). A PoC
   cross-compiled cleanly with `CGO_ENABLED=0` for darwin/{arm64,amd64},
   linux/{amd64,arm64}, and windows/amd64. **Do not use `@latest`** — HEAD
   commits can be non-buildable (observed: a stray `bridge_test.go` declaring
   `package bridge` in `pkg/tcpip/stack` broke every target). netstack is fed
   packets via a `channel` endpoint, so it is independent of the Wintun/TUN
   driver. Cost: ~5–6 MB added to the binary plus several `golang.org/x/*`
   modules.

## Testing strategy recap

- Pure unit tests for `internal/mux` (codec + state machine), matching the
  existing style of `framing_test.go` / `hdrcomp_test.go`.
- Integration tests wiring two in-process `varaip` PEPs through `test/fakevara`,
  asserting payload integrity, absence of on-air TCP ACKs, bounded modem queue,
  and clean teardown on session loss.
- `go test -race ./...` throughout, matching current CI expectations.
