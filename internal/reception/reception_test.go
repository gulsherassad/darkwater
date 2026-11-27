package reception

import (
	"math"
	"path/filepath"
	"testing"

	h3 "github.com/uber/h3-go/v4"

	"github.com/gulsherassad/darkwater/internal/ais"
	"github.com/gulsherassad/darkwater/internal/grid"
)

func cell(lat, lon float64) h3.Cell {
	return grid.CellOf(ais.Position{Lat: lat, Lon: lon})
}

func TestSmoothing(t *testing.T) {
	good, poor, unseen := cell(55.7, 12.6), cell(57.0, 11.0), cell(56.5, 8.0)
	m := Fit(map[h3.Cell]Counts{
		good: {Present: 1000, Heard: 500}, // 50%
		poor: {Present: 1000, Heard: 100}, // 10%
	}, 20)

	if math.Abs(m.Global-0.3) > 1e-9 {
		t.Fatalf("global should be 0.3, got %.3f", m.Global)
	}
	if math.Abs(m.Prob(good)-0.5) > 0.01 {
		t.Fatalf("lots of data: should stay near its own 50%%, got %.3f", m.Prob(good))
	}
	if m.Prob(unseen) != m.Global {
		t.Fatalf("no data: should equal the global rate, got %.3f", m.Prob(unseen))
	}
}

func TestSilenceLogProb(t *testing.T) {
	c := cell(55.7, 12.6)
	m := Fit(map[h3.Cell]Counts{c: {Present: 1000, Heard: 500}}, 20)
	p := m.Prob(c)

	got := math.Exp(m.SilenceLogProb([]h3.Cell{c, c, c}))
	want := math.Pow(1-p, 3)
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("3 silent minutes: want %.6f, got %.6f", want, got)
	}
}

func TestSaveLoad(t *testing.T) {
	a, b := cell(55.7, 12.6), cell(57.0, 11.0)
	m := Fit(map[h3.Cell]Counts{a: {Present: 400, Heard: 100}, b: {Present: 50, Heard: 2}}, 20)

	path := filepath.Join(t.TempDir(), "model.csv")
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []h3.Cell{a, b} {
		if math.Abs(loaded.Prob(c)-m.Prob(c)) > 1e-12 || loaded.Data(c) != m.Data(c) {
			t.Fatalf("cell %s changed after save/load", c)
		}
	}
}

func TestTierCuts(t *testing.T) {
	// Sorted by chance: 1%, 5%, 10%, 20% (100 heard reports each) and 40% (300).
	// Total 700. The 20% cell is the first with ≥ 1/3 (233) of the reports below
	// it (300) → lo = 20%. No cell has ≥ 2/3 (467) below it, so the top tier is
	// just the best cell → hi = 40%.
	cs := map[h3.Cell]Counts{
		cell(55.0, 11.0): {Present: 10000, Heard: 100},
		cell(55.5, 11.0): {Present: 2000, Heard: 100},
		cell(56.0, 11.0): {Present: 1000, Heard: 100},
		cell(56.5, 11.0): {Present: 500, Heard: 100},
		cell(57.0, 11.0): {Present: 750, Heard: 300},
		cell(57.5, 11.0): {Present: 10, Heard: 5}, // too little data: ignored
	}
	m := Fit(cs, 0) // no smoothing: Prob = Heard/Present
	lo, hi := m.TierCuts(30)
	if math.Abs(lo-0.2) > 1e-9 || math.Abs(hi-0.4) > 1e-9 {
		t.Fatalf("want cuts 0.20 / 0.40, got %.3f / %.3f", lo, hi)
	}
	if lo, hi := Fit(map[h3.Cell]Counts{}, 20).TierCuts(30); lo != 0 || hi != 0 {
		t.Fatalf("no data: want 0, 0, got %g, %g", lo, hi)
	}
}
