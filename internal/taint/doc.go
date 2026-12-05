// Package taint tracks session taint in Valkey. After an untrusted ingestion
// tool is authorized, high-impact tools are blocked or downgraded for the rest
// of the delegation chain.
package taint
