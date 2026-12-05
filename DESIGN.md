# Warden design

Status: design phase. Nothing here is implemented yet. This document fixes the
requirements and the decisions the implementation must follow.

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
   4. taint     read chain taint; record taint for ingestion tools
   5. budget    atomic consume for the chain and tool class
   ▼
OK (with headers for the upstream) or Denied (403, JSON-RPC error body)
```

Any error, timeout or unexpected state in any stage is a deny. The handler has
one success return, after all five stages succeed.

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
- **Binding (RFC 8693).** The token's `act.sub` must equal the authenticated
  agent identity. Nested `act` claims give the delegation chain, outermost
  first. A chain longer than the configured depth, a repeated actor, or an
  actor not allowed to delegate is denied.
- **Chain key.** Budgets and taint use a chain key derived from claims the
  agent cannot reset by fetching a new token: issuer, user `sub`, the root
  actor, and the IdP session (`sid`). The client-controlled `Mcp-Session-Id`
  header is never part of the key. Open question for review: the fallback
  when the IdP issues no `sid`.

## Requirement 2: body handling

**Release prerequisite.** Warden is not accepted as meeting requirement 2,
and no release claims it, until the Envoy configuration that fronts it sets
`with_request_body.allow_partial_message: false` on the `ext_authz` filter.
That has to come from one of:

- a kube-agentic-networking translator release that emits `false` (or makes
  it configurable), pinned by version; or
- an integration path the project explicitly supports for that setting.

Warden does not patch generated Envoy configuration out of band. Acceptance
needs both of these:

- the generated configuration, read from Envoy's `/config_dump`, shows
  `allow_partial_message: false` and `failure_mode_allow: false`;
- the oversized, partial, malformed and batch cases of the chaos suite are
  rejected end to end through Envoy, not only in Warden's unit tests.

**Downstream checks.** Independently of Envoy, Warden denies, before any
policy runs, when:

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

- Valkey (Redis protocol) is the only enforcing store. One Lua script per
  check does the read, compare and increment atomically (`EVALSHA`), with the
  window TTL set on first use.
- Keys: `warden:budget:{chain}:{tool_class}:{window}`; the hash tag keeps a
  chain's keys in one cluster slot.
- When Valkey is unavailable or slow past its deadline, the request is denied.
- The in-memory implementation exists only as a benchmark baseline and cannot
  be selected in a deployment manifest.

## Requirement 4: taint

- Policy marks tools as `untrusted_ingestion` or `high_impact`.
- Taint is recorded when an ingestion call is **authorized**, before its
  response can reach the agent, so no window exists where the agent holds
  untrusted content and an untainted chain.
- Taint attaches to the chain key, so sub-agents inherit it through `act`.
- A tainted chain calling a high-impact tool gets a deny, or a downgrade
  (for example a dry-run route or a required approval header) if the policy
  says so.
- **Taint outlives the chain.** A chain must never be able to make a request
  after its taint record is gone. Warden enforces that with a bound on chain
  lifetime:
  - `max_chain_lifetime` (configuration, for example 24 h) caps how long one
    delegation chain may act. A chain's age runs from the user's
    authentication time (`auth_time` in the subject token, or its `iat` when
    the IdP omits `auth_time`). Warden denies every request from a chain
    older than `max_chain_lifetime`, so continuing past it takes a new login
    and therefore a new chain.
  - The taint record's TTL is at least `max_chain_lifetime` from the moment
    of tainting. A policy may set a longer TTL, never a shorter one: policy
    reload rejects a taint TTL below `max_chain_lifetime`.
  - Refreshing or exchanging tokens keeps the chain key, which is built from
    the subject, the actor chain and the IdP session, never from a token ID.
    A refresh therefore cannot clear taint.
- **Lost state is not clean state.** Valkey runs with persistence (AOF) and
  `maxmemory-policy noeviction`. Warden stores an epoch key, created once,
  and records the epoch with each chain's first sighting. If the epoch
  changes or a chain's record is missing while its age shows it predates the
  current epoch, its taint state is unknown, and Warden denies its
  high-impact calls. The chaos suite includes a Valkey restart with data loss.
- Valkey errors deny high-impact calls.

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
| Request from a chain older than `max_chain_lifetime` | deny |
| Valkey restarted with data loss, then a high-impact call from an older chain | deny |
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
