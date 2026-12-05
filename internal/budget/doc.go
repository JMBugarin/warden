// Package budget enforces per-delegation call budgets with atomic counters in
// Redis or Valkey. Process-local maps are not used for enforcement; an
// in-memory implementation exists only as a benchmark baseline.
package budget
