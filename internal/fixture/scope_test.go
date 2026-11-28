package fixture_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"pgregory.net/rapid"
)

func TestScopePrefixesParsesTheFormSection(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			"list with backticks and globs",
			"### Scope\n\n- `internal/x/`\n* cmd/y/**\n+ docs/z/*\n",
			[]string{"internal/x", "cmd/y", "docs/z"},
		},
		{
			"plain lines and heading case",
			"### scope\ninternal/a\n\ninternal/b/\n### Other\nnot/this\n",
			[]string{"internal/a", "internal/b"},
		},
		{
			"level 2 scope heading",
			"## Scope\n\n- `internal/x/`\n",
			[]string{"internal/x"},
		},
		{
			"level 2 heading ends scope",
			"### Scope\n- `a/b`\n## Next\n- c/d\n",
			[]string{"a/b"},
		},
		{
			"no response",
			"### Scope\n\n_No response_\n",
			nil,
		},
		{
			"absent",
			"### Summary\n\nx\n",
			nil,
		},
		{
			"repo-root files and bare directory names",
			"### Scope\n- Makefile\n- README.md\n- LICENSE\n- docs\n- BUILD.bazel\n- .gitignore\n",
			[]string{"Makefile", "README.md", "LICENSE", "docs", "BUILD.bazel", ".gitignore"},
		},
		{
			"scoped package and file globs",
			"### Scope\n- `web/@scope/pkg/`\n- `docs/*.md`\n",
			[]string{"web/@scope/pkg", "docs/*.md"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := fixture.ScopePrefixes(tc.body)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestScopePrefixesRejectsMalformedLinesExplicitly(t *testing.T) {
	malformedBodies := map[string]string{
		"absolute path":                  "### Scope\n- src/\n- /etc/passwd\n",
		"directory traversal leading":    "### Scope\n- src/\n- ../outside\n",
		"directory traversal inline":     "### Scope\n- src/\n- a/../../b\n",
		"dot directory":                  "### Scope\n- src/\n- .\n",
		"dotdot directory":               "### Scope\n- src/\n- ..\n",
		"whitespace in path":             "### Scope\n- src/\n- path with spaces\n",
		"invalid characters dollar":      "### Scope\n- src/\n- invalid$$path\n",
		"invalid characters exclamation": "### Scope\n- src/\n- path!\n",
		"invalid characters percent":     "### Scope\n- src/\n- 100%covered\n",
		"invalid characters semicolon":   "### Scope\n- src/\n- a;b\n",
		"invalid characters backslash":   "### Scope\n- src/\n- a\\b\n",
		"placeholder mixed with valid":   "### Scope\n- src/\n- tbd\n",
		"placeholder none mixed":         "### Scope\n- src/\n- none\n",
		"placeholder nothing mixed":      "### Scope\n- src/\n- nothing/\n",
		"placeholder and-or mixed":       "### Scope\n- src/\n- and/or\n",
		"placeholder everything mixed":   "### Scope\n- src/\n- everything\n",
		"bare wildcard star":             "### Scope\n- *\n",
		"bare wildcard double star":      "### Scope\n- **\n",
		"invalid glob syntax":            "### Scope\n- docs/[-a\n",
	}

	for name, body := range malformedBodies {
		t.Run(name, func(t *testing.T) {
			prefixes, err := fixture.ParseAllowedScopePrefixes(body)
			if err == nil {
				t.Fatalf("%s: expected error, got prefixes %v", name, prefixes)
			}
			if got := fixture.ScopePrefixes(body); got != nil {
				t.Fatalf("%s: ScopePrefixes expected nil, got %v", name, got)
			}
		})
	}
}

func setextTestCases() []struct {
	name string
	body string
} {
	return []struct {
		name string
		body string
	}{
		{"setext level 1 does not open scope", "Scope\n=====\n- internal/fixture\n- cmd/factoryctl\n"},
		{"setext level 2 opens scope", "Scope\n-----\n- internal/fixture\n- cmd/factoryctl\n"},
		{"setext level 1 ends scope", "## Scope\n- internal/fixture\n\nNext Section\n============\n- not/in/scope\n"},
		{"setext level 2 ends scope", "## Scope\n- internal/fixture\n\nNext Section\n------------\n- not/in/scope\n"},
		{"hash-prefixed setext level 2", "#not-atx\n---\n### Scope\n- internal/fixture\n"},
		{"hash-prefixed setext level 1", "##not-atx\n===\n### Scope\n- internal/fixture\n"},
		{"hash-only setext level 1", "#\n===\n### Scope\n- internal/fixture\n"},
		{"hash-only setext level 2", "##\n---\n### Scope\n- internal/fixture\n"},
	}
}

func TestSetextScopeHeadings(t *testing.T) {
	for _, tc := range setextTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			got, err := fixture.ParseAllowedScopePrefixes(tc.body)
			if err == nil {
				t.Fatalf("expected error for setext heading %q, got %v", tc.name, got)
			}
		})
	}
}

func testFenceCharMatching(t *testing.T) {
	body := "````markdown\n~~~~still-open\n## Scope\n- specs/should/be/skipped/\n~~~~\n## Scope\n- real/path\n````\n"
	if err := fixture.ValidateSpecScope(body); err == nil {
		t.Fatal("expected failure when Scope is inside unclosed fence")
	}
}

