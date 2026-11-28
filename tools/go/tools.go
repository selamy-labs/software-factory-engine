//go:build tools

// Package tools pins modules that Bazel builds from go.mod but that no
// checked-in Go file imports directly: the quality tools, and the runtime
// modules of the generated protobuf package (which lives in bazel-bin).
// Without these imports `go mod tidy` would demote them to indirect and
// `bazel mod tidy` would drop their repositories.
package tools

import (
	_ "buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
	_ "github.com/googleapis/api-linter/v2/cmd/api-linter"
	_ "google.golang.org/genproto/googleapis/api/annotations"
	_ "google.golang.org/protobuf/proto"
	_ "honnef.co/go/tools/cmd/staticcheck"
)
