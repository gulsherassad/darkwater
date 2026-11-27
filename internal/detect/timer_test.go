package detect

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	h3 "github.com/uber/h3-go/v4"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/grid"
	"github.com/gulsherassad/darkwater/internal/reception"
	"github.com/gulsherassad/darkwater/internal/tracker"
)

func timerMonitor(m *reception.Model, alive FeedAlive, ps ...ais.Position) *Monitor {
	store := tracker.New()
	for _, p := range ps {
		store.Update(p)
	}
	return NewMonitor(m, store, alive) // timer mode is the default
}

func TestTimerFiresAt60And120(t *testing.T) {
	mo := timerMonitor(emptyModel(), nil, mover)
	if mo.Mode != ModeTimer {
		t.Fatalf("default mode should be timer, got %q", mo.Mode)
	}
	cases := []struct {
		at    time.Duration
		level string
	}{{59 * time.Minute, ""}, {60 * time.Minute, LevelWatch}, {119 * time.Minute, LevelWatch}, {120 * time.Minute, LevelAlert}, {8 * time.Hour, LevelAlert}}
	for _, c := range cases {
		alerts, judged := mo.Scan(start.Add(c.at))
		if judged != 1 {
			t.Fatalf("%s: moving ship should be judged", c.at)
		}
		if c.level == "" {
			if len(alerts) != 0 {
				t.Fatalf("%s: want nothing, got %+v", c.at, alerts)
			}
			continue
		}
		if len(alerts) != 1 || alerts[0].Level != c.level || alerts[0].Reason != ReasonTimer {
			t.Fatalf("%s: want %s (timer), got %+v", c.at, c.level, alerts)
		}
	}
	// MaxSilence cap: live minutes stop at 360
	alerts, _ := mo.Scan(start.Add(8 * time.Hour))
	if alerts[0].LiveMinutes != int(MaxSilence/time.Minute) || alerts[0].SilentMinutes != int(MaxSilence/time.Minute) {
		t.Fatalf("silence should be capped at MaxSilence: %+v", alerts[0])
	}
}

func TestTimerThresholdsConfigurable(t *testing.T) {
	mo := timerMonitor(emptyModel(), nil, mover)
	mo.WatchMinutes, mo.AlertMinutes = 30, 45
	if a, _ := mo.Scan(start.Add(30 * time.Minute)); len(a) != 1 || a[0].Level != LevelWatch {
		t.Fatalf("30 min: want watch, got %+v", a)
	}
	if a, _ := mo.Scan(start.Add(45 * time.Minute)); len(a) != 1 || a[0].Level != LevelAlert {
		t.Fatalf("45 min: want alert, got %+v", a)
	}
}

func TestTimerIgnoresSlowShips(t *testing.T) {
	slow := mover
	slow.SpeedKn = MinSpeedKn - 0.1
	mo := timerMonitor(emptyModel(), nil, slow)
	if a, judged := mo.Scan(start.Add(3 * time.Hour)); len(a) != 0 || judged != 0 {
		t.Fatalf("slow ship: not judged, no alerts; got judged=%d %+v", judged, a)
	}
}

func TestTimerRespectsFeedOutage(t *testing.T) {
	// Feed down for minutes 30-39 of the silence (> MaxFeedDownMin): not judged at all
	outage := func(minute int64) bool { off := minute - start.Unix()/60; return off < 30 || off > 39 }
	mo := timerMonitor(emptyModel(), outage, mover)
	if a, judged := mo.Scan(start.Add(3 * time.Hour)); len(a) != 0 || judged != 0 {
		t.Fatalf("feed outage during the silence: want nothing, got judged=%d %+v", judged, a)
	}
	// A 3-minute blip is tolerated, but only live minutes count
	blip := func(minute int64) bool { off := minute - start.Unix()/60; return off < 30 || off > 32 }
	mo = timerMonitor(emptyModel(), blip, mover)
	if a, _ := mo.Scan(start.Add(62 * time.Minute)); len(a) != 0 {
		t.Fatalf("62 min with 3 down = 59 live: want nothing yet, got %+v", a)
	}
	if a, _ := mo.Scan(start.Add(63 * time.Minute)); len(a) != 1 || a[0].Level != LevelWatch || a[0].LiveMinutes != 60 {
		t.Fatalf("63 min with 3 down = 60 live: want watch, got %+v", a)
	}
}

func TestTimerIgnoresShipsLeavingTheFeedArea(t *testing.T) {
	leaving := mover
	leaving.Lon, leaving.SpeedKn = 15.9, 20 // heading east out of the box within minutes
	mo := timerMonitor(emptyModel(), nil, leaving)
	if a, _ := mo.Scan(start.Add(3 * time.Hour)); len(a) != 0 {
		t.Fatalf("ship projected out of the feed area: want nothing, got %+v", a)
	}
}

// tieredModel: three cells with known reception (~2%, ~10%, ~30%), each with
// a third of the heard reports → one cell per tier.
func tieredModel(poor, medium, good ais.Position) *reception.Model {
	return reception.Fit(map[h3.Cell]reception.Counts{
		grid.CellOf(poor):   {Present: 5000, Heard: 100},
		grid.CellOf(medium): {Present: 1000, Heard: 100},
		grid.CellOf(good):   {Present: 333, Heard: 100},
	}, 20)
}

func TestTierAttachedAndSorting(t *testing.T) {
	at := func(mmsi int64, lat, lon float64, silentFor time.Duration) ais.Position {
		p := mover
		p.MMSI, p.Lat, p.Lon = mmsi, lat, lon
		p.Time = start.Add(-silentFor)
		return p
	}
	poor := at(1, 55.0, 11.0, 70*time.Minute)
	medium := at(2, 56.0, 11.0, 65*time.Minute)
	good := at(3, 57.0, 11.0, 61*time.Minute)
	unknown := at(4, 57.5, 8.0, 100*time.Minute)
	goodLong := at(5, 57.0, 11.0, 90*time.Minute)
	alertPoor := at(6, 55.0, 11.0, 150*time.Minute)

	mo := timerMonitor(tieredModel(poor, medium, good), nil, poor, medium, good, unknown, goodLong, alertPoor)
	alerts, _ := mo.Scan(start)
	var got []string
	for _, a := range alerts {
		got = append(got, fmt.Sprintf("%s/%s/%d", a.Level, a.Tier, a.MMSI))
	}
	if len(alerts) != 6 {
		t.Fatalf("want 6 alerts, got %v", got)
	}
	order := []int64{6, 5, 3, 2, 1, 4}
	tiers := []string{TierPoor, TierGood, TierGood, TierMedium, TierPoor, TierUnknown}
	for i, a := range alerts {
		if a.MMSI != order[i] || a.Tier != tiers[i] {
			t.Fatalf("order: want MMSIs %v with tiers %v, got %v", order, tiers, got)
		}
	}
	// Tier and reason travel with events (JSON)
	ev := mo.Diff(start, alerts)
	b, _ := json.Marshal(ev[0])
	if !strings.Contains(string(b), `"tier":"poor"`) || !strings.Contains(string(b), `"reason":"timer"`) {
		t.Fatalf("event JSON should carry tier and reason: %s", b)
	}
}

func TestTimerWithoutReceptionModel(t *testing.T) {
	mo := timerMonitor(nil, nil, mover)
	a, _ := mo.Scan(start.Add(61 * time.Minute))
	if len(a) != 1 || a[0].Tier != TierUnknown {
		t.Fatalf("no reception model: still flags, tier unknown; got %+v", a)
	}
}
