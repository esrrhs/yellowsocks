//go:build bindings

package main

// runningBindingsGeneration is true for the throwaway binary `wails build`
// compiles (and runs) to emit the TypeScript bindings. That binary shares this
// main(), so every side effect before wails.Run would happen for real: the
// single-instance claim would make it exit early, and the stale-proxy cleanup
// would touch the live installation. Skipping the setup keeps the build
// side-effect free and lets wails.Run do its one job.
const runningBindingsGeneration = true
