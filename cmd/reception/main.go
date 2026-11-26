package main

import (
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"sort"
	"time"

	h3 "github.com/uber/h3-go/v4"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/grid"
	"github.com/gulsherassad/darkwater/internal/presence"
	"github.com/gulsherassad/darkwater/internal/reception"
	"github.com/gulsherassad/darkwater/internal/replay"
)

const (
	priorStrength = 20.0
	minCellData   = 30 // ship-minutes before a cell counts in the spread stats
	maxInterpMin  = presence.MaxInterpMin
)

var naiveMinutes = []int{5, 10, 15, 20, 30, 60, 90}
var alphas = []float64{0.05, 0.01, 0.001}

type key = presence.Key

type gap struct {
	minutes int
	logP    float64
}

func percentile(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	return s[int(p*float64(len(s)-1))]
}

// minutesToFlag: how long a ship must be silent in a cell with hearing
// chance p before the model flags it at level alpha.
func minutesToFlag(p, alpha float64) float64 {
	return math.Ceil(math.Log(alpha) / math.Log(1-p))
}

func main() {
	outPath := flag.String("out", "", "where to save the model fitted on all ships (required; the live server reads data/grid/reception-res6.csv)")
	comparePath := flag.String("compare", "", "optional: a saved model (e.g. another day's) to compare cell by cell and on this day's held-out ships")
	flag.Parse()
	if *outPath == "" || flag.NArg() < 2 {
		fmt.Fprintln(os.Stderr, "usage: go run ./cmd/reception -out model.csv [-compare other.csv] <dma.csv> <recording.jsonl>...")
		os.Exit(2)
	}
	args := flag.Args()

	// 1) Feed: which ships it heard in which minute, and which minutes it was alive
	heard := map[key]bool{}
	alive := map[int64]bool{}
	var firstAlive, lastAlive int64 = math.MaxInt64, 0
	for _, path := range args[1:] {
		_, err := replay.ReadFile(path, func(p ais.Position) {
			if !grid.InDenmark(p) {
				return
			}
			m := p.Time.Unix() / 60
			heard[key{MMSI: p.MMSI, Minute: m}] = true
			alive[m] = true
			firstAlive = min(firstAlive, m)
			lastAlive = max(lastAlive, m)
		})
		if err != nil {
			log.Fatal(err)
		}
	}

	// 2) DMA: one fix per ship per minute, around the feed's alive period
	fixes, err := presence.LoadDMA(args[0], firstAlive-maxInterpMin, lastAlive+maxInterpMin)
	if err != nil {
		log.Fatal(err)
	}

	// 3) Presence: DMA's own fixes, plus interpolated minutes inside short DMA gaps
	present := map[key]h3.Cell{}
	observed, interpolated := 0, 0
	add := func(mmsi, m int64, lat, lon float64, isFix bool) {
		if !alive[m] {
			return // feed wasn't recording: silence here says nothing
		}
		present[key{MMSI: mmsi, Minute: m}] = grid.CellOf(ais.Position{Lat: lat, Lon: lon})
		if isFix {
			observed++
		} else {
			interpolated++
		}
	}
	presence.Walk(fixes, func(mmsi int64, f presence.Fix, observed bool) {
		add(mmsi, f.Minute, f.Lat, f.Lon, observed)
	})

	// 4) Fit on one random half of ships; keep counts for all ships for the saved model
	fitCounts := map[h3.Cell]reception.Counts{}
	allCounts := map[h3.Cell]reception.Counts{}
	evalShips := map[int64][]int64{} // other half -> minutes present
	fitMinutes := 0
	for k, c := range present {
		h := 0
		if heard[k] {
			h = 1
		}
		a := allCounts[c]
		a.Present++
		a.Heard += h
		allCounts[c] = a

		if presence.InFitSet(k.MMSI) {
			fc := fitCounts[c]
			fc.Present++
			fc.Heard += h
			fitCounts[c] = fc
			fitMinutes++
		} else {
			evalShips[k.MMSI] = append(evalShips[k.MMSI], k.Minute)
		}
	}
	model := reception.Fit(fitCounts, priorStrength)

	// 5) Find feed gaps on eval ships, while DMA confirms they were still there
	var other *reception.Model
	if *comparePath != "" {
		if other, err = reception.Load(*comparePath, priorStrength); err != nil {
			log.Fatal(err)
		}
	}
	var gaps, otherGaps []gap
	evalMinutes := 0
	evalKnown, evalKnownOther := 0, 0 // eval ship-minutes in cells each model can judge
	for mmsi, minutes := range evalShips {
		sort.Slice(minutes, func(i, j int) bool { return minutes[i] < minutes[j] })
		evalMinutes += len(minutes)
		for _, m := range minutes {
			c := present[key{MMSI: mmsi, Minute: m}]
			if model.Data(c).Present >= minCellData {
				evalKnown++
			}
			if other != nil && other.Data(c).Present >= minCellData {
				evalKnownOther++
			}
		}

		afterHeard := false // only count gaps that start after a heard minute
		var silent []h3.Cell
		var prev int64 = -1
		for _, m := range minutes {
			if prev >= 0 && m != prev+1 {
				afterHeard, silent = false, nil // lost the ship: can't judge this stretch
			}
			k := key{MMSI: mmsi, Minute: m}
			if heard[k] {
				if afterHeard && len(silent) > 0 {
					gaps = append(gaps, gap{len(silent), model.SilenceLogProb(silent)})
					if other != nil {
						otherGaps = append(otherGaps, gap{len(silent), other.SilenceLogProb(silent)})
					}
				}
				afterHeard, silent = true, nil
			} else if afterHeard {
				silent = append(silent, present[k])
			}
			prev = m
		}
	}

	// 6) Report
	run, longest := 0, 0
	var longestEnd int64
	for m := firstAlive; m <= lastAlive; m++ {
		if alive[m] {
			run++
			if run > longest {
				longest, longestEnd = run, m
			}
		} else {
			run = 0
		}
	}
	fmt.Printf("feed alive: %d minutes (%s → %s UTC); longest unbroken stretch %d min, ending %s\n", len(alive),
		hhmm(firstAlive), hhmm(lastAlive), longest, hhmm(longestEnd))
	fmt.Printf("ship-minutes present: %d (%d observed by DMA, %d interpolated across DMA gaps ≤ %d min)\n",
		len(present), observed, interpolated, maxInterpMin)
	fmt.Printf("split: fit %d, eval %d\n", fitMinutes, evalMinutes)
	fmt.Printf("overall chance the feed hears a present ship in a given minute: %.1f%% (≈ 1 message every %.1f min)\n",
		100*model.Global, 1/model.Global)

	var probs []float64
	for c, cnt := range fitCounts {
		if cnt.Present >= minCellData {
			probs = append(probs, model.Prob(c))
		}
	}
	fmt.Printf("\nsilent minutes needed before the model flags (%d cells with ≥ %d ship-minutes):\n", len(probs), minCellData)
	fmt.Printf("  %-17s %8s", "coverage", "hearing")
	for _, a := range alphas {
		fmt.Printf("  α=%-6g", a)
	}
	fmt.Println()
	for _, q := range []struct {
		label string
		p     float64
	}{{"poor (10th pct)", 0.1}, {"typical (median)", 0.5}, {"good (90th pct)", 0.9}} {
		p := percentile(probs, q.p)
		fmt.Printf("  %-17s %7.1f%%", q.label, 100*p)
		for _, a := range alphas {
			fmt.Printf("  %5.0f min", minutesToFlag(p, a))
		}
		fmt.Println()
	}

	hours := float64(evalMinutes) / 60
	fmt.Printf("\nFALSE ALARMS on eval ships (DMA confirms all were still present)\n")
	fmt.Printf("%d feed gaps over %.0f ship-hours\n\n", len(gaps), hours)
	fmt.Printf("  %-34s %8s %12s\n", "rule", "alarms", "per 100 h")
	for _, n := range naiveMinutes {
		c := 0
		for _, g := range gaps {
			if g.minutes >= n {
				c++
			}
		}
		fmt.Printf("  %-34s %8d %12.1f\n", fmt.Sprintf("naive: silent ≥ %d min", n), c, 100*float64(c)/hours)
	}
	modelRows := func(label string, gs []gap) {
		for _, a := range alphas {
			c := 0
			for _, g := range gs {
				if g.logP < math.Log(a) {
					c++
				}
			}
			fmt.Printf("  %-34s %8d %12.1f\n", fmt.Sprintf("%s: α = %g", label, a), c, 100*float64(c)/hours)
		}
	}
	modelRows("reception model", gaps)
	fmt.Printf("\neval ship-minutes in cells with ≥ %d ship-minutes (judgeable): %.1f%%\n", minCellData, 100*float64(evalKnown)/float64(evalMinutes))

	if other != nil {
		fmt.Printf("\nCOMPARISON with %s (overall hearing %.1f%%/min)\n", *comparePath, 100*other.Global)
		fmt.Printf("same eval gaps, scored with the other model:\n")
		modelRows("other model", otherGaps)
		fmt.Printf("eval ship-minutes judgeable by the other model: %.1f%%\n", 100*float64(evalKnownOther)/float64(evalMinutes))
		compareCells(reception.Fit(allCounts, priorStrength), other)
	}

	// 7) Save the model fitted on ALL ships, for the live detector
	if err := reception.Fit(allCounts, priorStrength).Save(*outPath); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("\nsaved model (all ships) → %s\n", *outPath)
}

