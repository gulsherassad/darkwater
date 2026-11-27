// Command gapmodel fits the empirical gap model (internal/gapmodel) on one
// day's FIT-SET ships, plus the reception model its tiers come from (also
// fit-set ships only), saves both, and prints per-group diagnostics: how many
// gaps, how they ended, how long the long ones are, and whether the groups
// differ at all.
//
// Usage: go run ./cmd/gapmodel -out gap.csv -reception-out rec.csv [-strength 20] <dma.csv> <recording.jsonl>...
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"sort"

	"github.com/gulsherassad/darkwater/internal/evalday"
	"github.com/gulsherassad/darkwater/internal/gapmodel"
	"github.com/gulsherassad/darkwater/internal/presence"
	"github.com/gulsherassad/darkwater/internal/reception"
)

const priorStrength = 20.0 // reception model, as the live server

var alphas = []float64{0.05, 0.02, 0.01, 0.005, 0.001}

func q(s []float64, p float64) string {
	if t := gapmodel.Quantile(s, p); t >= 0 {
		return fmt.Sprint(t)
	}
	return "—" // censoring: the curve never gets that low
}

func flagAt(s []float64, a float64) string {
	if t := gapmodel.FlagAt(s, a); t >= 0 {
		return fmt.Sprint(t)
	}
	return "never"
}

func summary(label string, gs []gapmodel.Gap) {
	ev, longest := 0, 0
	for _, g := range gs {
		if !g.Censored {
			ev++
		}
		longest = max(longest, g.Minutes)
	}
	s := gapmodel.KM(gs)
	fmt.Printf("  %-16s %6d %7d %7d %6s %6s %6s %6s %8d\n", label, len(gs), ev, len(gs)-ev, q(s, 0.5), q(s, 0.9), q(s, 0.99), q(s, 0.999), longest)
}

func logrank(label string, sets [][]gapmodel.Gap) {
	chi, df := gapmodel.LogRank(sets)
	fmt.Printf("  log-rank %-28s χ² = %8.1f, df = %2d, p = %.3g\n", label, chi, df, gapmodel.ChiSquareSF(chi, df))
}

