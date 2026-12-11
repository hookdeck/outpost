//go:build race

package apirouter_test

// raceEnabled skips allocation tests: the race detector changes allocations.
const raceEnabled = true
