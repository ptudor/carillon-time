# carillon design

An NTPv4-compatible time daemon, in Go, for FreeBSD and Linux,
built around one precise input — a PPS pulse on a serial-port modem-control
line — and one deployment: a GPS-disciplined home machine that is the trusted
upstream for a colocated server which serves time to the rest of the world.

This document is the specification. When the code and this document disagree,
one of them is wrong and the document is fixed first.

**M5 implementation (2026-09-08):** §6.8 and §8.5 describe durable leap
authority, automatic refresh, and authenticated distribution between Carillon
hosts. See `review/2026/09/M5_IMPLEMENTATION.md` for verification and remaining
hardware acceptance, and `deploy/README.md` for configuration and upgrade notes.

Contents

1. Goals and non-goals
2. Deployment topology
3. Requirements and accuracy targets
4. Architecture
5. Time sources
6. Clock discipline
7. NTP server
8. Wire format and timestamps
9. Configuration
10. Observability and control
11. Privileges, sandboxing, and init integration
12. Process model and concurrency
13. Testing strategy
14. Failure modes and safety
15. Milestones
16. Decision log
17. References

---

## 1. Goals and non-goals

### Goals

- Discipline the system clock from a **PPS signal on a serial port** using the
  RFC 2783 PPS API on FreeBSD (`uart(4)`/`ucom(4)` capture) and Linux
  (`pps_ldisc` or any `/dev/ppsN`), to the accuracy the hardware allows —
  single-digit microseconds on a real UART.
- Number the PPS seconds from either an **NMEA** stream from the same receiver
  (GPS receiver) or from ordinary **NTP servers** (bare PPS from a GPSDO,
  rubidium, or a receiver with no data line).
- Keep **leap information locally**, so GPS/NMEA/PPS service remains correct
  when network upstreams disappear, for the validity period of that information.
  One host can retrieve the NIST table and redistribute it to trusted downstream
  Carillon hosts over NTP; every receiver persists its own validated copy (§6.8).
- Act as an **NTP client** to upstream servers with the standard RFC 5905
  filter / select / cluster / combine pipeline, so a host with no refclock is
  a well-behaved stratum-2+ client.
- Act as an **NTP server** (modes 3 → 4 only), correctly reporting stratum,
  reference id, root delay, root dispersion, and leap state; safe on the
  public internet (no amplification, rate limited, ACL'd).
- Authenticate the home → colo association with **AES-128-CMAC** message
  authentication (RFC 8573) so the colo trusts only its own upstream.
- One static binary per OS/arch, cross-compiled from macOS. Same code and
  behaviour on FreeBSD and Linux.

### Non-goals (v1)

- NTP modes 1/2 (symmetric), 5 (broadcast), 6/7 (control/private). 6 and 7
  are never implemented (§16, D5).
- NTS (RFC 8915), interleaved mode, hardware (NIC) timestamping, PTP. All
  are compatible with this design and listed as later work (§15).
- Kernel PPS discipline (`hardpps`, `PPS_SYNC`, `STA_PPSFREQ`). The kernel
  is used only as an actuator (§16, D2).
- A generic refclock driver framework. There are two refclock types, `pps`
  and `gps`; that is the whole zoo.
- Running on macOS. The Mac is a build/test host; the clock and PPS backends
  are compile-time stubs there.
- OpenWrt. The static Go footprint is too large for the intended routers;
  router PPS/time support is deferred to a separate C project (§16, D13).

---

## 2. Deployment topology

```
  GPS antenna
      │
  GPS receiver ──NMEA (TX)──┐
      │                     │      home host (FreeBSD or Linux)
      └──PPS──► DCD/CTS ────┴──► /dev/cuau0 ──► carillon  stratum 1, refid "GPS"/"PPS"
                                                   │  serves LAN (unauthenticated)
                                                   │  serves colo (AES-CMAC key 1)
                                          NAT ─────┤  via WireGuard or a UDP/123 forward
                                                   ▼
                                        colo host  carillon  stratum 2
                                          upstream: home (prefer, key 1)
                                                    + 2–3 public servers as falseticker detectors
                                          serves: the internet, rate limited
                                                   │
                                                   ▼
                                               clients (chrony, ntpd, Windows, ...)
```

- **Home** is the only stratum-1. It serves the LAN without authentication and
  the colo with a shared CMAC key. It may also list a few public servers with
  `noselect = true` purely so `carillonctl sources` shows how far the world thinks
  it is from GPS.
- **Leap distribution is independent of time selection.** Home keeps a current
  local leap table, obtained directly from NIST, imported by the operator, or
  learned from an explicitly trusted Carillon distributor. Colo and other
  Carillon downstreams can cache and redistribute that same table. Ordinary
  clients continue to receive the standard NTP leap indicator. A leap table
  does not make a bare PPS pulse into an independent calendar source.
- **Colo** polls home (client/server, mode 3/4). Home is `prefer = true`; as
  long as home survives the intersection algorithm its offset is used as-is,
  and the public servers only exist to detect the case where home is wrong.
  If home is voted a falseticker or becomes unreachable the colo falls back to
  the public survivors and logs it at ERROR. Expected colo accuracy is bounded
  by WAN path asymmetry: low milliseconds, not microseconds. The PPS precision
  does not survive the WAN; what the colo gains is a *trusted* upstream.
- **Reaching home from the colo.** Recommended, in order: (a) an existing
  WireGuard tunnel — poll home's tunnel address, one extra encapsulation adds
  negligible, symmetric delay; (b) a UDP/123 port-forward on the home router
  restricted to the colo's source address. Symmetric-active "push" mode was
  considered and rejected (§16, D3).

---

## 3. Requirements and accuracy targets

| Scenario | Target (steady state) | Limiting factor |
|---|---|---|
| PPS on a real UART (16550 / SoC UART) | ≤ 10 µs RMS offset to the edge; typically 1–5 µs | interrupt latency, oscillator wander |
| PPS via USB serial (`ucom`, `pl2303`, `ftdi_sio`) | ~100 µs – 1 ms | USB frame polling (1 ms / 125 µs) |
| NMEA only (no PPS) | ~10–50 ms after offset calibration | sentence timing jitter |
| NTP client, LAN | ≤ 100 µs | server quality, switch queuing |
| NTP client, WAN (colo ← home) | 1–5 ms | path asymmetry |
| Server response accuracy | RX kernel-timestamped; TX user-space, tens of µs | none worth fixing before interleaved mode |

Other requirements:

- **Platforms:** FreeBSD 14+ amd64/arm64 and Linux 5.10+ amd64/arm64.
  Build/test-only on darwin.
- **Startup:** with `iburst` on a reachable server, first correction within
  ~10 s; PPS lock (see §6.5) within one averaging window after a numbering
  source is available.
- **Never a hazard to the host.** No stepping after startup unless the
  configured policy allows it; frequency bounded ±500 ppm by the kernel
  anyway; refuse absurd corrections (§6.6).
- **Compatibility:** interoperates as client and server with ntpd, chrony,
  systemd-timesyncd, Windows Time, and each other; responds to NTP versions
  1–4 with the request's version number.
- **Footprint:** static, no cgo; no runtime files other than config, keys,
  leap data and its acceptance metadata, optional statistics files, drift,
  and the control socket.

---

## 4. Architecture

```
            ┌────────────────────────────────────────────────────────────┐
            │                        engine goroutine                    │
  sources   │   Measurement ──► per-source filter ──► select/cluster ──►  │
  ────────► │                                        combine ──► loop ───┼──► clock actuator
  (chan)    │                                                   │        │    (SetFrequency / Step)
            │                          Status snapshot ◄────────┘        │
            └───────────────┬────────────────────────────┬───────────────┘
                            │ atomic.Pointer[Status]     │ control requests
                            ▼                            ▼
                     server goroutines             control / monitoring
                     (one per listen socket)       (carillonctl, JSON, Prometheus)

  source goroutines:  ntp poller ×N   |   pps fetch loop   |   nmea reader
```

Packages (see `CLAUDE.md` for the tree):

- `internal/ntp` — packet encode/decode, 64-bit timestamp ↔ `time.Time` with
  era handling, MAC append/verify, KoD codes. Pure; fuzz-tested.
- `internal/source` — the `Source` interface and the NTP client source.
- `internal/refclock` — `pps` and `gps` refclocks, NMEA parser.
- `internal/pps` — RFC 2783 bindings per OS.
- `internal/serial` — termios setup; Linux `N_PPS` attach.
- `internal/clock` — `Clock` actuator interface; real backends per OS; `Fake`.
- `internal/discipline` — filter, selection, clustering, combining, loop.
  Pure functions over values; the simulation tests live here.
- `internal/engine` — owns state; single goroutine; wires everything.
- `internal/server` — listeners, responder, ACL, rate limiter.
- `internal/control` — local unix-socket status and `carillonctl` protocol.
- `internal/monitor` — read-only HTTP status, health and Prometheus endpoints.

Data types shared across packages:

```go
// Measurement is what a source delivers after its own clock filter has run.
// Offsets are "true minus local": positive means the local clock is behind.
type Measurement struct {
    Source string
    Now    float64   // monotonic seconds when produced
    Reach  uint8     // the source's reach register after this poll
    Poll   int8      // the source's current poll exponent
    Valid  bool      // false = a poll without a new estimate (only Reach/Poll count)

    At         float64  // monotonic time of the sample the filter chose
    Offset     float64  // θ, seconds
    Delay      float64  // δ, seconds (0 for a refclock)
    Dispersion float64  // ε, seconds
    Jitter     float64  // ψ, seconds

    Leap        ntp.Leap
    Stratum     uint8    // 0 for a refclock
    RefID       ntp.RefID // the source's own reference id
    SourceRefID ntp.RefID // what we advertise when this source drives us
    RootDelay   float64
    RootDisp    float64
    Precision   int8
    RefTime     time.Time
}
```

---

## 5. Time sources

### 5.1 Source interface

```go
type Source interface {
    Name() string
    Run(ctx context.Context, out chan<- discipline.Measurement) error // returns when ctx is done or on a fatal error
    Reset()                                                            // discard samples taken before a clock step
    Info() Info                                                        // lock-free snapshot for carillonctl
}
```

Every source keeps an 8-bit **reach register**, shifted left on each expected
sample slot with the low bit set when a sample arrived, and reports it in
every `Measurement`. A source with reach 0 is unreachable and excluded from
selection. NTP sources shift once per poll; refclocks once per second. The
RFC 5905 clock filter (`discipline.Filter`) also runs inside the source, so
a `Measurement` carries a filtered estimate; `Valid = false` reports a poll
that produced no new estimate. After a clock step the engine calls `Reset()`
on every source, because samples taken before the step are wrong by the step.

**Measurement generation.** `Reset()` alone is not enough: it only affects
samples not yet added. Every source runs in its own goroutine and sends into a
buffered channel, so at startup several measurements are queued before the
engine reads the first. The engine steps on one of them and then reads
another that was computed against the pre-step clock — which, being the only
valid candidate left, becomes the system source and steps the clock a second
time by the same amount in the opposite direction. The same window exists
*inside* one exchange, whose T1 is before a step and T4 after it.

So the engine owns a **generation** counter (`atomic.Uint64`), the clock
*epoch*. It carries two states:

- **Even values are settled epochs.** The first is 2.
- **An odd value means a discontinuity is executing right now** — a clock step,
  or the source reset that follows a leap second — and no clock reading taken
  while it is in progress can be trusted.

The engine increments once *before* the operation and once *after*, so the
whole discontinuity is bracketed by an odd counter. Incrementing only before
the syscall was not enough: it left the counter at its new, apparently settled
value while the clock was still moving, so a source that started a sample in
that window labelled a pre-step observation with the post-step epoch and
defeated the check entirely. The completing increment runs even when the
operation fails, so a refused step cannot leave acquisition permanently in
progress.

Each source reads the epoch when it *starts* a sample — an NTP source before
T1, a PPS source before the fetch that will return the edge, an NMEA source
around the clock read that fixes the arrival timestamp, not later at byte
framing — and reads it again before the sample is used:

- if it changed, **or if it is odd**, the sample is dropped: it does not enter
  the source's filter or window, reach is updated (the server did answer, the
  edge did happen), the `Stale` counter is incremented, and the emitted
  `Measurement` is `Valid = false`;
- otherwise the `Measurement` carries that epoch, and the engine admits it only
  when it is still exactly the current settled epoch — closing the remaining
  window, where the change happened after the source's last look but before the
  engine dequeued the measurement.

`Measurement.Generation = 0` means the source does not stamp and is never
treated as stale. Stale drops are counted per source and surface as
`carillon_source_events_total{result="stale"}` and the `stale` field of
`carillonctl sources`.

**Processing time.** A measurement carries two timestamps: `At`, the time of
the observation, and `Now`, which the engine *re-establishes at consumption*
from its own monotonic clock rather than taking the producer's enqueue-time
reading. That clock never decreases. A buffered or cross-source measurement
can otherwise arrive after a newer tick and move global time backwards,
understating candidate ages, restarting timeouts that have already expired,
and making the published uptime and root uncertainty regress while the real
clock advances.

**Ordering against discontinuities.** A leap boundary is detected and
processed *before* a queued measurement is admitted and before any correction
action is evaluated. An observation spanning the boundary is wrong by exactly
one second, and resetting the sources afterwards cannot undo a step the loop
has already asked for; the epoch bump that accompanies the reset is what makes
such an observation recognisably stale.

Per-source config common to all types: `prefer` and `noselect`. There is no
per-source weight; combining is by root distance (§6.3).

### 5.2 PPS refclock (`type = "pps"`)

The reason the project exists.

**Signal path.** A PPS source drives a modem-control input of a serial port:
DCD (DE-9 pin 1) or CTS (pin 8). The UART raises an interrupt on the line
change; the kernel's PPS layer timestamps it with `CLOCK_REALTIME` in the
interrupt handler and stores it with a sequence number. Nothing in user space
is in that path, which is why a Go daemon is as accurate as a C one here.

**FreeBSD.** `uart(4)` implements PPS capture natively. Configure with the
`dev.uart.<N>.pps_mode` sysctl (or `hw.uart.pps_mode` as a loader tunable for
all units): `0x00` disabled, `0x01` CTS, `0x02` DCD; OR in `0x10` to invert
(TTL-level wiring, or a receiver with active-low pulses) and `0x20` to
attempt narrow-pulse capture (the driver then synthesises ASSERT and CLEAR
with the same timestamp). `ucom(4)` (USB serial) uses `hw.usb.ucom.pps_mode`
with plain values 0/1/2. The PPS ioctls (`PPS_IOC_SETPARAMS`, `PPS_IOC_GETCAP`,
`PPS_IOC_FETCH` from `<sys/timepps.h>`) are issued on the tty fd itself.
Open the **callout** device (`/dev/cuau0`, `/dev/cuaU0` for USB) —
`/dev/ttyu0` blocks in `open(2)` until carrier is asserted, and carrier is
the PPS line. `PPS_IOC_FETCH` blocks until the next event when the timeout
is non-zero; `tv_sec = -1` waits forever.

The daemon reads `dev.uart.<N>.pps_mode` (via `unix.Sysctl`) when the device
is `/dev/cuau<N>` and logs an ERROR at startup if it is 0 — the most likely
"why is there no PPS" mistake.

