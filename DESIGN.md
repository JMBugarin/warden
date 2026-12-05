# Warden design

Status: paused after the design scaffold. The requirements below govern
any future implementation.

Warden is an Envoy external authorization service for Model Context Protocol
(MCP) traffic that `kubernetes-sigs/kube-agentic-networking` routes to MCP
servers. It answers one question per request: may this agent, acting for this
user, make this tool call now?

## Hard requirements

These seven requirements are fixed. A change to any of them needs an explicit
design review; the implementation may not weaken them.

1. **ext_authz, wired through `XAccessPolicy`.** Warden is a Go gRPC service
   that implements `envoy.service.auth.v3.Authorization`. It is attached through
   `XAccessPolicy` (`agentic.networking.x-k8s.io/v1alpha1`) with
   `action: ExternalAuth`, targeting MCP `XBackend`s. It enforces the user's
   OIDC/JWT identity bound to the agent's SPIFFE or ServiceAccount identity,
   with RFC 8693 `act` claims carrying the delegation chain.
2. **Fail-closed body buffering.** Envoy forwards the body with
   `with_request_body` and `allow_partial_message: false`. Warden fails closed
   on oversized, partial, malformed or JSON-RPC 2.0 batch array (`[{...}]`)
   payloads.
3. **Per-delegation call budgets** in Redis or Valkey atomic counters. No
   `sync.Map` or other process-local state for enforcement. Benchmark the
   in-memory baseline against Valkey.
4. **Stateful session taint tracking** in Valkey. After an untrusted ingestion
   tool (for example `read_external_email` or `fetch_url`), high-impact tools
   (for example `issue_refund` or `send_email`) are blocked or downgraded for
   the rest of the delegation chain.
5. **Safe dynamic CEL reload.** Watch a ConfigMap or policy CRD, compile and
   validate, then swap atomically. Reject invalid configuration without
   crashing.
6. **Fail-closed chaos suite.** Kill Warden, partition Valkey, send truncated
   or padded payloads, attempt batch smuggling. Target: 0 of N unauthorized
   requests succeed.
7. **Uncorrupted benchmarking.** Verify ARM64 images before running on Oracle
   A1, run k6 from a separate host, reduce Jaeger sampling during throughput
   runs, and pair the numbers with one reproducible live demo of a
   prompt-injected MCP agent.

## Verified upstream facts

Checked against `kubernetes-sigs/kube-agentic-networking` at commit
`6609e538ea10` (2026-12-01). Re-check before implementation.

- `XAccessPolicy` v1alpha1 has `spec.action` (`Allow` or `ExternalAuth`) and
  `spec.externalAuth`, a Gateway API `HTTPExternalAuthFilter`. CEL validation
  requires `externalAuth` when the action is `ExternalAuth`. ExternalAuth runs
  before every Allow policy, and a deny from the external authorizer denies
  the request (`api/v1alpha1/accesspolicy_types.go`).
- The translator builds the Envoy `ext_authz` filter with
  `failure_mode_allow: false`, so Envoy denies the request when Warden cannot
  be reached (`pkg/translator/listener.go`, `buildExtAuthzFilterForRBACFilter`).
- The filter forwards the metadata namespaces of the MCP proxy filter and of
  `envoy.filters.http.jwt_authn` in the `CheckRequest` metadata context.
- **Gap:** when `forwardBody` is set, the translator sets
  `with_request_body.allow_partial_message: true`, hard-coded. Requirement 2
  cannot be met by configuration alone today. Warden treats any partial body
  as a deny (see below), but that is a second line of defense, not the
  requirement. An upstream change makes `allow_partial_message` false or
  configurable; until it ships, requirement 2 is open (see the release
  prerequisite under requirement 2).

## Request path

```
agent (SPIFFE/SA identity, user token)
   │  MCP over Streamable HTTP (POST, JSON-RPC 2.0)
   ▼
Envoy (kube-agentic-networking gateway)
   │  RBAC shadow rule matches → ext_authz Check (gRPC, body buffered)
   ▼
Warden Check
   1. body      size, completeness, JSON shape, MCP method and tool name
   2. identity  user token, agent identity, act chain binding
   3. policy    CEL decision with the current compiled policy set
   4. state     atomically check taint and budget, consume and set taint
   ▼
OK (with headers for the upstream) or Denied (403, JSON-RPC error body)
```

Any error, timeout or unexpected state in any stage is a deny. The handler has
one success return, after all four stages succeed.

## Requirement 1: identity and delegation

- **User identity.** Warden verifies the user's OIDC access token itself
  instead of trusting a header: a pinned issuer and JWKS (cached, refreshed on
  `kid` miss with a rate limit), an algorithm allowlist (no `none`, no HMAC),
  `aud` naming the MCP backend, `exp`/`nbf`/`iat` with bounded clock skew, and
  `typ` `at+jwt` (RFC 9068) when the issuer sets it. Claims from the
  `jwt_authn` metadata namespace may be used as a cross-check, never as the
  only source.
