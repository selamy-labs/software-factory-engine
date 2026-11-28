package intake

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/fixture"
)

// The form parser's Markdown edge cases, which the Admit table tests do
// not need to repeat: heading case, CRLF line endings, text before the
// first heading, and checklist boxes.
func TestFormComplete(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"canonical form", DefaultFormMarker + "\n### Summary\ns\n### Acceptance Criteria\n- [ ] a\n### Scope\np/\n", true},
		{"lower-case headings and CRLF", DefaultFormMarker + "\r\n### summary\r\ns\r\n### acceptance criteria\r\n- [X] a\r\n### scope\r\np/\r\n", true},
		{"text before the first heading is not a section", "preface\n" + DefaultFormMarker + "\n### Acceptance Criteria\n- [ ] a\n### Scope\np/\n", false},
		{"marker missing", "### Summary\ns\n### Acceptance Criteria\n- [ ] a\n### Scope\np/\n", false},
		{"summary only whitespace", DefaultFormMarker + "\n### Summary\n \n\t\n### Acceptance Criteria\n- [ ] a\n### Scope\np/\n", false},
		{"acceptance criteria is prose", DefaultFormMarker + "\n### Summary\ns\n### Acceptance Criteria\nworks\n### Scope\np/\n", false},
		{"acceptance criteria box without text", DefaultFormMarker + "\n### Summary\ns\n### Acceptance Criteria\n- [ ]\n### Scope\np/\n", false},
		{"scope is the empty marker", DefaultFormMarker + "\n### Summary\ns\n### Acceptance Criteria\n- [ ] a\n### Scope\n" + noResponse + "\n", false},
		{"level-4 heading is not a form section", DefaultFormMarker + "\n#### Summary\ns\n### Acceptance Criteria\n- [ ] a\n### Scope\np/\n", false},
		{"level-2 summary heading is accepted", DefaultFormMarker + "\n## Summary\ns\n### Acceptance Criteria\n- [ ] a\n### Scope\np/\n", true},
		{"level-2 scope heading is accepted", DefaultFormMarker + "\n### Summary\ns\n### Acceptance Criteria\n- [ ] a\n## Scope\np/\n", true},
		{"all level-2 headings are accepted", DefaultFormMarker + "\n## Summary\ns\n## Acceptance Criteria\n- [ ] a\n## Scope\np/\n", true},
		{"empty body", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			body := tc.body

			// Act
			got := formComplete(body, DefaultFormMarker)

			// Assert
			if got != tc.want {
				t.Fatalf("formComplete = %v, want %v for %q", got, tc.want, body)
			}
		})
	}
}

func TestFormSectionsRejectsDuplicateHeadings(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			"duplicate Scope",
			"### Scope\nfirst\n### Scope\nsecond",
			"duplicate section heading \"Scope\"",
		},
		{
			"duplicate case-insensitive scope",
			"### Scope\nfirst\n### scope\nsecond",
			"duplicate section heading \"scope\"",
		},
		{
			"duplicate Summary",
			"### Summary\nfirst\n### Summary\nsecond",
			"duplicate section heading \"Summary\"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := formSections(tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestFormSectionsPreservesInnerBlankLines(t *testing.T) {
	// Arrange
	body := "### Scope\n\nsecond\n\nthird\n\n"

	// Act
	sections, err := formSections(body)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Assert
	if got := sections[sectionScope]; got != "second\n\nthird" {
		t.Fatalf("scope = %q", got)
	}
	if len(sections) != 1 {
		t.Fatalf("sections = %v", sections)
	}
}

