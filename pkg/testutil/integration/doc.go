//go:build integration

// Package integration owns the opt-in, serial Docker Swarm used by real
// deployment tests. It refuses pre-existing Swarms and only cleans resources
// carrying its run label. Tests using this package must be tagged integration.
package integration
