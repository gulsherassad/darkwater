// Package gapmodel is an empirical alternative to the reception model's
// "independent chance of hearing each minute" assumption. The live feed's
// silences are bursty (AISStream throttles per ship), so instead of
// multiplying per-minute chances it learns, from real feed gaps on ships DMA
// confirms were present and moving, how long such silences last:
//
//	S_g(t) = P(a confirmed-present moving ship stays silent for at least t live minutes)
//
// per group g (reception tier at the last fix × the ship's own recent
// reporting rate), by Kaplan–Meier with censoring. A silent ship is flagged
// when S_g(t) < alpha at its current silent live minutes t.
//
// Live minutes are counted exactly like detect.LiveMinutes (feed alive and the
// projected position inside the feed area, capped at detect.MaxSilence), and
// the same "moving at last fix" and feed-outage rules apply as in detect.ScoreGap.
package gapmodel

import (
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/detect"
	"github.com/gulsherassad/darkwater/internal/grid"
	"github.com/gulsherassad/darkwater/internal/presence"
	"github.com/gulsherassad/darkwater/internal/reception"
)

// MaxT: curves run t = 0..MaxT live minutes (detect.MaxSilence).
const MaxT = int(detect.MaxSilence / time.Minute)

// HistoryGaps: how many of the ship's previous feed gaps set its reporting rate.
const HistoryGaps = 5

// Reception tiers (cell hearing chance at the last fix) and reporting-rate buckets.
var (
	Tiers = []string{"poor", "medium", "good", "unknown"}
	Rates = []string{"<3", "3-6", "6-12", ">=12", "none"}
)

// Group is one cell of the model: reception tier × reporting-rate bucket.
type Group struct{ Tier, Rate string }

func (g Group) String() string { return g.Tier + "/" + g.Rate }

// Gap is one training silence.
type Gap struct {
	Prob     float64 // reception model's hearing chance in the cell of the last fix
	Known    bool    // that cell has >= detect.MinCellData ship-minutes
	History  float64 // median of the ship's previous feed gaps, minutes; < 0 = no history
	Minutes  int     // silent live minutes observed
	Censored bool    // true: still silent when observation stopped; false: heard again
	Cause    string  // why a censored gap stopped: Outage, EndOfData, NotMoving, Cap
}

// Censoring causes
const (
	Outage    = "feed outage"
	EndOfData = "end of data"
	NotMoving = "DMA: not present+moving"
	Cap       = "MaxSilence cap"
)

// Model holds one survival curve per group and a pooled one.
type Model struct {
	Strength       float64 // shrinkage: pseudo-ships at risk pulling each group's hazard to the pooled one
	TierLo, TierHi float64 // reception tier cut points (terciles of training gaps in known cells)
	Pooled         []float64
	Groups         map[Group][]float64
	// Diagnostics (not needed for scoring; saved for reference)
	N, Events map[Group]int
}

// RateOf buckets a ship's median recent feed gap (minutes; < 0 = none).
func RateOf(history float64) string {
	switch {
	case history < 0:
		return "none"
	case history < 3:
		return "<3"
	case history < 6:
		return "3-6"
	case history < 12:
		return "6-12"
	}
	return ">=12"
}

// TierOf: reception tier for a cell with hearing chance prob.
func (m *Model) TierOf(prob float64, known bool) string {
	switch {
	case !known:
		return "unknown"
	case prob < m.TierLo:
		return "poor"
	case prob < m.TierHi:
		return "medium"
	}
	return "good"
}

func (m *Model) GroupOf(prob float64, known bool, history float64) Group {
	return Group{m.TierOf(prob, known), RateOf(history)}
}

// Score: chance a confirmed-present ship in group g stays silent >= t live minutes.
func (m *Model) Score(g Group, t int) float64 { return at(m.Groups[g], t) }

// ScorePooled: the same, ignoring groups (≈ the naive timer in this framework).
func (m *Model) ScorePooled(t int) float64 { return at(m.Pooled, t) }

