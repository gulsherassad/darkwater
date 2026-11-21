package detect

import (
	"testing"
	"time"

	"github.com/gulsherassad/darkwater/internal/ais"
)

// group scans n slow ships ~33 m apart in a line, once a minute for an hour.
func group(d *EncounterDetector, n int) {
	for m := 0; m <= 60; m++ {
		var ships []ais.Position
		for i := 0; i < n; i++ {
			p := pos(219000300+int64(i), float64(m), 55.5+float64(i)*0.0003, 11.0)
			p.SpeedKn = 0.5
			ships = append(ships, p)
		}
		d.Scan(t0.Add(time.Duration(m)*time.Minute), ships)
	}
}

func countStarts(events []EncounterEvent) int {
	n := 0
	for _, e := range events {
		if e.Kind == EncounterStart {
			n++
		}
	}
	return n
}

func TestCrowdIgnored(t *testing.T) {
	d := NewEncounterDetector()
	got := encEvents(d)
	group(d, 5) // 5 boats within ~130 m: each has 4 neighbours
	if n := countStarts(*got); n != 0 {
		t.Fatalf("a crowd of 5 is a harbour, not a transfer: got %d encounters", n)
	}
}

func TestThreeShipsStillCount(t *testing.T) {
	d := NewEncounterDetector()
	got := encEvents(d)
	group(d, 3) // e.g. two tankers plus a bunker barge: each has 2 neighbours
	if n := countStarts(*got); n != 3 {
		t.Fatalf("3 ships together should still report their 3 pairs, got %d", n)
	}
}
