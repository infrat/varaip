# varaip design docs — TCP performance over VARA

This directory documents the design for making TCP behave well over a VARA
half-duplex ARQ link by terminating TCP locally at each endpoint (a transparent
**Performance Enhancing Proxy**, PEP) instead of tunnelling raw IP end to end.

> Status: **design / pre-implementation.** No code here yet — these documents
> are the agreed plan we implement next.

## Why

On a half-duplex ARQ link every change of transmit direction ("changeover")
costs real time and resets VARA's adaptive-modulation ramp. Plain TCP-over-IP
forces a changeover for essentially every segment, because each data segment in
one direction triggers a pure TCP ACK in the other. The link spends most of its
airtime turning around instead of moving data, and the adaptive algorithm never
gets to climb to a high modulation level.

VARA's ARQ **already** provides a reliable, ordered, error-free byte stream, so
TCP's own reliability (and its ACK traffic) is redundant *on the air*. The plan
removes TCP ACKs from the radio entirely and lets VARA's ARQ be the reliability
layer — exactly what the modem is good at.

## Reading order

1. [problem-analysis.md](problem-analysis.md) — the physics of the link and why
   TCP ACKs are the bottleneck.
2. [architecture.md](architecture.md) — the transparent PEP built on a userspace
   TCP stack wired to the existing TUN device.
3. [mux-protocol.md](mux-protocol.md) — the on-air stream-multiplexing protocol
   and per-stream state machine.
4. [flow-control.md](flow-control.md) — the two-level flow control (per-stream
   credits over the existing `BUFFER` watermark gate).
5. [implementation-plan.md](implementation-plan.md) — phased delivery plan and
   how it maps onto the current packages.

## One-paragraph summary

`varaip` already owns the TUN device, so it sees every packet. Instead of
framing raw IP packets onto the VARA data port, we run a **userspace TCP stack**
(gVisor `netstack`, pure Go, no cgo) bound to that TUN. Locally originated TCP
connections are terminated in-process and ACKed locally; only the application
payload plus a small multiplexing header crosses the radio. The remote `varaip`
re-originates each connection toward the real destination, spoofing the peer's
source address so the destination sees a normal inbound connection. Non-TCP
traffic (UDP/ICMP) keeps the existing raw-framing passthrough path so tools like
`ping` still work. This is zero-config for the user and requires no
OS-specific packet interception.