func at(s []float64, t int) float64 {
	if len(s) == 0 {
		return 1
	}
	return s[min(max(t, 0), len(s)-1)]
}

// FlagAt: the first t with S(t) < alpha — how long a silence must last before
// a curve flags it — or -1 if never (within MaxT).
func FlagAt(s []float64, alpha float64) int {
	for t, v := range s {
		if v < alpha {
			return t
		}
	}
	return -1
}

// Quantile: the first t with S(t) <= 1-q (e.g. q = 0.9 → 90th percentile
// silence), or -1 if the curve never gets there.
func Quantile(s []float64, q float64) int {
	for t, v := range s {
		if v <= 1-q {
			return t
		}
	}
	return -1
}

// Silence is what the detector would know about a ship last heard at `last`,
// as of now: its silent live minutes, and whether it may be judged at all
// (moving at the last fix; feed down for at most detect.MaxFeedDownMin of the
// silence) — the same rules as detect.ScoreGap.
func Silence(last ais.Position, now time.Time, alive detect.FeedAlive) (t int, ok bool) {
	if last.SpeedKn < detect.MinSpeedKn {
		return 0, false
	}
	minutes := int(min(now.Sub(last.Time), detect.MaxSilence) / time.Minute)
	down := 0
	for i := 1; i <= minutes; i++ {
		if alive != nil && !alive(last.Time.Add(time.Duration(i)*time.Minute).Unix()/60) {
			down++
		}
	}
	if down > detect.MaxFeedDownMin {
		return 0, false
	}
	return detect.LiveMinutes(last, now, alive), true
}

// ---- Fitting ----

// counts: at risk n(t) and events d(t) for t = 0..MaxT. A gap observed for L
// minutes is at risk at t = 0..L; if it ended (heard again) it is an event at L.
func counts(gaps []Gap) (n, d []float64) {
	n, d = make([]float64, MaxT+1), make([]float64, MaxT+1)
	for _, g := range gaps {
		l := min(g.Minutes, MaxT)
		for t := 0; t <= l; t++ {
			n[t]++
		}
		if !g.Censored {
			d[l]++
		}
	}
	return n, d
}

// curve turns at-risk/event counts into S(t) = P(silent >= t), shrinking each
// minute's hazard toward prior (nil = plain Kaplan–Meier):
//
//	h(t) = (d(t) + k·prior(t)) / (n(t) + k),  S(0) = 1,  S(t+1) = S(t)·(1 − h(t))
//
// With lots of data at t the group's own hazard dominates; where few of its
// gaps are still at risk (the tail, or a small group) it follows the prior.
// A minute with nobody at risk and no prior has hazard 0 (the curve stays flat).
func curve(n, d, prior []float64, k float64) []float64 {
	s := make([]float64, MaxT+1)
	s[0] = 1
	for t := 0; t < MaxT; t++ {
		h := 0.0
		switch {
		case prior != nil && n[t]+k > 0:
			h = (d[t] + k*prior[t]) / (n[t] + k)
		case n[t] > 0:
			h = d[t] / n[t]
		}
		s[t+1] = s[t] * (1 - h)
	}
	return s
}

func hazard(n, d []float64) []float64 {
	h := make([]float64, len(n))
	for t := range n {
		if n[t] > 0 {
			h[t] = d[t] / n[t]
		}
	}
	return h
}

// KM is the plain Kaplan–Meier S(t) = P(silent >= t) of a set of gaps.
func KM(gaps []Gap) []float64 {
	n, d := counts(gaps)
	return curve(n, d, nil, 0)
}

