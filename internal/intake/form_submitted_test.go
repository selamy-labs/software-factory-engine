package intake

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// submittedBody is an issue body in the shape form.go assumes GitHub
// submits: one `### ` heading per field label, in form order, the field
// text under it, and `_No response_` for an empty optional field. GitHub
// documents only that a `type: markdown` element is not submitted and that
// a textarea's `value` is pre-filled; the heading and `_No response_`
// shapes are observed, not documented.
func submittedBody(summary string) string {
	return strings.Join([]string{
		"### Summary", "", summary, "",
		"### Acceptance Criteria", "", "- [ ] the ledger has one T047", "",
		"### Scope", "", "specs/001-hermetic-toolchain/tasks.md", "",
		"### Technical approach (optional)", "", "_No response_", "",
		"### Links (optional)", "", "_No response_", "",
	}, "\n")
}

// T054 (FR-002, F31): the template's marker is the first line of the
// Summary field's value, so a form-created issue carries it inside the
// Summary section and intake accepts the body.
func TestSubmittedFormBodyCarriesTheMarkerInsideSummary(t *testing.T) {
	// Arrange
	body := submittedBody(DefaultFormMarker + "\nRename the duplicate T047.")

	// Act
	complete := formComplete(body, DefaultFormMarker)

	// Assert
	if !complete {
		t.Fatalf("form-created body refused:\n%s", body)
	}
	sections, err := formSections(body)
	if err != nil {
		t.Fatal(err)
	}
	if got := sections[sectionSummary]; !strings.HasPrefix(got, DefaultFormMarker) {
		t.Fatalf("summary section does not start with the marker: %q", got)
	}
}

// A body without the marker (the filer deleted the line, or the template
// carried the marker only in a markdown element, which is never submitted)
// is refused: the contract requires an issue created from the form.
func TestSubmittedFormBodyWithoutTheMarkerIsRefused(t *testing.T) {
	// Arrange
	body := submittedBody("Rename the duplicate T047.")

	// Act
	complete := formComplete(body, DefaultFormMarker)

	// Assert
	if complete {
		t.Fatal("accepted without the marker")
	}
}

// The template itself: the marker must be the first line of the Summary
// textarea's value (a submitted field) and must not sit only in a
// `type: markdown` element. A line scan of the checked-in form that tracks
// the element and the attribute it is in, so the F31 failure cannot return
// by editing the template.
func TestTemplateSubmitsTheMarkerFromTheSummaryField(t *testing.T) {
	// Arrange
	form := string(readTemplate(t))

	// Act
	first, inMarkdown := templateMarkerPlacement(form)

	// Assert
	if first != DefaultFormMarker {
		t.Fatalf("the summary field's value does not start with %q: %q", DefaultFormMarker, first)
	}
	if inMarkdown {
		t.Fatal("the marker sits in a markdown element, which GitHub does not submit")
	}
}

// Negative controls for the guard, in memory: each mutation of the
// checked-in form must be rejected.
func TestTemplateGuardRejectsUnsubmittedMarkerPlacements(t *testing.T) {
	form := string(readTemplate(t))
	valueBlock := "      value: |\n        " + DefaultFormMarker + "\n"
	if !strings.Contains(form, valueBlock) {
		t.Fatalf("fixture: the checked-in form lacks the expected value block")
	}
	for name, mutate := range map[string]func(string) string{
		"placeholder instead of value": func(f string) string {
			return strings.Replace(f, valueBlock, strings.Replace(valueBlock, "value:", "placeholder:", 1), 1)
		},
		"marker on the second line of the value": func(f string) string {
			return strings.Replace(f, valueBlock, "      value: |\n        Summary first.\n        "+DefaultFormMarker+"\n", 1)
		},
		"marker only in the markdown element": func(f string) string {
			f = strings.Replace(f, valueBlock, "", 1)
			return strings.Replace(f, "  - type: markdown\n    attributes:\n      value: |\n", "  - type: markdown\n    attributes:\n      value: |\n        "+DefaultFormMarker+"\n", 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			mutated := mutate(form)
			if mutated == form {
				t.Fatal("fixture: the mutation did not apply")
			}

			// Act
			first, inMarkdown := templateMarkerPlacement(mutated)

			// Assert
			if first == DefaultFormMarker && !inMarkdown {
				t.Fatalf("%s: accepted", name)
			}
		})
	}
}

