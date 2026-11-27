// Command inject measures how well the dark-ship gap detectors catch ships
// that switch off AIS: it takes real held-out ships, deletes their feed fixes
// after a random moment (synthetic switch-off), and watches each detector
// minute by minute. Real, uninjected feed gaps of the same ships (DMA confirms
// present and moving) are the false-alarm controls. Detectors: the naive
// "silent >= N minutes" timer, the reception model (detect.ScoreGap), the
// fallback timer, and optionally an empirical gap model (gapmodel), grouped
// and pooled.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/detect"
	"github.com/gulsherassad/darkwater/internal/evalday"
	"github.com/gulsherassad/darkwater/internal/gapmodel"
	"github.com/gulsherassad/darkwater/internal/grid"
	"github.com/gulsherassad/darkwater/internal/presence"
	"github.com/gulsherassad/darkwater/internal/reception"
)

const priorStrength = 20.0 // same as the live server

var (
	alphas    = []float64{0.05, 0.01, 0.001}              // reception model
	naive     = []int{15, 20, 30, 45, 60, 90}             // naive timer
	empAlphas = []float64{0.05, 0.02, 0.01, 0.005, 0.001} // empirical gap model
	withinMin = []int{30, 60, 120}
)

// One synthetic switch-off and what the detectors did about it.
type injection struct {
	mmsi, seed int64
	t          time.Time
	prob       float64 // reception: chance per minute the feed hears a ship in the cell at T
	known      bool    // the cell has enough data for the detector to judge it
	group      gapmodel.Group
	out        Outcome
}

// rule is one detector setting: when (minute after the start) it fired.
type rule struct {
	label string
	kind  string // naive, model, fallback, combined, grouped, pooled
	det   func(Outcome) int
	// filled in below
	alarms int
	ships  map[int64]bool // control ships it flagged
	surv   survival
	atT    int
}