func main() {
	out := flag.String("out", "", "where to save the gap model (required)")
	recOut := flag.String("reception-out", "", "where to save the fit-set reception model the tiers come from (required)")
	strength := flag.Float64("strength", 20, "shrinkage toward the pooled curve, in pseudo-gaps at risk")
	flag.Parse()
	if *out == "" || *recOut == "" || flag.NArg() < 2 {
		fmt.Fprintln(os.Stderr, "usage: go run ./cmd/gapmodel -out gap.csv -reception-out rec.csv [-strength 20] <dma.csv> <recording.jsonl>...")
		os.Exit(2)
	}

	day, err := evalday.Load(flag.Arg(0), flag.Args()[1:], 0)
	if err != nil {
		log.Fatal(err)
	}
	rec := reception.Fit(day.FitCounts, priorStrength)
	if err := rec.Save(*recOut); err != nil {
		log.Fatal(err)
	}

	var ships []int64
	for mmsi := range day.Feed {
		if presence.InFitSet(mmsi) && day.Truth[mmsi] != nil {
			ships = append(ships, mmsi)
		}
	}
	sort.Slice(ships, func(i, j int) bool { return ships[i] < ships[j] })
	var gaps []gapmodel.Gap
	used := 0
	for _, mmsi := range ships {
		gs := gapmodel.Extract(day.Feed[mmsi], day.Truth[mmsi], day.Alive, day.EndMinute, rec)
		if len(gs) > 0 {
			used++
		}
		gaps = append(gaps, gs...)
	}
	m := gapmodel.Fit(gaps, *strength)
	if err := m.Save(*out); err != nil {
		log.Fatal(err)
	}

	causes := map[string]int{}
	for _, g := range gaps {
		if g.Censored {
			causes[g.Cause]++
		}
	}
	fmt.Printf("feed: %d alive minutes; reception model (fit-set ships) overall hearing %.1f%%/min → %s\n", day.AliveMinutes, 100*rec.Global, *recOut)
	fmt.Printf("training gaps: %d on %d fit-set ships (moving ≥ 1 kn at last fix, DMA present & moving)\n", len(gaps), used)
	fmt.Printf("censored: %d feed outage, %d end of data, %d DMA no longer present+moving, %d at the 6 h cap\n",
		causes[gapmodel.Outage], causes[gapmodel.EndOfData], causes[gapmodel.NotMoving], causes[gapmodel.Cap])
	fmt.Printf("reception tiers (terciles of hearing chance at the last fix, known cells): poor < %.1f%% ≤ medium < %.1f%% ≤ good\n", 100*m.TierLo, 100*m.TierHi)
	fmt.Printf("shrinkage strength %.0f; saved → %s\n", *strength, *out)

	byGroup := map[gapmodel.Group][]gapmodel.Gap{}
	byTier := map[string][]gapmodel.Gap{}
	byRate := map[string][]gapmodel.Gap{}
	for _, g := range gaps {
		grp := m.GroupOf(g.Prob, g.Known, g.History)
		byGroup[grp] = append(byGroup[grp], g)
		byTier[grp.Tier] = append(byTier[grp.Tier], g)
		byRate[grp.Rate] = append(byRate[grp.Rate], g)
	}

	fmt.Printf("\nGAP LENGTHS, live minutes (plain Kaplan–Meier; — = not reached because of censoring)\n")
	head := fmt.Sprintf("  %-16s %6s %7s %7s %6s %6s %6s %6s %8s", "group", "gaps", "heard", "cens.", "p50", "p90", "p99", "p99.9", "longest")
	fmt.Println(head)
	summary("ALL (pooled)", gaps)
	fmt.Println("  by reception tier:")
	for _, t := range gapmodel.Tiers {
		summary(t, byTier[t])
	}
	fmt.Println("  by reporting rate (median of last ≤ 5 feed gaps, min):")
	for _, r := range gapmodel.Rates {
		summary(r, byRate[r])
	}
	fmt.Println("  by group (tier/rate):")
	for _, t := range gapmodel.Tiers {
		for _, r := range gapmodel.Rates {
			g := gapmodel.Group{Tier: t, Rate: r}
			summary(g.String(), byGroup[g])
		}
	}

	fmt.Printf("\nDO THE GROUPS DIFFER? (log-rank; gaps of one ship aren't independent, so p-values are optimistic)\n")
	var tiers, rates, all [][]gapmodel.Gap
	for _, t := range gapmodel.Tiers {
		tiers = append(tiers, byTier[t])
	}
	for _, r := range gapmodel.Rates {
		rates = append(rates, byRate[r])
	}
	for _, t := range gapmodel.Tiers {
		for _, r := range gapmodel.Rates {
			all = append(all, byGroup[gapmodel.Group{Tier: t, Rate: r}])
		}
	}
	logrank("reception tiers", tiers)
	logrank("reporting-rate buckets", rates)
	logrank("all tier × rate groups", all)

	fmt.Printf("\nSILENCE NEEDED TO FLAG (live minutes until S(t) < α; shrunk group curves vs pooled)\n")
	fmt.Printf("  %-16s %6s", "group", "gaps")
	for _, a := range alphas {
		fmt.Printf(" %7s", fmt.Sprintf("α=%g", a))
	}
	fmt.Println()
	row := func(label string, n int, s []float64) {
		fmt.Printf("  %-16s %6d", label, n)
		for _, a := range alphas {
			fmt.Printf(" %7s", flagAt(s, a))
		}
		fmt.Println()
	}
	row("pooled", len(gaps), m.Pooled)
	for _, t := range gapmodel.Tiers {
		for _, r := range gapmodel.Rates {
			g := gapmodel.Group{Tier: t, Rate: r}
			row(g.String(), m.N[g], m.Groups[g])
		}
	}
}
