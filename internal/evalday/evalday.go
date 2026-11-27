// Package evalday loads one day of feed recordings and DMA ground truth the
// way the offline evaluations need it: the feed replayed like live (liveness
// on every position report, then validation, then the tracker), DMA presence
// per ship per minute, and the reception-model counts for the fit-set ships.
// Used by cmd/inject and cmd/gapmodel.
package evalday

import (
	"math"
	"time"

	h3 "github.com/uber/h3-go/v4"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/detect"
	"github.com/gulsherassad/darkwater/internal/grid"
	"github.com/gulsherassad/darkwater/internal/liveness"
	"github.com/gulsherassad/darkwater/internal/presence"
	"github.com/gulsherassad/darkwater/internal/reception"
	"github.com/gulsherassad/darkwater/internal/replay"
	"github.com/gulsherassad/darkwater/internal/tracker"
)

// Day is one day of feed + DMA.
type Day struct {
	Feed         map[int64][]ais.Position // fixes the tracker accepted, per ship, oldest first
	Alive        detect.FeedAlive         // minutes the feed delivered any position report
	FirstMin     int64                    // first and last feed minute (Unix minutes)
	EndMinute    int64
	AliveMinutes int
	// DMA presence (fixes + short interpolated gaps), per ship per minute, all ships
	Truth map[int64]map[int64]presence.Fix
	// Reception-model counts from fit-set ships only (same rules as cmd/reception)
	FitCounts map[h3.Cell]reception.Counts
}

// Load replays the recordings (in the order given) and reads DMA from the
// start of the feed to afterMin minutes past its end.
func Load(dmaPath string, recordings []string, afterMin int64) (*Day, error) {
	live := liveness.New(48 * time.Hour)
	store := tracker.New()
	d := &Day{Feed: map[int64][]ais.Position{}, Truth: map[int64]map[int64]presence.Fix{}, FitCounts: map[h3.Cell]reception.Counts{}}
	heard := map[presence.Key]bool{} // cmd/reception: valid, in Denmark
	fitAlive := map[int64]bool{}
	d.FirstMin = math.MaxInt64
	for _, path := range recordings {
		_, err := replay.ReadAll(path, func(p ais.Position, valid bool) {
			live.Mark(p.Time)
			m := p.Time.Unix() / 60
			d.FirstMin, d.EndMinute = min(d.FirstMin, m), max(d.EndMinute, m)
			if !valid {
				return
			}
			if _, ok := store.Update(p); ok {
				d.Feed[p.MMSI] = append(d.Feed[p.MMSI], p)
			}
			if grid.InDenmark(p) {
				heard[presence.Key{MMSI: p.MMSI, Minute: m}] = true
				fitAlive[m] = true
			}
		})
		if err != nil {
			return nil, err
		}
	}
	d.Alive = detect.FeedAlive(live.Alive)
	for m := d.FirstMin; m <= d.EndMinute; m++ {
		if d.Alive(m) {
			d.AliveMinutes++
		}
	}

	fixes, err := presence.LoadDMA(dmaPath, d.FirstMin-presence.MaxInterpMin, d.EndMinute+afterMin+presence.MaxInterpMin)
	if err != nil {
		return nil, err
	}
	presence.Walk(fixes, func(mmsi int64, f presence.Fix, _ bool) {
		if d.Truth[mmsi] == nil {
			d.Truth[mmsi] = map[int64]presence.Fix{}
		}
		d.Truth[mmsi][f.Minute] = f
		if !presence.InFitSet(mmsi) || !fitAlive[f.Minute] {
			return // held-out ship, or feed wasn't recording: silence here says nothing
		}
		cell := grid.CellOf(ais.Position{Lat: f.Lat, Lon: f.Lon})
		c := d.FitCounts[cell]
		c.Present++
		if heard[presence.Key{MMSI: mmsi, Minute: f.Minute}] {
			c.Heard++
		}
		d.FitCounts[cell] = c
	})
	return d, nil
}
