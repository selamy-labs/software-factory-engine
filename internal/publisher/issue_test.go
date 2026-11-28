package publisher_test

import (
	"errors"
	"testing"

	scopefixture "github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
)

func TestR16ScopePrefixesRejectsChildlessListItems(t *testing.T) {
	header := "### Summary\nImplement <!-- factory-issue-form: v1 -->\n\n### Acceptance Criteria\n- [ ] verified\n\n"
	cases := []struct {
		name  string
		scope string
	}{
		{
			name:  "unordered_trailing_empty",
			scope: "### Scope\n- src/\n-\n",
		},
		{
			name:  "ordered_trailing_empty",
			scope: "### Scope\n1. src/\n2.\n",
		},
		{
			name:  "unordered_leading_empty",
			scope: "### Scope\n-\n- src/\n",
		},
		{
			name:  "unordered_single_empty",
			scope: "### Scope\n-\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := header + tc.scope
			if got := publisher.ScopePrefixes(body); got != nil {
				t.Fatalf("publisher.ScopePrefixes(%s) = %v; want nil", tc.name, got)
			}
			_, err := scopefixture.ParseAllowedScopePrefixes(tc.scope)
			if !errors.Is(err, scopefixture.ErrScopeInvalid) {
				t.Fatalf("fixture.ParseAllowedScopePrefixes(%s) err = %v; want ErrScopeInvalid", tc.name, err)
			}
		})
	}
}