func hhmm(minute int64) string { return time.Unix(minute*60, 0).UTC().Format("15:04") }

// compareCells: how different are per-cell hearing chances between this day
// (all ships) and the other model, for cells with enough data in both?
func compareCells(day, other *reception.Model) {
	for _, minData := range []int{minCellData, 300} {
		var a, b, absDiff, logRatio []float64
		within2, z3 := 0, 0
		for _, c := range day.Cells() {
			da, db := day.Data(c), other.Data(c)
			if da.Present < minData || db.Present < minData {
				continue
			}
			pa := float64(da.Heard) / float64(da.Present)
			pb := float64(db.Heard) / float64(db.Present)
			a, b = append(a, pa), append(b, pb)
			absDiff = append(absDiff, math.Abs(pa-pb))
			// smoothed probabilities, so cells heard 0 times don't give infinite ratios
			r := math.Log(day.Prob(c) / other.Prob(c))
			logRatio = append(logRatio, r)
			if math.Abs(r) <= math.Log(2) {
				within2++
			}
			// two-proportion z: treats minutes as independent, so it overstates significance
			pool := float64(da.Heard+db.Heard) / float64(da.Present+db.Present)
			se := math.Sqrt(pool * (1 - pool) * (1/float64(da.Present) + 1/float64(db.Present)))
			if se > 0 && math.Abs(pa-pb)/se > 3 {
				z3++
			}
		}
		n := len(a)
		if n < 3 {
			fmt.Printf("\ncells with ≥ %d ship-minutes on both days: %d (too few to compare)\n", minData, n)
			continue
		}
		fmt.Printf("\ncells with ≥ %d ship-minutes on both days: %d\n", minData, n)
		fmt.Printf("  raw hearing rate: Pearson r = %.2f, Spearman ρ = %.2f\n", pearson(a, b), pearson(ranks(a), ranks(b)))
		fmt.Printf("  |difference|: median %.1f pp, 90th pct %.1f pp\n", 100*percentile(absDiff, 0.5), 100*percentile(absDiff, 0.9))
		fmt.Printf("  this day / other (smoothed): median ×%.2f, 10th–90th pct ×%.2f–×%.2f\n",
			math.Exp(percentile(logRatio, 0.5)), math.Exp(percentile(logRatio, 0.1)), math.Exp(percentile(logRatio, 0.9)))
		fmt.Printf("  within a factor of 2: %.0f%%; |z| > 3 (binomial, ignores within-ship correlation): %.0f%%\n",
			100*float64(within2)/float64(n), 100*float64(z3)/float64(n))
	}
}

func pearson(x, y []float64) float64 {
	n := float64(len(x))
	var mx, my float64
	for i := range x {
		mx, my = mx+x[i]/n, my+y[i]/n
	}
	var sxy, sxx, syy float64
	for i := range x {
		sxy += (x[i] - mx) * (y[i] - my)
		sxx += (x[i] - mx) * (x[i] - mx)
		syy += (y[i] - my) * (y[i] - my)
	}
	return sxy / math.Sqrt(sxx*syy)
}

// ranks: average ranks (ties share the mean rank), for Spearman.
func ranks(x []float64) []float64 {
	idx := make([]int, len(x))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(i, j int) bool { return x[idx[i]] < x[idx[j]] })
	r := make([]float64, len(x))
	for i := 0; i < len(idx); {
		j := i
		for j+1 < len(idx) && x[idx[j+1]] == x[idx[i]] {
			j++
		}
		for k := i; k <= j; k++ {
			r[idx[k]] = float64(i+j) / 2
		}
		i = j + 1
	}
	return r
}
