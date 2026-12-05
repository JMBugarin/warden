// Package identity verifies the user OIDC access token and binds it to the
// calling agent identity (SPIFFE ID or Kubernetes ServiceAccount). Delegation
// follows RFC 8693: the token act claim must name the authenticated peer, and
// nested act claims form the delegation chain.
package identity
