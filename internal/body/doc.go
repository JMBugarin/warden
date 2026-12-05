// Package body validates the buffered request body that Envoy forwards with
// with_request_body. It fails closed on oversized, partial, malformed or
// JSON-RPC 2.0 batch payloads and extracts the MCP method and tool name.
package body