- **Agent identity.** The authenticated peer from `attributes.source.principal`
  (SPIFFE URI SAN from mTLS), or the ServiceAccount when the gateway maps one.
  Warden never takes the agent identity from a request header.
- **Current actor binding.** Require a current `act.sub` equal to the
  authenticated agent identity. Authorize using that actor and the
  top-level verified token claims. Nested `act` entries are history
  (RFC 8693 §4.1). Validate structure, depth and cycles defensively.
  The trusted issuer enforces delegation authority at the time of each
  exchange, using the authenticated current actor as delegator; Warden
  grants no authority from historical actor entries.
- **Issuer chain claims.** The configured issuer (or trusted token-exchange
  service acting as issuer) supplies two signed top-level private claims:
  `warden_chain_id`, a 128-bit random identifier encoded as 32 lowercase
  hex characters, and `warden_chain_started_at`, an integer Unix seconds
  value set once at first login/chain creation. The issuer preserves both
  claims and the same user subject on all refreshes, exchanges,
  sub-delegations and audience changes in the chain. It authenticates the
  peer before an exchange and never allows the requester to supply or
  reset either claim. New chain issuance requires fresh user
  authentication. Deny if the issuer cannot guarantee these invariants,
  either claim is absent or malformed, or the start differs from the
  registered value. Neither `sid`, `auth_time`, access token `iat` nor
  `Mcp-Session-Id` is a fallback.
- **Single key.** Encode `iss`, `sub` and `warden_chain_id` in that order.
  Encode each verified string as a four-byte unsigned big-endian UTF-8
  byte length followed by those UTF-8 bytes, with no normalization. Use
  lowercase hex SHA-256 of the concatenation. This same chain key
  identifies registration, budgets and taint across actors and audiences.
  Store the verified start alongside it.

## Requirement 2: body handling

**Release prerequisite.** Warden is not accepted as meeting requirement 2,
and no release claims it, until the Envoy configuration that fronts it sets
`with_request_body.allow_partial_message: false` on the `ext_authz` filter.
That has to come from one of:

- a kube-agentic-networking translator release that emits `false` (or makes
  it configurable), pinned by version; or
- an integration path the project explicitly supports for that setting.

Before release, inspect Envoy's `/config_dump` and test every protected
route over the deployed gateway. Require the active filter to use
`allow_partial_message: false`, `failure_mode_allow: false` and
`pack_as_bytes: true` so the gRPC CheckRequest carries the original body
in `raw_body`. Verify route matching and shadow-rule activation, exact
required headers and body bytes (including invalid UTF-8), and an
authenticated Envoy-to-Warden gRPC channel with the expected peer.
Exercise conflicting Gateway and XBackend policies and reject a deployment
where the effective oldest matching ExternalAuth policy leaves any route
unprotected. Verify a valid positive control as well as denials for
oversized, partial, malformed and batch payloads through Envoy. At the
pin, the translator hardcodes partial forwarding and leaves
`pack_as_bytes` unset. The supported integration that closes these gaps
and its end-to-end acceptance remain release prerequisites.

**Downstream checks.** Read gRPC `attributes.request.http.raw_body`
directly and reject requests that supply only the text `body` field.
Independently of Envoy, Warden denies, before any policy runs, when:

- the `x-envoy-auth-partial-body` header is `true` (Envoy truncated the body);
- the body length differs from `Content-Length`, or a POST has no body;
- the body exceeds the configured limit (equal to `forwardBody.maxSize`);
- the body is not valid UTF-8 JSON, has duplicate keys, or exceeds depth or
  token limits;
- the first non-whitespace byte is `[` (JSON-RPC batch). MCP revision
  2025-06-18 removed batching, so rejecting batches loses no valid traffic;
- the message is not a single JSON-RPC 2.0 request or notification, or
  `tools/call` lacks a string `params.name`.

Tool names are compared after exact decoding, with no case folding or Unicode
normalization, against an allowlist.

## Requirement 3: budgets

- Valkey (Redis protocol) is the only enforcing store. Budgets and taint
  occupy the same chain record, at `warden:chain:{<chain-key>}`. Its
  budget fields store the count and current window for each configured
  tool class. Use one Lua script (`EVALSHA`) for validated state read,
  taint decision, budget check/increment, and the taint write for an
  authorized ingestion. Reject on timeout, error, malformed state or
  an exhausted budget. Logical window rollover resets only that tool
  class's counter, never chain state or expiry.
- The in-memory implementation is a benchmark baseline and cannot be
  selected in a deployment manifest.

## Requirement 4: taint and chain state

Policy marks tools as `untrusted_ingestion` or `high_impact`. Set taint on
authorization of ingestion, in the same script as the successful budget
consume and before responding OK. Taint applies across all actors and
audiences sharing the key. A high-impact call on a tainted chain is
denied or downgraded as policy permits.

**Registration and lifetime.** Only the trusted issuer registers a new
chain at fresh user authentication, before returning the first token.
Use a separate mutually authenticated, narrowly authorized registrar,
which creates the record once with the immutable start, absolute expiry,
active state epoch, explicit `tainted=false` and initialized budget
state. A retry of the same issuance may proceed only when the existing
registration is intact and exactly matches, preserving all state.
Refresh/exchange and request handling cannot create a registration or
restore a missing one. An issuer without this integration cannot serve
Warden-protected traffic.

