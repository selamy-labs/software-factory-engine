package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

type githubCLI struct{}

// Get executes a bounded literal GET route using the established CLI identity.
func (githubCLI) Get(ctx context.Context, route string, into any) error {
	var output limitedBuffer
	options := procrun.Options{Stdout: &output, Stderr: io.Discard, Timeout: 10 * time.Second, WaitDelay: time.Second}
	args, err := readArguments(route)
	if err != nil {
		return err
	}
	if _, err := procrun.Run(ctx, options, procrun.NewGHProgram(), args...); err != nil {
		return errors.New("GitHub API unavailable")
	}
	if err := json.Unmarshal(output.Bytes(), into); err != nil {
		return errors.New("GitHub response invalid")
	}
	return nil
}

type limitedBuffer struct{ bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 4<<20 {
		return 0, errors.New("response exceeds limit")
	}
	return b.Buffer.Write(p)
}

func readArguments(route string) ([]string, error) {
	if strings.HasPrefix(route, "graphql?query=") {
		values, err := url.ParseQuery(strings.TrimPrefix(route, "graphql?"))
		if err != nil {
			return nil, err
		}
		query := values.Get("query")
		if !strings.HasPrefix(query, "query {") || strings.Contains(query, "mutation") {
			return nil, errors.New("only read queries allowed")
		}
		return []string{"api", "--hostname", "github.com", "graphql", "--raw-field", "query=" + query}, nil
	}
	return []string{"api", "--method", "GET", "--hostname", "github.com", route}, nil
}
