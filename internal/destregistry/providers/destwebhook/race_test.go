//go:build race

package destwebhook

// raceEnabled skips allocation tests: the race detector changes allocations.
const raceEnabled = true
