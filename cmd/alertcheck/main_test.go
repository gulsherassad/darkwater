package main

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 20, 19, 0, 0, 0, time.UTC)

func at(min int) fix { return fix{t: t0.Add(time.Duration(min) * time.Minute), sog: 10} }

func TestJudge(t *testing.T) {
	e := episode{LastSeen: t0, End: t0.Add(40 * time.Minute)}
	cases := []struct {
		name  string
		fixes []fix
		want  string
	}{
		{"heard by DMA mid-gap", []fix{at(-5), at(0), at(20), at(45)}, VerdictMiss},
		{"silent to both", []fix{at(-5), at(0), at(45)}, VerdictSilent},
		{"fix within a minute of last seen isn't evidence", []fix{at(-5), {t: t0.Add(30 * time.Second)}, at(45)}, VerdictSilent},
		{"never in DMA", nil, VerdictNoDMA},
		{"DMA only before", []fix{at(-5), at(0)}, VerdictOneSided},
	}
	for _, c := range cases {
		if got := Judge(e, c.fixes, nil).Verdict; got != c.want {
			t.Errorf("%s: want %q, got %q", c.name, c.want, got)
		}
	}
	// A DMA fix while our feed was down isn't a feed miss
	down := func(m int64) bool { return m != at(20).t.Unix()/60 }
	c := Judge(e, []fix{at(-5), at(20), at(45)}, down)
	if c.Verdict != VerdictSilent || c.DownFixes != 1 {
		t.Fatalf("fix during feed outage: want silent with 1 down fix, got %+v", c)
	}
}

func TestEpisodesGroupBySilence(t *testing.T) {
	ev := []event{
		{Time: t0.Add(30 * time.Minute), Kind: "escalate", MMSI: 1, Level: "alert", LastSeen: t0},
		{Time: t0.Add(10 * time.Minute), Kind: "open", MMSI: 1, Level: "watch", LastSeen: t0},
		{Time: t0.Add(40 * time.Minute), Kind: "reappeared", MMSI: 1, Level: "alert", LastSeen: t0},
		{Time: t0.Add(90 * time.Minute), Kind: "open", MMSI: 1, Level: "watch", Reason: "timeout", LastSeen: t0.Add(50 * time.Minute)},
	}
	eps := Episodes(ev)
	if len(eps) != 2 {
		t.Fatalf("want 2 episodes, got %+v", eps)
	}
	a, b := eps[0], eps[1]
	if a.Level != "alert" || a.EndKind != "reappeared" || a.Reason != "model" || a.SilentMinutes() != 40 {
		t.Fatalf("first silence wrong: %+v", a)
	}
	if b.EndKind != "" || b.Reason != "timeout" {
		t.Fatalf("second silence: still open, flagged by timeout: %+v", b)
	}
}
