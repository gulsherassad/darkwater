package detect

import (
	"context"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/geo"
	"github.com/gulsherassad/darkwater/internal/reception"
	"github.com/gulsherassad/darkwater/internal/tracker"
)

const (
	LevelWatch = "watch" // unusual: keep an eye on it
	LevelAlert = "alert" // genuinely unlikely to be bad reception
)

// Why a ship was flagged
const (
	ReasonTimer   = "timer"   // timer mode: silent for -watch-min / -alert-min live minutes
	ReasonModel   = "model"   // the reception model finds the silence unlikely
	ReasonTimeout = "timeout" // fallback timer: long silence the model couldn't judge
)

// Detector modes
const (
	// ModeTimer flags moving ships after fixed live-minute silences. It won the
	// evaluation (notes.md: Nov 20 injection + gap-model results) and is the default.
	ModeTimer = "timer"
	// ModeModel uses the reception model (ScoreGap) plus the fallback timer.
	ModeModel = "model"
)

// Timer-mode defaults: live minutes of silence before watch and alert
const (
	DefaultWatchMinutes = 60
	DefaultAlertMinutes = 120
)

// Event kinds, logged whenever a ship's alert status changes
const (
	EventOpen       = "open"       // newly flagged
	EventEscalate   = "escalate"   // watch -> alert
	EventDeescalate = "deescalate" // alert -> watch
	EventReappeared = "reappeared" // heard again: no longer silent
	EventCleared    = "cleared"    // stopped being judged (left coverage, feed outage)
)

// Alert is one suspicious ship, as the API and map see it.
type Alert struct {
	MMSI          int64     `json:"mmsi"`
	Name          string    `json:"name"`
	Level         string    `json:"level"`
	Reason        string    `json:"reason"` // ReasonTimer, ReasonModel or ReasonTimeout
	Tier          string    `json:"tier"`   // coverage tier of the last-fix cell: good / medium / poor / unknown
	SilentMinutes int       `json:"silentMinutes"`
	LiveMinutes   int       `json:"liveMinutes"`   // of those, minutes the feed could have heard it (timer mode)
	JudgedMinutes int       `json:"judgedMinutes"` // model mode: minutes in cells with known reception
	Chance        float64   `json:"chance"`        // model mode: chance bad reception explains the silence (1 in timer mode)
	LastSeen      time.Time `json:"lastSeen"`
	LastLat       float64   `json:"lastLat"`
	LastLon       float64   `json:"lastLon"`
	SpeedKn       float64   `json:"speedKn"`
	CourseDeg     float64   `json:"courseDeg"`
	ProjLat       float64   `json:"projLat"` // where it probably is now
	ProjLon       float64   `json:"projLon"`
}

// Event is one change in a ship's alert status.
type Event struct {
	Time  time.Time `json:"time"`
	Kind  string    `json:"kind"`
	Alert           // the alert's fields, flattened into the same JSON object
	// Only for "reappeared": where it turned up, and how far from the projection
	ReappearedLat float64 `json:"reappearedLat,omitempty"`
	ReappearedLon float64 `json:"reappearedLon,omitempty"`
	MissKm        float64 `json:"missKm,omitempty"`
}

// Monitor re-scores every ship on a timer and keeps the current alert list.
type Monitor struct {
	model          *reception.Model // nil is allowed in timer mode (tiers are then unknown)
	tierLo, tierHi float64
	store          *tracker.Store
	alive          FeedAlive

	Mode string // ModeTimer (default) or ModeModel
	// Timer mode: live minutes of silence before watch / alert
	WatchMinutes, AlertMinutes int

	// Model mode
	WatchAlpha float64
	AlertAlpha float64
	// FallbackMinutes: live minutes of silence before the fallback timer flags
	// a moving ship the model couldn't judge (watch level). 0 disables it.
	FallbackMinutes int
	OnEvent         func(Event) // optional: called for every status change

	mu     sync.RWMutex
	alerts []Alert
	prev   map[int64]Alert // last scan's alerts, for diffing
}

// NewMonitor starts in timer mode. m (the reception model) gives coverage
// tiers in both modes and is required in model mode.
func NewMonitor(m *reception.Model, store *tracker.Store, alive FeedAlive) *Monitor {
	mo := &Monitor{
		model: m, store: store, alive: alive,
		Mode:         ModeTimer,
		WatchMinutes: DefaultWatchMinutes, AlertMinutes: DefaultAlertMinutes,
		WatchAlpha: 0.01, AlertAlpha: 0.001,
		FallbackMinutes: DefaultFallbackMinutes,
		prev:            map[int64]Alert{},
	}
	if m != nil {
		mo.tierLo, mo.tierHi = m.TierCuts(MinCellData)
	}
	return mo
}

// TierCuts: the hearing-chance cut points between poor / medium / good.
func (mo *Monitor) TierCuts() (lo, hi float64) { return mo.tierLo, mo.tierHi }

// Scan scores every ship as of now. Returns alerts (alert before watch, then
// good coverage first, then longest silence) and how many ships were judged.
func (mo *Monitor) Scan(now time.Time) ([]Alert, int) {
	var out []Alert
	var judged int
	if mo.Mode == ModeModel {
		out, judged = mo.scanModel(now)
	} else {
		out, judged = mo.scanTimer(now)
	}
	SortAlerts(out)
	return out, judged
}