// Fit builds the model. strength is the shrinkage k (pseudo-ships at risk).
func Fit(gaps []Gap, strength float64) *Model {
	var probs []float64
	for _, g := range gaps {
		if g.Known {
			probs = append(probs, g.Prob)
		}
	}
	sort.Float64s(probs)
	m := &Model{Strength: strength, Groups: map[Group][]float64{}, N: map[Group]int{}, Events: map[Group]int{}}
	if len(probs) > 0 {
		m.TierLo, m.TierHi = probs[len(probs)/3], probs[2*len(probs)/3]
	}

	pn, pd := counts(gaps)
	m.Pooled = curve(pn, pd, nil, 0)
	prior := hazard(pn, pd)

	byGroup := map[Group][]Gap{}
	for _, g := range gaps {
		grp := m.GroupOf(g.Prob, g.Known, g.History)
		byGroup[grp] = append(byGroup[grp], g)
	}
	for _, tier := range Tiers {
		for _, rate := range Rates {
			grp := Group{tier, rate}
			gs := byGroup[grp]
			n, d := counts(gs)
			m.Groups[grp] = curve(n, d, prior, strength)
			m.N[grp] = len(gs)
			for _, g := range gs {
				if !g.Censored {
					m.Events[grp]++
				}
			}
		}
	}
	return m
}

// ---- Extracting training gaps ----

// HistoryMedian: median of the ship's last up to HistoryGaps feed gaps ending
// at or before fixes[j] (minutes), skipping gaps that span a feed outage
// (> detect.MaxFeedDownMin down minutes). -1 if there are none.
func HistoryMedian(fixes []ais.Position, j int, alive detect.FeedAlive) float64 {
	var gs []float64
	for k := j; k >= 1 && len(gs) < HistoryGaps; k-- {
		a, b := fixes[k-1], fixes[k]
		down := 0
		for m := a.Time.Unix()/60 + 1; m < b.Time.Unix()/60; m++ {
			if alive != nil && !alive(m) {
				down++
			}
		}
		if down > detect.MaxFeedDownMin {
			continue // the feed, not the ship
		}
		gs = append(gs, b.Time.Sub(a.Time).Minutes())
	}
	if len(gs) == 0 {
		return -1
	}
	sort.Float64s(gs)
	if len(gs)%2 == 1 {
		return gs[len(gs)/2]
	}
	return (gs[len(gs)/2-1] + gs[len(gs)/2]) / 2
}

// Observe follows one feed silence starting at last fix a until the next fix
// at `next` (zero time = never heard again), minute by minute, counting live
// minutes as detect.LiveMinutes does. It stops early (censored) when the feed
// outage rule trips, past endMinute (end of data), at the MaxSilence cap, or
// when DMA stops showing the ship present and moving (>= detect.MinSpeedKn):
// up to then it is a confirmed feed miss. ok is false if the silence wouldn't
// be judged at all: a slow last fix, or DMA not showing it present and moving
// at a. cause is "" if the ship was heard again, else why it was censored.
func Observe(a ais.Position, next time.Time, truth map[int64]presence.Fix, alive detect.FeedAlive, endMinute int64) (minutes int, cause string, ok bool) {
	if a.SpeedKn < detect.MinSpeedKn {
		return 0, "", false
	}
	if f, present := truth[a.Time.Unix()/60]; !present || f.SpeedKn < detect.MinSpeedKn {
		return 0, "", false
	}
	steps := MaxT + 1 // never heard again: run until something censors it
	if !next.IsZero() {
		steps = int(next.Sub(a.Time) / time.Minute)
	}
	live, down := 0, 0
	for i := 1; i <= steps; i++ {
		if i > MaxT {
			return live, Cap, true // detector's cap
		}
		t := a.Time.Add(time.Duration(i) * time.Minute)
		m := t.Unix() / 60
		if m > endMinute {
			return live, EndOfData, true
		}
		if f, present := truth[m]; !present || f.SpeedKn < detect.MinSpeedKn {
			return live, NotMoving, true // no longer confirmed present and moving
		}
		if alive != nil && !alive(m) {
			if down++; down > detect.MaxFeedDownMin {
				return live, Outage, true // detector stops judging
			}
			continue
		}
		lat, lon := detect.Project(a, float64(i))
		if grid.InDenmark(ais.Position{Lat: lat, Lon: lon}) {
			live++
		}
	}
	return live, "", true
}

