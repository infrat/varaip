# Problem analysis: TCP over a half-duplex ARQ link

## The link

VARA (both FM and HF) is a **half-duplex, single-carrier ARQ** soft modem:

- Only one station transmits at a time. The link "turns around" (a *changeover*)
  whenever the direction of data flow reverses.
- Each changeover costs real wall-clock time: PTT keying delay, receiver sync,
  and an ACK exchange at the modem level. On a link running at ~2–5 kbit/s this
  is a large fixed cost paid *per turnaround*.
- VARA uses **adaptive modulation**: the longer it transmits continuously in one
  direction under good conditions, the higher the modulation level it climbs to.
  A turnaround interrupts that ramp.
- VARA's ARQ delivers a **reliable, ordered, error-free byte stream** within a
  session. It never loses, duplicates, or reorders delivered bytes. This is the
  same guarantee `internal/hdrcomp` already relies on for safe stateful header
  compression.

The consequences, already summarised in the project README:

- **Bulk, one-directional transfer is the best case.** VARA keeps transmitting,
  ramps modulation, and amortises changeovers.
- **Chatty, bidirectional traffic is the worst case.** Every reversal forces a
  changeover; airtime is spent turning around, not moving data.

## Where TCP hurts

Running TCP/IP end to end over this link creates a **double ARQ**: TCP
retransmits and acknowledges data that VARA has *already* delivered reliably.
The redundancy itself is cheap, but the reverse-direction traffic it generates
is not:

- Every TCP data segment in one direction elicits a **pure ACK** (a 40-byte
  IP+TCP header with no payload) in the other direction.
- On a full-duplex wired link that ACK is free. On VARA it forces a
  **changeover**, then another changeover to resume sending data.
- The result is a metronome of turnarounds. The adaptive algorithm never gets a
  long uninterrupted transmit window, so it also fails to reach a high
  modulation level — a second-order penalty on top of the raw turnaround cost.

```
 Host A (sender)          radio            Host B (receiver)
   seg 1  ───────────────►  A→B  ─────────────►  seg 1
                         (CHANGEOVER)
   ACK 1  ◄───────────────  B→A  ◄─────────────  ACK 1
                         (CHANGEOVER)
   seg 2  ───────────────►  A→B  ─────────────►  seg 2
                         (CHANGEOVER)
   ...
```

Header compression (`--header-compress`, `internal/hdrcomp`) shrinks the *size*
of those ACKs but does nothing about the **turnaround they trigger** — the
airtime cost is dominated by the changeover, not by the bytes.

## The key insight

Because VARA already guarantees reliable in-order delivery, **TCP's ACK loop is
the wrong reliability layer to run over the air.** If TCP were terminated
locally at each end:

- The sending host's segments are ACKed **locally**, over the loopback / kernel,
  so ACKs never reach the radio.
- Only the *application payload* needs to cross the link.
- Reliability on the air is provided by **VARA's ARQ**, which is designed for it
  and batches its own acknowledgements efficiently.
- The link only needs to turn around when the **application** genuinely has data
  to send in the other direction (e.g. an HTTP request vs. its response), not on
  every segment.

This is the classic **Performance Enhancing Proxy** (PEP) / TCP-splitting
technique used on high-latency satellite links (see RFC 3135, SCPS-TP, PEPsal).
It is also, in spirit, why Winlink/PACTOR never runs TCP over the radio: it uses
its own store-and-forward application protocol instead.

## Design constraints (decided)

From the design discussion, the target scenario is:

1. **Traffic is mainly TCP.** UDP/ICMP must keep working but need not be
   optimised.
2. **Zero-config.** No changes to applications, no OS-specific firewall/redirect
   rules, no proxy settings. The user runs `varaip` exactly as today.
3. **Point-to-point with two known IPs.** No third-party gateway / no
   re-origination to arbitrary hosts; both endpoints are known from
   `--local-ip` / `--peer-ip`.

These constraints are what make the transparent, in-process approach in
[architecture.md](architecture.md) both sufficient and simple.

## Non-goals

- **No encryption, ever.** Amateur-radio regulations prohibit encrypted content.
  The PEP carries plaintext only. (Authentication without encryption — e.g. a
  TOTP-style scheme — is acceptable; obscuring meaning is not.)
- Not a general-purpose router or NAT to the wider internet.
- Not attempting to optimise UDP/ICMP; those pass through unchanged.
