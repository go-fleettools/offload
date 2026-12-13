package startbench

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// heavy draws a log-normal start-up time (median 10 ms, sigma 0.4) with a heavy
// tail: one draw in ten is up to 5x slower, as a cold cache or a scheduler
// hiccup would make it.
func heavy(rng *rand.Rand, shift float64) time.Duration {
	v := 10 * math.Exp(0.4*rng.NormFloat64()) * shift
	if rng.IntN(10) == 0 {
		v *= 1 + 4*rng.Float64()
	}
	return time.Duration(v * float64(time.Millisecond))
}

// simulate runs one synthetic measurement of four labels: old, twin (the A/A
// control of old), same and shifted. All draw from one distribution except
// shifted, whose scale is multiplied by shift. It returns the verdicts of
// "same" and "shifted" against "old".
func simulate(seed uint64, rounds int, shift float64) (same, shifted string) {
	rng := rand.New(rand.NewPCG(seed, 99))
	s := map[string][]time.Duration{}
	for r := 0; r < rounds; r++ {
		for _, l := range []string{"old", "twin", "same"} {
			s[l] = append(s[l], heavy(rng, 1))
		}
		s["shifted"] = append(s["shifted"], heavy(rng, shift))
	}
	floor := Floor(s, []Pair{{"old", "twin"}}, seed)
	med := func(l string) time.Duration { return Summarize(l, s[l]).Median }
	return Verdict(med("same")-med("old"), floor), Verdict(med("shifted")-med("old"), floor)
}

// TestNullSimulationFalseVerdicts: when every label draws from the same
// distribution, a false faster/slower verdict must stay at or under 5 % (plus
// a tolerance for the sample: with 400 runs the standard error of a 5 % rate
// is 1.1 points, so 8 % is under three sigma of a true 5 % and the bound that
// is asserted).
func TestNullSimulationFalseVerdicts(t *testing.T) {
	const runs, rounds = 400, 30
	false_ := 0
	for i := 0; i < runs; i++ {
		if v, _ := simulate(uint64(1000+i), rounds, 1); v != "not measurable" {
			false_++
		}
	}
	rate := float64(false_) / runs
	t.Logf("null simulation: %d of %d runs gave a false verdict (%.2f %%), %d rounds each", false_, runs, 100*rate, rounds)
	if rate > 0.08 {
		t.Fatalf("false verdict rate %.2f %% over the 8 %% tolerance (target 5 %%)", 100*rate)
	}
}

// TestRealShiftIsDetected: a shift of 80 % of the median, several times the
// spread of a median of 30 rounds, is called slower in nearly every run.
func TestRealShiftIsDetected(t *testing.T) {
	const runs, rounds = 200, 30
	hit := 0
	for i := 0; i < runs; i++ {
		if _, v := simulate(uint64(5000+i), rounds, 1.8); v == "slower" {
			hit++
		}
	}
	t.Logf("real +80 %% shift detected in %d of %d runs", hit, runs)
	if hit < runs*9/10 {
		t.Fatalf("shift detected %d of %d times", hit, runs)
	}
}