// SortAlerts: alert before watch, then by coverage tier (good first: silence
// where coverage is good is the most surprising), then longest silence.
func SortAlerts(as []Alert) {
	sort.SliceStable(as, func(i, j int) bool {
		a, b := as[i], as[j]
		if a.Level != b.Level {
			return a.Level == LevelAlert
		}
		if ta, tb := tierRank[a.Tier], tierRank[b.Tier]; ta != tb {
			return ta < tb
		}
		if a.SilentMinutes != b.SilentMinutes {
			return a.SilentMinutes > b.SilentMinutes
		}
		return a.MMSI < b.MMSI
	})
}

func (mo *Monitor) newAlert(p ais.Position, level, reason string, silent int) Alert {
	projLat, projLon := Project(p, float64(silent))
	return Alert{
		MMSI: p.MMSI, Name: p.Name, Level: level, Reason: reason,
		Tier:          CoverageTier(mo.model, p, mo.tierLo, mo.tierHi),
		SilentMinutes: silent, Chance: 1,
		LastSeen: p.Time, LastLat: p.Lat, LastLon: p.Lon,
		SpeedKn: p.SpeedKn, CourseDeg: p.CourseDeg,
		ProjLat: projLat, ProjLon: projLon,
	}
}

func (mo *Monitor) scanTimer(now time.Time) ([]Alert, int) {
	var out []Alert
	judged := 0
	for _, p := range mo.store.Snapshot() {
		level, live, ok := TimerLevel(p, now, mo.alive, mo.WatchMinutes, mo.AlertMinutes)
		if !ok {
			continue
		}
		judged++
		if level == "" {
			continue
		}
		silent := int(min(now.Sub(p.Time), MaxSilence) / time.Minute)
		a := mo.newAlert(p, level, ReasonTimer, silent)
		a.LiveMinutes = live
		out = append(out, a)
	}
	return out, judged
}

func (mo *Monitor) scanModel(now time.Time) ([]Alert, int) {
	var out []Alert
	judged := 0
	for _, p := range mo.store.Snapshot() {
		r := ScoreGap(mo.model, p, now, mo.alive)
		if r.JudgedMinutes > 0 {
			judged++
		}
		level, reason := "", ReasonModel
		switch {
		case r.Suspicious(mo.AlertAlpha):
			level = LevelAlert
		case r.Suspicious(mo.WatchAlpha):
			level = LevelWatch
		case Timeout(r, p, now, mo.alive, mo.FallbackMinutes):
			level, reason = LevelWatch, ReasonTimeout
		default:
			continue
		}
		a := mo.newAlert(p, level, reason, r.SilentMinutes)
		a.JudgedMinutes, a.Chance = r.JudgedMinutes, r.Prob()
		out = append(out, a)
	}
	return out, judged
}

// Diff compares this scan's alerts with the previous scan's and returns
// what changed. It updates the remembered state.
func (mo *Monitor) Diff(now time.Time, alerts []Alert) []Event {
	cur := make(map[int64]Alert, len(alerts))
	var events []Event

	for _, a := range alerts {
		cur[a.MMSI] = a
		old, had := mo.prev[a.MMSI]
		switch {
		case !had:
			events = append(events, Event{Time: now, Kind: EventOpen, Alert: a})
		case old.Level != a.Level && a.Level == LevelAlert:
			events = append(events, Event{Time: now, Kind: EventEscalate, Alert: a})
		case old.Level != a.Level:
			events = append(events, Event{Time: now, Kind: EventDeescalate, Alert: a})
		}
	}

	for mmsi, old := range mo.prev {
		if _, still := cur[mmsi]; still {
			continue
		}
		e := Event{Time: now, Kind: EventCleared, Alert: old}
		if p, ok := mo.store.Get(mmsi); ok && p.Time.After(old.LastSeen) {
			// Heard again: compare where it turned up with where we projected it
			last := ais.Position{Lat: old.LastLat, Lon: old.LastLon, SpeedKn: old.SpeedKn, CourseDeg: old.CourseDeg}
			projLat, projLon := Project(last, p.Time.Sub(old.LastSeen).Minutes())
			e.Kind = EventReappeared
			e.ReappearedLat, e.ReappearedLon = p.Lat, p.Lon
			e.MissKm = geo.HaversineKm(projLat, projLon, p.Lat, p.Lon)
		}
		events = append(events, e)
	}

	mo.prev = cur
	return events
}

// Run scans every `every` until ctx is cancelled.
// onUpdate (optional) receives each new alert list.
func (mo *Monitor) Run(ctx context.Context, every time.Duration, onUpdate func([]Alert)) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now().UTC() // store everything in UTC; convert only for display
			alerts, judged := mo.Scan(now)
			mo.mu.Lock()
			mo.alerts = alerts
			mo.mu.Unlock()

			for _, e := range mo.Diff(now, alerts) {
				if mo.OnEvent != nil {
					mo.OnEvent(e)
				}
			}

			watch := 0
			for _, a := range alerts {
				if a.Level == LevelWatch {
					watch++
				}
			}
			log.Printf("monitor: %d judged, %d watch, %d alert", judged, watch, len(alerts)-watch)
			if onUpdate != nil {
				onUpdate(alerts)
			}
		}
	}
}

// Current returns a copy of the latest alert list.
func (mo *Monitor) Current() []Alert {
	mo.mu.RLock()
	defer mo.mu.RUnlock()
	return append([]Alert{}, mo.alerts...)
}