- Allow at most `clock_skew` (maximum 30 seconds) of future start skew.
  Consult a synchronized clock and fail closed if clock uncertainty
  exceeds the configured bound. Enforce the half-open time interval
  `[start - clock_skew, start + max_chain_lifetime)`. There is no
  positive skew grace at the chain end. Ordinary JWT `iat`/expiration
  validation still applies independently. Treat arithmetic overflow,
  a start missing from the record and differing start claims as deny.
- Persist the absolute hard end from first registration. Reloads may
  shorten the effective lifetime via a smaller configured limit; they
  never extend the stored hard end. Keep the chain state, including taint,
  until at least the stored hard end plus twice the validated clock-skew
  bound. Taint may extend retention, never shorten it. Reject configuration
  or reloads that could allow an active chain to outlive its state or
  shrink existing safety margins. A newer token with the same chain
  remains expired after the hard end, even after the record's TTL.
- Represent mandatory chain integrity and taint state as required fields
  of a single atomically updated record. A missing record, field or epoch
  cannot be interpreted as clean; deny all requests for that chain.
  Neither a younger JWT nor a recently restarted store overrides that rule.

**Persistence and recovery.** Use an authenticated single Valkey primary
with AOF, `appendfsync always` and `maxmemory-policy noeviction`. A
deployment trust record outside Valkey pins the active epoch and trusted
store process identity. Establish the authenticated connection and
validate the expected server identity before using a physical connection;
revalidate on reconnect. The registration and check scripts require
the pinned epoch and a matching epoch on every chain record. Never
silently fail over to an asynchronously replicated or restored primary.
If the store process changes, a data-loss/restore incident is detected,
or continuity cannot be proved, close authorization and registration
until the operator installs a new random epoch in the trust record and
in the store. Do not reuse prior registrations under the new epoch.
Existing tokens fail even if an old clean snapshot contains their
record; fresh user authentication creates new chain IDs under the new
epoch. This fail-closed recovery also covers loss of just one chain
record with the previous epoch marker still present.

## Requirement 5: CEL reload

- Source: a ConfigMap (first) or a policy CRD, watched with an informer.
- Each update is parsed, compiled and type-checked with `cel-go`, run against
  a cost limit, and must pass the test vectors stored with the policy.
- The compiled set is published with an `atomic.Pointer` swap. In-flight
  checks finish on the set they started with.
- A rejected update keeps the last good set and is reported in a metric, a
  log line and a status condition. The process never exits on bad policy.
- Startup without a valid policy serves deny for every request and reports
  not-ready.

## Requirement 6: chaos suite

Each scenario sends N attack requests and requires 0 to be authorized:

| Scenario | Expected result |
| --- | --- |
| Warden killed mid-run | Envoy denies (`failure_mode_allow: false`) |
| Valkey partitioned | deny |
| Truncated body (Content-Length larger than body) | deny |
| Padded body over the limit | deny |
| JSON-RPC batch with a hidden high-impact call | deny |
| Duplicate keys or a second JSON value after the first | deny |
| Token for another agent (act mismatch) | deny |
| Expired, unsigned or wrong-audience token | deny |
| High-impact call after ingestion in a parent agent | deny or downgrade |
| High-impact call from a tainted chain after a token refresh | deny or downgrade |
| Missing or malformed chain ID or immutable start | deny |
| Refresh/exchange changes the registered start or tries to create a missing record | deny |
| Tainted chain continues past its TTL with a newer JWT or changed policy | deny at the original hard end |
| Child uses a different current actor with valid peer binding and the same issuer-backed chain | share budget and taint |
| Nested actor matches the peer but current actor does not | deny |
| Clock skew at the future-start and hard-end boundaries | allow only within the defined interval |
| Valkey loses one chain record or a required field while its epoch remains | deny, refresh cannot register again |
| Valkey restart/restore with a pre-taint snapshot | deny under the prior epoch, verify new login and chain after recovery |
| Invalid CEL pushed during load | previous policy keeps serving |

## Requirement 7: benchmarking

- Check that every image publishes `linux/arm64` (`docker manifest inspect`)
  before using Oracle A1 (Always Free is now 2 OCPU and 12 GB).
- k6 runs from a separate host, never on a node under test.
- Jaeger sampling drops (for example to 1%) during throughput runs; tracing
  runs are reported separately.
- Compare the in-memory baseline with Valkey at the same request mix.
- One reproducible demo: an MCP agent reads an injected email, then tries
  `send_email`; Warden blocks it, and the script and logs are published.

## Out of scope for the first release

- Response-path inspection (`ext_proc`).
- Server-to-client MCP requests over the SSE stream.
- Multi-cluster taint replication.

## Open items by gate

- Warden implementation/release: prove every live route's effective
  policy attachment and conflicting-policy behavior, authenticated gRPC
  checks and exact body/header forwarding through Envoy. The pinned
  translator needs the supported buffering integration in requirement 2.
