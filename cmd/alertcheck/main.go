// Command alertcheck checks the live detector's silence alerts against DMA
// ground truth. Each silence (one ship, one last-heard fix) that reached watch
// or alert is compared with DMA's fixes for that MMSI between the ship's last
// live fix and the moment the alert ended (reappeared/cleared, or the last event):
//
//   - feed miss:      DMA heard the ship during the silence → false alarm
//   - silent to both: DMA heard it before and after but not during → unconfirmed, possibly real
//   - no DMA:         DMA never heard this MMSI that day → out of DMA coverage, can't judge
//   - DMA one-sided:  nothing in the gap, and DMA only has it before or only after → can't judge
//
// With -feed, only DMA fixes in minutes our feed was alive count as evidence
// of a feed miss: a ship DMA heard only while our feed was down is no miss.
//
// Usage: go run ./cmd/alertcheck -dma data/dma/aisdk-2026-11-20.csv \
//
//	-feed 'data/raw-server/2026-11-20T*.jsonl' data/alerts/2026-11-20T*.jsonl
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/detect"
	"github.com/gulsherassad/darkwater/internal/dma"
	"github.com/gulsherassad/darkwater/internal/replay"
)

const (
	VerdictMiss     = "feed miss (false alarm)"
	VerdictSilent   = "silent to both (unconfirmed)"
	VerdictNoDMA    = "no DMA (can't judge)"
	VerdictOneSided = "DMA one-sided (can't judge)"
)

// gapSlack: a DMA fix this close after the last live fix is the same broadcast
// (or its neighbour), not evidence about the silence.
const gapSlack = time.Minute

// event: the fields of a detect.Event we need (other event types lack mmsi/lastSeen).
type event struct {
	Time     time.Time `json:"time"`
	Kind     string    `json:"kind"`
	MMSI     int64     `json:"mmsi"`
	Name     string    `json:"name"`
	Level    string    `json:"level"`
	Reason   string    `json:"reason"`
	LastSeen time.Time `json:"lastSeen"`
	SpeedKn  float64   `json:"speedKn"`
	LastLat  float64   `json:"lastLat"`
	LastLon  float64   `json:"lastLon"`
	MissKm   float64   `json:"missKm"`
}

// episode: one silence of one ship, from its first alert event to its last.
type episode struct {
	MMSI             int64
	Name             string
	LastSeen         time.Time // last live fix before the silence
	Opened, End      time.Time // first and last alert event
	EndKind          string    // reappeared / cleared, or "" if the log ends with it still flagged
	Level, Reason    string    // highest level reached; reason when first flagged
	SpeedKn          float64
	LastLat, LastLon float64
	MissKm           float64
}

func (e episode) SilentMinutes() float64 { return e.End.Sub(e.LastSeen).Minutes() }

// fix: one DMA report (deduplicated to one per second).
type fix struct {
	t        time.Time
	lat, lon float64
	sog      float64
}

// Check is the DMA verdict for one episode.
type Check struct {
	InGap                int  // DMA fixes during the silence
	GapMinutes           int  // distinct minutes with DMA fixes during it
	DownFixes            int  // DMA fixes during the silence while our feed was down (not counted)
	Before, First, After *fix // last DMA fix before, first inside, first after the silence
	Verdict              string
	DMAGapMin            float64 // DMA's own silence: last fix before → first fix after (if no fix inside)
}

// Judge compares one silence with DMA's fixes for that ship (sorted by time).
// alive (nil = always) says which minutes our feed was listening.
func Judge(e episode, fs []fix, alive func(minute int64) bool) Check {
	var c Check
	if len(fs) == 0 {
		c.Verdict = VerdictNoDMA
		return c
	}
	from := e.LastSeen.Add(gapSlack)
	minutes := map[int64]bool{}
	for i := range fs {
		f := &fs[i]
		switch {
		case !f.t.After(from):
			c.Before = f
		case !f.t.After(e.End):
			if alive != nil && !alive(f.t.Unix()/60) {
				c.DownFixes++
				continue
			}
			if c.First == nil {
				c.First = f
			}
			c.InGap++
			minutes[f.t.Unix()/60] = true
		case c.After == nil:
			c.After = f
		}
	}
	c.GapMinutes = len(minutes)
	switch {
	case c.InGap > 0:
		c.Verdict = VerdictMiss
	case c.Before != nil && c.After != nil:
		c.Verdict = VerdictSilent
		c.DMAGapMin = c.After.t.Sub(c.Before.t).Minutes()
	default:
		c.Verdict = VerdictOneSided
	}
	return c
}