func testBacktickInfoRule(t *testing.T) {
	body := "```info`invalid\n## Scope\n- real/path\n```\n"
	if _, err := fixture.ParseAllowedScopePrefixes(body); err == nil {
		t.Fatal("expected refusal for unclosed block inside Scope")
	}
}

func testPlaceholders(t *testing.T) {
	placeholders := []string{
		"tbd", "none", "nothing", "todo", "n/a", "na", "placeholder",
		"pending", "everything", "all", "any", "nil", "null", "-", "--", "---",
		"...", "_no response_", "and/or",
	}
	for _, p := range placeholders {
		t.Run("placeholder_"+p, func(t *testing.T) {
			body := "## Scope\n- " + p + "\n"
			if err := fixture.ValidateSpecScope(body); err == nil {
				t.Fatalf("expected placeholder %q to be rejected", p)
			}
		})
	}
}

func testInvalidChars(t *testing.T) {
	invalidChars := []string{"$", "!", "%", "&", "?", "~", "^", ";", ":", "|", "<", ">", "(", ")"}
	for _, ch := range invalidChars {
		t.Run("invalid_char_"+ch, func(t *testing.T) {
			body := "## Scope\n- bad" + ch + "path\n"
			if err := fixture.ValidateSpecScope(body); err == nil {
				t.Fatalf("expected character %q to be rejected", ch)
			}
		})
	}
}

func testMultilineComment(t *testing.T) {
	body := "## Scope\n- valid/path\n<!--\n- secret/path\n-->\n"
	prefixes, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(prefixes, []string{"valid/path"}) {
		t.Fatalf("got %v, want [valid/path]", prefixes)
	}

	commentOnly := "## Scope\n<!--\n- secret/path\n-->\n"
	if err := fixture.ValidateSpecScope(commentOnly); err == nil {
		t.Fatal("expected failure when all paths are in comments")
	}
}

func testDeduplication(t *testing.T) {
	body := "## Scope\n- pkg/foo\n- pkg/foo/\n- pkg/foo/**\n- pkg/bar\n"
	prefixes, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(prefixes, []string{"pkg/foo", "pkg/bar"}) {
		t.Fatalf("got %v, want [pkg/foo pkg/bar]", prefixes)
	}
}

func testIndentedSublist(t *testing.T) {
	body := "## Scope\n- valid/path\n    - secret/indented\n\t- secret/tab\n"
	if _, err := fixture.ParseAllowedScopePrefixes(body); err == nil {
		t.Fatal("expected refusal for indented sublist inside Scope")
	}
}

func testHTMLBlocksRefused(t *testing.T) {
	body := "<pre>\n## Scope\n- fake/in/pre\n</pre>\n## Scope\n- real/path\n<script>\n- fake/in/script\n</script>\n"
	if _, err := fixture.ParseAllowedScopePrefixes(body); err == nil {
		t.Fatal("expected refusal for body containing HTML blocks")
	}
}

func testFenceOnListMarker(t *testing.T) {
	body := "## Scope\n- real/path\n- ```\n  - fake/in/fence\n  ```\n"
	if _, err := fixture.ParseAllowedScopePrefixes(body); err == nil {
		t.Fatal("expected refusal for list item containing code fence")
	}
}

func TestParserMutantKillersAndEdgeCases(t *testing.T) {
	t.Run("fence char matching on close", testFenceCharMatching)
	t.Run("backtick info rule", testBacktickInfoRule)
	t.Run("placeholders", testPlaceholders)
	t.Run("invalid characters", testInvalidChars)
	t.Run("multiline comment ignored", testMultilineComment)
	t.Run("deduplication", testDeduplication)
	t.Run("four space indent refused", testIndentedSublist)
	t.Run("html blocks refused", testHTMLBlocksRefused)
	t.Run("fence on list marker refused", testFenceOnListMarker)
}

func TestInScopeExamples(t *testing.T) {
	prefixes := []string{"internal/x", "docs/README.md", "docs/*.md", "packages/*", "Makefile"}
	cases := map[string]bool{
		"internal/x/a.go":        true,
		"internal/x":             true,
		"internal/xy/a.go":       false,
		"docs/README.md":         true,
		"docs/README.mdx":        false,
		"internal/x/../y":        false,
		"docs/guide.md":          true,
		"docs/guide.txt":         false,
		"docs/sub/guide.md":      false,
		"packages/ui/btn.tsx":    true,
		"packages/api/router.go": true,
		"Makefile":               true,
		"Makefile.bak":           false,
		"other/Makefile":         false,
	}
	for p, want := range cases {
		if got := fixture.InScope(p, prefixes); got != want {
			t.Errorf("InScope(%q) = %v, want %v", p, got, want)
		}
	}
	if fixture.InScope("anything", nil) {
		t.Fatal("empty scope allows a path")
	}
}

func TestInScopeProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		segment := rapid.StringMatching(`[a-z][a-z0-9_]{0,7}`)
		prefix := segment.Draw(t, "p1") + "/" + segment.Draw(t, "p2")
		if prefix == "n/a" || prefix == "and/or" {
			return
		}
		body := "### Scope\n- `" + prefix + "/`\n"
		under := prefix + "/" + segment.Draw(t, "child")
		sibling := prefix + "x/" + segment.Draw(t, "other")

		prefixes := fixture.ScopePrefixes(body)
		if !fixture.InScope(under, prefixes) || fixture.InScope(sibling, prefixes) {
			t.Fatalf("prefixes %q under %q sibling %q", prefixes, under, sibling)
		}
	})
}

