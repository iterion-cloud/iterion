package ciguard

import (
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
)

// This package runs whole in test-unit and again under -race in race-shard,
// inside one 2400 s package timeout on a shared four-core runner. Two kinds of
// work cost the race leg most and give the detector nothing to read:
//
//   - a mutation table runs the same single-threaded analysis once per case,
//     each over its own copy of the tree; under -race the regexp engine it
//     spends its time in is instrumented, about 8.5 times slower;
//   - a recipe witness spends its time in go and bash subprocesses, which the
//     detector does not instrument: under -race only the exec calls run.
//
// Under -race a mutation table therefore runs its first raceSampleCases cases,
// concurrently as every case does, so the state the cases share (content
// caches, compiled expressions) stays under the detector; a recipe witness is
// skipped. test-unit runs every case and every witness on each pull request.

// raceSampleCases is how many cases of a mutation table run under -race.
const raceSampleCases = 2

// raceFullEnv, set to any value, runs every case and every witness under
// -race too.
const raceFullEnv = "CIGUARD_RACE_FULL"

// raceTrimmed reports whether this run trims the work the race detector
// cannot read.
func raceTrimmed() bool {
	return raceEnabled && os.Getenv(raceFullEnv) == ""
}

// skipPastRaceSample skips case i of a mutation table under -race once the
// sample has run.
func skipPastRaceSample(t *testing.T, i int) {
	t.Helper()
	if raceTrimmed() && i >= raceSampleCases {
		t.Skipf("under -race a mutation table runs its first %d cases, concurrently; this case repeats the same single-threaded analysis, which test-unit runs (%s=1 runs it here)", raceSampleCases, raceFullEnv)
	}
}

// skipSubprocessWitnessUnderRace skips, under -race, a test whose work runs in
// go or bash subprocesses.
func skipSubprocessWitnessUnderRace(t *testing.T) {
	t.Helper()
	if raceTrimmed() {
		t.Skipf("its work runs in subprocesses the race detector does not instrument; test-unit runs it (%s=1 runs it here)", raceFullEnv)
	}
}

// TestTheRaceSampleKeepsItsCasesAndTheEscapeKeepsAll runs a table of four
// parallel cases through skipPastRaceSample: without -race every case runs;
// under -race the first raceSampleCases run and the others skip, unless
// raceFullEnv is set, which runs them all.
func TestTheRaceSampleKeepsItsCasesAndTheEscapeKeepsAll(t *testing.T) {
	const cases = 4
	ran := func(t *testing.T) []int {
		var mu sync.Mutex
		var got []int
		t.Run("table", func(t *testing.T) {
			for i := range cases {
				t.Run(strconv.Itoa(i), func(t *testing.T) {
					skipPastRaceSample(t, i)
					t.Parallel()
					mu.Lock()
					defer mu.Unlock()
					got = append(got, i)
				})
			}
		})
		slices.Sort(got)
		return got
	}
	all := []int{0, 1, 2, 3}
	want := all
	if raceEnabled {
		want = all[:raceSampleCases]
	}
	t.Setenv(raceFullEnv, "")
	if got := ran(t); !slices.Equal(got, want) {
		t.Errorf("race detector %v, %s unset: cases %v ran, want %v", raceEnabled, raceFullEnv, got, want)
	}
	t.Setenv(raceFullEnv, "1")
	if got := ran(t); !slices.Equal(got, all) {
		t.Errorf("race detector %v, %s=1: cases %v ran, want every case %v", raceEnabled, raceFullEnv, got, all)
	}
}
