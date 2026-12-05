// Package authz implements the envoy.service.auth.v3 Authorization gRPC
// service. Check composes the other packages in a fixed order (body, identity,
// policy, taint, budget) and denies on any error: no path returns OK without
// every stage succeeding.
package authz