**Linux.** PPS on a serial port means the `pps_ldisc` line discipline on the
tty, which captures **DCD only**: ASSERT on DCD going active, CLEAR on it
going inactive. Configuration is either

- `device = "/dev/ttyS0"` — the daemon opens the tty, sets `CLOCAL`, does
  `ioctl(fd, TIOCSETD, N_PPS)` (18), then scans `/sys/class/pps/pps*/path`
  for the entry equal to the tty path and opens that `/dev/ppsN`. The tty fd
  is held open for the lifetime of the source (closing it detaches the
  discipline). Requires the `pps_ldisc` module; the error message says so.
- `device = "/dev/pps0"` — a PPS device somebody else created (`ldattach PPS
  /dev/ttyS0`, `pps-gpio` on a Raspberry Pi/OpenWrt, `pps-ktimer` for tests).

**N_PPS does not take the serial stream away.** `pps_ldisc` is registered
through `n_tty_inherit_ops()`, keeps the inherited `open` as
`alias_n_tty_open` and calls it from `pps_tty_open()`, so N_PPS is N_TTY
*plus* a `dcd_change` hook, not a replacement for it (§14): reads
keep delivering bytes while carrier transitions are timestamped in the
interrupt handler. That is exactly what `ldattach(8) PPS` has always relied on
— it holds the tty open with the discipline attached while another process
reads NMEA from the same port — and carillon attaching the discipline itself
is the same operation without the extra daemon. One receiver on one port
therefore needs no `ldattach`, no `pps-gpio`, and no second tty (§5.3).

Attaching a discipline frees the previous one's read buffer, so whatever the
tty had buffered is discarded. carillon opens the NMEA reader before it
attaches N_PPS; the cost is at most a partial sentence, which the framer
resynchronises past on the next `$`.

The daemon does not take this on trust: `TestNPPSKeepsDeliveringSerialData`
in `internal/serial` attaches N_PPS to a pseudo-terminal on the running kernel
and asserts that bytes written afterwards still arrive. It needs no hardware
and no privilege, and skips where the kernel will not attach the discipline at
all, so it can never report a problem it did not observe.

`PPS_FETCH` (`<linux/pps.h>`) blocks until the next event; a timeout with
`flags = PPS_TIME_INVALID` waits forever, zero returns immediately.

**Struct layouts** for both OSes are declared by hand in `internal/pps`
(`pps_params`, `pps_info`, FreeBSD `pps_fetch_args`, Linux `pps_kparams`,
`pps_kinfo`, `pps_fdata`, `pps_ktime`) per `GOARCH`, with `hwtest`-tagged cgo
size/offset tests.

**Both:** set `CLOCAL` in the very first `tcsetattr` after `open`, because a
DCD drop on a non-`CLOCAL` tty is a hangup. On Linux, if the first open loses
that race (reads return `EIO`), close and reopen once.

**Configuration.**

```toml
[[refclock]]
name      = "pps0"
type      = "pps"
device    = "/dev/cuau0"    # FreeBSD tty, Linux tty, or Linux /dev/ppsN
edge      = "assert"        # or "clear"; choose the edge that is the second boundary
offset    = 0.0             # seconds added to every sample (cable/driver delay)
prefer    = true
lock_jitter = 0.0002        # seconds; window MAD below this = "locked" (UART: set ~20e-6)
poll_min  = 4               # log2 seconds; averaging window 16 s ...
poll_max  = 7               # ... up to 128 s
```

**Sample rule.** Each fetch yields `(seq, ts)` for the configured edge.
The PPS offset is the distance from `ts` to the nearest whole second:

```
frac = ts.nsec / 1e9
θ    = -frac         if frac < 0.5
θ    = 1 - frac      otherwise
```

This is only valid when the local clock is already within ±0.5 s of true
time. The engine therefore marks a PPS source **qualified** only while at
least one selected non-PPS source with `Numbering = true` reports
`|θ| < 0.4 s` (0.1 s guard band). Unqualified PPS samples are still collected
and reported by `carillonctl` but never fed to the loop. With no numbering source
at all, the daemon logs once at ERROR: *PPS present but nothing to number its
seconds — add an NTP server or use a gps refclock*.

**Proximity is not agreement.** The guard band alone says only that the clock
is roughly right, not that the *pulse* marks the second the numbering source
thinks it does. A PPS captured on the wrong edge — `edge = "assert"` on a
receiver whose second mark is the falling edge, or an inverted signal that
`dev.uart.N.pps_mode` should have had `0x10` for — reports a rock-steady
offset equal to the **pulse width**, typically 20–200 ms, with microsecond
jitter. It locks, it qualifies, it becomes the system source, and the daemon
disciplines the clock 20–200 ms wrong while advertising stratum 1, refid
`PPS` and a few microseconds of root dispersion; the numbering source then
reports roughly minus the pulse width, still inside the 0.4 s band, so the
source that is *correct* is the one that looks wrong. Downstream instances
that `prefer` this host inherit the error with a plausible root distance.

So a PPS is qualified only when some **surviving** numbering source `n`
satisfies `|θ_n − θ_pps| ≤ λ_n + max(4·ψ_n, 1 ms)`, where λ_n is that
source's root distance. A locked, stable PPS that fails this is marked
**falseticker** (not merely unqualified), which raises `EventFalseticker` —
logged once at WARN — and `carillonctl refclock` shows *disagrees with
&lt;source&gt; by X ms* so the operator is pointed at `edge`, `pps_mode 0x10`
or `offset` rather than at the network.

**Validation** (each applies before the sample enters the window):

- `seq` must be `prev + 1`; a gap shifts the reach register by the number of
  missed pulses and resets nothing else.
- `ts - prev_ts` must be within 1 s ± 100 ms (glitch / double pulse).
- Spike rejection, once the window has ≥ 4 samples: fit a least-squares line
  through the last 8 accepted offsets (x = sequence number, so a gap is
  accounted for) and require
  `|θ − predicted| ≤ max(5·MAD(residuals), 1 µs) + max_slew_ppm·1e-6·Δseq`,
  with `Δseq` clamped to 8 pulses. The line, not a median, is the reference
  because while the PPS is the system source the loop is slewing the very
  clock that timestamps the pulses: every edge moves by up to
  `max_slew_ppm` per second, and a median of past offsets is exactly as stale
  as the correction being applied. Comparing against a frozen median rejects
  the whole train and, because a rejected sample never enters the window,
  never recovers.
- Because a rejected sample cannot refresh the window, a run of 4 consecutive
  rejections (spike or glitch) drops the window and re-primes it from the
  following pulses, and a fetch timeout drops it whenever reach is zero — not
  only on the transition into unreachable.

**Filter.** A ring of the last `2^poll` accepted samples. Every `2^poll`
seconds the source emits one `Measurement` with `Offset = median`,
`Dispersion = MAD × 1.4826` (robust σ) plus configured `offset`; `Delay = 0`;
`Precision` from the clock's measured resolution; `RefID = "PPS "`. `poll`
adapts like an NTP source: up when the window σ is below `lock_jitter` and
the loop's residual offset is under 4σ, down when σ grows.

### 5.3 GPS refclock (`type = "gps"`)

One receiver that provides both an NMEA data stream and a PPS edge. Internally
it is a PPS source plus an NMEA source, and
produces two logical sources `<name>/pps` and `<name>/nmea` so they can be
selected and displayed independently.

```toml
[[refclock]]
name        = "gps"
type        = "gps"
device      = "/dev/cuau0"
baud        = 9600
pps         = "dcd"         # "dcd", "cts" (FreeBSD), "none", or a device path
pps_edge    = "assert"
pps_offset  = 0.0
nmea_offset = 0.150         # seconds: measured lag of the sentence behind its PPS edge
sentences   = ["RMC", "ZDA"]  # accepted talkers: GP, GN, GL, GA, BD
prefer      = true
```

A batteryless u-blox receiver may return its UART to a factory rate whenever
the tty closes and a USB bridge's `PWREN#` output removes receiver power. Set
`receiver = "ublox"`, `default_baud` to that cold-start rate, and `baud` to
the desired operating rate. Carillon opens the tty once at the desired rate,
probes UART1, falls back to `default_baud` when necessary, copies the current
`UBX-CFG-PRT` payload while changing only its baud field, and switches the
same open descriptor to the desired rate before verifying the readback. It
does not save receiver nonvolatile memory. The operation is repeated by the
normal device-reopen path after a disconnect. If two physical ports expose
one receiver UART, exactly one refclock block owns this initialization; the
other can be opened at the desired rate before the owner performs the switch.

**One receiver, one port, on both platforms.** `pps = "dcd"` names the pulse
pin on the receiver's own tty and is the normal configuration everywhere. On
FreeBSD, native UART PPS and NMEA use independent opens of the same callout
tty. On Linux the daemon attaches `N_PPS` to that tty and reads the resulting
`/dev/ppsN`, and the sentence stream keeps flowing because `pps_ldisc`
inherits the N_TTY operations (§5.2): the two roles are again independent
opens of one tty, one held only to keep the discipline attached.

`pps = "cts"` is FreeBSD-only — `pps_ldisc` hooks `dcd_change` and has no
equivalent for CTS — and `carillon -check` says so on Linux. An absolute path
in `pps` selects a *different* device for the pulse: a `/dev/ppsN` created by
`pps-gpio` or `ldattach`, or a second tty. `pps = "none"` creates only
`<name>/nmea` on either platform.

Until 2026-09-09 the Linux check refused `pps = "dcd"` outright, on the belief
that attaching `N_PPS` replaced normal tty input. It does not, and the
restriction cost every Linux GPS host either an `ldattach(8)` service or a
second serial port.

**Serial setup:** raw mode, 8N1, `CLOCAL`, `CREAD`, no flow control, no echo,
`VMIN=1, VTIME=0`; opened `O_RDWR|O_NOCTTY|O_NONBLOCK`. Reads use `poll(2)`
with a bounded timeout and a buffered line framer, so shutdown never waits for
another serial byte. The timestamp of a
sentence is the `CLOCK_REALTIME` read taken when the read that delivered its
`$` returned (at 9600 baud a 70-byte RMC takes ~73 ms to arrive; the start
character is the anchor).

**NMEA parsing:** checksum mandatory; `RMC` (status `A`, date `ddmmyy`, time
`hhmmss.ss`), `ZDA` (full year, preferred when present), `GGA` only for fix
quality reporting. Talker prefixes `GP`, `GN`, `GL`, `GA`, `BD`. A sentence
whose time has a non-zero fractional second is ignored (it is not aligned to
a PPS edge). Two-digit RMC years are `20yy`; any decoded date earlier than the
binary's build date is rejected and logged as *suspected GPS week rollover*
(1024-week rollovers: 1999-08, 2019-04, 2038-11). The build date is embedded
via `debug.ReadBuildInfo` (`vcs.time`) with an `-ldflags -X` override for
non-VCS builds.

**Chronology and eras.** Each accepted sentence must be *after* the last one
and no more than an hour ahead of it: a receiver reporting once a second
cannot legitimately advance further. Anything else — a repeat, a replay, or a
jump too large to be normal progression — is refused **and is not committed to
the watermark**. A single checksum-valid glitch dating a sentence in 2099 used
to become the watermark before the engine had accepted or refused the
correction, after which every later correct timestamp was silently dropped and
recovery needed a daemon restart.

A genuinely new era — a receiver replaced, or one that has corrected itself —
is still adoptable: it proves itself with four consecutive, self-consistent
sentences, at which point the window built in the old era is dropped and the
new era becomes the watermark. That is bounded repeated evidence, not an open
door, and the build-date guard above still rejects week-rollover dates.
Re-priming re-establishes ordering too, so a window reset, a device
replacement or a successful reconnect starts from no watermark rather than
carrying the old device's era for ever.

**Freshness.** Losing reach drops the offset window. One fresh sentence must
not be able to requalify a mostly historical window and stamp its median as
current: the host may have slewed or drifted during the outage, making that
estimate wrong *and* falsely precise. A gap wider than the reach register does
the same even when no timeout tick intervened. Ordinary short packet loss does
not: the window survives until reach actually empties.

**NMEA measurement:** `θ = sentence_time − arrival_time + nmea_offset`,
`Dispersion` = robust σ of the last 16 sentences (tens of ms), `Numbering =
true`, `RefID = "GPS "`, reach shifted once per second. When PPS is also
present and locked, the source records the median of `(arrival − pps_edge)`
and exposes it in `carillonctl refclock` as the suggested `nmea_offset`; it does
not apply it automatically in v1 (§15).

When PPS is locked, the NMEA logical source is not demoted to `noselect`.
It stays a normal source with a large dispersion; the intersection and
clustering steps keep it as a survivor (it is *correct*, just noisy) and it is
exactly what numbers the PPS seconds. Combining is by root distance, so its
contribution to the combined offset would be negligible anyway, and the PPS
`prefer` rule (§6.3) bypasses combining entirely.

### 5.4 NTP client source

Standard RFC 5905 client, one goroutine per configured server.

```toml
[[server]]
name     = "home"
address  = "home.tunnel.invalid:123"  # host or IP, optional :port; IPv4/IPv6
key      = 1                          # key id from the keys file; omit = unauthenticated
prefer   = true
iburst   = true
poll_min = 4                          # log2 seconds
poll_max = 6
noselect = false
```

**On the wire:**

- A fresh UDP socket per request, bound to an ephemeral port (RFC 9109 port
  randomisation), **connected** (`connect(2)`) to the server address, closed
  after the reply or timeout. Connected matters: ICMP port-unreachable is
  delivered only to a connected socket, so a host that is up but is not
  running NTP fails at once instead of costing the full 2 s timeout on every
  poll. It is reported as a miss with the reason
  "connection refused". The reply's source address is still checked, because
  a server that answers from a different address is one whose reply we drop.
- A hostname is resolved once, when the source starts, and re-resolved only
  after 8 consecutive timeouts (the server may have moved). There is no
  periodic re-resolution. A pool name such as `2.fedora.pool.ntp.org` answers
  with a different server on every lookup, and the first soak (2026-08-23)
  showed the earlier 1024 s re-resolution silently changing every source's
  server about every 17 minutes while its clock filter blended samples from
  unrelated servers: 20 ms jitter, a system source that changed every few
  minutes, and 30–40 ms root dispersion. When a re-resolution yields a
  different address the source's clock filter is reset, since its samples
  describe the previous server; the same address keeps the filter, and stale
  samples age out through dispersion.
- Client packets: LI=0, VN=4, mode 3, poll = current poll exponent, precision
  from the clock, root delay/dispersion = 0, refid 0, receive/origin = 0,
  **transmit = 64 random bits** used purely as a nonce; the real T1 is kept
  locally. The reply's origin timestamp must equal the nonce or the reply is
  dropped (off-path spoof / stale reply protection).
- Receive timestamp T4 from the kernel (§8.3). T2/T3 from the packet.
  `θ = ((T2−T1) + (T3−T4)) / 2`, `δ = (T4−T1) − (T3−T2)`.
- Reply sanity: mode 4, stratum 1..15, LI ≠ 3, `δ ≥ 0` (else drop as
  "bogus"), root distance sane (`< 1 s` unless configured otherwise),
  reference time not in the future by more than 1 s.
