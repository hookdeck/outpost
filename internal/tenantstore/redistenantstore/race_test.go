//go:build race

package redistenantstore_test

// raceEnabled skips allocation tests: the race detector changes allocations.
const raceEnabled = true