// templateMarkerPlacement scans the form: it returns the first line of the
// `summary` textarea's `value` block (empty when there is none) and whether
// any `type: markdown` element's text contains the marker.
func templateMarkerPlacement(form string) (summaryFirst string, markerInMarkdown bool) {
	block, inMarkdown := templateSummaryValue(form)
	if block != "" {
		summaryFirst = strings.TrimSpace(strings.SplitN(block, "\n", 2)[0])
	}
	return summaryFirst, inMarkdown
}

// An untouched submission of the template (the filer kept the pre-filled
// Summary exactly as rendered) is refused: the whole value block, not only
// its first line, must be nothing but the marker, or a future second line of
// pre-filled prose would pass as a summary.
func TestUntouchedTemplateSubmissionIsRefused(t *testing.T) {
	// Arrange
	block, _ := templateSummaryValue(string(readTemplate(t)))
	if block == "" {
		t.Fatal("fixture: the template has no summary value block")
	}

	// Act
	complete := formComplete(submittedBody(block), DefaultFormMarker)

	// Assert
	if complete {
		t.Fatalf("an untouched submission was accepted; summary value block %q", block)
	}
	if strings.TrimSpace(block) != DefaultFormMarker {
		t.Fatalf("the pre-filled summary is more than the marker: %q", block)
	}
}

// templateSummaryValue scans the form and returns the `summary` textarea's
// whole `value` block (trimmed, empty when there is none) and whether any
// `type: markdown` element's text contains the marker. Only three
// indentation levels matter: `  - type:` starts an element, `      id:` and
// `      <attr>:` are the element's keys, and deeper lines are block text.
func templateSummaryValue(form string) (summaryValue string, markerInMarkdown bool) {
	var pos templatePosition
	var block []string
	for _, line := range strings.Split(form, "\n") {
		text, isText := pos.classify(line)
		if !isText {
			continue
		}
		if pos.element == "markdown" && strings.Contains(text, DefaultFormMarker) {
			markerInMarkdown = true
		}
		if pos.element == "textarea" && pos.id == "summary" && pos.attr == "value" {
			block = append(block, text)
		}
	}
	return strings.TrimSpace(strings.Join(block, "\n")), markerInMarkdown
}

// templatePosition is where the scan is: the current element, its id and
// the attribute whose block text follows.
type templatePosition struct {
	element, id, attr string
}

// classify updates the position for a structural line and returns the
// trimmed text and true for a block-text line of the current attribute.
func (p *templatePosition) classify(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(line, "  - type: "):
		p.element, p.id, p.attr = strings.TrimPrefix(trimmed, "- type: "), "", ""
	case strings.HasPrefix(line, "    id: "):
		p.id = strings.TrimPrefix(trimmed, "id: ")
	case strings.HasPrefix(line, "      ") && !strings.HasPrefix(line, "        "):
		p.attr, _, _ = strings.Cut(strings.TrimSuffix(strings.TrimSuffix(trimmed, " |"), ":"), ":")
	case strings.HasPrefix(line, "        "):
		return trimmed, true
	}
	return "", false
}

func readTemplate(t *testing.T) []byte {
	t.Helper()
	rel := filepath.Join(".github", "ISSUE_TEMPLATE", "factory-task.yml")
	candidates := []string{rel, filepath.Join("..", "..", rel)}
	if dir := os.Getenv("TEST_SRCDIR"); dir != "" {
		candidates = append([]string{filepath.Join(dir, os.Getenv("TEST_WORKSPACE"), rel)}, candidates...)
	}
	for _, c := range candidates {
		if b, err := os.ReadFile(c); err == nil {
			return b
		}
	}
	t.Fatalf("template not found in %v", candidates)
	return nil
}
