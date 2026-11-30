//go:build race

package transcript

// raceEnabled: under the race detector sync.Pool drops what is put back, so
// allocation counts measure the pool's misses, not this package's code.
const raceEnabled = true
