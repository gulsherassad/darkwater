package detect

import (
	"math"
	"time"

	h3 "github.com/uber/h3-go/v4"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/geo"
	"github.com/gulsherassad/darkwater/internal/grid"
	"github.com/gulsherassad/darkwater/internal/reception"
)

const (
	MinSpeedKn     = 1.0           // slower ships (in port, at anchor) aren't judged
	MaxSilence     = 6 * time.Hour // beyond this the projection is meaningless
	MinCellData    = 30            // ship-minutes needed before we trust a cell's reception
	MaxFeedDownMin = 5             // longer feed outages during a silence: don't judge

	// Fallback timer, for silences the reception model can't see (unknown
	// cells): flag a moving ship after this many live minutes of silence...
	DefaultFallbackMinutes = 90
	// ...if the model judged less than this share of those minutes. When the
	// model judged most of the silence and didn't flag it, reception there is
	// poor enough to explain it: overriding that would bring back the naive
	// timer's false alarms exactly where the model is meant to prevent them.
	FallbackMaxJudgedShare = 0.5
)

// FeedAlive reports whether our feed was receiving anything in a given
// minute (Unix seconds / 60). nil means "always alive".
type FeedAlive func(minute int64) bool

// GapResult describes how unusual a ship's current silence is.
type GapResult struct {
	SilentMinutes   int     // minutes since the last report
	FeedDownMinutes int     // of those, minutes our own feed was down
	JudgedMinutes   int     // minutes spent in cells where we know the reception
	LogP            float64 // log chance of this much silence (0 = nothing judged)
}

// Prob is the chance of this silence happening by bad reception alone.
func (r GapResult) Prob() float64 { return math.Exp(r.LogP) }

// Suspicious: silence this long would happen less than alpha of the time.
func (r GapResult) Suspicious(alpha float64) bool { return r.LogP < math.Log(alpha) }

// ScoreGap judges a ship that has been silent since `last`, as of `now`.
func ScoreGap(m *reception.Model, last ais.Position, now time.Time, alive FeedAlive) GapResult {
	silent := now.Sub(last.Time)
	if silent > MaxSilence {
		silent = MaxSilence
	}
	minutes := int(silent / time.Minute)
	res := GapResult{SilentMinutes: minutes}
	if last.SpeedKn < MinSpeedKn {
		return res // stationary or unknown speed: don't judge
	}

	var cells []h3.Cell
	for i := 1; i <= minutes; i++ {
		minute := last.Time.Add(time.Duration(i)*time.Minute).Unix() / 60
		if alive != nil && !alive(minute) {
			res.FeedDownMinutes++
			continue // our feed wasn't listening: not the ship's fault
		}
		lat, lon := Project(last, float64(i))
		p := ais.Position{Lat: lat, Lon: lon}
		if !grid.InDenmark(p) {
			continue // outside the study area: no evidence
		}
		c := grid.CellOf(p)
		if m.Data(c).Present < MinCellData {
			continue // not enough data about reception here
		}
		cells = append(cells, c)
	}

	if res.FeedDownMinutes > MaxFeedDownMin {
		return res // we lost track during a feed outage: can't judge
	}
	res.JudgedMinutes = len(cells)
	res.LogP = m.SilenceLogProb(cells)
	return res
}

// LiveMinutes counts the minutes of a silence (capped at MaxSilence, as in
// ScoreGap) in which the feed could have heard the ship: our feed was alive
// and the ship's projected position was inside the study area (the feed's
// bounding box). Ships that sail out of the box don't accumulate silence.
func LiveMinutes(last ais.Position, now time.Time, alive FeedAlive) int {
	minutes := int(min(now.Sub(last.Time), MaxSilence) / time.Minute)
	n := 0
	for i := 1; i <= minutes; i++ {
		if alive != nil && !alive(last.Time.Add(time.Duration(i)*time.Minute).Unix()/60) {
			continue
		}
		lat, lon := Project(last, float64(i))
		if grid.InDenmark(ais.Position{Lat: lat, Lon: lon}) {
			n++
		}
	}
	return n
}

