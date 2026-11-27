package gapmodel

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/presence"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

func TestKMWithCensoring(t *testing.T) {
	// Heard again after 2 and 5, 5; one still silent when watching stopped at 3.
	s := KM([]Gap{{Minutes: 2}, {Minutes: 3, Censored: true}, {Minutes: 5}, {Minutes: 5}})
	// t ≤ 2: S = 1. At 2: 4 at risk, 1 ends → S(3) = 3/4.
	// The censored gap leaves after 3; at 5: 2 at risk, both end → S(6) = 0.
	want := map[int]float64{0: 1, 2: 1, 3: 0.75, 4: 0.75, 5: 0.75, 6: 0, 100: 0}
	for tm, w := range want {
		if !near(s[tm], w) {
			t.Fatalf("S(%d): want %.3f, got %.3f (curve %v)", tm, w, s[tm], s[:8])
		}
	}
}

func gaps(n, minutes int, g Gap) []Gap {
	out := make([]Gap, n)
	for i := range out {
		out[i] = g
		out[i].Minutes = minutes
	}
	return out
}

func TestShrinkage(t *testing.T) {
	fast := Gap{Known: true, Prob: 0.5, History: 1} // good/<3 once tiers are set
	slow := Gap{Known: false, History: 20}          // unknown/>=12
	// Pooled data: 1000 slow gaps lasting 60 min, plus the fast group
	var all []Gap
	all = append(all, gaps(1000, 60, slow)...)
	all = append(all, gaps(2, 5, fast)...) // tiny group: 2 gaps of 5 min

	m := Fit(all, 20)
	gFast := m.GroupOf(0.5, true, 1)
	// Plain KM of the tiny group would hit 0 right after 5 min; shrunk, it keeps
	// most of the pooled survival (2 real gaps vs 20 pseudo-gaps)
	if s := m.Score(gFast, 6); s < 0.85 {
		t.Fatalf("tiny group should be pulled toward the pooled curve: S(6) = %.3f", s)
	}
	// A group with no data follows the pooled curve exactly
	empty := Group{"medium", "3-6"}
	for _, tm := range []int{0, 5, 30, 60, 61, 200} {
		if !near(m.Score(empty, tm), m.ScorePooled(tm)) {
			t.Fatalf("empty group must equal pooled at %d: %.4f vs %.4f", tm, m.Score(empty, tm), m.ScorePooled(tm))
		}
	}
	// A big group keeps its own shape: 1000 gaps of 60 min → still ~1 at 60, ~0 at 61
	gSlow := m.GroupOf(0, false, 20)
	if m.Score(gSlow, 60) < 0.99 || m.Score(gSlow, 61) > 0.03 {
		t.Fatalf("big group should follow its own data: S(60)=%.3f S(61)=%.3f", m.Score(gSlow, 60), m.Score(gSlow, 61))
	}
	// Strength 0 = plain Kaplan–Meier per group
	m0 := Fit(all, 0)
	if m0.Score(gFast, 6) != 0 {
		t.Fatalf("no shrinkage: tiny group's own KM is 0 after 5 min, got %.3f", m0.Score(gFast, 6))
	}
}

func TestTiersAndRates(t *testing.T) {
	var all []Gap
	for i := 0; i < 9; i++ {
		all = append(all, Gap{Known: true, Prob: float64(i) / 10, History: -1, Minutes: 3})
	}
	m := Fit(all, 20)
	if m.TierOf(0.05, true) != "poor" || m.TierOf(0.4, true) != "medium" || m.TierOf(0.8, true) != "good" || m.TierOf(0.8, false) != "unknown" {
		t.Fatalf("tiers wrong (cut points %.2f / %.2f)", m.TierLo, m.TierHi)
	}
	for h, want := range map[float64]string{-1: "none", 2.9: "<3", 3: "3-6", 11: "6-12", 12: ">=12"} {
		if RateOf(h) != want {
			t.Fatalf("RateOf(%g) = %s, want %s", h, RateOf(h), want)
		}
	}
}