// Episodes groups alert events by (MMSI, lastSeen): every event of one silence
// carries the same last-heard time, so this survives server restarts too.
func Episodes(events []event) []episode {
	type key struct {
		mmsi int64
		last int64
	}
	byKey := map[key]*episode{}
	var order []key
	sort.SliceStable(events, func(i, j int) bool { return events[i].Time.Before(events[j].Time) })
	for _, ev := range events {
		k := key{ev.MMSI, ev.LastSeen.UnixNano()}
		ep, ok := byKey[k]
		if !ok {
			reason := ev.Reason
			if reason == "" {
				reason = detect.ReasonModel // logs from before the fallback timer
			}
			ep = &episode{MMSI: ev.MMSI, Name: ev.Name, LastSeen: ev.LastSeen, Opened: ev.Time,
				Level: ev.Level, Reason: reason, SpeedKn: ev.SpeedKn, LastLat: ev.LastLat, LastLon: ev.LastLon}
			byKey[k] = ep
			order = append(order, k)
		}
		ep.End = ev.Time
		if ev.Level == detect.LevelAlert {
			ep.Level = detect.LevelAlert
		}
		switch ev.Kind {
		case detect.EventReappeared, detect.EventCleared:
			ep.EndKind = ev.Kind
			ep.MissKm = ev.MissKm
		default:
			ep.EndKind = ""
		}
	}
	out := make([]episode, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	return out
}

func readEvents(paths []string) ([]event, error) {
	silence := map[string]bool{detect.EventOpen: true, detect.EventEscalate: true, detect.EventDeescalate: true,
		detect.EventReappeared: true, detect.EventCleared: true}
	var out []event
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			var ev event
			if json.Unmarshal(sc.Bytes(), &ev) != nil || !silence[ev.Kind] || ev.MMSI == 0 || ev.LastSeen.IsZero() {
				continue // spoof / encounter events, or a half-written line
			}
			out = append(out, ev)
		}
		f.Close()
		if err := sc.Err(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return out, nil
}

// readDMA: every valid DMA fix (anywhere, not just the study area) for the given MMSIs.
func readDMA(paths []string, want map[int64]bool) (map[int64][]fix, error) {
	out := map[int64][]fix{}
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		rd, err := dma.NewReader(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		for {
			p, reason, err := rd.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				f.Close()
				return nil, err
			}
			if reason != "" || !want[p.MMSI] || p.Validate() != "" {
				continue
			}
			out[p.MMSI] = append(out[p.MMSI], fix{p.Time, p.Lat, p.Lon, p.SpeedKn})
		}
		f.Close()
	}
	for mmsi, fs := range out {
		sort.Slice(fs, func(i, j int) bool { return fs[i].t.Before(fs[j].t) })
		dedup := fs[:0]
		for _, x := range fs {
			if n := len(dedup); n > 0 && dedup[n-1].t.Equal(x.t) {
				continue // same broadcast logged by several shore stations
			}
			dedup = append(dedup, x)
		}
		out[mmsi] = dedup
	}
	return out, nil
}

func describe(label string, f *fix) string {
	if f == nil {
		return label + " —"
	}
	sog := fmt.Sprintf("%.1fkn", f.sog)
	if f.sog < 0 {
		sog = "?kn"
	}
	return fmt.Sprintf("%s %s %s %.4f,%.4f", label, f.t.Format("15:04"), sog, f.lat, f.lon)
}

