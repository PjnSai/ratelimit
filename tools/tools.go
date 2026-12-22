//go:build tools

// Package tools lists the Go tools CI runs. They have their own go.mod, so
// Dependabot can update them without adding anything to the main one.
package tools

import _ "golang.org/x/vuln/cmd/govulncheck"
