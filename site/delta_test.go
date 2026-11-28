package main

import (
	"math"
	"testing"
	"time"
)

func TestCardDeltas(t *testing.T) {
	built := time.Date(2026, 11, 28, 7, 30, 0, 0, time.UTC)
	pt := func(age time.Duration, v0, v1, v2 float64) scorePoint {
		return scorePoint{t: built.Add(-age), v: [nSeries]float64{v0, v1, v2, math.NaN(), math.NaN(), math.NaN(), math.NaN()}}
	}
	s := scores{Coverage: 100, Country: 97.43, City: 61.3, Built: built}
	hist := []scorePoint{
		pt(10*24*time.Hour, 90, 90, 90),
		pt(7*24*time.Hour+time.Hour, 99.96, 97.38, math.NaN()), // the one compared with
		pt(7*24*time.Hour-3*time.Hour, 50, 50, 50),             // inside the tolerance: also old enough, newer
		pt(2*24*time.Hour, 10, 10, 10),
	}
	got := cardDeltas(s, hist)
	// 100.0 - 50.0, 97.4 - 50.0, 61.3 - 50.0
	if got[0] != (cardDelta{"+50.0", true}) || got[1] != (cardDelta{"+47.4", true}) || got[2] != (cardDelta{"+11.3", true}) {
		t.Errorf("tolerance: %+v", got)
	}
	got = cardDeltas(s, hist[:2])
	// 100.0 - 100.0 (shown values equal) = none; 97.4 - 97.4 = none; NaN = none
	if got != ([3]cardDelta{}) {
		t.Errorf("equal or unknown: %+v", got)
	}
	got = cardDeltas(scores{Coverage: 99.8, Country: 97, City: 61, Built: built}, hist[:1])
	if got[0] != (cardDelta{"+9.8", true}) {
		t.Errorf("gain: %+v", got)
	}
	got = cardDeltas(scores{Coverage: 89.9, Country: 90, City: 90, Built: built}, hist[:1])
	if got[0] != (cardDelta{"-0.1", false}) || got[1].Text != "" {
		t.Errorf("drop: %+v", got)
	}
	if got := cardDeltas(s, hist[3:]); got != ([3]cardDelta{}) {
		t.Errorf("no week-old build: %+v", got)
	}
	if got := cardDeltas(scores{Coverage: 1}, hist); got != ([3]cardDelta{}) {
		t.Errorf("no build time: %+v", got)
	}
}