func TestValidateSpecScope(t *testing.T) {
	if err := fixture.ValidateSpecScope("## Scope\n- `cmd/factoryctl`\n"); err != nil {
		t.Fatalf("unexpected error for valid scope: %v", err)
	}
	if err := fixture.ValidateSpecScope("### Scope\n- `internal/e2e`\n"); err != nil {
		t.Fatalf("unexpected error for valid level 3 scope: %v", err)
	}
	if err := fixture.ValidateSpecScope("### Scope\n_No response_\n"); err == nil {
		t.Fatal("expected error for empty scope, got nil")
	}
	if err := fixture.ValidateSpecScope("# Spec without scope\nSome description\n"); err == nil {
		t.Fatal("expected error for missing scope, got nil")
	}
}

func TestScopeMarkdownFenceAndCommentControls(t *testing.T) {
	invalidCases := map[string]string{
		"four backtick fence short close":    "````markdown\n```\n## Scope\n- specs/002-single-worker-batch-pilot/\n````\n",
		"fence close with info":              "~~~markdown\n~~~still-code\n## Scope\n- specs/002-single-worker-batch-pilot/\n~~~\n",
		"comment prefixed heading":           "<!-- comment -->## Scope\n- specs/002-single-worker-batch-pilot/\n",
		"multiline comment prefixed heading": "<!-- comment\n-->## Scope\n- specs/002-single-worker-batch-pilot/\n",
		"excluded subheading":                "## Scope\n### Excluded\n- specs/002-single-worker-batch-pilot/evidence/fixture.md\n",
		"placeholder tbd":                    "## Scope\n- TBD.\n",
		"placeholder none":                   "## Scope\n- None.\n",
		"placeholder everything":             "## Scope\n- Everything\n",
		"placeholder dashes":                 "## Scope\n- ---\n",
	}
	for name, content := range invalidCases {
		t.Run(name, func(t *testing.T) {
			if err := fixture.ValidateSpecScope(content); err == nil {
				t.Fatalf("expected error for %s, got nil", name)
			}
		})
	}

	validCases := map[string]string{
		"scoped package": "## Scope\n- `web/@scope/pkg/`\n",
		"glob in path":   "## Scope\n- docs/*.md\n",
	}
	for name, content := range validCases {
		t.Run(name, func(t *testing.T) {
			if err := fixture.ValidateSpecScope(content); err != nil {
				t.Fatalf("unexpected error for %s: %v", name, err)
			}
		})
	}
}

func testR5OrderedListFences(t *testing.T) {
	bodies := []string{
		"1. ```\n   ### Scope\n   - secrets/\n   ```\n",
		"1) ```\n   ### Scope\n   - secrets/\n   ```\n",
		"> ```\n> ### Scope\n> - secrets/\n> ```\n",
	}
	for _, b := range bodies {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected ErrScopeMissing for fence %q, got nil", b)
		}
	}
}

func testR5GenericHTMLBlocks(t *testing.T) {
	bodies := []string{
		"<div>\n### Scope\n- secrets/\n## Next\n</div>\n",
		"<table>\n### Scope\n- secrets/\n</table>\n",
		"<div>\nhello\n</div>\n\n### Scope\n- src/\n",
	}
	for _, b := range bodies {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for HTML block body %q, got nil", b)
		}
	}
}

func testR5FencesFirst(t *testing.T) {
	commentBody := "```\n<!--\n```\n### Scope\n- src/\n"
	got, err := fixture.ParseAllowedScopePrefixes(commentBody)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src], got %v (err: %v)", got, err)
	}

	preBody := "```\n<pre>\n```\n### Scope\n- src/\n"
	got, err = fixture.ParseAllowedScopePrefixes(preBody)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src], got %v (err: %v)", got, err)
	}

	scriptBody := "```\n<script>\n```\n### Scope\n- src/\n"
	got, err = fixture.ParseAllowedScopePrefixes(scriptBody)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src], got %v (err: %v)", got, err)
	}
}

func testR5HeadingRules(t *testing.T) {
	hashNoSpace := "### Scope#\n- secrets/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(hashNoSpace); err == nil {
		t.Fatal("expected ErrScopeMissing for Scope# heading")
	}

	hashWithSpace := "### Scope ###\n- src/\n"
	got, err := fixture.ParseAllowedScopePrefixes(hashWithSpace)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src], got %v (err: %v)", got, err)
	}

	setextCases := []string{
		"Unrelated\nScope\n=====\n- secrets/\n",
		"Unrelated\nScope\n-----\n- secrets/\n",
		"Scope\n=\n- src/\n",
	}
	for _, b := range setextCases {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for setext case %q, got nil", b)
		}
	}
}

func testR5HTMLInProseAndCodeSpans(t *testing.T) {
	refusedCases := []string{
		"A <preview> pane in summary\n\n### Scope\n- src/\n",
		"Adding <script> support\n\n### Scope\n- src/\n",
	}
	for _, b := range refusedCases {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for raw tag in prose %q, got nil", b)
		}
	}

	admittedCases := []struct {
		name string
		body string
	}{
		{"pre in code span", "Here is `<pre>` in a code span\n\n### Scope\n- src/\n"},
		{"comment in code span", "A `<!--` comment in span\n\n### Scope\n- src/\n"},
	}
	for _, tc := range admittedCases {
		got, err := fixture.ParseAllowedScopePrefixes(tc.body)
		if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
			t.Fatalf("%s: expected [src], got %v (err: %v)", tc.name, got, err)
		}
	}
}

