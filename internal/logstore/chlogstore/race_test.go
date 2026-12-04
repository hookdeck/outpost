//go:build race

package chlogstore

// raceEnabled skips allocation tests: the race detector changes allocations.
const raceEnabled = true
