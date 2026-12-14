// Package tools retains build-time-only dependencies in go.mod.
// The gnmi_cli patch (patches/0001-Updated-to-filter-and-write-to-file.patch)
// adds an import of golang.org/x/crypto/ssh/terminal, which in x/crypto v0.24.0+
// depends on golang.org/x/term. Since this import is only added by a post-vendor
// patch (not present in the original source), go mod tidy would otherwise strip
// golang.org/x/term from go.mod.
// gnmi_cli also needs github.com/openconfig/gnmi/cli, which the Makefile copies
// into vendor; it imports txtpbfmt/parser, which go mod vendor would otherwise omit.
package tools

import (
	_ "github.com/protocolbuffers/txtpbfmt/parser"
	_ "golang.org/x/term"
)
