//go:build race

package testenv

// RaceEnabled distinguishes instrumented runs from native timing checks.
const RaceEnabled = true

// Allow for instrumented SQLite work in test watchdogs only.
const WatchdogScale = 4