// FeedDownMinutes counts the minutes of a silence (capped at MaxSilence) in
// which our feed was down — the same count ScoreGap makes for moving ships.
func FeedDownMinutes(last ais.Position, now time.Time, alive FeedAlive) int {
	if alive == nil {
		return 0
	}
	minutes := int(min(now.Sub(last.Time), MaxSilence) / time.Minute)
	down := 0
	for i := 1; i <= minutes; i++ {
		if !alive(last.Time.Add(time.Duration(i)*time.Minute).Unix() / 60) {
			down++
		}
	}
	return down
}

// TimerLevel is the timer detector: a ship moving (>= MinSpeedKn) at its last
// fix is flagged at watch after watchMin live minutes of silence and at alert
// after alertMin (live minutes as in LiveMinutes: feed alive, projected
// position inside the feed area, capped at MaxSilence). Silences spanning more
// than MaxFeedDownMin minutes of feed outage aren't judged, as in ScoreGap.
// judged is false when the ship isn't judged at all; level is "" when it is
// judged but not (yet) flagged.
func TimerLevel(last ais.Position, now time.Time, alive FeedAlive, watchMin, alertMin int) (level string, live int, judged bool) {
	if last.SpeedKn < MinSpeedKn || FeedDownMinutes(last, now, alive) > MaxFeedDownMin {
		return "", 0, false
	}
	live = LiveMinutes(last, now, alive)
	switch {
	case live >= alertMin:
		level = LevelAlert
	case live >= watchMin:
		level = LevelWatch
	}
	return level, live, true
}

// Coverage tiers of the cell a ship was last heard in
const (
	TierGood    = "good"
	TierMedium  = "medium"
	TierPoor    = "poor"
	TierUnknown = "unknown" // < MinCellData ship-minutes, or no reception model
)

// tierRank orders alerts: silence in good coverage is the most surprising.
var tierRank = map[string]int{TierGood: 0, TierMedium: 1, TierPoor: 2, TierUnknown: 3}

// CoverageTier: the tier of the cell p is in, using cut points from
// reception.Model.TierCuts(MinCellData). m may be nil (→ unknown).
func CoverageTier(m *reception.Model, p ais.Position, lo, hi float64) string {
	if m == nil {
		return TierUnknown
	}
	c := grid.CellOf(p)
	if m.Data(c).Present < MinCellData {
		return TierUnknown
	}
	switch prob := m.Prob(c); {
	case prob < lo:
		return TierPoor
	case prob < hi:
		return TierMedium
	}
	return TierGood
}

// Timeout is the fallback timer. r is ScoreGap's result for the same ship and
// time. It fires when the ship was moving at its last fix, the feed-outage rule
// allows a judgement (as for the model), it has been silent for at least
// fallbackMin live minutes (LiveMinutes), and the model judged less than
// FallbackMaxJudgedShare of them. fallbackMin <= 0 disables it.
func Timeout(r GapResult, last ais.Position, now time.Time, alive FeedAlive, fallbackMin int) bool {
	if fallbackMin <= 0 || last.SpeedKn < MinSpeedKn || r.FeedDownMinutes > MaxFeedDownMin {
		return false
	}
	if r.SilentMinutes-r.FeedDownMinutes < fallbackMin {
		return false // can't reach the threshold: skip the projection
	}
	live := LiveMinutes(last, now, alive)
	return live >= fallbackMin && float64(r.JudgedMinutes) < FallbackMaxJudgedShare*float64(live)
}

// Project: where the ship probably is after `minutes`, by dead reckoning.
func Project(last ais.Position, minutes float64) (float64, float64) {
	if last.SpeedKn < 0 || last.CourseDeg < 0 {
		return last.Lat, last.Lon
	}
	km := last.SpeedKn * 1.852 * minutes / 60
	return geo.Destination(last.Lat, last.Lon, last.CourseDeg, km)
}
