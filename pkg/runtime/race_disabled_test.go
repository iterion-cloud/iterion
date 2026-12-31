//go:build !race

package runtime

// raceEnabled reports whether the test binary runs under the race detector.
const raceEnabled = false