func testR5GlobPatterns(t *testing.T) {
	invalidGlobs := []string{
		"### Scope\n- docs/**/x.md\n",
		"### Scope\n- */*/*\n",
		"### Scope\n- */something\n",
		"### Scope\n- **\n",
	}
	for _, b := range invalidGlobs {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected error for invalid glob %q", b)
		}
	}

	validGlob := "### Scope\n- docs/*.md\n"
	got, err := fixture.ParseAllowedScopePrefixes(validGlob)
	if err != nil || !reflect.DeepEqual(got, []string{"docs/*.md"}) {
		t.Fatalf("expected [docs/*.md], got %v (err: %v)", got, err)
	}
}

func TestR5ScopeParserFindings(t *testing.T) {
	t.Run("SF-BR4-SOL61-01 ordered list fence hides scope", testR5OrderedListFences)
	t.Run("SF-BR4-SOL61-02 generic html block hides scope", testR5GenericHTMLBlocks)
	t.Run("SF-BR4-SOL61-03 fences first preserves later scope", testR5FencesFirst)
	t.Run("SF-BR4-SOL61-04 heading rules", testR5HeadingRules)
	t.Run("SF-BR4-01 html in prose and code spans", testR5HTMLInProseAndCodeSpans)
	t.Run("SF-BR4-03 glob patterns", testR5GlobPatterns)
}

func testR6ErrScopeInvalid(t *testing.T) {
	globstar := "### Scope\n- docs/**/x.md\n"
	_, err := fixture.ParseAllowedScopePrefixes(globstar)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, fixture.ErrScopeInvalid) {
		t.Fatalf("expected ErrScopeInvalid, got: %v", err)
	}
}

func testR6CodeSpanWithOpener(t *testing.T) {
	body := "`<script>` must be escaped\n\n### Scope\n- src/\n"
	got, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src], got %v (err: %v)", got, err)
	}

	bodyPre := "`<pre>` tag at line start\n\n## Scope\n- src/\n"
	got, err = fixture.ParseAllowedScopePrefixes(bodyPre)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src], got %v (err: %v)", got, err)
	}
}

func testR6HTMLBlockTypes(t *testing.T) {
	refusedCases := []string{
		"<div></div>\n### Scope\n- secrets/\n",
		"<div></div>\n\n### Scope\n- src/\n",
		"<custom>\n### Scope\n- secrets/\n## Next\n</custom>\n",
		"<custom>\n</custom>\n\n### Scope\n- src/\n",
		"<?target\n### Scope\n- secrets/\n## Next\n?>\n",
		"<!DOCTYPE x\n### Scope\n- secrets/\n## Next\n>\n",
		"<![CDATA[\n### Scope\n- secrets/\n## Next\n]]>\n",
	}
	for _, b := range refusedCases {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for HTML block %q, got nil", b)
		}
	}
}

func testR6FenceContainerContext(t *testing.T) {
	rootWithQuote := "```\n> ```\n### Scope\n- secrets/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(rootWithQuote); err == nil {
		t.Fatal("expected rejection for Fence_closed_by_quote")
	}

	listEnds := "- ```\n\n### Scope\n- src/\n"
	got, err := fixture.ParseAllowedScopePrefixes(listEnds)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for Fence_list_ends, got %v (err: %v)", got, err)
	}
}

func testR6ActiveBlockPrecedence(t *testing.T) {
	fenceInComment := "<!--\n```\n-->\n### Scope\n- src/\n"
	got, err := fixture.ParseAllowedScopePrefixes(fenceInComment)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for Fence_in_comment, got %v (err: %v)", got, err)
	}

	fenceInHTML := "<div>\n```\n\n### Scope\n- src/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(fenceInHTML); err == nil {
		t.Fatal("expected refusal for Fence_in_html, got nil")
	}

	commentInFence := "```\n<!--\n```\n### Scope\n- src/\n"
	got, err = fixture.ParseAllowedScopePrefixes(commentInFence)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for comment_in_fence, got %v (err: %v)", got, err)
	}
}

func testR6PathNormalization(t *testing.T) {
	paths := []string{
		"### Scope\n- ./*/key.pem\n",
		"### Scope\n- ./pkg/\n",
		"### Scope\n- ../escape\n",
		"### Scope\n- a/./b\n",
	}
	for _, p := range paths {
		if _, err := fixture.ParseAllowedScopePrefixes(p); err == nil {
			t.Fatalf("expected refusal for path %q, got nil", p)
		}
	}
}

func testR6Type7TagVariants(t *testing.T) {
	hiddenCases := []string{
		"<custom-tag>\n### Scope\n- secrets/\n",
		"<custom-el>\n### Scope\n- secrets/\n",
		"<x-y>\n### Scope\n- secrets/\n",
		"<my-widget/>\n### Scope\n- secrets/\n",
		"</custom-tag>\n### Scope\n- secrets/\n",
		"</custom-tag   >\n### Scope\n- secrets/\n",
		"<custom title=\"a>b\">\n### Scope\n- secrets/\n",
		"<custom title='a>b'>\n### Scope\n- secrets/\n",
		"<custom a=b>\n### Scope\n- secrets/\n",
		"<custom disabled>\n### Scope\n- secrets/\n",
		"<custom a=\"1\" b='2' c=3 disabled>\n### Scope\n- secrets/\n",
	}
	for _, b := range hiddenCases {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for type-7 tag variant %q, got nil", b)
		}
	}
}

