//go:build !race

package checker

// underRace is true when built with -race.
const underRace = false