// Extract returns every judgeable feed silence of one ship (fixes oldest
// first), labelled with the reception at its last fix and its reporting history.
func Extract(fixes []ais.Position, truth map[int64]presence.Fix, alive detect.FeedAlive, endMinute int64, rec *reception.Model) []Gap {
	var out []Gap
	for j, a := range fixes {
		var next time.Time
		if j+1 < len(fixes) {
			next = fixes[j+1].Time
		}
		mins, cause, ok := Observe(a, next, truth, alive, endMinute)
		if !ok {
			continue
		}
		c := grid.CellOf(a)
		out = append(out, Gap{
			Prob: rec.Prob(c), Known: rec.Data(c).Present >= detect.MinCellData,
			History: HistoryMedian(fixes, j, alive), Minutes: mins, Censored: cause != "", Cause: cause,
		})
	}
	return out
}

// ---- Save / Load ----

// Save writes one row per curve: kind, tier, rate, n, events, then S(0..MaxT).
// The first row holds the parameters. Floats are written exactly.
func (m *Model) Save(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	ff := func(x float64) string { return strconv.FormatFloat(x, 'g', -1, 64) }
	w.Write([]string{"params", ff(m.Strength), ff(m.TierLo), ff(m.TierHi)})
	row := func(kind, tier, rate string, n, ev int, s []float64) {
		r := []string{kind, tier, rate, strconv.Itoa(n), strconv.Itoa(ev)}
		for _, v := range s {
			r = append(r, ff(v))
		}
		w.Write(r)
	}
	total, events := 0, 0
	for _, g := range m.sortedGroups() {
		total += m.N[g]
		events += m.Events[g]
	}
	row("pooled", "", "", total, events, m.Pooled)
	for _, g := range m.sortedGroups() {
		row("group", g.Tier, g.Rate, m.N[g], m.Events[g], m.Groups[g])
	}
	w.Flush()
	return w.Error()
}

func (m *Model) sortedGroups() []Group {
	var gs []Group
	for _, t := range Tiers {
		for _, r := range Rates {
			if _, ok := m.Groups[Group{t, r}]; ok {
				gs = append(gs, Group{t, r})
			}
		}
	}
	return gs
}

func Load(path string) (*Model, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rd := csv.NewReader(f)
	rd.FieldsPerRecord = -1
	rows, err := rd.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(rows) < 2 || rows[0][0] != "params" || len(rows[0]) < 4 {
		return nil, errors.New("gap model file: missing params row")
	}
	m := &Model{Groups: map[Group][]float64{}, N: map[Group]int{}, Events: map[Group]int{}}
	vals := make([]float64, 3)
	for i := range vals {
		if vals[i], err = strconv.ParseFloat(rows[0][i+1], 64); err != nil {
			return nil, fmt.Errorf("params: %w", err)
		}
	}
	m.Strength, m.TierLo, m.TierHi = vals[0], vals[1], vals[2]
	for _, r := range rows[1:] {
		if len(r) < 6 {
			return nil, fmt.Errorf("gap model file: short row %q", r[0])
		}
		s := make([]float64, 0, len(r)-5)
		for _, x := range r[5:] {
			v, err := strconv.ParseFloat(x, 64)
			if err != nil {
				return nil, err
			}
			s = append(s, v)
		}
		n, _ := strconv.Atoi(r[3])
		ev, _ := strconv.Atoi(r[4])
		switch r[0] {
		case "pooled":
			m.Pooled = s
		case "group":
			g := Group{r[1], r[2]}
			m.Groups[g], m.N[g], m.Events[g] = s, n, ev
		}
	}
	if m.Pooled == nil {
		return nil, errors.New("gap model file: no pooled curve")
	}
	return m, nil
}

// ---- Do groups differ? ----