func testR6BlockquoteFenceLifecycle(t *testing.T) {
	validCases := []string{
		"> ```\n### Scope\n- src/\n",
		"> ```\n\n### Scope\n- src/\n",
		"> ```\n> ```\n### Scope\n- src/\n",
		"- ```\n### Scope\n- src/\n",
		"   - ```\n### Scope\n- src/\n",
	}
	for _, b := range validCases {
		got, err := fixture.ParseAllowedScopePrefixes(b)
		if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
			t.Fatalf("expected [src] for %q, got %v (err: %v)", b, got, err)
		}
	}

	invalidCases := []string{
		"> ```\n> ### Scope\n> - secrets/\n> ```\n",
		"```\n> ```\n### Scope\n- secrets/\n```\n",
	}
	for _, b := range invalidCases {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for %q, got nil", b)
		}
	}
}

func testR6InlineCodeSpansAndParagraph(t *testing.T) {
	codeSpanCases := []string{
		"`<p>` tag at line start\n### Scope\n- src/\n",
		"`<script>` must be escaped\n### Scope\n- src/\n",
	}
	for _, b := range codeSpanCases {
		got, err := fixture.ParseAllowedScopePrefixes(b)
		if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
			t.Fatalf("expected [src] for %q, got %v (err: %v)", b, got, err)
		}
	}

	refusedCases := []string{
		"<script>\n### Scope\n- secrets/\n",
		"`code`<script>\n### Scope\n- src/\n",
		"Some text\n<custom>\n### Scope\n- src/\n",
	}
	for _, b := range refusedCases {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for %q, got nil", b)
		}
	}
}

func testR6BranchCoverageAndEdges(t *testing.T) {
	setextEdges := []string{
		"- item\n---\n### Scope\n- src/\n",
		"# heading\n---\n### Scope\n- src/\n",
		"<!-- comment -->\n---\n### Scope\n- src/\n",
		"Title\n    ---\n### Scope\n- src/\n",
	}
	for _, b := range setextEdges {
		got, err := fixture.ParseAllowedScopePrefixes(b)
		if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
			t.Fatalf("expected [src] for setext edge %q, got %v (err: %v)", b, got, err)
		}
	}

	invalidTags := []string{
		"</custom-tag extra>\n### Scope\n- src/\n",
		"</bad_tag>\n### Scope\n- src/\n",
		"</script>\n### Scope\n- src/\n",
		"<custom a=>\n### Scope\n- src/\n",
		"<custom a=\"unclosed>\n### Scope\n- src/\n",
		"<custom a='unclosed>\n### Scope\n- src/\n",
		"<custom a=\"b\"\n### Scope\n- src/\n",
		"<custom attr\n### Scope\n- src/\n",
		"<custom 123attr>\n### Scope\n- src/\n",
		"<custom/\n### Scope\n- src/\n",
		"<!123>\n### Scope\n- src/\n",
	}
	for _, b := range invalidTags {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for invalid tag %q, got nil", b)
		}
	}
}

func TestR6ScopeParserFindings(t *testing.T) {
	t.Run("SF-BR5-02(b) invalid entries return ErrScopeInvalid", testR6ErrScopeInvalid)
	t.Run("SF-BR5-04 line starts with inline code span holding html opener", testR6CodeSpanWithOpener)
	t.Run("SF-BR5-SOL61-01 HTML block types 1-7", testR6HTMLBlockTypes)
	t.Run("SF-BR5-SOL61-02 fence container context", testR6FenceContainerContext)
	t.Run("SF-BR5-SOL61-03 active block precedence", testR6ActiveBlockPrecedence)
	t.Run("SF-BR5-SOL61-04 path normalization before wildcard check", testR6PathNormalization)
	t.Run("SF-BR6-SOL61-01 and SF-BR6-01 type-7 HTML tag variants", testR6Type7TagVariants)
	t.Run("SF-BR6-SOL61-02 and SF-BR6-02 blockquote fence lifecycle", testR6BlockquoteFenceLifecycle)
	t.Run("SF-BR6-SOL61-03 and SF-BR6-02 inline code spans and paragraph", testR6InlineCodeSpansAndParagraph)
	t.Run("SF-BR6 scope parser branch coverage and edge cases", testR6BranchCoverageAndEdges)
}

func testArgonTitleContinuation(t *testing.T) {
	thematicTitleBody := "[x]: /url \"unclosed\n---\n\"\n<custom>\n### Scope\n- src/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(thematicTitleBody); err == nil {
		t.Fatal("expected refusal for thematic break interrupted title, got nil")
	}
}

func testContainerStackAndRefDefs(t *testing.T) {
	cases := []string{
		"- > [x]: /u\n  > \"title\"\n<custom>\n### Scope\n- secrets/\n",
		"> - [x]: /u\n>   \"title\"\n<custom>\n### Scope\n- secrets/\n",
		"> - > [x]: /u\n>   > \"title\"\n<custom>\n### Scope\n- secrets/\n",
		"- item\n\n  > [x]:\n  > /url\n<custom>\n### Scope\n- secrets/\n",
		"Paragraph.\n> [x]:\n> /url\n<custom>\n### Scope\n- secrets/\n",
		"Paragraph.\n- [x]:\n  /url\n<custom>\n### Scope\n- secrets/\n",
		"Paragraph.\n> [x]: /url\n> \"title\"\n<custom>\n### Scope\n- secrets/\n",
		"Paragraph.\n- [x]: /url\n  \"title\"\n<custom>\n### Scope\n- secrets/\n",
		"- [x]: /url\n    ```\n  ### Scope\n  - secrets/\n",
		"- [x]:\n  /url\n    ```\n  ### Scope\n  - secrets/\n",
	}
	for _, b := range cases {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for container refdef case %q, got nil", b)
		}
	}
}