func main() {
	seeds := flag.Int("seeds", 5, "switch-off times per ship (seeds 1..N)")
	outPath := flag.String("out", "data/ml/injection.csv", "per-injection results")
	fallbackMin := flag.Int("fallback", detect.DefaultFallbackMinutes, "fallback timer threshold, live silent minutes (0 = off), as the server's -fallback")
	modelPath := flag.String("model", "", "score with this saved reception model instead of refitting on this day's fit-set ships")
	gapPath := flag.String("gapmodel", "", "optional: empirical gap model (cmd/gapmodel); its reception tiers use the -model reception model")
	flag.Parse()
	if flag.NArg() < 2 {
		fmt.Fprintln(os.Stderr, "usage: go run ./cmd/inject [-seeds 5] [-out path] [-fallback 90] [-model saved.csv] [-gapmodel gap.csv] <dma.csv> <recording.jsonl>...")
		os.Exit(2)
	}

	// 1) Feed + DMA truth, from the start of the feed to 2 h past its end
	day, err := evalday.Load(flag.Arg(0), flag.Args()[1:], stayAfterMin)
	if err != nil {
		log.Fatal(err)
	}
	alive, firstMin, endMinute := day.Alive, day.FirstMin, day.EndMinute

	// 2) Reception model fitted on this day's fit-set ships, or loaded
	model := reception.Fit(day.FitCounts, priorStrength)
	modelDesc := "fit-set ships only"
	if *modelPath != "" {
		if model, err = reception.Load(*modelPath, priorStrength); err != nil {
			log.Fatal(err)
		}
		modelDesc = "loaded from " + *modelPath
	}
	var gm *gapmodel.Model
	if *gapPath != "" {
		if gm, err = gapmodel.Load(*gapPath); err != nil {
			log.Fatal(err)
		}
		if *modelPath == "" {
			log.Printf("warning: -gapmodel without -model: tiers use this day's fit-set reception model, not the one the gap model was fitted with")
		}
	}
	groupOf := func(fixes []ais.Position, i int) gapmodel.Group {
		if gm == nil {
			return gapmodel.Group{}
		}
		c := grid.CellOf(fixes[i])
		return gm.GroupOf(model.Prob(c), model.Data(c).Present >= detect.MinCellData, gapmodel.HistoryMedian(fixes, i, alive))
	}
	scorers := func(g gapmodel.Group) []EmpScorer {
		if gm == nil {
			return nil
		}
		return []EmpScorer{
			func(t int) float64 { return gm.Score(g, t) },
			func(t int) float64 { return gm.ScorePooled(t) },
		}
	}

	var ships []int64 // held-out ships with DMA truth
	for mmsi := range day.Truth {
		if !presence.InFitSet(mmsi) {
			ships = append(ships, mmsi)
		}
	}
	sort.Slice(ships, func(i, j int) bool { return ships[i] < ships[j] })

	// 3) Injections
	var injs []injection
	eligible := 0
	for _, mmsi := range ships {
		fixes := day.Feed[mmsi]
		cands := candidates(day.Truth[mmsi], fixes, alive, firstMin, endMinute)
		if len(cands) == 0 {
			continue
		}
		eligible++
		for seed := int64(1); seed <= int64(*seeds); seed++ {
			m := pick(cands, seed, mmsi)
			t := time.Unix(m*60, 0).UTC()
			i := lastIndexAtOrBefore(fixes, t) // candidates guarantee one exists
			last := fixes[i]
			f := day.Truth[mmsi][m]
			cell := grid.CellOf(ais.Position{Lat: f.Lat, Lon: f.Lon})
			g := groupOf(fixes, i)
			injs = append(injs, injection{
				mmsi: mmsi, seed: seed, t: t,
				prob: model.Prob(cell), known: model.Data(cell).Present >= detect.MinCellData, group: g,
				out: Watch(model, last, t, watchSteps, alive, endMinute, alphas, naive, *fallbackMin, scorers(g), empAlphas),
			})
		}
	}

	// 4) Rules
	var rules []*rule
	add := func(label, kind string, det func(Outcome) int) {
		rules = append(rules, &rule{label: label, kind: kind, det: det, ships: map[int64]bool{}})
	}
	for k, n := range naive {
		add(fmt.Sprintf("naive ≥ %d min", n), "naive", func(o Outcome) int { return o.Naive[k] })
	}
	for k, a := range alphas {
		add(fmt.Sprintf("reception α=%g", a), "model", func(o Outcome) int { return o.Alpha[k] })
	}
	if *fallbackMin > 0 {
		add(fmt.Sprintf("fallback %d", *fallbackMin), "fallback", func(o Outcome) int { return o.Fallback })
		for k, a := range alphas {
			add(fmt.Sprintf("rec α=%g+fb%d", a, *fallbackMin), "combined", func(o Outcome) int { return firstOf(o.Alpha[k], o.Fallback) })
		}
	}
	if gm != nil {
		for k, a := range empAlphas {
			add(fmt.Sprintf("gap grouped α=%g", a), "grouped", func(o Outcome) int { return o.Emp[0][k] })
		}
		for k, a := range empAlphas {
			add(fmt.Sprintf("gap pooled α=%g", a), "pooled", func(o Outcome) int { return o.Emp[1][k] })
		}
	}
	find := func(label string) *rule {
		for _, r := range rules {
			if r.label == label {
				return r
			}
		}
		return nil
	}

	// 5) Controls: real gaps of the same held-out ships, DMA confirms present and moving
	ctlGaps, ctlShips, ctlMinutes := 0, 0, 0
	for _, mmsi := range ships {
		fs := day.Feed[mmsi]
		used := false
		for i := 0; i+1 < len(fs); i++ {
			a, b := fs[i], fs[i+1]
			if !controlGap(day.Truth[mmsi], a, b) {
				continue
			}
			o := Watch(model, a, a.Time.Add(time.Minute), controlSteps(a, b), alive, endMinute, alphas, naive, *fallbackMin,
				scorers(groupOf(fs, i)), empAlphas)
			ctlGaps++
			ctlMinutes += o.Watched
			used = true
			for _, r := range rules {
				if r.det(o) != notDetected {
					r.alarms++
					r.ships[mmsi] = true
				}
			}
		}
		if used {
			ctlShips++
		}
	}
	ctlHours := float64(ctlMinutes) / 60
	perHundred := func(n int) float64 { return 100 * float64(n) / ctlHours }

	for _, r := range rules {
		for _, in := range injs {
			d := r.det(in.out)
			r.surv.add(d, in.out.Watched)
			if d == 0 {
				r.atT++
			}
		}
	}

	// 6) Report
	censored, outage, full := 0, 0, 0
	for _, in := range injs {
		switch {
		case in.out.Outage:
			outage++
		case in.out.Censored:
			censored++
		case in.out.Watched == watchSteps:
			full++
		}
	}
	run, window, windowStart := feedStretches(alive, firstMin, endMinute, detect.MaxFeedDownMin)
	fmt.Printf("feed: %s → %s UTC, %d alive minutes\n",
		time.Unix(firstMin*60, 0).UTC().Format("2006-01-02 15:04"), time.Unix(endMinute*60, 0).UTC().Format("15:04"), day.AliveMinutes)
	fmt.Printf("longest feed stretch: %d min unbroken; %d min with ≤ %d down minutes (from %s UTC) = the longest watch possible\n",
		run, window, detect.MaxFeedDownMin, time.Unix(windowStart*60, 0).UTC().Format("15:04"))
	fmt.Printf("reception model: %s, prior strength %.0f, overall hearing %.1f%%/min\n", modelDesc, priorStrength, 100*model.Global)
	fmt.Printf("fallback timer: %d live minutes (0 = off), fires if the model judged < %.0f%% of them\n", *fallbackMin, 100*detect.FallbackMaxJudgedShare)
	if gm != nil {
		fmt.Printf("gap model: %s (shrinkage %.0f, reception tiers < %.1f%% / < %.1f%% / above)\n", *gapPath, gm.Strength, 100*gm.TierLo, 100*gm.TierHi)
	}
	fmt.Printf("held-out ships with DMA truth: %d, with a usable switch-off time: %d\n", len(ships), eligible)
	fmt.Printf("injections: %d (%d ships × %d seeds); watch ended at end of feed data: %d, at a feed outage: %d, watched full 6 h: %d\n",
		len(injs), eligible, *seeds, censored, outage, full)
	fmt.Printf("controls: %d real feed gaps on %d held-out ships, %.1f ship-hours watched\n\n", ctlGaps, ctlShips, ctlHours)

	rate := func(s *survival, x int) string {
		r, n, ok := s.within(x)
		if !ok {
			return fmt.Sprintf("%17s", fmt.Sprintf("n/a (n=%d)", n))
		}
		return fmt.Sprintf("%17s", fmt.Sprintf("%.1f%% (%d|%d)", 100*r, n, s.atRisk(x)))
	}
	median := func(s *survival) string {
		if m, ok := s.median(); ok {
			return fmt.Sprintf("%d min (%d)", m, s.atRisk(m))
		}
		return "not reached"
	}

	fmt.Println("DETECTION (Kaplan–Meier, censored at end of feed data / feed outage) and FALSE ALARMS on controls")
	fmt.Println("(n|r): n = injections that inform the rate (detected by then, or watched that long undetected);")
	fmt.Println("r = still under watch and undetected at that minute. Median (r) = at risk at the median.")
	fmt.Printf("%-20s %7s %9s %17s %17s %17s %14s %6s\n", "rule", "alarms", "per 100h", "≤ 30 min", "≤ 1 h", "≤ 2 h", "median", "at T")
	for _, r := range rules {
		fmt.Printf("%-20s %7d %9.2f", r.label, r.alarms, perHundred(r.alarms))
		for _, x := range withinMin {
			fmt.Printf(" %s", rate(&r.surv, x))
		}
		fmt.Printf(" %14s %6d\n", median(&r.surv), r.atT)
	}
	fmt.Println(`"at T" = already flagged at the switch-off moment, from feed silence before it`)
	fmt.Printf("0 alarms in %.1f ship-hours ⇒ true rate < %.2f per 100 h (95%%, rule of three)\n", ctlHours, perHundred(3))

	// 7) Matched false alarms: closest naive N and closest reception α (ties → first listed)
	closest := func(r *rule, kind string) *rule {
		var best *rule
		for _, c := range rules {
			if c.kind == kind && (best == nil || math.Abs(float64(c.alarms-r.alarms)) < math.Abs(float64(best.alarms-r.alarms))) {
				best = c
			}
		}
		return best
	}
	cellOf := func(r *rule) string {
		return fmt.Sprintf("%-18s %6.2f %s %s %14s", r.label, perHundred(r.alarms), rate(&r.surv, 30), rate(&r.surv, 60), median(&r.surv))
	}
	matchKinds := []string{"grouped", "pooled"}
	if gm == nil {
		matchKinds = []string{"model", "combined"}
	}
	fmt.Printf("\nMATCHED FALSE ALARMS (per 100 h, ≤ 30 min, ≤ 1 h, median)\n")
	head := fmt.Sprintf("%-18s %6s %17s %17s %14s", "", "/100h", "≤ 30 min", "≤ 1 h", "median")
	fmt.Printf("%s │ %s │ %s\n", head, strings.Replace(head, "                  ", "closest naive     ", 1), strings.Replace(head, "                  ", "closest reception ", 1))
	for _, r := range rules {
		if r.kind != matchKinds[0] && r.kind != matchKinds[1] {
			continue
		}
		line := cellOf(r) + " │ " + cellOf(closest(r, "naive"))
		if r.kind != "model" {
			line += " │ " + cellOf(closest(r, "model"))
		}
		fmt.Println(line)
	}

	// 8) Real feed-miss silences flagged (= the false alarms, alertcheck-style)
	fmt.Printf("\nREAL FEED-MISS SILENCES on held-out ships (DMA present & moving throughout): of %d silences on %d ships, flagged:\n", ctlGaps, ctlShips)
	for _, r := range rules {
		fmt.Printf("  %-20s %5d silences (%.2f%%) on %d ships\n", r.label, r.alarms, 100*float64(r.alarms)/float64(max(ctlGaps, 1)), len(r.ships))
	}

	// 9) Stratified detection
	var strat []*rule
	for _, l := range []string{"naive ≥ 30 min", "naive ≥ 90 min", "reception α=0.01", fmt.Sprintf("rec α=0.01+fb%d", *fallbackMin), "gap grouped α=0.01", "gap pooled α=0.01"} {
		if r := find(l); r != nil {
			strat = append(strat, r)
		}
	}
	type band struct {
		label string
		keep  func(injection) bool
	}
	stratify := func(title string, bands []band) {
		fmt.Printf("\n%s\n", title)
		fmt.Printf("%-24s %-20s %6s %17s %17s %17s %14s\n", "band", "detector", "inj.", "≤ 30 min", "≤ 1 h", "≤ 2 h", "median")
		for _, b := range bands {
			for _, r := range strat {
				var s survival
				n := 0
				for _, in := range injs {
					if b.keep(in) {
						s.add(r.det(in.out), in.out.Watched)
						n++
					}
				}
				fmt.Printf("%-24s %-20s %6d %s %s %s %14s\n", b.label, r.label, n, rate(&s, 30), rate(&s, 60), rate(&s, 120), median(&s))
			}
		}
	}
	var probs []float64
	for _, in := range injs {
		if in.known {
			probs = append(probs, in.prob)
		}
	}
	sort.Float64s(probs)
	if len(probs) >= 3 {
		lo, hi := probs[len(probs)/3], probs[2*len(probs)/3]
		stratify("BY RECEPTION AT T (terciles of cell hearing chance/min among this day's judgeable injection cells)", []band{
			{fmt.Sprintf("poor (< %.1f%%)", 100*lo), func(in injection) bool { return in.known && in.prob < lo }},
			{fmt.Sprintf("median (%.1f–%.1f%%)", 100*lo, 100*hi), func(in injection) bool { return in.known && in.prob >= lo && in.prob < hi }},
			{fmt.Sprintf("good (≥ %.1f%%)", 100*hi), func(in injection) bool { return in.known && in.prob >= hi }},
			{fmt.Sprintf("cell < %d min data", detect.MinCellData), func(in injection) bool { return !in.known }},
		})
	}
	if gm != nil {
		var bands []band
		for _, rt := range gapmodel.Rates {
			bands = append(bands, band{"reporting " + rt + " min", func(in injection) bool { return in.group.Rate == rt }})
		}
		stratify("BY THE SHIP'S RECENT REPORTING RATE (gap model buckets, median of last ≤ 5 feed gaps)", bands)
	}

	// 10) Per-injection CSV for plotting
	if err := writeCSV(*outPath, injs, rules); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("\nsaved %d injections → %s\n", len(injs), *outPath)
}

func writeCSV(path string, injs []injection, rules []*rule) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	head := []string{"mmsi", "seed", "t_utc", "cell_prob", "cell_known", "gap_group", "watched_min", "censored"}
	clean := strings.NewReplacer(" ", "_", "≥", "ge", "α=", "alpha_", "+", "_")
	for _, r := range rules {
		head = append(head, "detect_min_"+clean.Replace(r.label))
	}
	fmt.Fprintln(w, strings.Join(head, ","))
	for _, in := range injs {
		row := []string{fmt.Sprint(in.mmsi), fmt.Sprint(in.seed), in.t.Format(time.RFC3339),
			fmt.Sprintf("%.4f", in.prob), fmt.Sprint(in.known), in.group.String(), fmt.Sprint(in.out.Watched), fmt.Sprint(in.out.Censored)}
		for _, r := range rules {
			d := r.det(in.out)
			if d == notDetected {
				row = append(row, "")
			} else {
				row = append(row, fmt.Sprint(d))
			}
		}
		fmt.Fprintln(w, strings.Join(row, ","))
	}
	return w.Flush()
}