var t0 = time.Date(2026, 11, 20, 19, 0, 0, 0, time.UTC)
var mover = ais.Position{MMSI: 1, Lat: 55.7, Lon: 12.6, SpeedKn: 5, CourseDeg: 90, Time: t0}

func TestSilenceRules(t *testing.T) {
	if tm, ok := Silence(mover, t0.Add(40*time.Minute), nil); !ok || tm != 40 {
		t.Fatalf("moving ship, 40 min: want 40 live minutes, got %d (%v)", tm, ok)
	}
	slow := mover
	slow.SpeedKn = 0.5
	if _, ok := Silence(slow, t0.Add(40*time.Minute), nil); ok {
		t.Fatal("slow ship must not be judged")
	}
	outage := func(m int64) bool { off := m - t0.Unix()/60; return off < 10 || off > 19 }
	if _, ok := Silence(mover, t0.Add(40*time.Minute), outage); ok {
		t.Fatal("10-minute feed outage: must not be judged")
	}
	blip := func(m int64) bool { off := m - t0.Unix()/60; return off < 10 || off > 12 }
	if tm, ok := Silence(mover, t0.Add(40*time.Minute), blip); !ok || tm != 37 {
		t.Fatalf("3-minute blip: want 37 live minutes, got %d (%v)", tm, ok)
	}
}

func TestScoring(t *testing.T) {
	// Every confirmed silence ends by 10 min: 10 silent minutes is unremarkable, 11 is not
	m := Fit(gaps(100, 10, Gap{History: -1}), 20)
	if p := m.ScorePooled(10); p != 1 {
		t.Fatalf("S(10) = %.3f, want 1", p)
	}
	if p := m.ScorePooled(11); p >= 0.01 {
		t.Fatalf("S(11) = %.3f, want < 0.01", p)
	}
	if m.ScorePooled(10000) != m.ScorePooled(MaxT) {
		t.Fatal("beyond MaxT: clamp to the last value")
	}
}

func TestObserve(t *testing.T) {
	m0 := t0.Unix() / 60
	truth := map[int64]presence.Fix{}
	for m := m0; m <= m0+100; m++ {
		truth[m] = presence.Fix{Minute: m, SpeedKn: 5}
	}
	// Heard again 20 min later: event at 20 live minutes
	if mins, cause, ok := Observe(mover, t0.Add(20*time.Minute), truth, nil, m0+1000); !ok || cause != "" || mins != 20 {
		t.Fatalf("want event at 20, got %d cause=%q ok=%v", mins, cause, ok)
	}
	// Never heard again: censored when DMA loses the ship after minute 100
	if mins, cause, ok := Observe(mover, time.Time{}, truth, nil, m0+1000); !ok || cause != NotMoving || mins != 100 {
		t.Fatalf("want censored (DMA lost it) at 100, got %d cause=%q", mins, cause)
	}
	// Feed outage from minute 30: censored once > MaxFeedDownMin are down
	down := func(m int64) bool { return m-m0 < 30 }
	if mins, cause, _ := Observe(mover, t0.Add(80*time.Minute), truth, down, m0+1000); cause != Outage || mins != 29 {
		t.Fatalf("want censored (outage) at 29 live minutes, got %d cause=%q", mins, cause)
	}
	// End of data at minute 15
	if mins, cause, _ := Observe(mover, t0.Add(80*time.Minute), truth, nil, m0+15); cause != EndOfData || mins != 15 {
		t.Fatalf("want censored (end of data) at 15, got %d cause=%q", mins, cause)
	}
	// Ship stops (per DMA) at minute 8: censored at 7
	stopped := map[int64]presence.Fix{}
	for k, v := range truth {
		stopped[k] = v
	}
	stopped[m0+8] = presence.Fix{Minute: m0 + 8, SpeedKn: 0}
	if mins, cause, _ := Observe(mover, t0.Add(20*time.Minute), stopped, nil, m0+1000); cause != NotMoving || mins != 7 {
		t.Fatalf("want censored at 7, got %d cause=%q", mins, cause)
	}
	// Slow last fix: not judged
	slow := mover
	slow.SpeedKn = 0.2
	if _, _, ok := Observe(slow, t0.Add(20*time.Minute), truth, nil, m0+1000); ok {
		t.Fatal("slow last fix: the detector wouldn't judge this silence")
	}
}

