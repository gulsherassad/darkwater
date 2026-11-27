package main

import (
	"math/rand/v2"
	"sort"
	"time"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/detect"
	"github.com/gulsherassad/darkwater/internal/gapmodel"
	"github.com/gulsherassad/darkwater/internal/presence"
	"github.com/gulsherassad/darkwater/internal/reception"
)

const (
	watchSteps   = int(detect.MaxSilence/time.Minute) + 1 // minutes 0..360 after the switch-off
	switchOffKn  = 3.0                                    // ship must be moving at least this fast at T
	stayAfterMin = 120                                    // and stay in DMA's view this long after T
	notDetected  = -1
)

// Outcome of watching one silence minute by minute.
type Outcome struct {
	Watched  int     // minutes scored (minute 0 .. Watched-1 after the start)
	Censored bool    // watch ended early: end of feed data or a feed outage (not a miss)
	Outage   bool    // ...and it was a feed outage (detector stops judging by design)
	Alpha    []int   // per alpha: first minute flagged, or notDetected
	Naive    []int   // per naive threshold: first minute flagged, or notDetected
	Fallback int     // first minute the fallback timer (detect.Timeout) fired, or notDetected
	Emp      [][]int // per empirical scorer, per its alpha: first minute flagged, or notDetected
}

// EmpScorer scores a silence of t live minutes with an empirical gap model
// (gapmodel), already bound to the ship's group: p = S(t).
type EmpScorer func(t int) float64

// Watch scores a ship whose last feed fix is `last`, at start, start+1 min, ...
// for up to `steps` minutes, exactly as the live monitor would (detect.ScoreGap).
// It stops early at the end of the feed data (endMinute, Unix minutes) or when a
// feed outage makes the silence unjudgeable (detect.MaxFeedDownMin). It does not
// stop once every rule has fired, so the minutes watched (control ship-hours)
// don't depend on which rules are being compared. fallbackMin is the fallback timer's threshold, exactly
// as the live monitor uses it (0 = off). emps are empirical gap-model scorers,
// each flagging when S(t) < alpha for alpha in empAlphas, with t and the
// judgeability rules from gapmodel.Silence.
func Watch(m *reception.Model, last ais.Position, start time.Time, steps int,
	alive detect.FeedAlive, endMinute int64, alphas []float64, naive []int, fallbackMin int,
	emps []EmpScorer, empAlphas []float64) Outcome {

	o := Outcome{Alpha: fill(len(alphas)), Naive: fill(len(naive)), Fallback: notDetected}
	for range emps {
		o.Emp = append(o.Emp, fill(len(empAlphas)))
	}
	for k := 0; k < steps; k++ {
		now := start.Add(time.Duration(k) * time.Minute)
		if now.Unix()/60 > endMinute {
			o.Censored = true
			return o
		}
		// The watch window depends on the feed only, for every ship and rule:
		// ScoreGap skips counting outages for slow ships, so count them here.
		if feedDown(last, now, alive) > detect.MaxFeedDownMin {
			o.Censored, o.Outage = true, true
			return o
		}
		r := detect.ScoreGap(m, last, now, alive)
		o.Watched = k + 1
		for i, a := range alphas {
			if o.Alpha[i] == notDetected && r.Suspicious(a) {
				o.Alpha[i] = k
			}
		}
		for i, n := range naive {
			if o.Naive[i] == notDetected && r.SilentMinutes >= n {
				o.Naive[i] = k
			}
		}
		if len(emps) > 0 {
			t, judged := gapmodel.Silence(last, now, alive)
			for e, score := range emps {
				p := 1.0
				if judged {
					p = score(t)
				}
				for i, a := range empAlphas {
					if o.Emp[e][i] == notDetected && p < a {
						o.Emp[e][i] = k
					}
				}
			}
		}
		if fallbackMin > 0 && o.Fallback == notDetected {
			if detect.Timeout(r, last, now, alive, fallbackMin) {
				o.Fallback = k
			}
		}
	}
	return o
}

// feedDown counts the minutes since `last` that our feed was down, over the
// same minutes detect.ScoreGap looks at.
func feedDown(last ais.Position, now time.Time, alive detect.FeedAlive) int {
	silent := min(now.Sub(last.Time), detect.MaxSilence)
	down := 0
	for i := 1; i <= int(silent/time.Minute); i++ {
		if !alive(last.Time.Add(time.Duration(i)*time.Minute).Unix() / 60) {
			down++
		}
	}
	return down
}

// firstOf: the earlier of two detection minutes (either may be notDetected).
// "Model OR fallback" fires at the first minute either does.
func firstOf(a, b int) int {
	switch {
	case a == notDetected:
		return b
	case b == notDetected:
		return a
	}
	return min(a, b)
}

// feedStretches: over minutes [from, to], the longest run of consecutive alive
// minutes, and the longest window containing at most maxDown down minutes
// (what caps a watch: the outage rule ends it after more than maxDown).
func feedStretches(alive detect.FeedAlive, from, to int64, maxDown int) (run, window int, windowStart int64) {
	cur, down := 0, 0
	lo := from
	for m := from; m <= to; m++ {
		if alive(m) {
			cur++
			run = max(run, cur)
		} else {
			cur = 0
			down++
		}
		for down > maxDown {
			if !alive(lo) {
				down--
			}
			lo++
		}
		if w := int(m - lo + 1); w > window {
			window, windowStart = w, lo
		}
	}
	return run, window, windowStart
}

