package detect

import (
	"sort"
	"sync"
	"time"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/geo"
)

const (
	EncounterStart = "encounter_start"
	EncounterEnd   = "encounter_end"
)

type EncounterEvent struct {
	Time     time.Time `json:"time"`
	Kind     string    `json:"kind"`
	MMSI1    int64     `json:"mmsi1"`
	Name1    string    `json:"name1"`
	Type1    int       `json:"type1,omitempty"`
	Draught1 float64   `json:"draught1,omitempty"`
	MMSI2    int64     `json:"mmsi2"`
	Name2    string    `json:"name2"`
	Type2    int       `json:"type2,omitempty"`
	Draught2 float64   `json:"draught2,omitempty"`
	Lat      float64   `json:"lat"`
	Lon      float64   `json:"lon"`
	Minutes  float64   `json:"minutes"` // how long they've been together
}

type pairKey struct{ a, b int64 } // a < b, so each pair has exactly one key

type pairState struct {
	first, last  time.Time // first and latest scan that saw them together
	open         bool      // encounter_start already reported
	lat, lon     float64
	name1, name2 string
}

// EncounterDetector finds pairs of slow ships staying close together.
type EncounterDetector struct {
	MaxKm         float64                               // closer than this = "together"
	MaxKn         float64                               // both must be slower than this
	MaxAge        time.Duration                         // ignore ships whose last position is older
	MinDuration   time.Duration                         // together this long = encounter
	EndAfter      time.Duration                         // apart (or unseen) this long = encounter over
	MaxNeighbours int                                   // a ship with more close neighbours is in a crowd (harbour, fishing ground)
	Masked        func(lat, lon float64) bool           // optional: ports and anchorages
	Info          func(mmsi int64) (ais.ShipInfo, bool) // optional: ship type and draught
	OnEvent       func(EncounterEvent)

	mu     sync.Mutex
	pairs  map[pairKey]*pairState
	recent []EncounterEvent
}

func NewEncounterDetector() *EncounterDetector {
	return &EncounterDetector{
		MaxKm: 0.2, MaxKn: 3,
		MaxAge: 30 * time.Minute, MinDuration: 30 * time.Minute, EndAfter: 30 * time.Minute,
		MaxNeighbours: 2, // allows a third vessel (bunker barge, support boat) alongside
		pairs:         map[pairKey]*pairState{},
	}
}

// Scan checks the latest position of every ship. Call it periodically.
// Returns how many ships were candidates (slow, fresh, outside ports, not service vessels).
func (d *EncounterDetector) Scan(now time.Time, ships []ais.Position) int {
	d.mu.Lock()
	n, events := d.scanLocked(now, ships)
	d.mu.Unlock()

	if d.OnEvent != nil {
		for _, e := range events {
			d.OnEvent(e)
		}
	}
	return n
}

// Recent returns the latest encounter events, oldest first.
func (d *EncounterDetector) Recent() []EncounterEvent {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]EncounterEvent{}, d.recent...)
}

func (d *EncounterDetector) info(mmsi int64) (ais.ShipInfo, bool) {
	if d.Info == nil {
		return ais.ShipInfo{}, false
	}
	return d.Info(mmsi)
}

// pairAllowed drops pairs that can't be a cargo transfer, when types are known.
// Unknown type = keep: a missing ID card isn't proof of innocence.
func (d *EncounterDetector) pairAllowed(a, b int64) bool {
	ia, okA := d.info(a)
	ib, okB := d.info(b)
	if okA && okB && ia.Type != 0 && ib.Type != 0 && !ia.CarriesCargo() && !ib.CarriesCargo() {
		return false // e.g. two fishing boats
	}
	return true
}

func (d *EncounterDetector) scanLocked(now time.Time, ships []ais.Position) (int, []EncounterEvent) {
	// 1) Keep only slow, recently-seen ships outside ports that aren't service vessels
	var c []ais.Position
	for _, p := range ships {
		if p.SpeedKn < 0 || p.SpeedKn > d.MaxKn || p.NavStatus == navMoored {
			continue
		}
		if now.Sub(p.Time) > d.MaxAge {
			continue
		}
		if d.Masked != nil && d.Masked(p.Lat, p.Lon) {
			continue
		}
		if info, ok := d.info(p.MMSI); ok && info.IsService() {
			continue // pilot, rescue, tug...
		}
		c = append(c, p)
	}

	// 2) Pass one: find every close pair and count each ship's neighbours.
	// Sorting by latitude means close ships are neighbours in this list.
	sort.Slice(c, func(i, j int) bool { return c[i].Lat < c[j].Lat })
	maxDLat := d.MaxKm / 111.0 // 1° latitude ≈ 111 km

	type closePair struct{ a, b ais.Position }
	var close []closePair
	neighbours := map[int64]int{}
	for i := range c {
		for j := i + 1; j < len(c); j++ {
			if c[j].Lat-c[i].Lat > maxDLat {
				break // everyone further down the list is even further north
			}
			if geo.HaversineKm(c[i].Lat, c[i].Lon, c[j].Lat, c[j].Lon) > d.MaxKm {
				continue
			}
			a, b := c[i], c[j]
			if a.MMSI > b.MMSI {
				a, b = b, a
			}
			close = append(close, closePair{a, b})
			neighbours[a.MMSI]++
			neighbours[b.MMSI]++
		}
	}

	// 3) Pass two: judge each pair now that crowd sizes are known
	var events []EncounterEvent
	for _, p := range close {
		a, b := p.a, p.b
		if neighbours[a.MMSI] > d.MaxNeighbours || neighbours[b.MMSI] > d.MaxNeighbours {
			continue // part of a crowd: a harbour or fishing ground, not a transfer
		}
		if !d.pairAllowed(a.MMSI, b.MMSI) {
			continue
		}
		k := pairKey{a.MMSI, b.MMSI}
		s := d.pairs[k]
		if s == nil {
			s = &pairState{first: now}
			d.pairs[k] = s
		}
		s.last = now
		s.lat, s.lon = (a.Lat+b.Lat)/2, (a.Lon+b.Lon)/2
		s.name1, s.name2 = a.Name, b.Name

		if !s.open && now.Sub(s.first) >= d.MinDuration {
			s.open = true
			events = append(events, d.event(EncounterStart, now, k, s))
		}
	}

	// 4) Pairs not seen together for a while: close them (deleting while ranging is fine in Go)
	for k, s := range d.pairs {
		if now.Sub(s.last) <= d.EndAfter {
			continue
		}
		if s.open {
			events = append(events, d.event(EncounterEnd, s.last, k, s))
		}
		delete(d.pairs, k)
	}

	d.recent = append(d.recent, events...)
	if len(d.recent) > recentMax {
		d.recent = d.recent[len(d.recent)-recentMax:]
	}
	return len(c), events
}

// event builds an encounter event, attaching type and draught when known,
// so start vs end draught shows whether a tanker loaded cargo.
func (d *EncounterDetector) event(kind string, t time.Time, k pairKey, s *pairState) EncounterEvent {
	e := EncounterEvent{
		Time: t, Kind: kind,
		MMSI1: k.a, Name1: s.name1, MMSI2: k.b, Name2: s.name2,
		Lat: s.lat, Lon: s.lon,
		Minutes: s.last.Sub(s.first).Minutes(),
	}
	if i, ok := d.info(k.a); ok {
		e.Type1, e.Draught1 = i.Type, i.DraughtM
	}
	if i, ok := d.info(k.b); ok {
		e.Type2, e.Draught2 = i.Type, i.DraughtM
	}
	return e
}
