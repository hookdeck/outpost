package chlogstore

import "time"

// lookupWindowAges split a lookup by ID into time windows, newest first: up to
// a day old, a day to a week, a week to a month, and everything older. The
// tables are sorted by time, so each window reads only its own part of them.
var lookupWindowAges = []time.Duration{
	24 * time.Hour,
	7 * 24 * time.Hour,
	30 * 24 * time.Hour,
}

// retrieveByWindow calls retrieve with a condition on timeColumn for each
// window, newest first, until it returns a row. The windows don't overlap and
// together cover all times, future ones included. A miss therefore reads what
// one unbounded query would, at the cost of a few more round trips, and no
// retention setting is needed: windows past it are empty.
func retrieveByWindow[T any](timeColumn string, retrieve func(window string, args []any) (*T, error)) (*T, error) {
	now := time.Now()
	var end time.Time // zero for the newest window, which has no upper bound
	for _, age := range lookupWindowAges {
		start := now.Add(-age)
		window, args := timeColumn+" >= ?", []any{start}
		if !end.IsZero() {
			window += " AND " + timeColumn + " < ?"
			args = append(args, end)
		}
		row, err := retrieve(window, args)
		if err != nil || row != nil {
			return row, err
		}
		end = start
	}
	return retrieve(timeColumn+" < ?", []any{end})
}
