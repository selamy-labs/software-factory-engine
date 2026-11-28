package intake

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
)

// The factory issue form (contracts/intake.md, *Issue form*) renders each
// field as a level-3 heading followed by the field's text; an empty optional
// field renders as `_No response_`.
const (
	headingPrefix = "### "
	noResponse    = "_No response_"

	sectionSummary    = "summary"
	sectionAcceptance = "acceptance criteria"
	sectionScope      = "scope"
)

// ValidateForm validates that body carries marker, non-empty Summary,
// Acceptance Criteria checklist, and a valid Scope section under the
// W-20261103T0809Z-sfscope Option (i) contract (conservative refusal over
// renderer parity: admit only when goldmark's AST has a single root-level
// ATX Scope heading followed by flat scope entries, and conservatively refuse
// any body containing raw HTML tags/blocks, link reference definitions, Setext
// headings, non-root headings, or nested/ambiguous containers; false refusals
// are acceptable and the operator fixes the issue text).
// It verifies that intake section parsing and downstream fixture full-body
// parsing produce identical allowed scope prefixes (zero divergence).
func ValidateForm(body, marker string) error {
	if !strings.Contains(body, marker) {
		return errors.New("issue body missing factory form marker")
	}
	sections, err := FormSections(body)
	if err != nil {
		return err
	}
	summaryText := withoutMarker(sections[sectionSummary], marker)
	if !nonEmpty(summaryText) {
		return errors.New("issue body has empty Summary")
	}
	if !hasChecklistItem(sections[sectionAcceptance]) {
		return errors.New("issue body Acceptance Criteria missing checklist item")
	}
	sectionPrefixes, err := validateScope(sections)
	if err != nil {
		return err
	}
	fullPrefixes, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil {
		return fmt.Errorf("issue body Scope section invalid: %w", err)
	}
	if !slices.Equal(fullPrefixes, sectionPrefixes) {
		return errors.New("issue body Scope section diverges between section and full body")
	}
	return nil
}

// formComplete reports whether body carries marker and non-empty Summary,
// Acceptance Criteria (at least one checklist item) and valid Scope sections.
func formComplete(body, marker string) bool {
	return ValidateForm(body, marker) == nil
}

func hasValidScope(body string) bool {
	sections, err := FormSections(body)
	if err != nil {
		return false
	}
	sectionPrefixes, err := validateScope(sections)
	if err != nil {
		return false
	}
	fullPrefixes, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil {
		return false
	}
	return slices.Equal(fullPrefixes, sectionPrefixes)
}

func validateScope(sections map[string]string) ([]string, error) {
	scopeSection, ok := sections[sectionScope]
	if !ok {
		return nil, errors.New("issue body missing Scope section")
	}
	trimmed := strings.TrimSpace(scopeSection)
	if trimmed == "" || trimmed == noResponse {
		return nil, errors.New("issue body Scope section is empty")
	}
	prefixes, err := fixture.ParseAllowedScopePrefixes("### Scope\n" + scopeSection)
	if err != nil {
		return nil, fmt.Errorf("issue body Scope section invalid: %w", err)
	}
	if len(prefixes) == 0 {
		return nil, errors.New("issue body Scope section contains no valid path prefixes")
	}
	return prefixes, nil
}

func withoutMarker(section, marker string) string {
	return strings.TrimSpace(strings.ReplaceAll(section, marker, ""))
}

func nonEmpty(section string) bool {
	return section != "" && section != noResponse
}

func hasChecklistItem(section string) bool {
	for _, line := range strings.Split(section, "\n") {
		line = strings.TrimSpace(line)
		for _, box := range []string{"- [ ]", "- [x]", "- [X]"} {
			if rest, ok := strings.CutPrefix(line, box); ok && strings.TrimSpace(rest) != "" {
				return true
			}
		}
	}
	return false
}

// FormSections splits a Markdown body at its root-level `### ` headings and returns
// each section's trimmed text keyed by lower-cased heading.
// It returns an error if any section heading appears more than once.
// Under the W-20261103T0809Z-sfscope Option (i) contract, it conservatively
// refuses bodies containing raw HTML blocks or tags (except pure HTML comments),
// link reference definitions, Setext headings, or non-root headings.
func FormSections(body string) (map[string]string, error) {
	return formSections(body)
}

func formSections(body string) (map[string]string, error) {
	source := fixture.NormalizeLoneCR([]byte(body))
	md := goldmark.New(goldmark.WithExtensions(extension.GFM))
	doc := md.Parser().Parse(text.NewReader(source))

	if err := fixture.ValidateConservativeMarkdown(doc, source); err != nil {
		return nil, err
	}

	headings, err := collectFormHeadings(doc, source)
	if err != nil {
		return nil, err
	}

	return buildSectionMap(headings, source), nil
}

type formHeading struct {
	title string
	key   string
	start int
	end   int
}

func isFormHeadingNode(n ast.Node) (*ast.Heading, bool) {
	h, ok := n.(*ast.Heading)
	return h, ok && (h.Level == 2 || h.Level == 3)
}

func collectFormHeadings(doc ast.Node, source []byte) ([]formHeading, error) {
	var headings []formHeading
	seen := make(map[string]bool)

	for c := doc.FirstChild(); c != nil; c = c.NextSibling() {
		h, ok := isFormHeadingNode(c)
		if !ok {
			continue
		}
		title := fixture.ExtractNodeText(h, source)
		key := strings.ToLower(title)
		if seen[key] {
			return nil, fmt.Errorf("issue body has duplicate section heading %q", title)
		}
		seen[key] = true
		hStart, hEnd := headingLineBounds(h, source)
		headings = append(headings, formHeading{title: title, key: key, start: hStart, end: hEnd})
	}
	return headings, nil
}

func headingLineBounds(h *ast.Heading, source []byte) (int, int) {
	lines := h.Lines()
	if lines == nil || lines.Len() == 0 {
		return 0, 0
	}
	start := lines.At(0).Start
	for start > 0 && source[start-1] != '\n' && source[start-1] != '\r' {
		start--
	}
	end := lines.At(lines.Len() - 1).Stop
	for end < len(source) && source[end] != '\n' && source[end] != '\r' {
		end++
	}
	if end < len(source) && source[end] == '\r' {
		end++
	}
	if end < len(source) && source[end] == '\n' {
		end++
	}
	return start, end
}

func buildSectionMap(headings []formHeading, source []byte) map[string]string {
	out := make(map[string]string, len(headings))
	for i, h := range headings {
		start := h.end
		end := len(source)
		if i+1 < len(headings) {
			end = headings[i+1].start
		}
		out[h.key] = strings.TrimSpace(string(source[start:end]))
	}
	return out
}