func testBareDestinationEscapes(t *testing.T) {
	cases := []string{
		"[x]: /url\\ x\n<custom>\n### Scope\n- secrets/\n",
		"[x]: /url\\ \n<custom>\n### Scope\n- secrets/\n",
		"[x]: /url\\)\n<custom>\n### Scope\n- secrets/\n",
	}
	for _, b := range cases {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for bare destination escape %q, got nil", b)
		}
	}
}

func testLazyContinuationAfterContainerRefused(t *testing.T) {
	customCases := []string{
		"Paragraph.\n<custom>\n### Scope\n- src/\n",
		"- item\n  <custom>\n### Scope\n- src/\n",
		"> item\n> <custom>\n### Scope\n- src/\n",
		"root paragraph\n- item\n  <custom>\n### Scope\n- docs/\n",
		"root paragraph\n> item\n> <custom>\n### Scope\n- docs/\n",
	}
	for _, b := range customCases {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for custom tag in container %q, got nil", b)
		}
	}

	validCases := []struct {
		body string
		want []string
	}{
		{"- item\n  plain continuation\n### Scope\n- src/\n", []string{"src"}},
		{"> item\n> plain continuation\n### Scope\n- src/\n", []string{"src"}},
	}
	for _, tc := range validCases {
		got, err := fixture.ParseAllowedScopePrefixes(tc.body)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("expected %v for %q, got %v (err: %v)", tc.want, tc.body, got, err)
		}
	}
}

func testOpusDuplicateScopeAfterRefDef(t *testing.T) {
	dupBody := "[x]: /u \"a\nb\"\n<custom>\n### Scope\n- secrets/\n\n### Scope\n- src/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(dupBody); err == nil {
		t.Fatal("expected error for duplicate Scope section, got nil")
	}

	onlyHiddenBody := "[x]: /u \"a\nb\"\n<custom>\n### Scope\n- secrets/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(onlyHiddenBody); err == nil {
		t.Fatal("expected error for ambiguous Scope inside HTML block, got nil")
	}
}

func TestR12ScopeParserFindings(t *testing.T) {
	t.Run("Argon_SF_BR11_01_TitleContinuationInterruptedByBlocks", testArgonTitleContinuation)
	t.Run("Sol_SF_BR11_SOL61_01_and_Argon_SF_BR11_02_ContainerStackAndRefDefs", testContainerStackAndRefDefs)
	t.Run("Sol_SF_BR11_OBS_01_BareDestinationEscapes", testBareDestinationEscapes)
	t.Run("Opus_SF_BR11_01_LazyContinuationAfterContainerRefused", testLazyContinuationAfterContainerRefused)
	t.Run("Opus_SF_BR12_01_DuplicateScopeAfterRefDef", testOpusDuplicateScopeAfterRefDef)
}

func testR13OpusWhitespaceTagVariants(t *testing.T) {
	variants := []string{
		"<custom\t>", "<custom a=\"b\"\t>", "</custom\t>", "<custom/>\t", "<custom>\t",
		"<custom\t/>", "<custom a=b\t/>", "<x-y\t>", "</x-y\t>", "<custom\x0b>",
		"<custom\x0c>", "<custom a='b'\t>", "<custom\t\t>",
	}
	for _, v := range variants {
		body := v + "\n### Scope\n- secrets/\n"
		if _, err := fixture.ParseAllowedScopePrefixes(body); err == nil {
			t.Fatalf("expected refusal for Opus tag variant %q, got nil", v)
		}
	}
	completeForm := "### Summary\n\n<!-- factory-issue-form: v1 -->\nFix it.\n\n### Acceptance Criteria\n\n- [ ] verified\n\n<custom>\t\n### Scope\n- secrets/\n\n### Approach\n\n_No response_\n"
	if _, err := fixture.ParseAllowedScopePrefixes(completeForm); err == nil {
		t.Fatal("expected refusal for Opus complete form case with <custom>\\t, got nil")
	}
}

func testR13SolUnderIndentedContinuations(t *testing.T) {
	reproducers := []struct {
		name string
		body string
	}{
		{"argon_partial_list_container", "- item 1\n-   item 2\n  <custom>\n### Scope\n- secrets/\n"},
		{"ordered_two_space_custom", "1. item\n  <custom>\n### Scope\n- src/\n"},
		{"custom_trailing", "- item\n<custom> trailing\n### Scope\n- src/\n"},
		{"custom_invalid_attr", "- item\n<custom invalid=>\n### Scope\n- src/\n"},
		{"tab_indented_custom", "- item\n\t<custom>\n### Scope\n- src/\n"},
		{"closing_tag_trailing", "- item\n</custom> trailing\n### Scope\n- src/\n"},
	}
	for _, r := range reproducers {
		if _, err := fixture.ParseAllowedScopePrefixes(r.body); err == nil {
			t.Fatalf("expected refusal for Sol reproducer %q, got nil", r.name)
		}
	}
}

