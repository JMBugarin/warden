// Package policy loads CEL policies from a ConfigMap or policy CRD, compiles
// and validates them, and swaps them in atomically. An invalid update is
// rejected and the last good policy stays active.
package policy