func TestRedact(t *testing.T) {
	// Arrange
	key := "sk-or-" + strings.Repeat("x", 16)
	base64ish := strings.Repeat("Ab+/", 8)
	cases := []struct{ in, want string }{
		{key, Redacted},
		{"sk-or-" + strings.Repeat("x", 15), "sk-or-" + strings.Repeat("x", 15)},
		{base64ish, Redacted},
		{strings.Repeat("a", 31), strings.Repeat("a", 31)},
		{"a " + key + " b " + base64ish, "a " + Redacted + " b " + Redacted},
		{"", ""},
	}
	for _, tc := range cases {
		// Act
		got := redact(tc.in)

		// Assert
		if got != tc.want {
			t.Fatalf("redact(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// T054-1 (Astra): the Summary field is pre-filled with the marker, so a
// filer who leaves it unchanged submits a Summary that is only transport
// metadata. That is no summary: refused, however the whitespace falls, and
// also when the field renders as `_No response_` after the marker.
func TestAstraMarkerOnlySummaryMustBeRefused(t *testing.T) {
	for name, summary := range map[string]string{
		"marker only":                   DefaultFormMarker,
		"marker and whitespace":         DefaultFormMarker + "\n \t",
		"marker then no response":       DefaultFormMarker + "\n_No response_",
		"whitespace around marker only": "  " + DefaultFormMarker + "  ",
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			body := submittedBody(summary)

			// Act
			complete := formComplete(body, DefaultFormMarker)

			// Assert
			if complete {
				t.Fatalf("%s: accepted a summary with no substance: %q", name, summary)
			}
		})
	}
}

// The positive twin: the marker followed by real text is accepted, and the
// marker itself is still required.
func TestMarkerWithASummaryIsAccepted(t *testing.T) {
	// Arrange
	body := submittedBody(DefaultFormMarker + "\nRename the duplicate T047.")

	// Act
	complete := formComplete(body, DefaultFormMarker)

	// Assert
	if !complete {
		t.Fatalf("refused a real summary after the marker:\n%s", body)
	}
}

// SF-BR3-01: Ensure Intake and Publisher parse the exact same Scope prefixes
// across code fences, multiline HTML comments, 4-space indents, root files and globs.
func TestIntakeScopeMatchesPublisherScope(t *testing.T) {
	cases := []struct {
		name         string
		scopeSection string
		wantPrefixes []string
	}{
		{
			name:         "commented path",
			scopeSection: "- `a/b/`\n<!--\n- `secrets/`\n-->\n",
			wantPrefixes: []string{"a/b"},
		},
		{
			name:         "root files and bare docs",
			scopeSection: "- Makefile\n- README.md\n- docs\n",
			wantPrefixes: []string{"Makefile", "README.md", "docs"},
		},
		{
			name:         "globs and scoped packages",
			scopeSection: "- `web/@scope/pkg/`\n- `docs/*.md`\n",
			wantPrefixes: []string{"web/@scope/pkg", "docs/*.md"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := DefaultFormMarker + "\n### Summary\ns\n### Acceptance Criteria\n- [ ] a\n### Scope\n" + tc.scopeSection
			if !formComplete(body, DefaultFormMarker) {
				t.Fatalf("intake formComplete refused valid body for %s", tc.name)
			}
			prefixes, err := fixture.ParseAllowedScopePrefixes(body)
			if err != nil {
				t.Fatalf("ParseAllowedScopePrefixes err: %v", err)
			}
			if !reflect.DeepEqual(prefixes, tc.wantPrefixes) {
				t.Fatalf("prefixes = %v, want %v", prefixes, tc.wantPrefixes)
			}
		})
	}
}

func TestIntakeRefusesAmbiguousScopeContainers(t *testing.T) {
	invalidScopes := []string{
		"- `a/b/`\n```\n- `secrets/`\n```\n",
		"- `a/b/`\n    - `secrets/`\n",
	}
	for _, s := range invalidScopes {
		body := DefaultFormMarker + "\n### Summary\ns\n### Acceptance Criteria\n- [ ] a\n### Scope\n" + s
		if formComplete(body, DefaultFormMarker) {
			t.Fatalf("expected formComplete to refuse ambiguous scope %q", s)
		}
	}
}

// SF-BR3-02: Ensure malformed non-empty lines in Scope are refused at intake.
func TestIntakeRejectsMalformedIssueScopes(t *testing.T) {
	cases := []string{
		"- src/\n- /etc/passwd\n",
		"- src/\n- ../outside\n",
		"- src/\n- invalid$$path\n",
		"- src/\n- tbd\n",
		"- src/\n- and/or\n",
		"- src/\n- nothing/\n",
		"- Makefile\n- invalid!path\n",
	}
	for _, scope := range cases {
		body := DefaultFormMarker + "\n### Summary\ns\n### Acceptance Criteria\n- [ ] a\n### Scope\n" + scope
		if formComplete(body, DefaultFormMarker) {
			t.Fatalf("intake formComplete accepted malformed scope:\n%s", scope)
		}
	}
}

func testR6FormApproachDuplicateScope(t *testing.T) {
	marker := DefaultFormMarker
	body := marker + "\n### Summary\ns\n### Acceptance Criteria\n- [ ] a\n### Scope\n- internal/x/\n### Technical approach (optional)\n### Scope\n- secrets/\n"
	err := ValidateForm(body, marker)
	if err == nil {
		t.Fatal("expected error for duplicate ### Scope heading in Approach, got nil")
	}
	if !strings.Contains(err.Error(), "duplicate section heading") {
		t.Fatalf("expected duplicate heading error, got: %v", err)
	}
}

func testR6FormSummaryDuplicateScope(t *testing.T) {
	marker := DefaultFormMarker
	body := marker + "\n### Summary\nValid summary text.\n### Scope\n- secrets/\n### Acceptance Criteria\n- [ ] a\n### Scope\n- internal/x/\n"
	err := ValidateForm(body, marker)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if strings.Contains(err.Error(), "empty Summary") {
		t.Fatalf("expected duplicate heading error, not empty Summary: %v", err)
	}
	if !strings.Contains(err.Error(), "duplicate section heading") {
		t.Fatalf("expected duplicate heading error, got: %v", err)
	}
}

func testR6FormGlobstarScopeInvalid(t *testing.T) {
	marker := DefaultFormMarker
	body := marker + "\n### Summary\ns\n### Acceptance Criteria\n- [ ] a\n### Scope\n- docs/**/x.md\n"
	err := ValidateForm(body, marker)
	if err == nil {
		t.Fatal("expected error for globstar, got nil")
	}
	if strings.Contains(err.Error(), "spec lacks a non-empty Scope section") {
		t.Fatalf("error should not claim Scope section is missing: %v", err)
	}
	if !strings.Contains(err.Error(), "spec Scope section is invalid") {
		t.Fatalf("expected ErrScopeInvalid in error: %v", err)
	}
}

func testR6FormInlineCodeSpanWithTag(t *testing.T) {
	marker := DefaultFormMarker
	body := marker + "\n### Summary\n`<script>` must be escaped\n\n### Acceptance Criteria\n- [ ] a\n\n### Scope\n- src/\n"
	if err := ValidateForm(body, marker); err != nil {
		t.Fatalf("expected valid form, got err: %v", err)
	}
}

func testR6FormHTMLBlockTypes(t *testing.T) {
	taskMarker := "<!-- factory:task:v1 -->"
	cases := []struct {
		name string
		body string
	}{
		{"type6", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<div></div>\n### Scope\n- secrets/\n"},
		{"type7", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<custom>\n### Scope\n- secrets/\n## Next\n</custom>\n"},
		{"processing", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<?target\n### Scope\n- secrets/\n## Next\n?>\n"},
		{"declaration", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<!DOCTYPE x\n### Scope\n- secrets/\n## Next\n>\n"},
		{"cdata", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<![CDATA[\n### Scope\n- secrets/\n## Next\n]]>\n"},
	}
	for _, tc := range cases {
		if err := ValidateForm(tc.body, taskMarker); err == nil {
			t.Fatalf("expected rejection for %s", tc.name)
		}
	}
}

func testR6FormFenceContainerContext(t *testing.T) {
	taskMarker := "<!-- factory:task:v1 -->"
	closedByQuote := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n```\n> ```\n### Scope\n- secrets/\n"
	if err := ValidateForm(closedByQuote, taskMarker); err == nil {
		t.Fatal("expected rejection for Fence_closed_by_quote")
	}

	listEnds := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- ```\n\n### Scope\n- src/\n"
	if err := ValidateForm(listEnds, taskMarker); err != nil {
		t.Fatalf("expected accepted for Fence_list_ends, got: %v", err)
	}
}

func testR6FormActiveBlockPrecedence(t *testing.T) {
	taskMarker := "<!-- factory:task:v1 -->"
	fenceInComment := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<!--\n```\n-->\n### Scope\n- src/\n"
	if err := ValidateForm(fenceInComment, taskMarker); err != nil {
		t.Fatalf("expected accepted for Fence_in_comment, got: %v", err)
	}

	fenceInHTML := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n<div>\n```\n\n### Scope\n- src/\n"
	if err := ValidateForm(fenceInHTML, taskMarker); err == nil {
		t.Fatal("expected rejection for Fence_in_html under conservative refusal")
	}
}

func testR6FormGlobNormalization(t *testing.T) {
	taskMarker := "<!-- factory:task:v1 -->"
	body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- ./*/key.pem\n"
	if err := ValidateForm(body, taskMarker); err == nil {
		t.Fatal("expected rejection for Glob_normalization ./*/key.pem")
	}
}

func testR6FormType7HyphenVariants(t *testing.T) {
	taskMarker := "<!-- factory:task:v1 -->"
	variants := []string{
		"<custom-tag>", "<custom-el>", "<x-y>", "<my-widget/>",
		"</custom-tag>", "<custom title=\"a>b\">", "<custom title='a>b'>",
		"<custom a=b>", "<custom disabled>",
	}
	for _, tag := range variants {
		body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n" + tag + "\n### Scope\n- secrets/\n"
		if err := ValidateForm(body, taskMarker); err == nil {
			t.Fatalf("expected rejection for %s hiding Scope", tag)
		}
	}
}

func testR6FormParagraphInterruptionAndClosingHashes(t *testing.T) {
	taskMarker := "<!-- factory:task:v1 -->"
	paraBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nSome text\n<custom>\n### Scope\n- src/\n"
	if err := ValidateForm(paraBody, taskMarker); err == nil {
		t.Fatal("expected rejection for raw HTML custom tag in prose")
	}

	closingHashBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope #\n- src/\n"
	if err := ValidateForm(closingHashBody, taskMarker); err != nil {
		t.Fatalf("expected accepted for closing hash sequence, got: %v", err)
	}

	multipleHashBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope ###\n- src/\n"
	if err := ValidateForm(multipleHashBody, taskMarker); err != nil {
		t.Fatalf("expected accepted for multiple closing hashes, got: %v", err)
	}
}

func testR6FormControls(t *testing.T) {
	taskMarker := "<!-- factory:task:v1 -->"
	quoteBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n`code`<script>\n### Scope\n- src/\n"
	if err := ValidateForm(quoteBody, taskMarker); err == nil {
		t.Fatal("expected rejection for unescaped <script> tag in text")
	}

	tabsBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- ```\n\t```\n### Scope\n- src/\n"
	if err := ValidateForm(tabsBody, taskMarker); err != nil {
		t.Fatalf("expected accepted for tabs fence closer in form, got: %v", err)
	}

	refBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url\n  \"title\"\n<custom>\n### Scope\n- secrets/\n"
	if err := ValidateForm(refBody, taskMarker); err == nil {
		t.Fatal("expected rejection for ref with title hiding scope")
	}

	headingBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]:\n### Scope\n- src/\n"
	if err := ValidateForm(headingBody, taskMarker); err == nil {
		t.Fatal("expected rejection for link ref line under conservative refusal")
	}

	nestedQuoteBody := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n> -\n<custom>\n### Scope\n- secrets/\n"
	if err := ValidateForm(nestedQuoteBody, taskMarker); err == nil {
		t.Fatal("expected rejection for > - followed by custom tag")
	}
}

func TestR6IntakeReviewFindings(t *testing.T) {
	t.Run("SF-BR5-01 approach injection fails with duplicate heading", testR6FormApproachDuplicateScope)
	t.Run("SF-BR5-02(a) scope in summary reports duplicate heading", testR6FormSummaryDuplicateScope)
	t.Run("SF-BR5-02(b) refused glob reason does not claim scope is missing", testR6FormGlobstarScopeInvalid)
	t.Run("SF-BR5-04 line starts with inline code span holding html opener", testR6FormInlineCodeSpanWithTag)
	t.Run("SF-BR5-SOL61-01 HTML block lifetime and block types 1-7", testR6FormHTMLBlockTypes)
	t.Run("SF-BR5-SOL61-02 Fence container context", testR6FormFenceContainerContext)
	t.Run("SF-BR5-SOL61-03 Active block precedence", testR6FormActiveBlockPrecedence)
	t.Run("SF-BR5-SOL61-04 Path normalization before first segment wildcard check", testR6FormGlobNormalization)
	t.Run("SF-BR6-SOL61-01 and SF-BR6-01 type7_hyphen variants", testR6FormType7HyphenVariants)
	t.Run("SF-BR6-02 paragraph interruption and ATX closing hashes whole forms", testR6FormParagraphInterruptionAndClosingHashes)
	t.Run("R10 form validation controls", testR6FormControls)
}

const r12TaskMarker = "<!-- factory:task:v1 -->"

func testArgonTitleContinuationInForm(t *testing.T) {
	fenceForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url \"unclosed\n```\n\"\n### Scope\n- secrets/\n```\n"
	if err := ValidateForm(fenceForm, r12TaskMarker); err == nil {
		t.Fatal("expected rejection when fence interrupts unclosed title")
	}

	thematicForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url \"unclosed\n---\n\"\n<custom>\n### Scope\n- src/\n"
	if err := ValidateForm(thematicForm, r12TaskMarker); err == nil {
		t.Fatal("expected rejection under conservative refusal for thematic break and custom tag")
	}
}

func testContainerStackInForm(t *testing.T) {
	solForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- > [x]: /u\n  > \"title\"\n<custom>\n### Scope\n- secrets/\n"
	if err := ValidateForm(solForm, r12TaskMarker); err == nil {
		t.Fatal("expected rejection for list-quote refdef followed by custom tag")
	}

	quoteListForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n> - [x]: /u\n>   \"title\"\n<custom>\n### Scope\n- secrets/\n"
	if err := ValidateForm(quoteListForm, r12TaskMarker); err == nil {
		t.Fatal("expected rejection for quote-list refdef followed by custom tag")
	}

	fenceInListForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- [x]: /url\n    ```\n  ### Scope\n  - secrets/\n"
	if err := ValidateForm(fenceInListForm, r12TaskMarker); err == nil {
		t.Fatal("expected rejection for list refdef followed by indented fence")
	}
}

func testBareDestinationEscapesInForm(t *testing.T) {
	validForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url\\ x\n<custom>\n### Scope\n- src/\n"
	if err := ValidateForm(validForm, r12TaskMarker); err == nil {
		t.Fatal("expected rejection under conservative refusal for link ref and custom tag")
	}

	hidingForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url\\ \n<custom>\n### Scope\n- secrets/\n"
	if err := ValidateForm(hidingForm, r12TaskMarker); err == nil {
		t.Fatal("expected rejection for valid bare dest /url\\ followed by custom tag")
	}
}

func testLazyContinuationInForm(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"lazyChecklist", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n<custom>\n### Scope\n- secrets/\n"},
		{"rootToListLazy", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nroot paragraph\n- item\n<custom>\n### Scope\n- secrets/\n"},
		{"rootToQuoteLazy", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nroot paragraph\n> item\n<custom>\n### Scope\n- secrets/\n"},
		{"matchedList", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- item\n  <custom>\n### Scope\n- src/\n"},
		{"matchedQuote", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n> item\n> <custom>\n### Scope\n- src/\n"},
		{"rootToListMatched", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nroot paragraph\n- item\n  <custom>\n### Scope\n- docs/\n"},
		{"rootToQuoteMatched", "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nroot paragraph\n> item\n> <custom>\n### Scope\n- docs/\n"},
	}
	for _, tc := range cases {
		if err := ValidateForm(tc.body, r12TaskMarker); err == nil {
			t.Fatalf("expected rejection for %s under conservative refusal", tc.name)
		}
	}
}

func testOpusDuplicateScopeInForm(t *testing.T) {
	dupForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /u \"a\nb\"\n<custom>\n### Scope\n- secrets/\n\n### Scope\n- src/\n"
	if err := ValidateForm(dupForm, r12TaskMarker); err == nil {
		t.Fatal("expected rejection for duplicate Scope heading in form")
	}
}

func TestR12IntakeReviewFindings(t *testing.T) {
	t.Run("Argon_SF_BR11_01_TitleContinuationInterruptedInForm", testArgonTitleContinuationInForm)
	t.Run("Sol_SF_BR11_SOL61_01_and_Argon_SF_BR11_02_ContainerStackInForm", testContainerStackInForm)
	t.Run("Sol_SF_BR11_OBS_01_BareDestinationEscapesInForm", testBareDestinationEscapesInForm)
	t.Run("Opus_SF_BR11_01_LazyContinuationInForm", testLazyContinuationInForm)
	t.Run("Opus_SF_BR12_01_DuplicateScopeInForm", testOpusDuplicateScopeInForm)
}

func testR13OpusWhitespaceTagsInForm(t *testing.T) {
	wsTags := []string{
		"<custom\t>", "<custom>\t", "<custom\x0b>", "<custom\x0c>",
		"<custom attr\t>", "<custom attr\x0b>", "<custom\x09>",
	}
	for _, tag := range wsTags {
		body := fmt.Sprintf("### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n%s\n### Scope\n- secrets/\n", tag)
		if err := ValidateForm(body, r12TaskMarker); err == nil {
			t.Fatalf("expected rejection for Opus whitespace tag %q in form", tag)
		}
	}
}

func testR13SolUnderIndentedContinuationsInForm(t *testing.T) {
	bodies := []string{
		"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- item\n <custom>\n### Scope\n- secrets/\n",
		"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n1. item\n  <custom>\n### Scope\n- secrets/\n",
	}
	for _, b := range bodies {
		if err := ValidateForm(b, r12TaskMarker); err == nil {
			t.Fatalf("expected rejection for Sol under-indented continuation in form: %q", b)
		}
	}
}

func testR13ArgonNonRootHeadingsAndSublistsInForm(t *testing.T) {
	bodies := []string{
		"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n> ### Scope\n- secrets/\n",
		"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- ### Scope\n- secrets/\n",
		"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- src/\n  - ../secrets/\n",
		"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- - ../secrets/\n",
		"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n#### Excluded\n- ../secrets/\n",
	}
	for _, b := range bodies {
		if err := ValidateForm(b, r12TaskMarker); err == nil {
			t.Fatalf("expected rejection for Argon non-root heading or sublist in form: %q", b)
		}
	}
}

func TestR13IntakeReviewFindings(t *testing.T) {
	t.Run("Opus whitespace tag variants in form", testR13OpusWhitespaceTagsInForm)
	t.Run("Sol under-indented continuations in form", testR13SolUnderIndentedContinuationsInForm)
	t.Run("Argon non-root headings and sublists in form", testR13ArgonNonRootHeadingsAndSublistsInForm)
}

func testR15InvalidSetextInForm(t *testing.T) {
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
			if err := ValidateForm(body, "<!-- factory-issue-form: v1 -->"); err == nil {
				t.Fatalf("expected ValidateForm refusal for %s", tc.name)
			}
			if _, err := FormSections(body); err == nil {
				t.Fatalf("expected FormSections refusal for %s", tc.name)
			}
		})
	}
}

func testR15ValidATXInForm(t *testing.T) {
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
			if err := ValidateForm(body, "<!-- factory-issue-form: v1 -->"); err != nil {
				t.Fatalf("unexpected refusal for %s: %v", tc.name, err)
			}
		})
	}
}

func assertFormAgrees(t *testing.T, body string) {
	if err := ValidateForm(body, "<!-- factory-issue-form: v1 -->"); err != nil {
		t.Fatalf("ValidateForm refused: %v", err)
	}
	sections, err := FormSections(body)
	if err != nil || strings.TrimSpace(sections["scope"]) != "- src/" {
		t.Fatalf("FormSections failed: %v, scope=%q", err, sections["scope"])
	}
	prefixes, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil || !slices.Equal(prefixes, []string{"src"}) {
		t.Fatalf("ParseAllowedScopePrefixes failed: %v, prefixes=%v", err, prefixes)
	}
}

func testR15PermittedLevel2ScopeInForm(t *testing.T) {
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
			assertFormAgrees(t, tc.body)
		})
	}
}

func TestR15IntakeReviewFindings(t *testing.T) {
	t.Run("invalid_setext_cases", testR15InvalidSetextInForm)
	t.Run("valid_atx_controls", testR15ValidATXInForm)
	t.Run("permitted_level_2_scope", testR15PermittedLevel2ScopeInForm)
}

func testR16ChildlessListItemInForm(t *testing.T) {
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
			err := ValidateForm(body, "<!-- factory-issue-form: v1 -->")
			if !errors.Is(err, fixture.ErrScopeInvalid) {
				t.Fatalf("ValidateForm(%s) err = %v, want ErrScopeInvalid", tc.name, err)
			}
		})
	}
}

func TestR16IntakeReviewFindings(t *testing.T) {
	t.Run("childless_list_items", testR16ChildlessListItemInForm)
}