- **Rate limiting and authentication.** Authentication is decided *before* the
  service bucket is chosen, so the bucket is keyed by the identity that was
  actually verified rather than by one a request merely claims — an optional
  key that verifies gets its own allowance instead of sharing the unsigned
  client's. The cost of verifying is metered from a **separate keyspace**, so
  invalid-authentication work and crypto-NAK emission can never spend the
  tokens a legitimate authenticated peer needs. Within that: an address the
  configuration does not expect to authenticate has its CMAC metered, so a
  public listener cannot be made to do crypto on demand; a `require_key` peer
  is always verified, because refusing to verify it while someone floods its
  address is precisely the starvation the separate keyspace exists to avoid,
  and only the *failures* spend a token. `RATE` replies to a request whose MAC
  and permitted identity were verified are themselves signed — an unsigned
  kiss is rejected by carillon's own authenticated client before it ever reads
  the kiss code, so two instances could not otherwise honour their own
  rate-control protocol.
- **Kiss-o'-Death** (stratum 0): `RATE` → double the poll interval and honour
  the packet's poll field as a new **minimum** that persists for as long as
  we are talking to that server. It bounds `adaptPoll` from below and survives
  a loss of reachability; without that, the next noisy update drops the poll
  straight back under what the server demanded, earns another kiss, and the
  client oscillates at the server's limit instead of backing off (RFC 8633
  §5.4).

  What a *remote* may demand is capped at poll **13** (8192 s), RFC 8633
  §5.4's recommended maximum, raised only if the operator's own `poll_max` is
  already larger — an operator's long poll is their decision, a server's
  demand is not. Without that cap a correctly matched but unauthenticated
  kiss could push a short configured poll to exponent 17, 131072 s, and take
  an association out of service for a day and a half.

  A demand longer than `poll_max` raises the **effective** maximum for that
  association — with one log line — rather than being silently clamped, since
  continuing to poll faster than a server asked is how a client earns a
  `DENY`. The configured `poll_max` itself never changes, and everything a
  peer demanded is discarded when the endpoint changes: a replacement server
  has no opinion yet, and inheriting the previous one's expanded maximum left
  a healthy new peer being polled once a day.

  A `RATE` accepted during an `iburst` ends the burst: the remaining
  two-second requests are exactly what the server asked us to stop sending.
  The ±5 % scheduling jitter is applied before a demanded minimum, never
  after, so a demanded interval is never undercut.
  `DENY`/`RSTR` → stop polling that server and log ERROR. Any KoD packet that carries a valid MAC is honoured;
  unauthenticated KoDs are honoured only for `RATE`.
- `iburst` sends one probe on the regular schedule while reach is zero. A
  usable reply opens three more requests spaced 2 s apart. An outstanding
  RATE minimum suppresses the burst for that endpoint.
- **Authentication:** if `key` is set, append a MAC (§8.4) to requests and
  require a valid MAC on replies — unauthenticated replies are dropped and
  counted.
- Timeout 2 s per request; a timeout is a missed reach slot.

**Clock filter** (RFC 5905 §10, kept as specified): the last 8 samples
`(θ, δ, ε, t)`; the sample with minimum δ is chosen; `jitter` = RMS of the
other samples' offsets relative to it; `ε` ages at φ = 15 ppm; a sample older
than the chosen one is never used again (the "popcorn"/staleness rule). Each
new filter output that differs from the previous one produces a
`Measurement`.

**Poll adaptation:** after each update, if `|θ| < 4·jitter` the poll exponent
increments (until `poll_max`), else it decrements by one (down to
`poll_min`). Exactly ntpd's rule, and it keeps public-pool load polite.

---

## 6. Clock discipline

### 6.1 Model

Local clock `T_loc`, true time `T_true`, offset `θ = T_true − T_loc`,
fractional frequency error `f` in ppm. The kernel exposes one frequency word
(scaled ppm; positive speeds the clock up) and one way to step. The daemon
does **all** filtering, selection, and loop control in user space and uses the
kernel only as the actuator (§16, D2). Slewing is done by temporarily offsetting
the frequency word (§6.4), so behaviour is identical on every OS.

### 6.2 Pipeline

For every `Measurement` the engine runs:

1. update the source's state (filter output, reach, dispersion aging)
2. **selection** across all reachable, non-`noselect` sources (§6.3)
3. **combine** survivors into `(θ_sys, ψ_sys, λ_sys)`
4. **loop update** (§6.4) → actions for the actuator
5. publish a new `Status` snapshot (server variables, `carillonctl` data)

Steps 2–4 are pure functions in `internal/discipline`; the engine is the only
thing that calls them and the only thing that touches the actuator.

### 6.3 Selection, clustering, combining

Implemented as in RFC 5905 §11.2, no deviations:

- **Root distance** `λ = (rootdelay + δ)/2 + rootdisp + ε + ψ`, where `ψ` is
  the source's filter jitter.
- **Intersection (Marzullo/Mills):** each candidate contributes the interval
  `[θ−λ, θ+λ]`; find the largest set of intervals with a common point,
  tolerating `f` falsetickers where `f < n/2`. Candidates outside are
  falsetickers and are logged at WARN the first time they become one.
**Observation time.** A clock filter output describes the moment its chosen
sample was taken, not the moment it is released. Between the two the loop has
already corrected part of that error, so feeding the stored offset to the loop
as present-time feedback re-integrates a correction that has already been
made. Every stored offset is therefore expressed at the selection instant
before it is compared, clustered or combined:

```
theta_now = theta_at - (phase the loop applied between `at` and now)
```

The applied phase is known exactly — the loop records the cumulative
correction at every accounting point and interpolates within one, where the
frequency word is constant — so this introduces no new estimate. The
oscillator's own drift over the interval is separate and is already carried by
the dispersion the filter ages at phi. The raw stored offset is kept for
status; only the selection algorithm sees the propagated one.

Without this, symmetric round-trip variation alone was enough to destabilise a
correctly seeded clock: in the twelve-hour simulation at poll 6 the frequency
error peaked at **358 ppm** and the final hour's RMS offset was **167 ms**,
from observations with no bias in them at all. With it, both are **3.6 ppm and
0 ms**.

**Filter ranking is by root distance.** RFC 5905 §10 and ntpd rank the eight
stages by raw `delay`, so a sample's growing dispersion never costs it its
place: one unusually fast early reply outranks every later one until the Allan
intercept demotes it, and because a loop update happens only when the filter
chooses a sample it has not reported before, the discipline loop does not run
for that whole period. Measured on `gummi` on 2026-09-05 that was **2533 s —
42 minutes — between consecutive loop updates**, longer than the Allan
intercept because the stale sample had to both age past it *and* lose on
delay. `gummi` drifted 18 ms blind in that window and 27 ms by the time it was
restarted; its two downstreams read the eventual correction as a rate change
and integrated it, reaching **-95.4 ppm** and **+46.0 ppm** against true values
of about +10 and +6. A blind spell upstream becomes a frequency error
downstream, and the chain amplifies it.

carillon therefore ranks by `delay/2 + dispersion`. A delay advantage is worth
delta/2 to the offset estimate, not delta, so a 20 ms advantage is spent once
phi*age reaches 10 ms — about 11 minutes — rather than lasting past the
34-minute Allan intercept. This is a deliberate deviation from RFC 5905 and
from ntpd, made with the simulation pass this document previously said it
wanted: in the twelve-hour reproduction it takes the maximum age of the
selected observation from 448 s to 0 s at poll 6 and from 1792 s to 0 s at
poll 8, delivers an update on essentially every poll, and leaves the symmetric
cases converging exactly as before. It is safe **only** together with the
observation-time propagation above; on its own it does not fix delayed
feedback. See `TestFilterWithholdsUpdatesWhileAnEarlyBestSampleStands` and
`TestAstra6FilterCadence` for the bound, and `deploy/ACCEPTANCE.md` for the
live trace.

**Priming uncertainty.** RFC 5905 initialises the absent stages to MAXDISP
(16 s), which makes a single-sample filter report about 7.9 s — past
`MaxDistance`, so a fresh association is inadmissible until five or six
packets have arrived. carillon cannot afford that for a host without `iburst`.
Omitting the absent stages entirely is the other extreme, and reported one
packet carrying 1 ms of dispersion as 0.5 ms — *more* certain than the single
measurement it rests on. The absent stages instead contribute a bounded
`primingDispersion` of 1 s at their rank weight, so one sample is reported with
at least 500 ms of uncertainty, decaying to 2 ms by the eighth. An unprimed
source stays admissible (lambda ~ 0.51 s on an ordinary path) so a host with
nothing else can still bootstrap from it, any primed source outranks it, and
the root dispersion this host serves during acquisition is honest.

**Metadata belongs to its observation.** Stratum, root delay, root dispersion,
reference identity, reference time, precision and leap bits are properties of
one exchange, so they are kept beside the sample in a ring the same depth as
the filter and reported with the observation whose offset is used — not taken
from whichever packet arrived last. The peer's own identity is a property of
the association and comes from the address. A change of the upstream's
*stratum* re-primes the filter: the samples already held describe a different
quality of service. Advertised root dispersion ages from the moment the
estimate was received, not from the moment the loop consumed it, so switching
to an older survivor does not advertise less uncertainty than it has.

- **Cluster:** repeatedly discard the survivor with the largest *selection
  jitter* (RMS distance to the other survivors) while it exceeds the smallest
  filter jitter among the survivors, and while more than **3** remain. Three
  is RFC 5905's `NMIN` (ntpd's `tos minclock`), a fixed floor, not a knob:
  clustering never reduces the set below it. `min_survivors` is a different
  thing — the number of survivors required before a system source is declared
  at all (default 1; set higher on a host with many upstreams, but never
  above the number of sources actually configured, or the daemon will never
  synchronize).
- **Combine:** weighted mean with weights `1/λ`; `ψ_sys` is the weighted RMS
  of survivor offsets around the mean.
- **prefer:** if a `prefer` source is among the survivors, `θ_sys` is *that
  source's* offset and the other survivors only contribute to `ψ_sys`. If it
  is a falseticker or unreachable, combining proceeds without it and the
  status shows `prefer_lost = true` (metric + ERROR log, once per transition).
  A `prefer` source that has not yet delivered its first estimate after a
  start is neither: it is still acquiring, and for `prefer_grace` seconds it
  is waited for instead of reported (§6.5, *Startup grace*).
- **PPS override:** a qualified (§5.2), locked PPS source that is also
  `prefer` is the system source outright; nothing else contributes to
  `θ_sys`. This is the ntpd "PPS peer" behaviour and is what makes the home
  host stratum 1 with a `GPS`/`PPS` refid.

The **system source** is the prefer/PPS source when there is one, and
otherwise the survivor ranked first by stratum then by `λ`. It supplies
stratum (+1), refid, root delay (+δ), root dispersion, leap bits, and
reference time for the server variables (§7.3).

Because a qualified PPS source has stratum 0 and a tiny `λ`, it sorts first
and is therefore the system source **whether or not it is marked `prefer`**;
`prefer` only additionally makes `θ_sys` its offset alone rather than the
distance-weighted mean. This matches ntpd's treatment of a refclock and is
intended: a locked, qualified, agreeing pulse is the best clock on the host.
A PPS that should be visible but never used is configured `noselect`.

### 6.4 Loop

A critically damped type-II phase-locked loop. The *structure* is ntpd's
(RFC 5905 §11.3): phase is slewed exponentially, frequency is integrated
from the offset, one time constant tied to the poll interval, a popcorn
spike gate and a clock-jitter estimate. The *gains* are not ntpd's — see D8.

- `freq` — base frequency correction (ppm), applied to the kernel
- `pending` — residual phase still to be slewed (seconds)
- `poll_sys` — one system-wide loop poll exponent, initially 6; an accepted
  update moves it at most one exponent toward the selected source's current
  poll. A source handoff therefore cannot replace the loop cadence in one jump.
- `P = 2^poll_sys` — the loop poll/averaging interval
- `τ = 4·P` — loop time constant (`TimeConstant`, default 4)
- `μ` — seconds since the previous loop update

Per update with `θ = θ_sys`:

```
if the step policy fires (§6.6) and a step is permitted: Step(θ); pending = 0; Reset() every source; return
if synced and |θ − θ_prev| > 3·ψ_clk and μ < 2P: ignore it (popcorn spike); return
poll_sys += sign(poll_source − poll_sys)            # at most one exponent
P = 2^poll_sys; τ = 4P
ψ_clk   = exp. average (weight 1/8) of |θ − θ_prev|, floored at the clock precision
          first update: |θ|/√8, not |θ| — otherwise a 100 ms initial offset is
          reported as 100 ms of clock jitter and is still 26 ms out twenty
          updates later. The update after a step is skipped: θ_prev is zero
          then and the difference describes nothing.
pending = θ                                       # replace, don't accumulate
if |θ| ≤ max_slew·τ:                              # linear region only — see anti-windup
    weight = min(μ, 2048)                         # 2048 s = Allan intercept
    if selection changed since last acceptance or P decreased: weight = min(weight, P)
    freq += θ · weight / (4τ²) · 1e6
freq    = clamp(freq, ±500)
```

Selection changes count even when the intervening source never supplies an
accepted update. A rejected or reused sample leaves the handoff pending. The
first accepted sample receives full phase weight, and the next independent
sample resumes ordinary frequency integration.

The source poll is a target, not the loop state itself. Association poll
adaptation is already one exponent at a time, but selection can move directly
between associations at very different cadences. Replacing `poll_sys` with the
new source's exponent made a poll-10 to poll-5 handoff shorten `τ` by 32 in one
sample; even with the handoff weight cap, a 2 ms observation then moved the
base frequency by about 1 ppm. Keeping one incremental system poll preserves
the intended gain across a source change.

An update issues no frequency word of its own. Writing the base alone would
remove the phase transient the previous tick applied and pause the slew until
the next one — about 6 % of the slew capacity with a PPS at poll 4 — so the
new base plus the transient for the new pending phase is issued by the tick
that follows, at most one tick away.

Every second (engine ticker). The tick **charges first, then issues**: it
debits the phase the word already in the kernel has moved since the last
accounting point, and only then computes the next word from what remains.

```
dt       = clamp(now − charge_from, [0, 2 s])     # the real elapsed time
pending -= (applied − applied_base)·1e-6 · dt     # the word that actually ran
charge_from = now
adj      = clamp(pending / τ, ±max_slew)          # max_slew = max_slew_ppm · 1e-6
total    = clamp(freq + adj·1e6, ±500)            # the kernel's own limit
applied, applied_base = total, freq
SetFrequency(total)                               # holds until the next tick
```

The transient charged is `applied − applied_base`: the word that was issued,
minus the base that was in effect *when it was issued*, which a loop update
since may have changed. Debiting the newly computed word instead — as this
used to — made even successive ordinary ticks disagree with the applied-word
integral, and an intervening update or a changed base made the discrepancy
larger.

The accounting point moves on every loop **update** as well as on every tick.
A new observation replaces the residual phase, and whatever the loop corrected
before that observation was taken is already reflected in the offset it
reports; charging that interval again would debit it twice. The first tick of
a run therefore charges nothing — no transient has run yet — and a step starts
a fresh interval and stops treating the word still in the kernel as a
transient, because there is no longer a residual for it to be charged against.

`dt` is clamped to `[0, 2 s]`. Backward time charges nothing. A longer gap is
charged at the 2 s ceiling rather than reduced to a nominal second: the word
really did stay in the kernel for the whole stall, and a daemon stalled that
long has a phase estimate the next measurement will replace outright.