// LogRank: k-sample log-rank chi-square (df = k−1) comparing the plain KM
// curves of the given gap sets. It treats every gap as independent; gaps from
// the same ship are not, so the p-value is optimistic.
func LogRank(sets [][]Gap) (chi2 float64, df int) {
	var ns, ds [][]float64
	for _, s := range sets {
		if len(s) == 0 {
			continue
		}
		n, d := counts(s)
		ns, ds = append(ns, n), append(ds, d)
	}
	k := len(ns)
	if k < 2 {
		return 0, 0
	}
	// O − E and its covariance, for groups 0..k−2
	z := make([]float64, k-1)
	v := make([][]float64, k-1)
	for i := range v {
		v[i] = make([]float64, k-1)
	}
	for t := 0; t <= MaxT; t++ {
		var nt, dt float64
		for g := 0; g < k; g++ {
			nt += ns[g][t]
			dt += ds[g][t]
		}
		if nt < 2 || dt == 0 {
			continue
		}
		for i := 0; i < k-1; i++ {
			z[i] += ds[i][t] - dt*ns[i][t]/nt
			for j := 0; j < k-1; j++ {
				delta := 0.0
				if i == j {
					delta = 1
				}
				v[i][j] += dt * (nt - dt) / (nt - 1) * ns[i][t] / nt * (delta - ns[j][t]/nt)
			}
		}
	}
	x, ok := solve(v, z)
	if !ok {
		return math.NaN(), k - 1
	}
	for i := range z {
		chi2 += z[i] * x[i]
	}
	return chi2, k - 1
}

// solve: Gaussian elimination with partial pivoting.
func solve(a [][]float64, b []float64) ([]float64, bool) {
	n := len(b)
	m := make([][]float64, n)
	for i := range a {
		m[i] = append(append([]float64{}, a[i]...), b[i])
	}
	for c := 0; c < n; c++ {
		p := c
		for r := c + 1; r < n; r++ {
			if math.Abs(m[r][c]) > math.Abs(m[p][c]) {
				p = r
			}
		}
		if math.Abs(m[p][c]) < 1e-12 {
			return nil, false
		}
		m[c], m[p] = m[p], m[c]
		for r := 0; r < n; r++ {
			if r == c {
				continue
			}
			f := m[r][c] / m[c][c]
			for k := c; k <= n; k++ {
				m[r][k] -= f * m[c][k]
			}
		}
	}
	x := make([]float64, n)
	for i := range x {
		x[i] = m[i][n] / m[i][i]
	}
	return x, true
}

// ChiSquareSF: P(X > x) for a chi-square with df degrees of freedom.
func ChiSquareSF(x float64, df int) float64 {
	if x <= 0 {
		return 1
	}
	return 1 - regGammaP(float64(df)/2, x/2)
}

// regGammaP: regularized lower incomplete gamma P(a, x) (series / continued fraction).
func regGammaP(a, x float64) float64 {
	lg, _ := math.Lgamma(a)
	if x < a+1 {
		sum, term := 1/a, 1/a
		for n := 1; n < 500; n++ {
			term *= x / (a + float64(n))
			sum += term
			if term < sum*1e-15 {
				break
			}
		}
		return sum * math.Exp(-x+a*math.Log(x)-lg)
	}
	// continued fraction for Q, Lentz's method
	b := x + 1 - a
	c, d := 1/1e-300, 1/b
	h := d
	for i := 1; i < 500; i++ {
		an := -float64(i) * (float64(i) - a)
		b += 2
		d = an*d + b
		if math.Abs(d) < 1e-300 {
			d = 1e-300
		}
		c = b + an/c
		if math.Abs(c) < 1e-300 {
			c = 1e-300
		}
		d = 1 / d
		del := d * c
		h *= del
		if math.Abs(del-1) < 1e-15 {
			break
		}
	}
	return 1 - math.Exp(-x+a*math.Log(x)-lg)*h
}
