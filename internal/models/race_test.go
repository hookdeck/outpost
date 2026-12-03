//go:build race

package models_test

// raceEnabled skips allocation tests: the race detector changes allocations.
const raceEnabled = true
