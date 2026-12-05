// Command warden is an Envoy ext_authz service for MCP traffic routed by
// kube-agentic-networking. It is in the design phase: see DESIGN.md.
package main

import (
	"flag"
	"fmt"
	"os"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "0.0.0-dev"

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	fmt.Fprintln(os.Stderr, "warden: not implemented yet (design phase); see DESIGN.md")
	os.Exit(2)
}
