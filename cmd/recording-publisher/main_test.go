package main

import (
	"slices"
	"testing"
)

func TestTargetPolicy(t *testing.T) {
	policy := []byte(`{"example/widgets":{"app_slug":"example-publisher","workflow_id":123,"artifact":"recordings-{attempt}","prefix":"output","checkout":"head"}}`)
	args := []string{"example/widgets", "1", "234", "2"}
	child, err := invocation(policy, args, 42)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-E", "-s", "-B", runnerPath, "--repo", "example/widgets", "--pr", "1", "--run", "234", "--attempt", "2", "--app-id", "42", "--app-slug", "example-publisher", "--workflow-id", "123", "--artifact", "recordings-2", "--prefix", "output", "--checkout", "head"}
	if !slices.Equal(child, want) {
		t.Fatalf("wrong trusted invocation: %v", child)
	}
	for _, bad := range [][]string{{}, {"another/repo", "1", "234", "2"}, {"example/widgets", "00", "6", "1"}, {"example/widgets", "5", "7", "-1"}} {
		if _, err := invocation(policy, bad, 42); err == nil {
			t.Fatalf("accepted invalid request: %v", bad)
		}
	}
}
