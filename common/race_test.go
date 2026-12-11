//go:build race

package common

// The race detector doubles util.ReadAll's allocation, so memory-bound tests
// widen their threshold under -race instead of skipping in CI.
const raceEnabled = true