**Why these gains.** With phase gain 1/τ and integral gain K, the closed
loop is `s² + s/τ + K = 0`. `K = 1/(4τ²)` puts a double pole at `−1/(2τ)`:
critically damped, no overshoot, settled in a few × 2τ — 512 s at poll 6,
128 s at poll 4. ntpd uses τ = 16·P and K = 1/(16τ²), which leaves a slow
real pole near `−1/(15τ)`: hours at poll 6, days at poll 10 (where ntpd
relies on its FLL instead). That buys noise immunity a PPS-disciplined host
does not need and a client already gets from the clock filter.

**Anti-windup.** A slew saturated at 500 ppm cannot follow the offset, and
integrating the offset meanwhile would wind the frequency straight to the
clamp. So the frequency is not integrated while `|θ|` exceeds what one τ can
slew (`max_slew·τ`, 0.128 s at poll 6); the phase runs at the limit and the
integral resumes in the linear region.

**Initial frequency:** the drift file (§10.4), else the kernel's current
frequency word if non-zero (a previous daemon left it), else unknown. When
unknown, the first `FreqMeasure` = 900 s are a direct measurement — ntpd's
FREQ state, but without withholding phase corrections: at the end,
`freq += (θ_now − θ_first + slewed)/elapsed`, where `slewed` is the phase the
ticks removed meanwhile. The PLL takes over afterwards.

**Measured in simulation** (`internal/discipline/sim_test.go`, 200 µs delay
noise, poll 6): 50 ppm error and 100 ms offset from nothing → 49.99 ppm
recovered, 27 µs RMS in hour 6, no step; with a drift file, under 1 ms in
about ten minutes; a 1 s jump after startup is slewed at exactly the 500 ppm
bound with no frequency disturbance.

