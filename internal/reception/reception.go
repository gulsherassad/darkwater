package reception

import (
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"

	h3 "github.com/uber/h3-go/v4"
)

// Counts for one hexagon: ship-minutes DMA saw there, and how many the feed heard.
type Counts struct {
	Present, Heard int
}

// Model: per-hexagon chance that the feed hears a present ship in a given minute.
type Model struct {
	Global   float64 // overall hearing rate, used as the prior
	Strength float64 // how many "pretend observations" the prior is worth
	cells    map[h3.Cell]Counts
}

func Fit(counts map[h3.Cell]Counts, strength float64) *Model {
	present, heard := 0, 0
	for _, c := range counts {
		present += c.Present
		heard += c.Heard
	}
	global := 0.0
	if present > 0 {
		global = float64(heard) / float64(present)
	}
	return &Model{Global: global, Strength: strength, cells: counts}
}

// Data returns the raw counts for a cell (zero if we have no data there).
func (m *Model) Data(c h3.Cell) Counts {
	return m.cells[c]
}

// Cells lists every cell with data, sorted.
func (m *Model) Cells() []h3.Cell {
	cells := make([]h3.Cell, 0, len(m.cells))
	for c := range m.cells {
		cells = append(cells, c)
	}
	sort.Slice(cells, func(i, j int) bool { return cells[i] < cells[j] })
	return cells
}

// TierCuts splits cells with at least minData ship-minutes into three
// coverage tiers by hearing chance: poor < lo <= medium < hi <= good. Cut
// points are terciles weighted by the feed fixes heard in each cell, so each
// tier holds about a third of the ship reports the detector starts silences
// from (cmd/gapmodel takes terciles over training gaps, which start at feed
// fixes). Returns 0, 0 if no cell qualifies.
func (m *Model) TierCuts(minData int) (lo, hi float64) {
	type cw struct{ p, w float64 }
	var cs []cw
	total := 0.0
	for c, cnt := range m.cells {
		if cnt.Present >= minData && cnt.Heard > 0 {
			cs = append(cs, cw{m.Prob(c), float64(cnt.Heard)})
			total += float64(cnt.Heard)
		}
	}
	if len(cs) == 0 {
		return 0, 0
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].p < cs[j].p })
	// A cut is the first cell with at least a third (two thirds) of the
	// weight below it; that cell starts the next tier (as probs[n/3] in cmd/gapmodel).
	acc := 0.0
	lo, hi = cs[len(cs)-1].p, cs[len(cs)-1].p
	foundLo := false
	for _, c := range cs {
		if !foundLo && acc >= total/3 {
			lo, foundLo = c.p, true
		}
		if acc >= 2*total/3 {
			hi = c.p
			break
		}
		acc += c.w
	}
	return lo, hi
}

// Prob is the chance the feed hears a ship in cell c during one minute.
// Cells with little data are pulled toward the global rate.
func (m *Model) Prob(c h3.Cell) float64 {
	cnt := m.cells[c]
	return (float64(cnt.Heard) + m.Strength*m.Global) / (float64(cnt.Present) + m.Strength)
}

// SilenceLogProb is the log of the chance of hearing nothing for one minute
// in each of the given cells (one entry per silent minute).
// Logs are added instead of multiplying probabilities, which avoids
// tiny numbers rounding to zero.
func (m *Model) SilenceLogProb(cells []h3.Cell) float64 {
	sum := 0.0
	for _, c := range cells {
		p := math.Min(m.Prob(c), 0.999)
		sum += math.Log(1 - p)
	}
	return sum
}

// Save writes every cell's counts and probability to CSV, sorted for reproducibility.
func (m *Model) Save(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	cells := m.Cells()

	w := csv.NewWriter(f)
	w.Write([]string{"cell", "present", "heard", "prob"})
	for _, c := range cells {
		cnt := m.cells[c]
		w.Write([]string{
			c.String(),
			strconv.Itoa(cnt.Present),
			strconv.Itoa(cnt.Heard),
			fmt.Sprintf("%.4f", m.Prob(c)),
		})
	}
	w.Flush()
	return w.Error()
}

// Load reads a model saved by Save. Probabilities are recomputed from
// the counts, so the prior strength can be changed without re-fitting.
func Load(path string, strength float64) (*Model, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(rows) < 2 {
		return nil, errors.New("reception model file is empty")
	}

	counts := map[h3.Cell]Counts{}
	for _, r := range rows[1:] {
		if len(r) < 3 {
			continue
		}
		id, err := strconv.ParseUint(r[0], 16, 64) // cell IDs are written in hex
		if err != nil {
			return nil, fmt.Errorf("bad cell %q: %w", r[0], err)
		}
		present, _ := strconv.Atoi(r[1])
		heard, _ := strconv.Atoi(r[2])
		counts[h3.Cell(id)] = Counts{Present: present, Heard: heard}
	}
	return Fit(counts, strength), nil
}