func TestHistoryMedian(t *testing.T) {
	at := func(min float64) ais.Position {
		return ais.Position{Time: t0.Add(time.Duration(min * float64(time.Minute)))}
	}
	fixes := []ais.Position{at(0), at(1), at(3), at(6), at(10), at(15), at(21), at(40)}
	// Gaps before fixes[6]: 6, 5, 4, 3, 2 (last five) → median 4
	if h := HistoryMedian(fixes, 6, nil); h != 4 {
		t.Fatalf("want 4, got %g", h)
	}
	if h := HistoryMedian(fixes, 0, nil); h != -1 {
		t.Fatalf("first fix: no history, got %g", h)
	}
	if h := HistoryMedian(fixes, 2, nil); h != 1.5 {
		t.Fatalf("two gaps 1 and 2: want 1.5, got %g", h)
	}
	// The 19-minute gap (21→40) spans a feed outage: skipped
	out := func(m int64) bool { off := m - t0.Unix()/60; return off < 25 || off > 35 }
	if h := HistoryMedian(fixes, 7, out); h != 4 {
		t.Fatalf("outage gap skipped: want median of 6,5,4,3,2 = 4, got %g", h)
	}
}

func TestSaveLoad(t *testing.T) {
	var all []Gap
	for i := 0; i < 50; i++ {
		all = append(all, Gap{Known: i%3 != 0, Prob: float64(i%7) / 10, History: float64(i % 15), Minutes: i % 23, Censored: i%5 == 0})
	}
	m := Fit(all, 20)
	path := filepath.Join(t.TempDir(), "gap.csv")
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}
	l, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if l.Strength != m.Strength || l.TierLo != m.TierLo || l.TierHi != m.TierHi || len(l.Groups) != len(m.Groups) {
		t.Fatalf("params changed: %+v vs %+v", l, m)
	}
	for tm := 0; tm <= MaxT; tm++ {
		if l.ScorePooled(tm) != m.ScorePooled(tm) {
			t.Fatalf("pooled S(%d) changed", tm)
		}
		for g := range m.Groups {
			if l.Score(g, tm) != m.Score(g, tm) || l.N[g] != m.N[g] || l.Events[g] != m.Events[g] {
				t.Fatalf("group %s changed at %d", g, tm)
			}
		}
	}
}

func TestLogRank(t *testing.T) {
	a := gaps(200, 5, Gap{})
	b := gaps(200, 5, Gap{})
	if chi, df := LogRank([][]Gap{a, b}); df != 1 || chi > 1e-9 {
		t.Fatalf("identical groups: chi2 should be 0, got %g (df %d)", chi, df)
	}
	var c []Gap
	for i := 0; i < 200; i++ {
		c = append(c, Gap{Minutes: 30 + i%10})
	}
	var d []Gap
	for i := 0; i < 200; i++ {
		d = append(d, Gap{Minutes: i % 10})
	}
	if chi, _ := LogRank([][]Gap{c, d}); ChiSquareSF(chi, 1) > 1e-6 {
		t.Fatalf("very different groups should separate: chi2 %g", chi)
	}
	if p := ChiSquareSF(3.841, 1); math.Abs(p-0.05) > 1e-3 {
		t.Fatalf("chi-square tail wrong: %g", p)
	}
	if p := ChiSquareSF(9.488, 4); math.Abs(p-0.05) > 1e-3 {
		t.Fatalf("chi-square tail (df 4) wrong: %g", p)
	}
}