**Estimator seam:** `Loop.Update/Tick` is the whole interface; a
regression-based estimator (chrony's approach) can replace it without
touching the engine.

### 6.5 States

```
  UNSYNCED ──first update──► SETTLING ──settling criterion──► SYNCED
      ▲                          │                              │
      └──── all sources lost ────┴───── (holdover timeout) ◄────┘
                                                        HOLDOVER: PPS/all sources unreachable,
                                                        freq held, root dispersion growing at φ
```

- **UNSYNCED:** server replies LI=3, stratum 16 (§7.4); kernel `STA_UNSYNC`
  set; no frequency changes have been applied yet.
- **SETTLING:** corrections are applied; the server still answers as
  unsynchronized. (The root dispersion, which includes the pending slew,
  tells clients the truth from then on; waiting for the offset to shrink
  first would keep a slowly converging client unsynced for an hour for no
  gain.) The state is left for SYNCED when all three of these hold:

  1. at least one loop update has run since the last step — a step is never
     served as synchronized;
  2. at least `settle_updates` measurements (default 1) have arrived *for the
     system source* since the last step;
  3. another step is no longer on the table: either the step budget is spent
     or the offset at the last update was under `threshold`.

  Progress is deliberately **not** counted in loop updates. A loop update
  needs a *new lowest-delay* filter sample, and on a quiet path the first
  reply is often the best the filter will see for dozens of polls: counting
  three of those kept a restarted host answering LI=3 for 15 minutes on a LAN
  and up to 51 minutes at poll 10, with every client and every downstream
  instance rejecting it while its clock was in fact fine. The evidence
  (2 and 1 above) is reset by **every** step, not only the first — otherwise a
  second step inside the startup window declares SYNCED an update early.

  A **leap transition is not a loss of synchronization.** The engine calls
  `System.Resync` rather than `InvalidateSources`: source estimates are
  dropped (their samples straddle the boundary) but the next fresh
  measurement restores SYNCED directly. A leap moves the clock by a whole
  second and changes neither the frequency nor the residual phase error, so
  there is nothing to settle, and passing through SETTLING would answer LI=3
  at exactly the moment a leap second makes a good server most valuable.
- **SYNCED:** `STA_UNSYNC` cleared, maxerror/esterror maintained; server
  serves. Clearing `STA_UNSYNC` is also what allows the kernel to write the
  clock back to the RTC periodically (Linux's 11-minute mode).
- **HOLDOVER:** the system source became unreachable. The frequency is held
  and the root dispersion reported by the server grows at φ = 15 ppm from the
  last update, which is the honest number. After `holdover_max` (default
  3600 s) without any survivor the daemon returns to UNSYNCED and sets
  `STA_UNSYNC`. If other survivors exist (e.g. NTP servers after PPS loss),
  they become the system source immediately and there is no holdover, only a
  stratum change.

**Startup grace for a `prefer` source.** A reference clock needs a full
window before it says anything — 2^poll seconds, 16 s by default — while a
pool server answers in a fraction of a second and raw NMEA once a second. A
host restarted with a clock its PPS had disciplined to a microsecond used to
spend that interval being steered by sources a thousand times worse. Measured
on a FreeBSD stratum-1 host on 2026-12-03: a pool server reading +2.9 ms
across an asymmetric path took the first update, NMEA reading +1.9 ms then
drove the loop once a second and walked the frequency 1.2 ppm off, and the
first two PPS estimates were rejected by the popcorn gate because they
differed from the last NMEA offset. The clock ended up 1 ms out, the
frequency swung 2.9 ppm past its true value on the way back, and recovery
took fourteen minutes — every restart.

So for `[discipline] prefer_grace` seconds after start (default 40: two
16-second refclock windows plus eight seconds to open and configure the
device; 0 disables), while a configured, selectable `prefer` source has
**never yet survived selection**:

- an offset from the other survivors that the loop would *slew* is held. The
  loop does not run, the sample is not consumed, the state stays where it is
  (UNSYNCED on an ordinary start, so the server answers LI=3), and
  `carillonctl tracking` reports *waiting for the preferred source*;
- an offset the **step policy** acts on is not held. A clock that is seconds
  out cannot wait, and a PPS cannot be qualified at all until its numbering
  source reads inside the 0.4 s guard band (§5.2). After such a step the
  fallback's slew corrections are held like any other;
- selection, PPS qualification and leap majority run as usual — the held
  sources still vouch for the second;
- `prefer_lost` is not reported. A source that has not arrived has not been
  lost, and this is what stops the ERROR that every healthy start used to log
  a few seconds before *preferred source is back in charge*.

The wait ends when the preferred source survives, which makes its first
estimate the loop's first update, or when the grace runs out. Then the
survivors drive exactly as before and the absent source is reported: a
miswired GPS still raises the ERROR, forty seconds after start instead of
one. The grace is for acquisition only — a preferred source that has been
usable and is then lost, even inside the window, is an ordinary loss with an
immediate fallback. The cost is the wait itself: a host restarted while its
preferred source is down stays unsynchronized for `prefer_grace` seconds
longer than it would have.

The same host restarted with the grace in place, an hour later: the loop's
first update was the PPS's own first estimate, 16 s after start, reading
−0.3 µs. The worst pulse in the three minutes that followed was 2.5 µs from
the second, against 1.1 ms in the same window after the earlier restart, and
the frequency moved less than 0.01 ppm.

PPS-specific: **locked** means the PPS window σ < `lock_jitter` and the source
is qualified; lock is lost after 8 missed pulses (reach 0) or when σ exceeds
4× `lock_jitter`.

### 6.6 Stepping policy

```toml
[step]
threshold        = 0.5    # seconds; |θ| beyond this is stepped instead of slewed ...
limit            = 3      # ... but only within the first N loop updates after start;
                          # 0 = never step, -1 = always allowed (not recommended on a server)
panic            = 1000   # seconds; refuse to correct more than this ...
panic_at_startup = false  # ... unless set, in which case it is allowed for the very first correction
                          # (set true on hosts with no RTC that start at 1970/build time;
                          #  needs limit != 0 — see below, limit = 0 still means never step)
```

**`limit` outranks `panic_at_startup`.** The two settings compose in one
direction only: `panic_at_startup` widens *which offsets* may be corrected on
the first update, and `limit` decides *whether a step may happen at all*. With
`limit = 0` the daemon never issues a step, and an offset beyond `panic` on the
first update is refused exactly as it would be with `panic_at_startup = false`
— it is not quietly turned into a slew of thousands of seconds. Configure
`panic_at_startup = true` together with a nonzero `limit` (the default 3, or
-1) for the RTC-less first boot it exists for.

**A second step needs more evidence than the first.** The first step of a run
is always permitted — it is how a host with no RTC gets its clock. A *further*
step is permitted only when the system source has delivered at least two valid
measurements since the last step, or when at least two survivors have each
delivered one (survivors have passed the intersection, so they agree). A step
that is withheld is *deferred*, not slewed: no loop state changes, no step
budget is consumed, and the decision is retaken on the next sample. This is
the second line of defence behind the generation counter (§5.1) against a
measurement computed before a step being applied after it.

Semantics match chrony's `makestep 0.5 3` plus ntpd's panic gate. A refused
panic correction is fatal: the daemon publishes the refusal first — UNSYNCED
with the `PANC` reference id, which is what an operator and every client see —
then ends the run, restores the base frequency, and exits 1 rather than
serving or slewing nonsense. The init script's restart backoff makes this
visible rather than harmful. Every step is logged at WARN with before/after times and
the source that justified it, and increments `carillon_steps_total`.

Backward steps are as allowed as forward ones under this policy (after the
startup window neither happens by default). Programs that cannot tolerate a
backward step at boot (databases) should be ordered after `carillon` has reached
SYNCED; `carillonctl waitsync [timeout]` exists for init scripts.

### 6.7 Actuator interface and per-OS implementation

```go
type Clock interface {
    Now() (unix.Timespec, error)           // CLOCK_REALTIME
    Frequency() (ppm float64, err error)   // current kernel frequency word
    SetFrequency(ppm float64) error
    Step(delta float64) error              // add delta seconds atomically where the OS can
    SetStatus(synced bool, leap Leap, maxerr, esterr float64) error
    Precision() int8                        // log2 seconds, measured once at start
}
```

- **Linux:** `unix.Adjtimex` / `unix.ClockAdjtime(CLOCK_REALTIME)` with
  `ADJ_FREQUENCY` (`freq = ppm × 65536`), `ADJ_STATUS` (clear `STA_PLL`,
  manage `STA_UNSYNC`, `STA_INS`, `STA_DEL`), `ADJ_MAXERROR`, `ADJ_ESTERROR`,
  `ADJ_NANO`; steps via `ADJ_SETOFFSET|ADJ_NANO` (atomic, no read-modify-write
  race).
- **FreeBSD:** `ntp_adjtime(2)` through `unix.Syscall(unix.SYS_NTP_ADJTIME)`
  with a hand-declared `timex` (all `long` fields are 64-bit on amd64/arm64),
  same `MOD_FREQUENCY`/`MOD_STATUS`/`MOD_MAXERROR`/`MOD_ESTERROR` semantics;
  steps via `clock_gettime` + `clock_settime` back-to-back (raw
  `SYS_CLOCK_SETTIME`; `x/sys` has no wrapper) — the read-to-write gap is a
  few hundred nanoseconds and is accepted. `adjtime(2)` is deliberately not
  used for slewing (its 5000 ppm rate is uncontrolled from our side).
- **Kernel PLL is disabled** (`STA_PLL` clear) on both, so the kernel never
  fights the daemon. `STA_PPSFREQ`/`STA_PPSTIME` are never set.
- **Precision** is measured at start as log2 of the minimum delta between
  successive `CLOCK_REALTIME` reads, clamped to `[-30, -6]`.
- **darwin / other:** every method returns `ErrUnsupportedPlatform`;
  `carillon query` and all tests still work.

### 6.8 Leap seconds

PPS supplies an edge, and
the supported NMEA RMC/ZDA sentences supply UTC date/time. Neither supplies an
advance leap warning. Listing NTP servers in a configuration does not supply
leap information during an outage. Every refclock host and every NTP-serving
host must have a valid, durably stored leap table before advertising
synchronization. A network-only client may instead use fresh survivor LI.

The table can be an operator-installed `daemon.leapfile`, an HTTPS download
from IERS or NIST, or a cache learned from an explicitly trusted Carillon
upstream. These are
acquisition methods for the same authority, with the same content, expiry and
rollback checks. A valid local copy continues to work through network loss
and restart. Autonomy ends at the table's expiry; no file predicts future IERS
decisions indefinitely. Bare PPS still needs a live or qualified holdover
source to number seconds (§6.5).

A first-install seed can use `carillon prepare-leap` while its incumbent daemon
reports kernel `TIME_OK`. Preparation commits a validated initial table under
the normal store lock. Startup still requires Carillon's own UTC evidence.

**Acquisition and redistribution.** One designated seed fetches
`leap-seconds.list` from one fixed publisher, either
[IERS](https://hpiers.obspm.fr/iers/bul/bulc/ntp/leap-seconds.list) or
[NIST](https://tf.nist.gov/leap-seconds.list), over certificate-validated
HTTPS, checks it at most daily in normal operation, and retains the original
bytes. IERS issues Bulletin C and publishes the file first; NIST republishes
it later and dates its `#$` record by the last change to the leap records
rather than the last edit of the file. The two copies are therefore not
interchangeable under the rollback rule: a deployment chooses one publisher
and stays with it, and the IANA copy is not offered as a third because it is
the IERS file. The seed is a polite client. It identifies itself with a
version and contact `User-Agent`, sends conditional requests and accepts
`304 Not Modified`, obeys `Retry-After`, retries a rejected request no more
than daily, and backs off exponentially on failure, never faster than 15
minutes even across restarts. Downstreams use an opt-in NTPv4 extension (§8.5)
to compare SHA-256, a 64-bit leap-record update date, and a 64-bit expiry
date. A changed, acceptable version is pulled in bounded chunks, validated,
persisted, and activated without restarting the clock loop. A downstream can
redistribute those unchanged bytes, so it needs no routine publisher download.
Network-only clients can also opt into caching. The protocol and
configuration are specified in [Leap-table distribution](docs/leap-distribution.md).
A publisher can advance expiry without changing the record-update date; that
is a valid renewal. Both dates participate in rollback checks, so neither a fresh
receipt time nor the old record-update date determines the table's validity.

A digest establishes content identity; it does not establish authenticity.
Only a configured leap distributor authenticated with the association's
AES-128-CMAC key can supply a table. `prefer`, stratum, an address ACL, and a
majority of public NTP sources do not grant that permission. Replay, rollback,
conflicting revisions, and compromised-distributor limits are addressed in
the distribution specification. No receiver fetches an address supplied by a
packet, and an unavailable peer does not silently enable direct HTTPS fetching.

**Authority and readiness.** Leap readiness is separate from acquiring UTC
and disciplining frequency. The effective synchronized state requires both
the normal discipline conditions and the applicable leap policy:

| Local table / role | Leap authority and behavior |
|---|---|
| Valid table covering established UTC | File is authoritative, including a known absence of an event; conflicting survivor LI is logged and reported |
| Table expires within 30 days | Remains authoritative; health degraded; refresh attempts continue |
| Missing, expired, invalid or time-unverified table; refclock or serving host | Clock acquisition continues, but kernel is unsynchronized and NTP replies LI=3 / stratum 16; health unhealthy |
| Missing or expired table; network-only client | Fresh consensus from eligible leap-capable survivors may supply LI; otherwise LI=3 reports unknown leap knowledge while discipline state, stratum and kernel synchronization continue through normal holdover |

Expired data is retained for diagnosis and rollback protection but loses its
authority immediately. It must never override a fresh upstream warning with
an apparent `LeapNone`. Expiry remains effective across a backward clock step
or restart. `LeapNone` means evidence of no pending event; unknown leap state
is represented separately. Bare PPS and the current NMEA driver have no leap
vote, so their default zero LI cannot vote down a network warning.

Cold start may use GPS calendar data or ordinary NTP acquisition to establish
plausible UTC while withholding synchronized service. This breaks the cycle
between checking table/TLS validity and initially learning the time. HTTPS
certificate checks are never disabled to bootstrap. `waitsync`, monitoring,
the kernel status and the NTP responder all use the same effective readiness.
Restoring a valid table also requires current acceptable time evidence before
synchronized service resumes.

Durable UTC checkpoints share the atomic object/rollback record. Routine
movement is saved every 15 minutes to limit flash writes; observed expiry and
execution are saved at the next worker iteration, and orderly shutdown
attempts a final save under the process shutdown deadline. An abrupt stop can
lose the last 15 minutes of routine UTC progress, but the saved object's
expiry still limits authority. A wrong future bound is never lowered
automatically; [operator recovery](docs/leap-distribution.md#operator-recovery)
documents the offline reset, its audit record, and the history it discards.

Survivor leap consensus is **published as soon as it is accepted**, not only
after the system source contributes a new filter output. Only fresh,
leap-capable survivors vote; stale measurements and leap-incapable refclocks
are not negative votes. Use each eligible source's latest accepted LI, at
most two current poll intervals old. A strict majority must agree on 0, 1 or
2; no voters or no majority means unknown. This fallback supplies the final-day
warning for a network-only client; it cannot establish durable future
coverage for a server.

Unknown survivor LI alone never sets `STA_UNSYNC` on a network-only client.
With no armed event the kernel leap flags are clear; an already armed event
remains latched until execution. Status and any wire response retain LI=3
when leap knowledge is unknown. A valid table during SETTLING may be exported,
but the published LI stays 3 until normal synchronization is reached.

Both authorities have a **boundary**, and both reset boundary-spanning
evidence exactly once when the kernel applies the leap. With a `leapfile` the
file says when the transition is. For a network-only client using survivor LI,
the boundary implied by a final-day warning is the end of the current UTC day.
An armed event is tracked independently of later table refreshes and source
loss. Crossing either boundary resets the sources under a bracketed epoch
(§5.1) and runs `Resync`, which keeps a previously synchronized host serving
when its leap authority remains valid, rather than dropping to SETTLING.

`leap_mode = "kernel"` (v1 only): on the last day of June or December with a
pending leap, set `STA_INS`/`STA_DEL` at 00:00 UTC; the kernel performs the
insertion at midnight; the flag is cleared and the PPS/NMEA filters are reset
afterwards because the PPS seconds numbering shifts by one. A late update
must never apply a past event retroactively, cancel an already armed event,
or execute it twice. A conflicting update during the armed day is rejected
for operator review; normal refreshes that leave the event unchanged proceed.

The NMEA parser cannot represent the leap second itself: `23:59:60` has no
distinct `time.Time`, so a sentence carrying it is refused rather than being
normalised into the following midnight and misdating that second's measurement.
Second 60 at any other minute is malformed. Losing one sentence per leap
second costs nothing at a 16-sample window. A `"slew"` mode (spread the second
over a window, chrony-style) is future work (§15).

The implementation also recognizes an insertion's repeated final UTC second
by comparing monotonic and wall elapsed time while the event is armed. It
resets observations at the repeat and records execution so midnight does not
reset them again. M5 closes the expired-authority defect RA6X-023. Fake-clock
simulations do not establish live receiver/kernel accuracy; that hardware
acceptance remains required.

---

## 7. NTP server

### 7.1 Listening

```toml
[serve]                                             # not [server]: that is the upstream array
listen         = ["0.0.0.0:123", "[::]:123"]
allow          = ["10.0.0.0/8", "2001:db8::/32"]   # required; empty = server disabled
deny           = []
require_key    = { "203.0.113.7/32" = 1 }          # prefix → key id: MAC mandatory from these
rate_limit_pps = 8                                  # per client address, token bucket
rate_burst     = 16
max_clients    = 65536                              # rate-limit table bound, LRU eviction
recv_buffer    = 0                                  # SO_RCVBUF bytes; 0 = kernel default
kod            = true                               # send RATE KoD when limiting
```

One goroutine per listen socket, `recvmsg` loop with a control-message buffer
for the receive timestamp and the destination address (`IP_PKTINFO` /
`IP_RECVDSTADDR`, `IPV6_RECVPKTINFO`); replies are sent from the address the
request arrived on (`IP_PKTINFO` / FreeBSD `IP_SENDSRCADDR`, `IPV6_PKTINFO`).
The server is not a client: it never sends anything except a reply to a
request it received.

`recv_buffer` sets `SO_RCVBUF` on each socket. The kernel default is a few
hundred packets of headroom (≈208 KB on Linux, ≈42 KB on FreeBSD), which a
busy public server outruns in a burst. **Linux clamps** the request to
`net.core.rmem_max` silently. **FreeBSD refuses** it: `sbreserve_locked`
returns 0 when the request exceeds `sb_max_adj` (`kern.ipc.maxsockbuf`,
default 2 MB adjusted to ≈1.86 MB) and `setsockopt` fails with `ENOBUFS`, so
the 4 MB the example configuration recommends for a public host would stop
the daemon starting. The listener therefore halves the request until the
kernel accepts it, down to a 64 KB floor, warning once with the name of the
sysctl to raise; only a refusal at the floor is fatal. Either way the size
actually granted is read back and logged. A shortfall produces a warning that
names the sysctl and reports requested and granted capacity. Linux readback
includes twice the requested capacity for kernel bookkeeping. Linux is additionally asked for `SO_RXQ_OVFL`, whose
per-datagram cumulative counter of receive-queue overflows is folded into
`kernel_drops` (§10.4) — without it a server that cannot keep up is
indistinguishable from a quiet one. FreeBSD has no per-socket equivalent;
its drops appear only in `netstat -sp udp`.

**Serving the public internet.** An operator who joins the NTP pool writes
`allow = ["0.0.0.0/0", "2000::/3"]`, which makes the ACL match every forged
and unroutable source address too. Startup and `-check` therefore say so,
naming the prefixes responsible, and repeat the warning for `rate_limit_pps`
and `recv_buffer` while they hold their LAN defaults. A prefix counts as
internet-facing when it is outside private address space *and* broader than
one site's allocation (/16 for IPv4, /32 for IPv6): a globally routable /64
is a delegation whose occupants the operator knows, while `2000::/3` is the
entire global unicast range. The defaults themselves are unchanged: 8 pps per client is right
for a two-host topology and roughly 64× more permissive than chrony's
`ratelimit interval 3 burst 8` for a public one.

### 7.2 Request handling

For each datagram, in this order. **Every drop increments exactly one
counter**, so the outcome counters partition received traffic and a chart of
good against bad traffic adds up (§10.4):

1. Size. Truncated (`MSG_TRUNC`) or larger than 1500 bytes → drop, count
   `oversize`.
2. Destination. A request addressed to a broadcast or multicast group would
   need an illegal source address on the reply, and one datagram sent to a
   directed broadcast would ask every host on the subnet to answer at once →
   drop, count `martian`. The unspecified address, the limited broadcast
   address `255.255.255.255` and any multicast group are rejected by address.
   A **directed** broadcast (`192.168.1.255`) cannot be recognised from the
   address alone without knowing the subnet, so on Linux it is caught by
   comparing the two halves of `IP_PKTINFO`: `ipi_addr` is the header
   destination, `ipi_spec_dst` the local address, and they are equal only for
   a unicast request. The reply's source is always built from `ipi_spec_dst`,
   never `ipi_addr`. (A host with asymmetric routing, where the reply would
   leave by a different interface than the request arrived on, is refused
   too; that is the same conservative trade ntpd makes.) **FreeBSD reports
   only the header destination** (`IP_RECVDSTADDR`) with no local-address
   companion, and has no `MSG_BCAST`/`MSG_MCAST` receive flags — those are
   NetBSD/OpenBSD constants that appear in no FreeBSD header. It matters more
   there than on Linux, because `in_pcbbind_setup` accepts a broadcast address
   as local, so the reply actually leaves the host with a broadcast source.

   The mechanism that works on both is to compare the reported destination
   against **this host's own interface broadcast addresses**, read from the
   interface list and cached for a minute: `192.0.2.255` is the broadcast of a
   /24 and an ordinary host address on a /23, so nothing but the interface
   configuration can tell them apart, and no address-suffix heuristic is used.
   A /31 or /32 has no broadcast address (RFC 3021) and contributes none. If
   the interface list cannot be read at all, the destination is treated as
   *not* a broadcast and the failure is logged once: failing closed would stop
   the server answering anything, which is worse than the narrow case this
   guards. A later failed refresh keeps the last known configuration rather
   than losing the check.
3. Decode. Shorter than 48 bytes, or a malformed extension field or MAC
   trailer → drop, count `malformed`. Version 0 or above 4 → drop, count
   `bad_version`; versions 1–4 are accepted and the reply carries the
   request's version.
4. Mode. Only mode 3 (client) is answered, plus mode 0 from a version 1
   client — NTPv1 predates a meaningful mode field and ntpd answers those
   too. Everything else → drop, count `non_client`, and separately by mode,
   so the modes 6 and 7 that carry every NTP amplification attack are visible
   as a scan rather than as silence.
5. Source address. Unspecified, `0.0.0.0/8`, multicast, the limited
   broadcast address, or a source port of zero → drop, count `martian`. This
   check is independent of the ACL and cannot be configured away, because on
   a public server the ACL matches these too. Loopback sources are served: a
   host queries its own server over `127.0.0.1`, and the kernel already drops
   loopback-sourced packets arriving on a real interface.
6. ACL: `deny` first, then `allow`; no match → drop, count `denied`.
7. **Authentication first, for `require_key` sources only.** If the source
   matches a `require_key` prefix, its MAC is verified *before* the limiter
   is consulted. The bucket is keyed by source address, so anyone able to
   forge the peer's address could otherwise drain its tokens with
   `rate_limit_pps` packets a second from anywhere on the path, push its poll
   to `poll_max`, and take the trusted upstream out of exactly the
   association the shared key exists to protect. The extra CMAC is bounded to
   the handful of addresses `require_key` names, so it is not a way to make a
   public listener do crypto on demand — and a hostile sender can already
   force one by sending a known key id with a bad MAC. No valid MAC with
   *that* key → drop, count `bad_auth`.
8. Rate limit (token bucket, `rate_limit_pps`/`rate_burst`, entries expire
   after 60 s idle, table bounded by `max_clients` with LRU eviction). The
   bucket is keyed by **(prefix, key id)**: the whole address for IPv4, the
   `rate_limit_v6_prefix` (default /64) for IPv6, and a separate keyspace per
   authenticated key id. A /128 key would give every residential IPv6
   customer — who controls at least a /64 — an unlimited supply of fresh
   buckets and fresh table slots to evict real clients with; a shared
   address-only key would let a spoofed flood starve the authenticated peer.
   Over limit → count `rate_limited`, and if `kod`, reply with stratum 0,
   refid `RATE`, poll = our suggested minimum, LI=3, at most once per 4 s per
   client, counted as `kod`; else drop. Under a flood of forged source
   addresses LRU eviction keeps the heavy hitters tracked and discards the
   one-shot tail, which is the right way round.
9. Authentication for everyone else: if the request carries a MAC, the key id
   must be known and the digest must verify. Otherwise → **crypto-NAK**: the
   48-byte header plus a 4-byte zero key id, counted `bad_auth`. ntpd and
   chrony do the same, and it tells the client (and `ntpq -p`) that the *key*
   is the problem rather than leaving it to drop an unexplained
   unauthenticated reply. The NAK is 52 bytes and is only ever sent for a
   request that carried a MAC trailer of its own, so the length invariant
   holds — asserted in the amplification fuzz. A valid MAC on the request
   produces a MAC on the reply with the same key.
10. Accounting. The version histogram and `last_request` are recorded here,
   after the ACL, the limiter and authentication, so that a spoofed flood
   does not appear as accepted traffic or advance `last_request` while
   nothing is being served.
11. Build the reply (§7.3), count `served`. Ordinary replies are 48 bytes,
   or 48 + 20 when the request carried a MAC that verified. Unknown extension
   fields are not echoed. The planned authenticated leap exchange (§8.5)
   answers only an authorized explicit request within its supplied space.
   Every reply remains no longer than the request — a property fuzzed over
   arbitrary request bytes and arbitrary source addresses.
12. Transmit timestamp is read immediately before `sendmsg`.

The current implementation ignores all request extension fields (skipping
them to find a trailing MAC per RFC 7822 framing). M5 adds the explicitly
requested leap extension; unsupported fields remain ignored and never echoed.

Counters are kept per address family. The NTP pool scores IPv4 and IPv6 as
two independent monitors, and a v6-only outage does not move a combined
total.

### 7.3 Server variables

Maintained in the `Status` snapshot by the engine after every loop update:

| Field | Value |
|---|---|
| LI | 0 normal with known leap state; 1/2 pending leap; 3 when effective synchronization is unavailable (§6.8) |
| Stratum | 1 with a refclock system source; upstream stratum + 1 otherwise; 16 when effective synchronization is unavailable (§7.4) |
| Precision | measured (§6.7) |
| Root delay | system source's root delay + its δ (0 for refclocks) |
| Root dispersion | source root dispersion + source ε + ψ_sys + φ·(now − last update) + |pending| |
| Reference ID | `GPS `/`PPS ` at stratum 1; IPv4 address of the system source; first 4 bytes of MD5(IPv6 address) per RFC 5905 |
| Reference timestamp | time of the last loop update |
| Poll | copied from the request |

### 7.4 Unsynchronised behaviour

When not SYNCED the server still answers (clients then see a rejected source
rather than a timeout, which is easier to diagnose): LI=3, packet stratum
**16** (not 0 — stratum 0 means Kiss-o'-Death), refid `INIT` before the first
update, `STEP` just after a step, `HOLD` after holdover expiry, and `PANC`
after a refused panic correction, following ntpd's conventions so
chrony/ntpd users recognise them. `HOLD` is reserved for holdover expiry
because that is how ntpd and chrony users read it — "was synchronized, lost
its sources" — and sends the operator to look at reachability; a clock so far
out that the panic gate refused it is a different problem and says so with
its own code. Root dispersion is reported as 16 s.

M5 also withholds synchronized replies when the required leap table is
missing, expired or not yet validated against established UTC (§6.8), even
while the clock loop acquires time. Use LI=3, stratum 16 and experimental
refid `XLEP`; the same readiness gate applies to kernel status and `waitsync`.
An authorized leap-data request can still be answered from a valid cached
table while the distributor's clock is unsynchronized; its NTP header remains
unsynchronized and the response contributes no time sample.

---

## 8. Wire format and timestamps

### 8.1 Packet

RFC 5905 §7.3, 48-byte header, big-endian. `internal/ntp` provides
`Decode([]byte) (Packet, MAC, error)` and `(Packet) Encode(buf []byte) []byte`,
with all 64-bit timestamps as `ntp.Time` (uint64) and helpers to and from
`time.Time` / `unix.Timespec`.

### 8.2 Eras

NTP timestamps are seconds since 1900-01-01 modulo 2^32; era 0 ends
2036-02-07T06:28:16Z. Conversion to absolute time picks the era that places
the value closest to the local clock (RFC 5905 §6, and the fact that any
source more than 68 years off is discarded anyway). Unix ↔ NTP seconds offset
is 2 208 988 800. Round-trip tests cover 2036 and 2038 boundaries.

Short-format 32-bit fields (root delay/dispersion): 16.16 fixed point,
saturating on encode.

The M5 leap extension's metadata dates (§8.5) are full 64-bit integer seconds
since the same epoch, with no fractional field or era inference. Ordinary NTP
header timestamps remain 32.32.

### 8.3 Receive timestamps

| OS | Socket option | Control message |
|---|---|---|
| Linux | `SO_TIMESTAMPNS` (`SO_TIMESTAMPING` with `SOF_TIMESTAMPING_RX_SOFTWARE\|SOFTWARE` later, for TX) | `SCM_TIMESTAMPNS` → `timespec` |
| FreeBSD | `SO_TIMESTAMP` + `SO_TS_CLOCK = SO_TS_REALTIME` | `SCM_REALTIME` → `timespec` |

If the control message is missing on a packet (should not happen) the
user-space read time is used and a counter is incremented. Transmit
timestamps are user space in v1 on both client and server.

### 8.4 Authentication (MAC)

RFC 5905 §7.3 MAC trailer with **AES-128-CMAC** (RFC 8573): 4-byte key id +
16-byte tag over the 48-byte header (plus any extension fields). Keys are
16 bytes. The MD5 MAC of RFC 5905 is **not** implemented — ntpd ≥ 4.2.8p11 and
chrony ≥ 4.0 both support `AES128CMAC`, and this daemon's only authenticated
peer is another instance of itself.

Keys file (`/usr/local/etc/carillon/keys`, mode `0600`, ntpd `ntp.keys` syntax so
one file can be shared with chrony/ntpd hosts):

```
# id  type        key (hex, 32 hex digits)
1     AES128CMAC  <generate with: openssl rand -hex 16>
```

`carillon -check` refuses a keys file that is group/world readable.

### 8.5 Leap-table extension (M5)

An opt-in NTPv4 mode 3/4 extension advertises the SHA-256, 64-bit record-update
and expiry dates, and size of a validated leap table. Authorized downstreams
request bounded chunks only when they need a different acceptable object,
then persist and activate it locally. Every exchange requires AES-128-CMAC
and explicit leap-distributor trust, independently of time-source preference.
Unsolicited data and unauthenticated advertisements cannot install a table.

The [wire and lifecycle specification](docs/leap-distribution.md) defines the
experimental type, framing, request correlation, replay/rollback protection,
resource bounds, atomic persistence, bootstrap and compatibility behavior.
Ordinary NTP clients keep receiving ordinary leap bits; no other NTP modes or
network listeners are added. A padded request bounds each chunk reply, so
the server's no-amplification invariant is preserved.

---

## 9. Configuration

TOML, strict (unknown keys are errors), loaded once at start; `SIGHUP` is not a
reload (restart is cheap and the drift file preserves the frequency). Defaults
are per OS. Naming: `[[server]]` entries are upstreams *we poll*; the listener
*we serve from* is `[serve]` (TOML cannot have both a table and an array of
tables called `server`). The keys file path is `[daemon] keys` because both
the client and the server side use it.

M5 treats validated leap-table updates as runtime data, separate from this
configuration policy. Trust settings and keys still require a restart. The
examples here use manual `daemon.leapfile`; automatic seed/learner settings
are described in [Leap-table distribution](docs/leap-distribution.md#configuration).

Full example, **home** (stratum 1):

```toml
# /usr/local/etc/carillon/carillon.toml
[daemon]
drift_file = "/var/db/carillon/drift"
control    = "/var/run/carillon/carillon.sock"
leapfile   = "/var/db/carillon/leap-seconds.list"
keys       = "/usr/local/etc/carillon/keys"
log_level  = "info"

[[refclock]]
name        = "gps"
type        = "gps"
device      = "/dev/cuau0"
baud        = 9600
pps         = "dcd"
pps_edge    = "assert"
nmea_offset = 0.150
prefer      = true
lock_jitter = 0.00002

[[server]]                     # sanity only; never selected
name     = "pool-a"
address  = "0.freebsd.pool.ntp.org"
noselect = true

[serve]
listen      = ["0.0.0.0:123", "[::]:123"]
allow       = ["192.168.1.0/24", "203.0.113.7/32"]   # LAN + colo
require_key = { "203.0.113.7/32" = 1 }

[step]
threshold = 0.5
limit     = 3

[monitor]
listen = "127.0.0.1:9124"
id     = "home"
name   = "Home GPS"
roles  = ["reference", "internal-server"]
```

**Colo** (stratum 2):

```toml
[daemon]
drift_file = "/var/db/carillon/drift"
control    = "/var/run/carillon/carillon.sock"
leapfile   = "/var/db/carillon/leap-seconds.list"
keys       = "/usr/local/etc/carillon/keys"

[[server]]
name     = "home"
address  = "10.9.0.1:123"        # WireGuard address of home
key      = 1
prefer   = true
iburst   = true
poll_min = 4
poll_max = 6

[[server]]
name    = "pool-a"
address = "0.pool.ntp.org"
[[server]]
name    = "pool-b"
address = "1.pool.ntp.org"
[[server]]
name    = "pool-c"
address = "2.pool.ntp.org"

[serve]                                             # public: see §7.1
listen         = ["0.0.0.0:123", "[::]:123"]
allow          = ["0.0.0.0/0", "2000::/3", "127.0.0.0/8", "::1/128"]
rate_limit_pps = 0.25
rate_burst     = 8
max_clients    = 262144
recv_buffer    = 4194304

[discipline]
min_survivors = 1
holdover_max  = 3600
max_slew_ppm  = 500
prefer_grace  = 40                                  # §6.5, Startup grace

[step]
threshold = 0.5
limit     = 3
```

Bare-PPS client (`pps` refclock numbered by the colo/home NTP server) is the
first config above with the `gps` block replaced by a `pps` block and a
`[[server]]` without `noselect`.

`carillon -check` validates the file, resolves nothing over the network, checks
device existence and permissions, keys-file mode, `pps_mode` on FreeBSD, and
warns about missing cached leap data and about an ACL that reaches
past private address space while `rate_limit_pps` and `recv_buffer` still hold
their LAN defaults.

M5 additionally checks acquisition policy, trusted keys and local cache state.
An empty automatic cache is allowed to acquire data at startup while
synchronized service is withheld; manual acquisition requires a valid file.
Configured network servers never waive the refclock/server leap requirement.

---

## 10. Observability and control

### 10.1 Logging

`log/slog`, text handler to stderr (rc.d's `daemon(8)`, systemd, and procd
all capture it); `log_level` in config. Events at WARN or above are the ones
an operator needs: steps, falsetickers, prefer lost/regained, PPS lock
lost/regained, KoD received, keys-file problems, leap flag set. Nothing per
packet above DEBUG.

### 10.2 Control socket and `carillonctl`

Unix socket, newline-delimited JSON request/response, `0660`. Commands:

- `tracking` — state, system source, θ, freq, ψ, root delay/dispersion,
  stratum, refid, leap, last update, pending slew, steps. `system_source` names
  the selection winner. `update_source` and `update_age_seconds` identify the
  last accepted discipline update and its monotonic age. Both fields are absent
  until the first update. `update_reason` records the decision for the selected
  source and retains a spike rejection across background ticks.
- `sources` — per source: reach (octal), poll, θ, δ, ψ, λ, selection status
  (`falseticker`/`survivor`/`system`/`noselect`/`unreachable`), prefer.
- `refclock` — PPS window σ, locked, qualified, sequence gaps, pulse
  interval σ, measured NMEA lag, fix status, satellites.
- `serverstats` — the §7.2 outcome counters with their totals and an `ipv4`
  and `ipv6` object beside them, the mode and version histograms, the
  distinct-client gauge, and kernel receive drops. The histograms are objects
  carrying only their non-zero buckets (`"modes": {"control": 6}`), and
  `last_request`/`last_served` are absent rather than zero when nothing has
  happened yet. `carillonctl` prints one total/ipv4/ipv6 column set with each
  refusal reason indented under the total it contributes to.
- `waitsync [seconds]` — block until SYNCED or timeout; exit status for init.

`carillonctl` prints these as aligned tables; `-json` passes the raw reply through.

M5 extends tracking with leap readiness, required-table policy, content hash,
record-update/expiry dates, immediate provider and last refresh/rejection result.
`LeapNone` and unknown leap knowledge are distinct. These additions and their
bounded metrics are specified in
[Leap-table distribution](docs/leap-distribution.md#observability-and-acceptance).

**Ownership of the socket path.** The daemon takes an exclusive advisory lock
(`flock(2)`) on a sibling lock file, `<control>.lock`, and holds it for its
whole run. That lock, not the presence of the socket inode, is what makes the
daemon single-instance on the control path; a second start reports the path as
in use and exits. Only while holding the lock does the daemon consider
removing the socket, and only when the path *is* a socket (`lstat(2)`, so a
symlink is never followed) and connecting to it is refused — which is the one
outcome that proves nothing is listening. A regular file, a directory, a
symlink, a fifo, a permission error or a connect timeout all fail startup with
the path untouched: the earlier "remove anything that does not answer"
behaviour could delete an operator's file after a mistyped path, or unlink a
live daemon's socket after a slow probe and let a second listener bind the
same name. The lock file is left in place between runs; deleting it would
reopen the race it closes.

### 10.3 HTTP monitoring

The optional `[monitor]` listener is a read-only network observability surface.
It never changes daemon state and is not a remote form of the control socket.
It is disabled when `listen` is empty. Its request ACL defaults to loopback,
even when an operator explicitly binds a non-loopback address:

```toml
[monitor]
listen = "127.0.0.1:9124"
allow  = ["127.0.0.0/8", "::1/128"]
id     = "twocom"
name   = "Twocom"
roles  = ["colo", "ntp-pool"]
```

`listen` is one numeric TCP address and non-zero port. On Fedora or RHEL, a
confined scraper needs the port labelled before it can reach this endpoint:
SELinux decides TCP connections per port type, and `zabbix_agent_t` may reach
`http_port_t` unconditionally but an unlabelled port only under the
`nis_enabled` boolean, which is off by default. Port 9123 is not merely
unlabelled — it is `jboss_management_port_t`, on no allow list at all. So
`semanage port -a -t http_port_t -p tcp 9124`, which grants exactly the one
connection wanted rather than enabling `nis_enabled` and opening every
unreserved port to that domain. Without it `connect()` returns `EACCES`, the
denial is `dontaudit`'d so `audit.log` stays empty, and curl renders it as
"Could not connect to server" — indistinguishable from `ECONNREFUSED`, while
the same command from a login shell succeeds because a shell is not in the
agent's domain. `allow` is checked
against the immediate TCP peer only; forwarded-address headers are ignored.
For a LAN-direct iPhone client, bind a private address and explicitly allow
the LAN prefix. An Internet-facing host keeps the default loopback listener
and has Apache proxy only the desired path over authenticated HTTPS.

Endpoints, all GET/HEAD only:

- `/api/v1/status` — one versioned JSON snapshot containing instance metadata,
  health, tracking, sources, refclocks and NTP listener statistics. It returns
  HTTP 200 whenever the snapshot can be encoded, including when carillon is
  unsynchronised, so a client can display the cause.
- `/healthz` — a small JSON probe. Healthy and degraded are both HTTP 200;
  only unhealthy is HTTP 503. A degraded instance is still serving time worth
  using, so failing its probe would withdraw a working server from a load
  balancer or page for a condition needing no immediate action. `synced` is
  healthy; `holdover` or loss of the preferred source is degraded; other
  discipline states are unhealthy. A snapshot more than five seconds old is
  unhealthy. The body always carries `status` and `reasons`, so a client that
  wants to alert on degraded reads them rather than the status code.
- `/metrics` — Prometheus exposition of the same snapshot and counters.

The JSON schema identifier is `carillon.status.v1`. `snapshot_at` is the time
at which the engine published the immutable snapshot; `served_at` is when the
HTTP response was built. Existing control-protocol field names are retained
inside `tracking`, `sources`, `refclocks` and `server`, and durations in those
objects are seconds unless a field name says otherwise. Additive fields are
permitted within v1; incompatible changes require `/api/v2` and a new schema
identifier. Responses use `Cache-Control: no-store` and standard defensive
content headers.

Instance `id`, display `name`, and `roles` are opaque operator metadata for
grouping hosts in clients. They do not affect selection, serving, or daemon
health policy. Role-specific expectations — for example, that a GPS reference
is stratum 1 and PPS-locked, or that a pool host recently served a request —
belong in the monitoring client.

The status and health endpoint proving reachable does not prove that UDP/123
is externally reachable. A client that needs that assertion must make an NTP
query from the observation point as a separate check.

### 10.4 Metrics

The `/metrics` endpoint exports:
`carillon_state`, `carillon_offset_seconds`, `carillon_frequency_ppm`,
`carillon_jitter_seconds`, `carillon_root_dispersion_seconds`, `carillon_stratum`,
`carillon_steps_total`, `carillon_source_offset_seconds{source}`,
`carillon_source_delay_seconds{source}`, `carillon_source_jitter_seconds{source}`,
`carillon_source_root_distance_seconds{source}`, `carillon_source_reach{source}`,
`carillon_source_selected{source}`, `carillon_source_last_update{source}`,
`carillon_update_age_seconds`, `carillon_source_events_total{source,result}`,
`carillon_pps_samples_total{source,result=ok|timeout|spike|gap|glitch}`,
`carillon_pps_jitter_seconds{source}`, `carillon_pps_locked{source}`,
`carillon_server_enabled`, `carillon_source_receive_timestamp_seconds{source}`,
`carillon_source_kernel_timestamp_missing_total{source}`, `carillon_leap_pending`,
`carillon_leapfile_expiry_timestamp_seconds`, `carillon_leapfile_valid`,
`carillon_gps_fix_valid{source}`, `carillon_gps_satellites{source}`,
`carillon_gps_nmea_lag_seconds{source}`, and `carillon_build_info{version}`.
Labels come only from configured source names
or fixed finite enums; operator roles are deliberately not metric labels.

Server traffic is exported per address family, `family="ipv4"|"ipv6"`:

| Metric | Meaning |
|---|---|
| `carillon_server_requests_total{family,result}` | every datagram read, partitioned by outcome: `served`, `denied`, `martian`, `rate_limited`, `bad_auth`, `bad_version`, `non_client`, `malformed`, `oversize` |
| `carillon_server_unsynced_replies_total{family}` | subset of `result="served"`: answered with LI=3 |
| `carillon_server_kod_replies_total{family}` | subset of `result="rate_limited"`: RATE kisses sent |
| `carillon_server_refused_mode_total{family,mode}` | refusals broken out by NTP mode; `mode="control"` and `mode="private"` are amplification probes |
| `carillon_server_client_version_total{family,version}` | requests by client protocol version, counted after the ACL, the rate limiter and authentication — what was actually answered |
| `carillon_server_clients{family}` | rate-limit buckets in use as of the last request served: one per IPv4 address, one per `rate_limit_v6_prefix` (default /64) for IPv6, and a separate one per authenticated key id. Entries expire after a minute, so this reads as "clients in the last minute" on a busy server and goes stale on an idle one — the table is owned by the listener goroutine and is only walked when a request arrives |
| `carillon_server_kernel_drops_total{family}` | receive-queue overflows (Linux `SO_RXQ_OVFL`; always 0 on FreeBSD) |
| `carillon_server_kernel_timestamp_missing_total{family}` | requests received without a kernel timestamp |
| `carillon_server_last_request_timestamp_seconds{family}` | last valid client request |
| `carillon_server_last_served_timestamp_seconds{family}` | last reply sent |

The `result` label is a partition, so summing over it gives total received
traffic with nothing double counted. The two subset counters are deliberately
separate metrics rather than extra `result` values, which would break that
sum. `sum by (result) (rate(carillon_server_requests_total[5m]))` is the
good-against-bad traffic chart.

### 10.5 Files

- **Leap table (M5):** exact imported/downloaded bytes and acceptance metadata,
  including digest, record-update date, expiry and rollback state, committed
  together in the state directory. The updater uses fsync, atomic replacement and
  directory fsync off the engine goroutine. A crash leaves a complete
  generation; restart validates it before use. An operator-owned manual file
  is never overwritten by a peer. Expired data is retained for diagnosis but
  loses authority. See the distribution specification for activation ordering.
- **Drift file:** one line, frequency in ppm, written atomically (temp +
  fsync + rename + **directory fsync**) every hour and at shutdown, read at
  start. Same format as chrony's. The directory sync is what makes the
  guarantee carillon states true — *a successful write is durable* — rather
  than merely atomic to a concurrent reader: `rename(2)` is atomic at any
  instant, but on the supported filesystems that says nothing about which
  entry survives power loss. A directory that cannot be opened or synced is
  reported as an error, because returning success there would be exactly the
  false promise the guarantee is about.
  The write is **gated on the estimate having stopped moving *while it was
  being measured***: the engine keeps an evidence window whose minimum is
  `drift_stable_seconds` (default 900). When two current system-poll intervals
  are longer, that cadence-derived span is used instead. The newest sample at
  or before the boundary is retained, so scheduling jitter does not discard
  the evidence needed to span the nominal window. The engine writes only
  while that history spans the effective window, its spread is within
  `drift_stable_spread_ppm` (default 1), **and at least two accepted loop
  updates fall inside it**. Thus a steady poll-10 association can qualify in
  2048 s and still receive the promised hourly rewrites; a fixed 900 s window
  could contain at most one such update and never qualify.
  Readings are taken only in SYNCED, and the history is discarded when the
  system source changes or the clock is stepped, because neither is the same
  measurement chain. Without the update requirement the gate measured only
  whether the *readings* were flat — which they are by construction when
  nothing is being measured, so a bad transient left standing during filter
  starvation or source silence looked perfectly stable after 900 s and
  overwrote a known-good drift file. A daemon locked to an
  upstream that is itself slewing follows that upstream's rate — correctly,
  that is what a PLL does — so its frequency word can sit tens of ppm from
  this host's own crystal error until the upstream settles. Persisting that
  would start the next run from a frequency nothing here needs and provoke
  the same excursion again. When the gate blocks, the file keeps what it has,
  which by construction is the last estimate that did hold still; a stale
  drift file costs one convergence the loop performs anyway. Observed on
  2026-09-05: a host went 6.13 → 32.28 ppm in four minutes after a restart of
  its upstream (`deploy/ACCEPTANCE.md`).
  **Persistence is off the engine goroutine.** The drift file is written by a
  single-owner worker with a one-slot candidate channel: the engine validates
  a frequency and hands it over without blocking, and a newer candidate
  replaces a pending one rather than queueing behind it, so a delayed write
  can never overwrite a newer accepted value. Create, write, fsync and rename
  used to run inline, where a slow filesystem stopped ticks, measurement
  handling and status publication — while the UDP listener kept answering
  from the frozen snapshot with `Synced = true` and an unchanging root
  dispersion. That last hazard is now bounded independently: the listener
  checks the snapshot's **monotonic publication age** and, past 30 s, serves
  unsynchronized rather than vouching for a clock nobody is watching. An
  `Observe` hook runs on the engine goroutine and must not block for the same
  reason; the statistics recorder's bounded non-blocking queue is the model.

- **Statistics** (optional, `[stats] dir`): `loop.tsv` (per update: time, θ,
  freq, ψ, poll, state), `pps.tsv` (per accepted pulse: time, θ),
  `events.tsv`, `sources.tsv`, and `server.tsv` (one row per address family per minute
  while the listener is enabled, carrying every counter of §10.4 plus the
  mode 6 and 7 probe counts and the version histogram; values are cumulative
  since startup, so a reader takes differences and treats a drop as a
  restart).
  A new file per UTC day, under a dated hierarchy:
  `<dir>/YYYY/MM/DD/loop.tsv`, three zero-padded segments so the paths sort
  lexically. A flat directory would collect four files a day — about 1,500 a
  year, `pps.tsv` alone carrying 86,400 rows a day — with no cheap way to age
  any of it out; a dated tree keeps each directory small and makes retention
  a per-day `rm -rf`. `[stats] keep_days` (default 0 = keep everything)
  removes day directories older than that at rotation, and prunes the month
  and year directories it empties. Retention runs from a *trusted horizon* —
  the latest wall time seen while the discipline reported SYNCED, which never
  moves backwards — and not from the date of the row being written. Rows are
  still labelled with their own observation time, and unsynchronized
  observations are still recorded; but a host whose RTC reads 2099 at boot,
  or a misdated PPS row, must not be able to delete the archive, and nothing
  is removed until the clock has been synchronized at least once. The horizon
  can lag the current day, so retention sometimes keeps a little more than
  `keep_days`; that is the safe direction.
  `pps.tsv` carries one row per **accepted pulse**, delivered by the refclock
  itself over a bounded non-blocking queue. Deriving it from each source's
  latest `Info` at snapshot time silently coalesced every pulse that arrived
  between two publications, with no drop counted; a pulse that cannot be
  queued is now counted and logged separately from snapshot drops, so a gap is
  always accounted for.

  `events.tsv` (`time, kind, subject, from, to`) records **transitions**:
  synchronization state, system source, PPS qualification, prefer loss, and
  each source's selection status and reachability. `loop.tsv` and
  `sources.tsv` are sampled per *loop update*, which is their contract and is
  unchanged — but it means the most useful health changes, during filter
  starvation, holdover entry and expiry, repeated failures or a source
  shutdown, may never appear in them at all. An explicitly separate stream
  gives an operator the outage without redefining what `Updates` means for
  anyone reading the existing files. Volume is bounded twice: only transitions
  are written, and one subject is recorded at most once a second.

  Buffered, flushed each minute and on exit. Snapshot delivery to the writer is bounded and
  non-blocking: a stalled disk drops and counts statistics snapshots rather
  than delaying the engine. Output errors are rate-limited WARNs and retried;
  they never stop clock discipline. This is what gets plotted when tuning.

---

## 11. Privileges, sandboxing, and init integration

The binary does no privilege dropping; the platform's mechanism grants only
what is needed.

**FreeBSD** (`deploy/freebsd/carillon` rc.d script, `/usr/sbin/daemon -f -p
/var/run/carillon.pid -u carillon`):

```
# /boot/loader.conf
mac_ntpd_load="YES"
security.mac.ntpd.uid=<uid of carillon>     # grants PRIV_ADJTIME, PRIV_CLOCK_SETTIME,
                                         # PRIV_NTP_ADJTIME, PRIV_NETINET_RESERVEDPORT,
                                         # PRIV_NETINET_REUSEPORT to that uid
hw.uart.pps_mode=2                       # DCD capture on all units; per unit at runtime:
                                         # sysctl dev.uart.0.pps_mode=2 (in /etc/sysctl.conf)
# user
pw groupadd carillon; pw useradd carillon -g carillon -G dialer -d /nonexistent -s /usr/sbin/nologin
```

`mac_ntpd` requires `options MAC` (present in GENERIC). Capsicum is a later
hardening item; per-request client sockets (§5.4) would need a pre-opened
socket pool first.

**Linux** (`deploy/systemd/carillon.service`):

```
[Service]
User=carillon
SupplementaryGroups=dialout
AmbientCapabilities=CAP_SYS_TIME CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_SYS_TIME CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ReadWritePaths=/var/lib/carillon /run
DeviceAllow=/dev/ttyS0 rw
DeviceAllow=char-pps rw
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
```

plus `pps_ldisc` in `/etc/modules-load.d/carillon.conf`. `TIOCSETD` needs write
access to the tty, nothing more, once the module is loaded.

**All:** `carillon` refuses to start if UDP 123 cannot be bound and says which
daemon is probably holding it. Two disciplining daemons on one host is the
classic "why does my clock wobble" and it must fail loudly, not coexist.

---

## 12. Process model and concurrency

- `main` parses flags, loads config (`-check` exits here), opens the control
  socket, constructs the clock backend (fails fast on privilege errors),
  reads the drift file, then starts the engine.
- **Engine goroutine:** `select` over the measurement channel, a 1 s ticker
  (slew step, holdover accounting, drift-file writes), source-exit
  notifications, and `ctx.Done()`. It is the only caller of the clock actuator and
  the only writer of discipline state. It publishes `Status` by storing a new
  immutable struct into an `atomic.Pointer`.
- **Source goroutines:** one per configured server and per refclock. PPS uses
  a bounded 1.5 s `PPS_FETCH`, which shifts reach on a missing pulse and also
  bounds shutdown latency; a vanished device is reopened with backoff. NMEA
  reads use `poll(2)` with a 500 ms bound; a `gps` refclock uses one source
  goroutine for NMEA and, when enabled, one for PPS.

  A **hard device error is reported before the reconnect loop is entered**,
  not after it succeeds: the refclock emits reach 0 with the estimate
  explicitly invalidated, and clears its window, sequence and framing state so
  the replacement device has to prime and qualify from scratch. Otherwise the
  engine hears nothing at all while the opener keeps failing, and a
  disconnected PPS stays system source — or a pre-outage NMEA estimate keeps
  numbering a live pulse — indefinitely. `LastError` keeps explaining the
  outage throughout. Every *local* reset that revokes an estimate carries that
  invalidation, including a run of rejected pulses and a PPS sequence restart:
  an ordinary invalid measurement deliberately *retains* the previous
  estimate, so an unlocked refclock with nonzero reach would otherwise stay
  selected on a window it no longer has.

  Should a source's `Run` return anyway, the engine keeps it registered,
  reports it with reach 0 and the returned error as its `LastError`, and
  restarts it after a backoff of one second doubling to one minute (§14). The
  measurements that source had already queued are dropped at that point —
  lifecycle events and measurements travel on different channels, so a stop
  can otherwise be overtaken by an older valid sample that revives a dead
  source — its estimate is revoked, and the recorded failure survives until
  the restarted run actually delivers something. Forgetting the source instead
  would make it disappear from `carillonctl sources`, `/api/v1/status` and
  every per-source metric series, where Prometheus sees the series vanish
  rather than reach drop to zero.
- **Server goroutines:** one per listen socket; read `Status` via the atomic
  pointer; never touch engine state. Rate limiter is per socket goroutine
  (no sharing needed: one client hits one socket).
- **Leap worker (M5):** owns bounded HTTPS/peer acquisition, validation and
  durable cache writes. It offers immutable generations to the engine for
  approval and activation; neither the engine nor responder waits for I/O.
  Leap transfers use separate requests and never refresh time-source reach
  or feed the filter. Only the configured IERS or NIST seed needs outbound
  HTTPS and access to the system CA trust store; peers reuse authorized UDP
  associations.
- **Control/monitoring:** a small unix-socket accept loop and standard
  `net/http`; both only read immutable snapshots. Only `waitsync` sends a
  request into the engine and waits on a reply channel.
- **Statistics writer:** receives immutable snapshots through a bounded
  non-blocking queue, owns its buffered daily files, flushes each minute, and
  drains queued snapshots on shutdown. It never calls into the engine.
- **Shutdown:** `SIGTERM`/`SIGINT` cancel the root context; the engine
  **restores the kernel frequency word first**, before waiting on anything
  else, then writes the drift file, then drains its sources; `main` waits for
  the auxiliaries with a 5 s deadline.

  The order matters. Waiting for the source goroutines first meant a stuck
  driver — or a wedged filesystem in the drift write — could hold the kernel
  at the phase-slew transient until a service manager gave up and killed the
  process, which is exactly the outcome the restore exists to prevent. The
  engine owns the actuator and no source can influence it once the loop has
  left, so restoring immediately is safe. Every wait after that is bounded:
  2 s for the final best-effort drift write, 5 s for the source drain, each
  logging what is still running and exiting anyway.
  The frequency estimate itself is kept — it is the best one anybody has —
  but the word the kernel is holding at that instant is the base plus the
  one-second phase-slew transient of the last tick, up to ±`max_slew_ppm`.
  Leaving that behind would run the host up to 500 ppm (43 s/day) off from
  the moment carillon stops until something else writes the frequency, and
  would disagree with the base value just written to the drift file. The
  residual phase is abandoned rather than slewed out: it can take arbitrarily
  long, and exit never steps. If the fatal error that ended the run *was* a
  refused frequency change, the restore is skipped rather than repeated.

  The 5 s deadline is on the *auxiliary* goroutines — statistics, the control
  socket, the NTP listener, the monitor — and is real: main waits on a done
  channel with a timer and exits anyway, logging which components are still
  running. The engine has already restored the base frequency and made its
  best effort at the drift file by the time it returns, so the deadline costs
  nothing but a late exit. Without it, a client that asked for `waitsync` with no timeout
  and then stopped reading held the control handler open for ever —
  `waitsync 0` clears that connection's deadline — and `service carillon
  stop` hung until the init system's own `TimeoutStopSec` killed the
  process. The reply write now carries a 5 s deadline of its own as well.
- **No `SIGHUP` reload** in v1. Restart. `SIGHUP` is *ignored* rather than
  left unhandled — Go's default action for an unhandled signal is to
  terminate the process at once, so an operator sending HUP expecting a
  reload, or a terminal hangup on an interactively started instance, would
  get an abrupt exit with no drift-file write and the slew transient left in
  the kernel. The first HUP logs a line saying so.

GC and scheduling jitter are not on the accuracy path: PPS and RX timestamps
are taken in the kernel; only TX timestamps and the once-per-second slew
application are user-space-timed, and a few hundred microseconds of lateness
in applying a frequency word is irrelevant at the loop's time constants.

---

## 13. Testing strategy

Everything below runs on the Mac with `go test -race ./...` unless marked.

- **Wire format:** golden packets (hand-assembled from RFC 5905 field
  definitions plus captures of ntpd and chrony replies), round-trip property
  tests, era boundary tests, `FuzzDecode`.
- **CMAC:** RFC 4493 test vectors; a MAC round-trip against a packet with
  extension fields.
- **NMEA:** table tests for RMC/ZDA/GGA, bad checksums, truncated lines,
  multiple talkers, the week-rollover rejection.
- **Selection/cluster/combine:** the RFC 5905 worked examples; falseticker
  scenarios (1 of 3 wrong, 2 of 5 wrong, prefer source wrong); PPS
  qualification/unqualification.
- **Loop / simulation:** `SimClock` models a local clock with configurable
  frequency error, random-walk wander, and white measurement noise; PPS and
  NTP sources are simulated on top of it. Tests assert: convergence to
  `|θ| < 3σ` within a bounded number of updates from a 100 ms initial offset
  and 50 ppm frequency error; steady-state RMS; no step after the startup
  window; correct holdover dispersion growth; step policy edge cases;
  frequency clamp. Deterministic seeds, and a `-sim.plot` flag that writes a
  TSV for eyeballing.
- **Server:** in-process listener on a loopback ephemeral port; verify reply
  fields, version echo, unsynced reply, ACL, rate limit + KoD, MAC required,
  reply length invariant (fuzz: no input produces a longer output).
- **Client source:** a fake server goroutine with scripted replies (wrong
  origin, KoD RATE/DENY, stratum 0, bogus delay) exercising the poller's
  state machine; `testing/synctest` for poll scheduling where Go's version
  permits.
- **Engine:** end-to-end with `clock.Fake` and a fake NTP server: reaches
  SYNCED, steps once at start, never again; snapshot contents.
- **Leap authority/distribution (M5):** offline GPS/PPS positive and negative
  leap simulations, expiry/readiness, rollback across restart, authentication,
  chunk framing, crash-safe cache activation, one-seed/multiple-relay transfer,
  and ordinary-peer compatibility. The detailed acceptance matrix is in
  [Leap-table distribution](docs/leap-distribution.md#observability-and-acceptance).
- **`hwtest` build tag** (`CARILLON_HW_TESTS=1`, run by the user on a target
  host, never by Claude): cgo size/offset checks for the ioctl structs,
  `PPS_GETCAP` on the configured device, one blocking fetch, a read/write of
  the kernel frequency word that restores the previous value.

Acceptance on real hardware is a manual checklist in `deploy/ACCEPTANCE.md`:
`carillonctl refclock` shows locked with σ in the expected band, `carillonctl
tracking` converges, a second host running chrony shows the server within its
expected accuracy, `loop.tsv` plotted over 24 h shows no steps and bounded
frequency wander.

---

## 14. Failure modes and safety

| Failure | Behaviour |
|---|---|
| PPS pulses stop | reach decays over 8 s; PPS unqualified; other survivors take over or HOLDOVER; WARN once |
| PPS present, no numbering source | PPS collected but unused; ERROR once; server unsynced |
| GPS loses fix | NMEA status `V` → sentences ignored; PPS may continue (receivers hold PPS briefly); dispersion grows |
| GPS date rollover / garbage date | rejected by build-date check; ERROR; source unreachable |
| Network lost with valid local leap table (M5) | table remains usable through its expiry and across restart; GPS/PPS continues if time inputs remain qualified |
| Required leap table missing or expired (M5) | keep acquiring time; kernel unsynchronized, NTP LI=3 / stratum 16 / `XLEP`; health unhealthy |
| Leap fetch or cache write fails (M5) | retain active generation within original validity; bounded retry and observable error |
| Untrusted, replayed or conflicting leap object (M5) | reject without changing accepted history; conflicts alert; no automatic trust changes |
| Home unreachable from colo | prefer lost → ERROR once; public survivors used; stratum changes; colo keeps serving |
| Home judged falseticker | same as above, plus the intersection outcome is logged with all intervals |
| Bad/missing MAC from home | replies dropped and counted; home effectively unreachable; ERROR |
| Offset beyond `panic` after startup | no correction; ERROR every update; server unsynced; operator must intervene |
| Offset beyond `panic` at startup, `panic_at_startup=false` | exit 1 with the offset in the message |
| Port 123 busy | exit 1 naming the likely daemon |
| Keys file readable by others | `-check` and startup fail |
| Serial device vanishes (USB unplug) | source goroutine exits with error; engine marks unreachable; reopen retried with backoff |
| Kernel refuses `ntp_adjtime` (privileges) | fail at startup, before any source runs |
| Clock read resolution coarse (VM) | precision reflects it; nothing else changes |

Security posture summary: no modes 6/7, reply never larger than request
(bounded MAC case aside), ACL default-deny, rate limiting with KoD, random
client ports and transmit nonces, origin timestamp check, CMAC-authenticated
NTP, keys file permission check, no dynamic memory growth driven by attackers
(rate-limit table is bounded and LRU). M5 adds certificate-validated IERS or
NIST HTTPS, explicit leap-distributor permissions and bounded authenticated transfers;
SHA-256 alone is never an authority.

---

## 15. Milestones

| | Deliverable | Done when |
|---|---|---|
| M0 ✅ 2026-08-23 | Repo skeleton, config, `internal/ntp` wire format + CMAC, `clock.Fake`, discipline package with simulation tests | `go test -race ./...` green on the Mac |
| M1 ✅ 2026-08-23 (initial host acceptance) | NTP client source, engine, Linux + FreeBSD actuators, drift file, `carillonctl tracking/sources` | Fedora and FreeBSD hosts both track and restart from drift; long-duration chrony comparison is now running |
| M2 ✅ 2026-08-23 (real hosts) | Server, ACL, rate limiting, KoD, MAC auth, systemd + rc.d | `gummi` → authenticated `twocom` topology runs end to end without a refclock; see `deploy/ACCEPTANCE.md` |
| M3 ✅ 2026-08-23 (code) | `pps` refclock (FreeBSD uart, Linux ldisc + `/dev/ppsN`), qualification, lock, holdover | kernel API/capability/fetch paths pass on both real hosts; stratum-1 acceptance awaits a live pulse on one of their serial inputs |
| M4 ✅ 2026-08-23 (code) | `gps` refclock (NMEA), leapfile, stats files, read-only JSON/health/Prometheus monitoring, `-check` | race suite and Linux/FreeBSD cross-builds pass; live GPS stratum-1 acceptance remains |
| M5 — code implemented 2026-09-08 | durable leap authority, expiry/readiness policy, NIST seed retrieval and authenticated NTP leap-table distribution | see `review/2026/09/M5_IMPLEMENTATION.md`; live GPS/PPS hardware acceptance remains |
| deferred | OpenWrt | moved to a separate C project because the static Go footprint is too large for the intended routers |
| later | Capsicum socket pool; further systemd sandboxing | deployment hardening after source/client socket ownership is redesigned |
| later | NTS (RFC 8915) server+client; interleaved mode; `SO_TIMESTAMPING` TX timestamps; slew leap mode; auto `nmea_offset`; regression estimator; FLL branch | as wanted |

---

## 16. Decision log

**D1 — Go, not C or Rust.** Matches every other daemon in `~/Git/daemons`
(TOML config, Prometheus, rc.d via `daemon(8)`), cross-compiles to both
targets with `CGO_ENABLED=0`, and the accuracy-critical timestamps are taken
in the kernel so the runtime's scheduling jitter is not in the error budget.
Cost: hand-declared ioctl structs (mitigated by `hwtest` cgo checks).

**D2 — User-space discipline; kernel is only an actuator.** Kernel PPS
discipline needs `options PPS_SYNC` (not in FreeBSD GENERIC) or
`CONFIG_NTP_PPS`, behaves differently per kernel,
and is opaque to test. Doing filter/select/loop in user space makes behaviour
identical everywhere and lets the whole loop run in a simulation under
`go test`. Slewing via a temporary frequency offset (chrony's "generic"
driver approach) is how the actuator stays to two operations.

**D3 — Colo pulls from home (client/server); no symmetric/push mode.**
Symmetric mode (1/2) is the NAT-friendly alternative but its mutual-sync
semantics are a well-known source of confusion and historical
vulnerabilities, and it would still need authentication. A WireGuard tunnel
or a source-restricted port-forward solves the reachability problem with no
new protocol surface.

**D4 — AES-128-CMAC only; no MD5 MAC; NTS later.** The only authenticated
association is between two copies of this daemon. RFC 8573 deprecates MD5;
ntpd and chrony both speak `AES128CMAC`, so interop is not lost. NTS is the
right answer for authenticating public clients and is a self-contained later
milestone.

**D5 — Modes 6/7 never.** Every NTP amplification attack has gone through
them. Control is a local unix socket. Remote observability is a separately
configured read-only HTTP listener offering versioned JSON, health and
Prometheus endpoints; it has no mutation handlers and defaults to a loopback
ACL.

**D6 — Server disabled unless `allow` is set.** chrony's default; a time
daemon that answers the internet by accident is worse than one that needs a
line of config.

**D7 — Two refclock types.** `pps` (the core interest) and `gps` (PPS + NMEA
from one receiver). Everything else — SHM, PTP, other receivers' binary protocols —
is out of scope. A future refclock would be a third type, not a framework.

**D8 — ntpd's loop structure, critically damped gains.** The filter →
select → PLL structure and the τ-per-poll scheme are RFC 5905's and ntpd's.
The gains are not: the first implementation used ntpd's (τ = 16·P, integral
gain 1/(16τ²)) and the simulation showed the expected ~15τ slow mode — hours
at poll 6 with no FLL to rescue longer polls — plus integrator windup during
a saturated slew. The loop is now critically damped (τ = 4·P, 1/(4τ²)) with
an anti-windup guard (§6.4): minutes to converge with a drift file, one to
two hours from nothing, 27 µs RMS on a 200 µs-noise simulated path. The
estimator stays behind `Loop.Update/Tick` so a regression estimator
(chrony-style) can still replace it.

**D9 — Second numbering from any qualified source, ntpd-style.** Using the
nearest whole second of the local clock (once within ±0.4 s) is simpler and
more robust than pairing individual NMEA sentences with individual pulses,
and it is what lets a bare PPS work with only an NTP server for numbering.

**D10 — ntpd `ntp.keys` file syntax.** One key file format the user already
knows, shareable with chrony/ntpd hosts on the LAN if ever needed.

**D11 — No `SIGHUP` reload.** Restart costs one drift-file read; a reload
path that has to tear down serial devices and line disciplines correctly is
code that would rarely run and rarely be tested. M5 leap-table replacement
is a bounded runtime data update, not a configuration or device reload.

**D12 — Hostnames are re-resolved only on failure.** ntpd and chrony both
keep a resolved address until the server stops answering, and the first soak
showed why: periodic re-resolution of a pool name is a server change every
interval, which turns the per-source clock filter into a blend of unrelated
servers. Failure-only re-resolution (8 consecutive timeouts) still follows a
server that moves, and a changed address resets the filter (§5.4).

**D13 — OpenWrt is a separate C project.** The Go implementation is a good
fit for Linux and FreeBSD servers but its static binary and runtime footprint
are too large for the intended routers. Keeping the router implementation in
C also lets its packaging, privilege model, and hardware acceptance remain
specific to constrained OpenWrt targets instead of distorting this daemon.

**D14 — Martian filtering is not configurable.** D6 makes the ACL the way an
operator says who may be served, but the moment that answer is "the internet"
the ACL stops being a filter: `0.0.0.0/0` matches `0.0.0.0`, `224.0.0.1` and
`255.255.255.255` as readily as a real client. Those datagrams can only be
forged, and answering one turns a single spoofed packet into a packet aimed
at a multicast group. ntpd and chrony both drop them regardless of their own
access rules, and there is no configuration that would make answering them
correct — so there is no knob. Loopback is the deliberate exception, since a
host legitimately queries its own server and the kernel already refuses
loopback-sourced packets from a real interface.

**D15 — Every drop is counted, and the outcome counters partition the
traffic.** Silent drops were the original design and they made the most
interesting traffic invisible: an operator could not distinguish a mode 6
amplification scan from an idle hour. Counting is nearly free, and making the
outcomes mutually exclusive — with `unsynced` and `kod` as separate metrics
rather than extra `result` values — is what lets a stacked chart of good
against bad traffic add up to what the socket actually received.

**D16 — Leap authority survives network loss; distribute it over authenticated
NTP.** A GPS/NMEA/PPS clock can have accurate edges and calendar time without
advance leap knowledge. Server and refclock readiness therefore requires a
current durable table regardless of configured network backups. One seed can
fetch NIST's file and downstream Carillons can cache and relay it. SHA-256 and
64-bit record-update/expiry dates identify the object; explicit CMAC-authenticated
distributor trust authorizes it. Expired files lose authority. The transport
uses an experimental opt-in extension with bounded pull requests and preserves
ordinary NTP behavior. Trust is inherited through configured distributors;
untrusted public relaying would require origin signatures. See §6.8, §8.5 and
the M5 specification and implementation verification record.

**D17 — Wait for the preferred source at start; do not steer on its stand-ins.**
`prefer` is the operator saying which source should drive the clock. A
reference clock is the slowest source to produce its first estimate and the
best once it has, so serving a few seconds sooner by slewing toward a pool
server or raw NMEA costs a restarted stratum-1 host a millisecond of phase
and minutes of frequency recovery (§6.5). The wait is bounded
(`prefer_grace`, 40 s), never delays a step, and reports the source as lost
when it runs out. Rejected: releasing the wait early when the preferred
source's first poll fails — one lost `iburst` packet would release it two
seconds before the reply that makes the wait worthwhile; and holding the
phase while letting the state reach SYNCED — a daemon that has applied no
measurement has nothing to serve as synchronized.

---

## 17. References

- RFC 5905 — NTPv4 protocol and algorithms (filter §10, selection §11.2,
  discipline §11.3, on-wire §8, KoD §7.4)
- RFC 2783 — Pulse-Per-Second API for UNIX-like systems
- RFC 8573 — Message Authentication Code for NTP (AES-CMAC)
- RFC 4493 — AES-CMAC algorithm and test vectors
- RFC 7822 — NTP extension field framing
- [RFC 9748](https://www.rfc-editor.org/rfc/rfc9748) — NTP registry updates,
  including experimental extension types and identifiers
- [NIST Internet Time Service](https://www.nist.gov/pml/time-and-frequency-division/time-distribution/internet-time-service-its)
  — leapfile publication and [HTTPS file](https://tf.nist.gov/leap-seconds.list)
- RFC 8633 — NTP Best Current Practices
- RFC 9109 — NTP port randomisation
- RFC 8915 — Network Time Security (later)
- FreeBSD: `uart(4)` (`pps_mode`), `ucom(4)`, `mac_ntpd(4)`, `ntp_adjtime(2)`,
  `timepps(3)`/`<sys/timepps.h>`, `daemon(8)`
- Linux: `Documentation/driver-api/pps.rst`, `<linux/pps.h>`,
  `<linux/timex.h>` (`adjtimex`, `ADJ_SETOFFSET`), `ldattach(8)`,
  `socket(7)` (`SO_TIMESTAMPNS`, `SO_TIMESTAMPING`)
- Linux `drivers/pps/clients/pps-ldisc.c` — `pps_tty_init()` calls
  `n_tty_inherit_ops()` and keeps the inherited `open` as `alias_n_tty_open`,
  which `pps_tty_open()` then calls; `pps_tty_dcd_change()` is the only
  capture hook, and it is on DCD. This is the authority for §5.2's claim that
  N_PPS keeps delivering serial data and for CTS being FreeBSD-only
- Mills, *Computer Network Time Synchronization*, 2nd ed. — the PLL/FLL
  derivation behind §6.4
- chrony `sys_generic.c` and `sources.c` — reference for frequency-offset
  slewing and for the regression estimator considered in D8
