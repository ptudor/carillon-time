package discipline

import (
	"math"
	"testing"

	"github.com/ptudor/carillon-time/internal/ntp"
)

// graceRig drives a System by hand against a simulated clock, in the shape of
// a stratum-1 host restarting: a pool server across an asymmetric path, raw
// NMEA at one sentence a second, and a preferred PPS whose first window takes
// sixteen seconds to fill. The three sources report the true offset plus
// their own bias, so whatever the loop does to the clock comes back to it.
type graceRig struct {
	t   *testing.T
	sys *System
	run simRun

	poolBias, nmeaBias float64
	ppsFrom            float64 // first PPS estimate; negative = never
	ppsLostFrom        float64 // PPS goes unreachable from here; 0 = never

	maxAbs float64 // largest |true - local| seen
}

func newGraceRig(t *testing.T, grace, initialOffset float64) *graceRig {
	cfg := simConfig()
	cfg.PreferGrace = grace
	const freq = -13.0
	sys := New(cfg, freq, true)
	sys.AddSource("pool", Options{Numbering: true})
	sys.AddSource("nmea", Options{Numbering: true, LeapIncapable: true})
	sys.AddSource("pps", Options{PPS: true, Prefer: true})
	g := &graceRig{
		t: t, sys: sys,
		poolBias: 2.9e-3, nmeaBias: 1.9e-3, ppsFrom: 16,
	}
	// The oscillator's intrinsic error is exactly what the drift file says,
	// so a loop that leaves the frequency alone keeps perfect time.
	g.run = simRun{sys: sys, clk: &simClock{drift: -freq, local: -initialOffset}}
	return g
}

// second runs one simulated second ending at integer time now.
func (g *graceRig) second(now float64) {
	clk := g.run.clk
	if int(now)%64 == 0 {
		g.run.apply(g.sys.Update(Measurement{
			Source: "pool", Now: now, At: now, Valid: true, Reach: 1, Poll: 6,
			Offset: clk.offset() + g.poolBias, Delay: 0.070, Dispersion: 0.5, Jitter: 1e-3,
			Stratum: 2, Leap: ntp.LeapNone, RootDelay: 0.1, RootDisp: 0.005,
			SourceRefID: ntp.RefIDFromString("pool"),
		}))
	}
	if now >= 3 {
		g.run.apply(g.sys.Update(Measurement{
			Source: "nmea", Now: now, At: now, Valid: true, Reach: 255, Poll: 4,
			Offset: clk.offset() + g.nmeaBias, Dispersion: 1e-3, Jitter: 5e-4,
			Leap: ntp.LeapNone, SourceRefID: ntp.RefIDFromString("GPS"),
		}))
	}
	switch {
	case g.ppsLostFrom > 0 && now >= g.ppsLostFrom:
		g.run.apply(g.sys.Update(Measurement{Source: "pps", Now: now, Poll: 4, Invalidate: true}))
	case g.ppsFrom >= 0 && now >= g.ppsFrom && int(now-g.ppsFrom)%16 == 0:
		g.run.apply(g.sys.Update(Measurement{
			Source: "pps", Now: now, At: now, Valid: true, Reach: 255, Poll: 4,
			Offset: clk.offset(), Dispersion: 2e-6, Jitter: 1e-6,
			Leap: ntp.LeapNone, SourceRefID: ntp.RefIDFromString("PPS"),
		}))
	case g.ppsFrom >= 0 && now >= g.ppsFrom:
		g.run.apply(g.sys.Update(Measurement{Source: "pps", Now: now, Poll: 4, Reach: 255, Acquired: true}))
	}
	g.run.apply(g.sys.Tick(now))
	if a := math.Abs(clk.offset()); a > g.maxAbs {
		g.maxAbs = a
	}
	clk.advance(1)
}

func (g *graceRig) until(from, to float64, each func(now float64)) {
	for now := from; now < to; now++ {
		g.second(now)
		if each != nil {
			each(now)
		}
	}
}