func testR13ArgonNonRootHeadingsAndSublists(t *testing.T) {
	reproducers := []struct {
		name string
		body string
	}{
		{"quoted_h3_heading", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n### Scope\n- src/\n> ### Notes\n- secrets/\n"},
		{"quoted_scope_heading", "> ### Scope\n> - secrets/\n"},
		{"list_scope_heading", "- ### Scope\n  - secrets/\n"},
		{"nested_sublist_in_scope", "### Scope\n- src/\n  - ../secrets\n"},
		{"double_bullet_in_scope", "### Scope\n- src/\n- - ../secrets\n"},
		{"blockquote_in_scope", "### Scope\n- src/\n> - ../secrets\n"},
		{"level4_heading_in_scope", "### Scope\n- src/\n#### Excluded\n- ../secrets\n"},
		{"setext_in_html_type7", "[x]: /u\n<custom>\nScope\n---\n- secrets/\n\n### Scope\n- src/\n"},
	}
	for _, r := range reproducers {
		if _, err := fixture.ParseAllowedScopePrefixes(r.body); err == nil {
			t.Fatalf("expected refusal for Argon reproducer %q, got nil", r.name)
		}
	}
}

func TestR13ScopeParserFindings(t *testing.T) {
	t.Run("Opus_whitespace_tag_variants", testR13OpusWhitespaceTagVariants)
	t.Run("Sol_under_indented_continuations", testR13SolUnderIndentedContinuations)
	t.Run("Argon_non_root_headings_and_sublists", testR13ArgonNonRootHeadingsAndSublists)
}

func testCoverageLoneCRAndEmptyScope(t *testing.T) {
	norm := fixture.NormalizeLoneCR([]byte("a\rb\r\nc\r"))
	if string(norm) != "a\nb\r\nc\n" {
		t.Fatalf("NormalizeLoneCR got %q", string(norm))
	}

	if err := fixture.ValidateSpecScope(""); !errors.Is(err, fixture.ErrScopeMissing) {
		t.Fatalf("expected ErrScopeMissing for empty text, got %v", err)
	}
	if err := fixture.ValidateSpecScope("   \n\t\n"); !errors.Is(err, fixture.ErrScopeMissing) {
		t.Fatalf("expected ErrScopeMissing for whitespace text, got %v", err)
	}
	if err := fixture.ValidateSpecScope("### Scope\n- src/\n"); err != nil {
		t.Fatalf("expected nil for valid scope text, got %v", err)
	}
}

func testCoverageBulletsAndOrderedPrefixes(t *testing.T) {
	body := "### Scope\n* src/\n+ docs/\n1. cmd/\n2) internal/\n"
	got, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil {
		t.Fatalf("unexpected error for varied bullets: %v", err)
	}
	want := []string{"src", "docs", "cmd", "internal"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for _, entry := range []string{"* src/", "+ docs/", "1. cmd/", "2) internal/"} {
		if _, err := fixture.CleanScopeEntry(entry); err != nil {
			t.Fatalf("unexpected error for CleanScopeEntry %q: %v", entry, err)
		}
	}

	refPrefixes := []string{
		"* [x]: /u\n### Scope\n- src/\n",
		"+ [x]: /u\n### Scope\n- src/\n",
		"1. [x]: /u\n### Scope\n- src/\n",
		"1) [x]: /u\n### Scope\n- src/\n",
	}
	for _, b := range refPrefixes {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for bulleted link ref def %q, got nil", b)
		}
	}
}

func testCoverageScopeStructureEdgeCases(t *testing.T) {
	dup := "### Scope\n- a/\n### Scope\n- b/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(dup); err == nil {
		t.Fatal("expected refusal for duplicate Scope headings")
	}

	htmlBlock := "### Scope\n<div>\n- a/\n</div>\n"
	if _, err := fixture.ParseAllowedScopePrefixes(htmlBlock); err == nil {
		t.Fatal("expected refusal for raw HTML block inside Scope")
	}

	nestedBullets := []string{
		"### Scope\n- - a/\n",
		"### Scope\n- * a/\n",
		"### Scope\n- + a/\n",
		"### Scope\n- 1. a/\n",
	}
	for _, b := range nestedBullets {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for nested bullet %q, got nil", b)
		}
	}

	invalidCleanPaths := []string{
		"### Scope\n- .\n",
		"### Scope\n- ..\n",
		"### Scope\n- ../outside\n",
	}
	for _, b := range invalidCleanPaths {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for invalid clean path %q, got nil", b)
		}
	}

	if fixture.InScope(".", []string{"src"}) || fixture.InScope("", []string{"src"}) {
		t.Fatal("expected InScope to be false for dot or empty path")
	}
	if fixture.InScope("src/file.go", []string{""}) || fixture.InScope("src/file.go", []string{"."}) {
		t.Fatal("expected InScope to be false for empty or dot prefix")
	}
	if _, err := fixture.ParseAllowedScopePrefixes("[x]:\n### Scope\n- src/\n"); err == nil {
		t.Fatal("expected refusal for incomplete link ref line")
	}
}

func testCoverageRawTagInMiddleOfText(t *testing.T) {
	tagsInText := []string{
		"word<custom>more\n### Scope\n- src/\n",
		"word</custom>more\n### Scope\n- src/\n",
		"word<div a=1>more\n### Scope\n- src/\n",
		"<!-- unclosed comment\n### Scope\n- src/\n",
	}
	for _, b := range tagsInText {
		if _, err := fixture.ParseAllowedScopePrefixes(b); err == nil {
			t.Fatalf("expected refusal for tag in text %q, got nil", b)
		}
	}
}

