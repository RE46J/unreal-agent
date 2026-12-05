//go:build !linux

package main

// These kernel counters come from Linux procfs and cgroupfs, not Go memory
// accounting. Omit unavailable fields rather than reporting zero.
func readProcessMemoryStats() processMemoryStats { return processMemoryStats{} }