// TestPreferGraceKeepsFallbacksOffAWarmClock is the restart measured on a
// FreeBSD stratum-1 host on 2026-12-03. Its clock was within a microsecond
// when the daemon was restarted. In the sixteen seconds before the first PPS
// window filled, a pool server reading +2.9 ms and then raw NMEA reading
// +1.9 ms once a second drove the loop: the frequency was walked 1.2 ppm off,
// the PPS's first two estimates were rejected as spikes against the NMEA
// offset, and the clock ended up a millisecond out and took fourteen minutes
// to come back.
func TestPreferGraceKeepsFallbacksOffAWarmClock(t *testing.T) {
	g := newGraceRig(t, 40, 0)
	g.until(0, 16, func(now float64) {
		st := g.sys.Status(now)
		if st.Updates != 0 || st.State != StateUnsynced {
			t.Fatalf("t=%v: the loop ran on a fallback source inside the grace: %+v", now, st)
		}
		if now >= 3 && st.UpdateReason != "waiting for the preferred source" {
			t.Fatalf("t=%v: update reason %q", now, st.UpdateReason)
		}
		if st.PreferLost {
			t.Fatalf("t=%v: a prefer source that is still acquiring was reported lost", now)
		}
		if st.Frequency != -13.0 {
			t.Fatalf("t=%v: frequency moved to %v ppm", now, st.Frequency)
		}
	})
	g.until(16, 120, nil)
	st := g.sys.Status(120)
	if st.SystemSource != "pps" || st.UpdateSource != "pps" || st.State != StateSynced {
		t.Fatalf("the preferred PPS did not take over: %+v", st)
	}
	if n := g.run.count(EventPreferLost); n != 0 {
		t.Fatalf("%d prefer-lost events on a start where the preferred source arrived in time", n)
	}
	if n := g.run.count(EventPopcorn); n != 0 {
		t.Fatalf("%d PPS estimates rejected as spikes against a fallback's offset", n)
	}
	if g.maxAbs > 1e-6 {
		t.Fatalf("clock moved %.1f µs from true time across the restart", g.maxAbs*1e6)
	}
	if d := math.Abs(st.Frequency - (-13.0)); d > 0.01 {
		t.Fatalf("frequency moved %.3f ppm across the restart", d)
	}
}

// TestPreferGraceDisabledReproducesTheExcursion pins the sensitivity of the
// test above: with the grace off, the same inputs move the clock and the
// frequency by amounts of the size the host recorded.
func TestPreferGraceDisabledReproducesTheExcursion(t *testing.T) {
	g := newGraceRig(t, 0, 0)
	g.until(0, 120, nil)
	if g.maxAbs < 200e-6 {
		t.Fatalf("clock excursion %.1f µs: the scenario no longer exercises the fallback steering", g.maxAbs*1e6)
	}
	if n := g.run.count(EventPopcorn); n == 0 {
		t.Fatal("no PPS estimate was rejected against the fallback's offset: the scenario has changed")
	}
}

// TestPreferGraceExpires covers a preferred source that never arrives: the
// wait is bounded, the fallback sources then drive as they always did, and
// the loss is reported once — at expiry, not at start (RA6X-050 still holds
// after the grace).
func TestPreferGraceExpires(t *testing.T) {
	g := newGraceRig(t, 40, 0)
	g.ppsFrom = -1
	g.until(0, 40, func(now float64) {
		if st := g.sys.Status(now); st.Updates != 0 || st.PreferLost {
			t.Fatalf("t=%v: inside the grace: %+v", now, st)
		}
	})
	if n := g.run.count(EventPreferLost); n != 0 {
		t.Fatalf("%d prefer-lost events before the grace ran out", n)
	}
	g.until(40, 60, nil)
	st := g.sys.Status(60)
	if st.Updates == 0 || st.State != StateSynced || st.SystemSource != "nmea" {
		t.Fatalf("the fallback did not take over when the grace ran out: %+v", st)
	}
	if !st.PreferLost || g.run.count(EventPreferLost) != 1 {
		t.Fatalf("an absent preferred source must be reported once after the grace: lost=%v events=%d",
			st.PreferLost, g.run.count(EventPreferLost))
	}
}

// TestPreferGraceDoesNotHoldASteppableOffset covers a cold start. A clock two
// seconds out is stepped by the fallback at once: it cannot wait, and the PPS
// cannot be qualified until its numbering source reads inside the guard band.
// The post-step slew corrections are then held like any other.
func TestPreferGraceDoesNotHoldASteppableOffset(t *testing.T) {
	g := newGraceRig(t, 40, 2.0)
	g.poolBias, g.nmeaBias = 0, 0
	g.until(0, 10, nil)
	if g.run.steps != 1 {
		t.Fatalf("steps inside the grace: %d, want 1", g.run.steps)
	}
	// The step is the only loop update. The clock is not served while the
	// wait lasts: a step is never synchronization by itself.
	st := g.sys.Status(10)
	if st.Updates != 1 || st.State == StateSynced || st.UpdateReason != "waiting for the preferred source" {
		t.Fatalf("after the step the fallback's slews must be held: %+v", st)
	}
	g.until(10, 40, nil)
	if st := g.sys.Status(40); st.SystemSource != "pps" || st.State != StateSynced || g.run.steps != 1 {
		t.Fatalf("the preferred PPS did not take over after the step: %+v steps=%d", st, g.run.steps)
	}
}