func TestScopeCoverageEdges(t *testing.T) {
	t.Run("lone_CR_and_empty_scope", testCoverageLoneCRAndEmptyScope)
	t.Run("bullets_and_ordered_prefixes", testCoverageBulletsAndOrderedPrefixes)
	t.Run("scope_structure_edge_cases", testCoverageScopeStructureEdgeCases)
	t.Run("raw_tag_in_middle_of_text", testCoverageRawTagInMiddleOfText)
}

func testR15InvalidSetextCases(t *testing.T) {
	header := "### Summary\nImplement <!-- factory-issue-form: v1 -->\n\n### Acceptance Criteria\n- [ ] verified\n\n"
	cases := []struct {
		name  string
		extra string
	}{
		{"ordinary_setext_control_dash", "Notes\n---\n\n"},
		{"ordinary_setext_control_equal", "Notes\n===\n\n"},
		{"hash_setext", "#not-atx\n---\n\n"},
		{"double_hash_setext", "##not-atx\n===\n\n"},
		{"minimal_hash_only_setext", "#\n===\n\n"},
		{"double_hash_only_setext", "##\n---\n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := header + tc.extra + "### Scope\n- src/\n"
			prefixes, err := fixture.ParseAllowedScopePrefixes(body)
			if !errors.Is(err, fixture.ErrScopeInvalid) {
				t.Fatalf("expected ErrScopeInvalid for %s, got %v (prefixes: %v)", tc.name, err, prefixes)
			}
		})
	}
}

func testR15ValidATXControls(t *testing.T) {
	header := "### Summary\nImplement <!-- factory-issue-form: v1 -->\n\n### Acceptance Criteria\n- [ ] verified\n\n"
	cases := []struct {
		name  string
		extra string
	}{
		{"atx_control", "## Notes\n\n"},
		{"atx_level_3_control", "### Notes\n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := header + tc.extra + "### Scope\n- src/\n"
			prefixes, err := fixture.ParseAllowedScopePrefixes(body)
			if err != nil || !reflect.DeepEqual(prefixes, []string{"src"}) {
				t.Fatalf("unexpected result for %s: %v, %v", tc.name, prefixes, err)
			}
		})
	}
}

func assertScopePrefixesSrc(t *testing.T, body string) {
	prefixes, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil || !reflect.DeepEqual(prefixes, []string{"src"}) {
		t.Fatalf("ParseAllowedScopePrefixes got %v, err=%v", prefixes, err)
	}
}

func testR15PermittedLevel2Scope(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			"root_level_2_scope",
			"### Summary\nImplement <!-- factory-issue-form: v1 -->\n\n### Acceptance Criteria\n- [ ] verified\n\n## Scope\n- src/\n\n### Approach\n_No response_\n",
		},
		{
			"all_level_2_sections",
			"## Summary\nImplement <!-- factory-issue-form: v1 -->\n\n## Acceptance Criteria\n- [ ] verified\n\n## Scope\n- src/\n\n## Approach\n_No response_\n",
		},
		{
			"level_3_control",
			"### Summary\nImplement <!-- factory-issue-form: v1 -->\n\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- src/\n\n### Approach\n_No response_\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertScopePrefixesSrc(t, tc.body)
		})
	}
}

func testR15ParserCoverageExtras(t *testing.T) {
	validExtras := []string{
		"   ### Scope\n- src/\n",
		"###\tScope\n- src/\n",
		"### Scope\r\n- src/\r\n",
		"Summary with <!-- comment --> inline\n\n### Scope\n- src/\n",
		"Summary with trailing bracket <\n\n### Scope\n- src/\n",
	}
	for _, body := range validExtras {
		assertScopePrefixesSrc(t, body)
	}

	invalidExtras := []string{
		"# Scope\n==x==\n- src/\n",
		"Scope\n    =====\n- src/\n",
	}
	for _, body := range invalidExtras {
		if _, err := fixture.ParseAllowedScopePrefixes(body); err == nil {
			t.Fatalf("expected refusal for %q, got nil", body)
		}
	}
}

func TestR15ScopeParserFindings(t *testing.T) {
	t.Run("invalid_setext_cases", testR15InvalidSetextCases)
	t.Run("valid_atx_controls", testR15ValidATXControls)
	t.Run("permitted_level_2_scope", testR15PermittedLevel2Scope)
	t.Run("parser_coverage_extras", testR15ParserCoverageExtras)
}

func testR16ChildlessListItems(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "unordered_trailing_empty",
			body: "### Scope\n- src/\n-\n",
		},
		{
			name: "ordered_trailing_empty",
			body: "### Scope\n1. src/\n2.\n",
		},
		{
			name: "unordered_leading_empty",
			body: "### Scope\n-\n- src/\n",
		},
		{
			name: "unordered_single_empty",
			body: "### Scope\n-\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prefixes, err := fixture.ParseAllowedScopePrefixes(tc.body)
			if !errors.Is(err, fixture.ErrScopeInvalid) {
				t.Fatalf("ParseAllowedScopePrefixes(%s) err = %v, want ErrScopeInvalid", tc.name, err)
			}
			if prefixes != nil {
				t.Fatalf("ParseAllowedScopePrefixes(%s) returned %v, want nil", tc.name, prefixes)
			}
			if got := fixture.ScopePrefixes(tc.body); got != nil {
				t.Fatalf("ScopePrefixes(%s) returned %v, want nil", tc.name, got)
			}
		})
	}
}

func TestR16ScopeParserFindings(t *testing.T) {
	t.Run("childless_list_items", testR16ChildlessListItems)
}
