package detect

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	h3 "github.com/uber/h3-go/v4"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/grid"
	"github.com/gulsherassad/darkwater/internal/reception"
	"github.com/gulsherassad/darkwater/internal/tracker"
)

// A ship moving east at 5 kn: stays inside the study area for the full 6 h.
var mover = ais.Position{MMSI: 219000002, Name: "MOVER", Lat: 55.7, Lon: 12.6, SpeedKn: 5, CourseDeg: 90, Time: start}

// Every cell on mover's projected path hears 1% of minutes: the model judges
// every minute, and 2 h of silence there is unremarkable (0.99^120 ≈ 0.3).
func poorPathModel() *reception.Model {
	counts := map[h3.Cell]reception.Counts{}
	for m := 0.0; m <= 400; m++ {
		lat, lon := Project(mover, m)
		counts[grid.CellOf(ais.Position{Lat: lat, Lon: lon})] = reception.Counts{Present: 1000, Heard: 10}
	}
	return reception.Fit(counts, 20)
}

// No cell has data: the model can't judge anything.
func emptyModel() *reception.Model { return reception.Fit(map[h3.Cell]reception.Counts{}, 20) }

func monitorFor(m *reception.Model, p ais.Position, alive FeedAlive) *Monitor {
	store := tracker.New()
	store.Update(p)
	mo := NewMonitor(m, store, alive)
	mo.Mode = ModeModel // the fallback timer belongs to model mode
	return mo
}

func TestFallbackFiresWhenModelCantJudge(t *testing.T) {
	mo := monitorFor(emptyModel(), mover, nil)
	if alerts, judged := mo.Scan(start.Add(89 * time.Minute)); len(alerts) != 0 || judged != 0 {
		t.Fatalf("89 min: want nothing yet, got judged=%d %+v", judged, alerts)
	}
	alerts, _ := mo.Scan(start.Add(90 * time.Minute))
	if len(alerts) != 1 || alerts[0].Level != LevelWatch || alerts[0].Reason != ReasonTimeout {
		t.Fatalf("90 min: want 1 watch (timeout), got %+v", alerts)
	}
	ev := mo.Diff(start.Add(90*time.Minute), alerts)
	b, _ := json.Marshal(ev[0])
	if !strings.Contains(string(b), `"reason":"timeout"`) {
		t.Fatalf("event JSON should carry the reason: %s", b)
	}
}

func TestFallbackDisabled(t *testing.T) {
	mo := monitorFor(emptyModel(), mover, nil)
	mo.FallbackMinutes = 0
	if alerts, _ := mo.Scan(start.Add(3 * time.Hour)); len(alerts) != 0 {
		t.Fatalf("fallback off: want no alerts, got %+v", alerts)
	}
}

func TestFallbackDefersToModelWhenItCanJudge(t *testing.T) {
	mo := monitorFor(poorPathModel(), mover, nil)
	alerts, judged := mo.Scan(start.Add(2 * time.Hour))
	if judged != 1 || len(alerts) != 0 {
		t.Fatalf("model judged the whole silence and found it normal: want no alerts, got judged=%d %+v", judged, alerts)
	}
}

func TestFallbackIgnoresSlowShips(t *testing.T) {
	slow := mover
	slow.SpeedKn = MinSpeedKn - 0.1
	mo := monitorFor(emptyModel(), slow, nil)
	if alerts, _ := mo.Scan(start.Add(3 * time.Hour)); len(alerts) != 0 {
		t.Fatalf("slow ship: want no alerts, got %+v", alerts)
	}
}

func TestFallbackRespectsFeedOutage(t *testing.T) {
	// Feed down for minutes 30-39 of the silence (> MaxFeedDownMin)
	outage := func(minute int64) bool {
		off := minute - start.Unix()/60
		return off < 30 || off > 39
	}
	mo := monitorFor(emptyModel(), mover, outage)
	if alerts, _ := mo.Scan(start.Add(3 * time.Hour)); len(alerts) != 0 {
		t.Fatalf("feed outage during the silence: want no alerts, got %+v", alerts)
	}

	// A 3-minute blip is tolerated, but those minutes don't count as live silence
	blip := func(minute int64) bool {
		off := minute - start.Unix()/60
		return off < 30 || off > 32
	}
	mo = monitorFor(emptyModel(), mover, blip)
	if alerts, _ := mo.Scan(start.Add(92 * time.Minute)); len(alerts) != 0 {
		t.Fatalf("92 min with 3 down = 89 live: want nothing yet, got %+v", alerts)
	}
	if alerts, _ := mo.Scan(start.Add(93 * time.Minute)); len(alerts) != 1 || alerts[0].Reason != ReasonTimeout {
		t.Fatalf("93 min with 3 down = 90 live: want a timeout watch, got %+v", alerts)
	}
}

func TestLiveMinutesStopAtStudyAreaEdge(t *testing.T) {
	// Heading east at 20 kn from 15.9°E leaves the box (lon ≤ 16) within minutes
	leaving := mover
	leaving.Lon, leaving.SpeedKn = 15.9, 20
	if n := LiveMinutes(leaving, start.Add(3*time.Hour), nil); n > 30 {
		t.Fatalf("minutes projected outside the study area must not count, got %d", n)
	}
	if n := LiveMinutes(mover, start.Add(10*time.Hour), nil); n != int(MaxSilence/time.Minute) {
		t.Fatalf("live minutes are capped at MaxSilence, got %d", n)
	}
}