// TestPreferGraceIsForAcquisitionOnly: a preferred source that has been
// usable and is then lost inside the grace window is an ordinary loss. The
// fallbacks take over immediately and it is reported.
func TestPreferGraceIsForAcquisitionOnly(t *testing.T) {
	g := newGraceRig(t, 40, 0)
	g.poolBias, g.nmeaBias = 0, 0
	g.ppsFrom = 4
	g.until(0, 8, nil)
	if st := g.sys.Status(8); st.SystemSource != "pps" || st.Updates == 0 {
		t.Fatalf("setup: the preferred PPS should be driving: %+v", st)
	}
	updates := g.sys.Status(8).Updates
	g.ppsLostFrom = 8
	g.until(8, 12, nil)
	st := g.sys.Status(12)
	if st.SystemSource != "nmea" || st.Updates <= updates {
		t.Fatalf("a preferred source lost after it was usable must not be waited for: %+v", st)
	}
	if !st.PreferLost {
		t.Fatal("losing a preferred source inside the grace window was not reported")
	}
}

// TestSelectAwaitingPrefer covers the selection half on its own.
func TestSelectAwaitingPrefer(t *testing.T) {
	fresh := func(prefer Options) (*SourceState, *SourceState) {
		gps := &SourceState{Name: "gps", Options: prefer}
		up := &SourceState{Name: "up", Options: Options{Numbering: true}}
		up.apply(Measurement{Source: "up", Now: 1, At: 1, Valid: true, Reach: 1, Poll: 6,
			Delay: 0.02, Dispersion: 0.001, Stratum: 2, Leap: ntp.LeapNone})
		return gps, up
	}
	open := SelectOptions{PreferGraceOpen: true}

	t.Run("waiting", func(t *testing.T) {
		gps, up := fresh(Options{Prefer: true, Numbering: true})
		sel := SelectAt([]*SourceState{gps, up}, 1, 1, open)
		if !sel.AwaitingPrefer || sel.PreferLost || sel.System != up {
			t.Fatalf("awaiting=%v lost=%v system=%v", sel.AwaitingPrefer, sel.PreferLost, sel.System)
		}
	})
	t.Run("grace closed", func(t *testing.T) {
		gps, up := fresh(Options{Prefer: true, Numbering: true})
		sel := SelectAt([]*SourceState{gps, up}, 1, 1, SelectOptions{})
		if sel.AwaitingPrefer || !sel.PreferLost {
			t.Fatalf("awaiting=%v lost=%v", sel.AwaitingPrefer, sel.PreferLost)
		}
	})
	t.Run("no prefer source", func(t *testing.T) {
		gps, up := fresh(Options{Numbering: true})
		if sel := SelectAt([]*SourceState{gps, up}, 1, 1, open); sel.AwaitingPrefer {
			t.Fatal("nothing is preferred, so there is nothing to wait for")
		}
	})
	t.Run("noselect prefer source", func(t *testing.T) {
		gps, up := fresh(Options{Prefer: true, Numbering: true, NoSelect: true})
		if sel := SelectAt([]*SourceState{gps, up}, 1, 1, open); sel.AwaitingPrefer {
			t.Fatal("a noselect source can never drive, so it is not waited for")
		}
	})
	t.Run("arrived", func(t *testing.T) {
		gps, up := fresh(Options{Prefer: true, Numbering: true})
		gps.apply(Measurement{Source: "gps", Now: 1, At: 1, Valid: true, Reach: 1, Poll: 4,
			Dispersion: 0.001, Leap: ntp.LeapNone})
		sel := SelectAt([]*SourceState{gps, up}, 1, 1, open)
		if sel.AwaitingPrefer || sel.PreferLost || sel.System != gps {
			t.Fatalf("awaiting=%v lost=%v system=%v", sel.AwaitingPrefer, sel.PreferLost, sel.System)
		}
		// Lost again while the grace is still open: an ordinary loss.
		gps.Reach = 0
		sel = SelectAt([]*SourceState{gps, up}, 2, 1, open)
		if sel.AwaitingPrefer || !sel.PreferLost {
			t.Fatalf("after a loss: awaiting=%v lost=%v", sel.AwaitingPrefer, sel.PreferLost)
		}
	})
}
