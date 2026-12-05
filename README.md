# Warden

> **Status: design phase, paused.** The repository holds the design and a
> buildable skeleton. No authorization logic exists yet, so do not deploy it.

Warden is an Envoy external authorization (`ext_authz`) service for agent
tool calls. It sits behind
[kube-agentic-networking](https://github.com/kubernetes-sigs/kube-agentic-networking)
and decides, per Model Context Protocol (MCP) request, whether an agent acting
for a user may call a tool right now.

It plugs into the project's `ExternalAuth` hook. That hook delegates the
decision to an external authorizer, and Warden is that authorizer: it binds
the user's identity to the agent's identity and carries state across calls.

## What it will enforce

- **Who is calling, for whom.** A verified OIDC token for the user, bound to
  the agent's SPIFFE or ServiceAccount identity through RFC 8693 `act` claims.
  A token issued to one agent does not work for another.
- **Only well-formed calls.** The buffered request body must be complete, at
  most the size limit, and a single JSON-RPC 2.0 message. Partial, padded,
  malformed and batch payloads are denied.
- **Budgets per delegation.** Atomic counters in Valkey cap calls per
  delegation chain and tool class.
- **Taint after untrusted input.** Once a chain calls an ingestion tool such
  as `fetch_url`, high-impact tools such as `send_email` are blocked or
  downgraded for the rest of that chain.
- **Policy as CEL, reloaded safely.** A bad policy update is rejected and the
  previous policy keeps serving.

Every failure path denies: a Warden outage (Envoy runs with
`failure_mode_allow: false`), a Valkey outage, a parse error and a policy
error all end in a deny.

## How it attaches

```yaml
apiVersion: agentic.networking.x-k8s.io/v1alpha1
kind: XAccessPolicy
metadata:
  name: tools-external-auth
  namespace: agents
spec:
  targetRefs:
    - group: agentic.networking.x-k8s.io
      kind: XBackend
      name: billing-mcp
  action: ExternalAuth
  externalAuth:
    protocol: GRPC
    backendRef:
      name: warden
      port: 9001
    forwardBody:
      maxSize: 65535
```

Illustrative only: the manifest set ships with the implementation.

## Repository layout

| Path | Purpose |
| --- | --- |
| `cmd/warden` | Service entry point |
| `internal/authz` | `envoy.service.auth.v3` Check handler that composes the stages |
| `internal/body` | Fail-closed body validation and MCP extraction |
| `internal/identity` | Token verification and agent binding (RFC 8693) |
| `internal/policy` | CEL compile, validate and atomic swap |
| `internal/taint` | Chain taint in Valkey |
| `internal/budget` | Atomic budgets in Valkey, plus the in-memory baseline |
| `deploy/` | Kubernetes manifests (planned) |
| `test/chaos/` | Fail-closed chaos suite (planned) |
| `bench/` | k6 scenarios and published results (planned) |

## Design

[DESIGN.md](DESIGN.md) fixes the seven hard requirements, the verified
upstream facts and the per-stage decisions. One upstream finding shapes it:
the kube-agentic-networking translator currently hard-codes
`allow_partial_message: true` for forwarded bodies. Warden therefore denies
any request that Envoy marks as partial, and the gap is reported upstream.

## Development

Go 1.26 or later.

```sh
go build ./...
go vet ./...
go test ./...
```

## License

Apache License 2.0. See [LICENSE](LICENSE).