func fill(n int) []int {
	s := make([]int, n)
	for i := range s {
		s[i] = notDetected
	}
	return s
}

// lastFixAtOrBefore is what the detector would know if the ship switched off
// at t: its last real feed fix at or before t. fixes are oldest first.
func lastFixAtOrBefore(fixes []ais.Position, t time.Time) (ais.Position, bool) {
	i := lastIndexAtOrBefore(fixes, t)
	if i < 0 {
		return ais.Position{}, false
	}
	return fixes[i], true
}

// lastIndexAtOrBefore: index of the last fix at or before t, or -1.
func lastIndexAtOrBefore(fixes []ais.Position, t time.Time) int {
	return sort.Search(len(fixes), func(i int) bool { return fixes[i].Time.After(t) }) - 1
}

// candidates lists the minutes at which a ship could switch off: per DMA it is
// moving >= switchOffKn and stays present every minute for stayAfterMin after;
// the feed was alive; and the feed had heard the ship at or before that minute's
// start (so the detector has a last fix: the first minute counted is the one
// starting at or after the first fix).
func candidates(truth map[int64]presence.Fix, fixes []ais.Position, alive detect.FeedAlive, from, to int64) []int64 {
	if len(fixes) == 0 {
		return nil
	}
	firstHeard := (fixes[0].Time.Unix() + 59) / 60
	var out []int64
	for m := max(from, firstHeard); m <= to; m++ {
		f, ok := truth[m]
		if !ok || f.SpeedKn < switchOffKn || !alive(m) {
			continue
		}
		stays := true
		for k := int64(1); k <= stayAfterMin; k++ {
			if _, ok := truth[m+k]; !ok {
				stays = false
				break
			}
		}
		if stays {
			out = append(out, m)
		}
	}
	return out
}

// pick chooses one switch-off minute, reproducibly for each (seed, ship).
func pick(cands []int64, seed, mmsi int64) int64 {
	rng := rand.New(rand.NewPCG(uint64(seed), uint64(mmsi)))
	return cands[rng.IntN(len(cands))]
}

// controlGap reports whether the feed gap between fixes a and b is a fair
// false-alarm test: DMA shows the ship present and moving (>= detect.MinSpeedKn)
// in every minute from a to b.
func controlGap(truth map[int64]presence.Fix, a, b ais.Position) bool {
	for m := a.Time.Unix() / 60; m <= b.Time.Unix()/60; m++ {
		f, ok := truth[m]
		if !ok || f.SpeedKn < detect.MinSpeedKn {
			return false
		}
	}
	return true
}

// controlSteps: minutes after a's fix that the ship is silent before b arrives.
func controlSteps(a, b ais.Position) int {
	n := 0
	for k := 1; a.Time.Add(time.Duration(k) * time.Minute).Before(b.Time); k++ {
		n++
	}
	return n
}

// ---- Detection curves with censoring (Kaplan–Meier) ----

// survival holds one rule's results: for each injection, the minute it was
// detected, or (if undetected) the last minute we watched it.
type survival struct {
	times    []int
	detected []bool
}

func (s *survival) add(detectedAt, watched int) {
	if detectedAt != notDetected {
		s.times, s.detected = append(s.times, detectedAt), append(s.detected, true)
		return
	}
	if watched == 0 {
		return // never watched at all: carries no information
	}
	s.times, s.detected = append(s.times, watched-1), append(s.detected, false)
}

// curve returns S(t), the Kaplan–Meier chance of NOT being detected by minute t,
// for t = 0..watchSteps-1.
func (s *survival) curve() []float64 {
	out := make([]float64, watchSteps)
	surv := 1.0
	for t := range out {
		atRisk, events := 0, 0
		for i, ti := range s.times {
			if ti >= t {
				atRisk++
				if ti == t && s.detected[i] {
					events++
				}
			}
		}
		if atRisk > 0 {
			surv *= 1 - float64(events)/float64(atRisk)
		}
		out[t] = surv
	}
	return out
}

// within: detection rate by minute x, and how many injections inform it
// (detected by x, or still under watch at x). ok is false when nothing was
// under watch at x and not everyone had been detected: the rate would be an
// extrapolation.
func (s *survival) within(x int) (rate float64, n int, ok bool) {
	atRisk := 0
	for i, ti := range s.times {
		switch {
		case s.detected[i] && ti <= x:
			n++
		case ti >= x:
			n++
			atRisk++
		}
	}
	if len(s.times) == 0 {
		return 0, 0, false
	}
	surv := s.curve()[x]
	if atRisk == 0 && surv > 0 {
		return 0, n, false
	}
	return 1 - surv, n, true
}

// atRisk: injections still under watch, undetected, at minute x. The
// Kaplan–Meier estimate at x rests on these; when few, it is fragile.
func (s *survival) atRisk(x int) int {
	n := 0
	for _, ti := range s.times {
		if ti >= x {
			n++
		}
	}
	return n
}

// median: first minute by which half the injections are detected (ok = false if never reached).
func (s *survival) median() (int, bool) {
	for t, v := range s.curve() {
		if v <= 0.5 {
			return t, true
		}
	}
	return 0, false
}