func main() {
	dmaPaths := flag.String("dma", "", "DMA CSV file(s), comma-separated (the day the alerts cover)")
	feedGlob := flag.String("feed", "", "optional: live recordings (quoted glob); DMA fixes while the feed was down don't count")
	flag.Parse()
	if *dmaPaths == "" || flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: go run ./cmd/alertcheck -dma aisdk-DAY.csv <alerts.jsonl>...")
		os.Exit(2)
	}

	events, err := readEvents(flag.Args())
	if err != nil {
		log.Fatal(err)
	}
	eps := Episodes(events)
	want := map[int64]bool{}
	for _, e := range eps {
		want[e.MMSI] = true
	}
	fixes, err := readDMA(strings.Split(*dmaPaths, ","), want)
	if err != nil {
		log.Fatal(err)
	}
	var alive func(int64) bool
	if *feedGlob != "" {
		paths, err := filepath.Glob(*feedGlob)
		if err != nil || len(paths) == 0 {
			log.Fatalf("-feed %q: no files", *feedGlob)
		}
		minutes := map[int64]bool{}
		for _, p := range paths {
			// the live liveness tracker marks every position report, valid or not
			if _, err := replay.ReadAll(p, func(p ais.Position, _ bool) { minutes[p.Time.Unix()/60] = true }); err != nil {
				log.Fatal(err)
			}
		}
		alive = func(m int64) bool { return minutes[m] }
		fmt.Printf("feed liveness from %d recordings (%d alive minutes): DMA fixes while the feed was down are not counted\n", len(paths), len(minutes))
	}

	fmt.Printf("%d silence events → %d episodes (ship + last-heard fix) on %d ships\n\n", len(events), len(eps), len(want))
	fmt.Printf("%-20s %9s %-5s %-7s %-11s %6s %5s %-28s %s\n",
		"name", "mmsi", "level", "reason", "window", "silent", "dma", "verdict", "DMA around the gap (last before | first in gap | first after)")
	type tally struct{ episodes, alert, timeout int }
	totals := map[string]*tally{}
	ships := map[string]map[int64]bool{}
	for _, e := range eps {
		c := Judge(e, fixes[e.MMSI], alive)
		end := e.EndKind
		if end == "" {
			end = "unclosed"
		}
		name := e.Name
		if name == "" {
			name = "?"
		}
		extra := ""
		if c.Verdict == VerdictSilent {
			extra = fmt.Sprintf("  (DMA silent %.0f min)", c.DMAGapMin)
		}
		if c.Verdict == VerdictMiss {
			extra = fmt.Sprintf("  (DMA fixes in %d distinct minutes)", c.GapMinutes)
		}
		if c.DownFixes > 0 {
			extra += fmt.Sprintf("  (+%d DMA fixes while our feed was down)", c.DownFixes)
		}
		if c.Verdict == VerdictNoDMA {
			extra += fmt.Sprintf("  (feed's last fix %.4f,%.4f %.1fkn)", e.LastLat, e.LastLon, e.SpeedKn)
		}
		fmt.Printf("%-20.20s %9d %-5s %-7s %s–%s %6.0f %5d %-28s %s | %s | %s  [%s]%s\n",
			name, e.MMSI, e.Level, e.Reason, e.LastSeen.Format("15:04"), e.End.Format("15:04"),
			e.SilentMinutes(), c.InGap, c.Verdict,
			describe("", c.Before), describe("", c.First), describe("", c.After), end, extra)

		t := totals[c.Verdict]
		if t == nil {
			t = &tally{}
			totals[c.Verdict] = t
			ships[c.Verdict] = map[int64]bool{}
		}
		t.episodes++
		ships[c.Verdict][e.MMSI] = true
		if e.Level == detect.LevelAlert {
			t.alert++
		}
		if e.Reason == detect.ReasonTimeout {
			t.timeout++
		}
	}

	fmt.Printf("\nTOTALS\n%-30s %9s %6s %13s %8s\n", "verdict", "episodes", "ships", "reached alert", "timeout")
	for _, v := range []string{VerdictMiss, VerdictSilent, VerdictNoDMA, VerdictOneSided} {
		t := totals[v]
		if t == nil {
			t = &tally{}
		}
		fmt.Printf("%-30s %9d %6d %13d %8d\n", v, t.episodes, len(ships[v]), t.alert, t.timeout)
	}
}
