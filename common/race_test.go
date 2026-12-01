//go:build race

package common

// The race detector disables compiler optimizations that elide copies, so
// allocation measurements under -race do not reflect production builds.
const raceEnabled = true
