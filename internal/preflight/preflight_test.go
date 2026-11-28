package preflight_test

import (
	"reflect"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
)

const taskMarker = "<!-- factory:task:v1 -->"

func TestSF_BR6_SOL61_01_and_SF_BR6_01_Type7Tags(t *testing.T) {
	cases := []struct {
		name string
		tag  string
	}{
		{"type7_hyphen", "<custom-tag>"},
		{"type7_hyphen_el", "<custom-el>"},
		{"type7_hyphen_xy", "<x-y>"},
		{"type7_hyphen_self_closing", "<my-widget/>"},
		{"type7_hyphen_closing", "</custom-tag>"},
		{"type7_hyphen_closing_spaces", "</custom-tag   >"},
		{"type7_quoted_angle_double", "<custom title=\"a>b\">"},
		{"type7_quoted_angle_single", "<custom title='a>b'>"},
		{"type7_unquoted_attr", "<custom a=b>"},
		{"type7_boolean_attr", "<custom disabled>"},
		{"type7_multi_attr", "<custom a=\"1\" b='2' c=3 disabled>"},
	}

	for _, tc := range cases {
		verifyType7TagRejected(t, tc.name, tc.tag)
	}
}

func verifyType7TagRejected(t *testing.T, name, tag string) {
	raw := tag + "\n### Scope\n- secrets/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(raw); err == nil {
		t.Fatalf("expected ErrScopeMissing for %s, got nil", name)
	}

	fullForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n" +
		tag + "\n### Scope\n- secrets/\n"
	if err := intake.ValidateForm(fullForm, taskMarker); err == nil {
		t.Fatalf("expected ValidateForm rejection for %s, got nil", name)
	}

	if got := publisher.ScopePrefixes(fullForm); len(got) != 0 {
		t.Fatalf("expected nil publisher scope for %s, got %v", name, got)
	}
}

func TestSF_BR6_SOL61_02_QuoteEndNoBlank(t *testing.T) {
	body := "> ```\n### Scope\n- src/\n"
	got, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for quote_end_no_blank, got %v (err: %v)", got, err)
	}

	fullForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n> ```\n### Scope\n- src/\n"
	if err := intake.ValidateForm(fullForm, taskMarker); err != nil {
		t.Fatalf("expected ValidateForm accept for quote_end_no_blank, got err: %v", err)
	}
	if pubScope := publisher.ScopePrefixes(fullForm); strings.Join(pubScope, ",") != "src" {
		t.Fatalf("expected [src] publisher scope for quote_end_no_blank, got %v", pubScope)
	}
}

func TestSF_BR6_SOL61_02_QuoteFenceContinuation(t *testing.T) {
	body := "> ```\n> ### Scope\n> - secrets/\n> ```\n"
	if _, err := fixture.ParseAllowedScopePrefixes(body); err == nil {
		t.Fatal("expected ErrScopeMissing for quote fence continuation, got nil")
	}
}

func TestSF_BR6_SOL61_02_QuoteFenceClosedExplicit(t *testing.T) {
	body := "> ```\n> ```\n### Scope\n- src/\n"
	got, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for quote_fence_closed_explicit, got %v (err: %v)", got, err)
	}
}

func TestSF_BR6_SOL61_02_RootFenceClosedByQuote(t *testing.T) {
	body := "```\n> ```\n### Scope\n- secrets/\n```\n"
	if _, err := fixture.ParseAllowedScopePrefixes(body); err == nil {
		t.Fatal("expected ErrScopeMissing for root fence containing '> ```', got nil")
	}
}

func TestSF_BR6_SOL61_02_ListFenceUnindentedHeading(t *testing.T) {
	body := "- ```\n### Scope\n- src/\n"
	got, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for list fence ending before heading, got %v (err: %v)", got, err)
	}
}

func TestSF_BR6_SOL61_02_ListFenceIndentedHeading(t *testing.T) {
	body := "   - ```\n### Scope\n- src/\n"
	got, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for 3-space list fence ending before heading, got %v (err: %v)", got, err)
	}
}

func TestSF_BR6_SOL61_03_HtmlInInlineQuote(t *testing.T) {
	body := "`code`<script>\n### Scope\n- src/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(body); err == nil {
		t.Fatal("expected refusal for raw script tag, got nil")
	}

	fullForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n`code`<script>\n### Scope\n- src/\n"
	if err := intake.ValidateForm(fullForm, taskMarker); err == nil {
		t.Fatal("expected ValidateForm refusal for html_in_inline_quote, got nil")
	}
	if pubScope := publisher.ScopePrefixes(fullForm); len(pubScope) != 0 {
		t.Fatalf("expected empty publisher scope for html_in_inline_quote, got %v", pubScope)
	}
}

func TestSF_BR6_SOL61_03_InlineCodeAtLineStart(t *testing.T) {
	pTag := "`<p>` tag at line start\n### Scope\n- src/\n"
	got, err := fixture.ParseAllowedScopePrefixes(pTag)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for `<p>` at line start, got %v (err: %v)", got, err)
	}

	scriptTag := "`<script>` must be escaped\n### Scope\n- src/\n"
	got, err = fixture.ParseAllowedScopePrefixes(scriptTag)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for `<script>` at line start, got %v (err: %v)", got, err)
	}
}

func TestSF_BR6_SOL61_03_RawScriptBlockHidesScope(t *testing.T) {
	body := "<script>\n### Scope\n- secrets/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(body); err == nil {
		t.Fatal("expected ErrScopeMissing for raw <script>, got nil")
	}
}

func TestSF_BR6_02_ParagraphInterruptionType7(t *testing.T) {
	body := "Some text\n<custom>\n### Scope\n- src/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(body); err == nil {
		t.Fatal("expected refusal for raw custom tag after paragraph, got nil")
	}

	fullForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nSome text\n<custom>\n### Scope\n- src/\n"
	if err := intake.ValidateForm(fullForm, taskMarker); err == nil {
		t.Fatal("expected ValidateForm refusal for para_interruption, got nil")
	}
	if pubScope := publisher.ScopePrefixes(fullForm); len(pubScope) != 0 {
		t.Fatalf("expected empty publisher scope for para_interruption, got %v", pubScope)
	}
}

func TestSF_BR6_02_ATXClosingHashes(t *testing.T) {
	cases := []string{
		"### Scope #\n- src/\n",
		"### Scope ###\n- src/\n",
		"### Scope #######\n- src/\n",
	}
	for _, b := range cases {
		got, err := fixture.ParseAllowedScopePrefixes(b)
		if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
			t.Fatalf("expected [src] for %q, got %v (err: %v)", b, got, err)
		}
	}
}

func TestSF_BR7_01_and_SF_BR7_SOL61_02_BooleanAttributes(t *testing.T) {
	cases := []struct {
		name string
		tag  string
	}{
		{"two_boolean_custom", "<custom a b>"},
		{"multi_boolean_custom", "<custom a b c d>"},
		{"colon_boolean_custom", "<custom :a :b>"},
		{"underscore_boolean_custom", "<custom a _b>"},
		{"mixed_colon_val_custom", "<custom :x _y=1>"},
		{"disabled_checked_custom", "<custom disabled checked>"},
		{"hidden_inert_custom", "<custom hidden inert>"},
		{"x_dialog_open_modal", "<x-dialog open modal>"},
		{"div_multi_data_attrs", "<div data-a data-b data-c>"},
		{"unquoted_multi_attrs", "<custom a=1 b=2>"},
		{"quoted_and_valueless", "<custom a=\"1\" b>"},
		{"multi_quoted_and_valueless", "<custom a='1' b='2' c>"},
		{"single_disabled", "<custom disabled>"},
		{"complex_multi_attr", "<custom a=\"1\" b='2' c=3 disabled>"},
	}

	for _, tc := range cases {
		verifyType7TagRejected(t, tc.name, tc.tag)
	}
}

func TestSF_BR7_SOL61_01_BlockElementsNotParagraph(t *testing.T) {
	negCases := []struct {
		name  string
		block string
	}{
		{"thematic_hyphen", "---\n"},
		{"thematic_star", "***\n"},
		{"thematic_underscore", "___\n"},
		{"atx_h2_heading", "## Other\n"},
		{"empty_ordered", "1.\n"},
		{"empty_ordered_paren", "1)\n"},
		{"empty_unordered", "-\n"},
		{"link_ref_single", "[x]: https://example.com\n"},
		{"link_ref_two_line", "[x]:\n  /url\n"},
		{"list_fence_opener", "- ```\n"},
		{"quote_heading", "> ## Other\n"},
	}

	for _, tc := range negCases {
		verifyBlockElementHidesScope(t, tc.name, tc.block)
	}

	verifyParagraphAcceptsScope(t)
	verifyLazyContinuationAcceptsScope(t)
}

func verifyLazyContinuationAcceptsScope(t *testing.T) {
	negCases := []struct {
		name string
		body string
	}{
		{
			"list_item_lazy_continuation",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- item\n<custom>\n### Scope\n- src/\n",
		},
		{
			"blockquote_lazy_continuation",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n> item\n<custom>\n### Scope\n- src/\n",
		},
		{
			"checklist_lazy_continuation",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n<custom>\n### Scope\n- secrets/\n",
		},
		{
			"list_item_asterisk_lazy_continuation",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n*\n  text\n<custom>\n### Scope\n- src/\n",
		},
		{
			"blockquote_lazy_title_refdef_continuation",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n> [x]: /u \"a\nb\"\n<custom>\n### Scope\n- secrets/\n",
		},
		{
			"paragraph_root_continuation",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nParagraph.\n<custom>\n### Scope\n- src/\n",
		},
		{
			"list_item_matched_container",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- item\n  <custom>\n### Scope\n- src/\n",
		},
		{
			"blockquote_matched_container",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n> item\n> <custom>\n### Scope\n- src/\n",
		},
	}
	for _, tc := range negCases {
		verifyLazyNegativeCase(t, tc.name, tc.body)
	}
}

func verifyLazyNegativeCase(t *testing.T, name, body string) {
	if err := intake.ValidateForm(body, taskMarker); err == nil {
		t.Fatalf("%s: expected ValidateForm refusal, got nil", name)
	}
	if got := publisher.ScopePrefixes(body); len(got) != 0 {
		t.Fatalf("%s: expected empty publisher scope, got %v", name, got)
	}
}

func verifyBlockElementHidesScope(t *testing.T, name, block string) {
	raw := block + "<custom>\n### Scope\n- secrets/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(raw); err == nil {
		t.Fatalf("expected ErrScopeMissing for %s, got nil", name)
	}

	fullForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n" +
		block + "<custom>\n### Scope\n- secrets/\n"
	if err := intake.ValidateForm(fullForm, taskMarker); err == nil {
		t.Fatalf("expected ValidateForm rejection for %s, got nil", name)
	}

	if got := publisher.ScopePrefixes(fullForm); len(got) != 0 {
		t.Fatalf("expected nil publisher scope for %s, got %v", name, got)
	}
}

func verifyParagraphAcceptsScope(t *testing.T) {
	fullForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\nSome paragraph text\n<custom>\n### Scope\n- src/\n"
	if err := intake.ValidateForm(fullForm, taskMarker); err == nil {
		t.Fatal("expected ValidateForm refusal for paragraph text before custom tag, got nil")
	}
	if got := publisher.ScopePrefixes(fullForm); len(got) != 0 {
		t.Fatalf("expected empty publisher scope for paragraph before custom, got %v", got)
	}
}

func TestSF_BR8_SOL61_02_NestedMarkerInLiveFence(t *testing.T) {
	body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- ```\n  - ```\n  ### Scope\n  - secrets/\n"
	raw := "- ```\n  - ```\n  ### Scope\n  - secrets/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(raw); err == nil {
		t.Fatal("expected ErrScopeMissing for nested marker in live fence, got nil")
	}
	if err := intake.ValidateForm(body, taskMarker); err == nil {
		t.Fatal("expected ValidateForm rejection for nested marker in live fence, got nil")
	}
	if got := publisher.ScopePrefixes(body); len(got) != 0 {
		t.Fatalf("expected nil publisher scope for nested marker in live fence, got %v", got)
	}
}

func TestSF_BR8_SOL61_03_IndentedListFence(t *testing.T) {
	verifyIndentedListFenceHiddenNegative(t)
	verifyIndentedListFenceRootExitPositive(t)
}

func verifyIndentedListFenceHiddenNegative(t *testing.T) {
	body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- item\n    ```\n  ### Scope\n  - secrets/\n"
	raw := "- item\n    ```\n  ### Scope\n  - secrets/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(raw); err == nil {
		t.Fatal("expected ErrScopeMissing for indented list fence, got nil")
	}
	if err := intake.ValidateForm(body, taskMarker); err == nil {
		t.Fatal("expected ValidateForm rejection for indented list fence, got nil")
	}
	if got := publisher.ScopePrefixes(body); len(got) != 0 {
		t.Fatalf("expected nil publisher scope for indented list fence, got %v", got)
	}
}

func verifyIndentedListFenceRootExitPositive(t *testing.T) {
	body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- item\n    ```\n### Scope\n- src/\n"
	raw := "- item\n    ```\n### Scope\n- src/\n"
	got, err := fixture.ParseAllowedScopePrefixes(raw)
	if err != nil || !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for raw indented list fence root exit, got %v (err: %v)", got, err)
	}
	if err := intake.ValidateForm(body, taskMarker); err != nil {
		t.Fatalf("expected ValidateForm accept for indented list fence root exit, got err: %v", err)
	}
	if gotScope := publisher.ScopePrefixes(body); !reflect.DeepEqual(gotScope, []string{"src"}) {
		t.Fatalf("expected [src] publisher scope for indented list fence root exit, got %v", gotScope)
	}
}

func TestSF_BR7_SOL61_03_ListToRootFence(t *testing.T) {
	verifyListRootRestartNegative(t)
	verifyListFenceIndentedCloserPositive(t)
	verifyListFenceUnindentedHeadingPositive(t)
	verifyIndentedFenceInListEndedByHeading(t)
}

func verifyListRootRestartNegative(t *testing.T) {
	negForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- ```\n```\n### Scope\n- secrets/\n"
	if err := intake.ValidateForm(negForm, taskMarker); err == nil {
		t.Fatal("expected ValidateForm rejection for list root fence restart, got nil")
	}
	if got := publisher.ScopePrefixes(negForm); len(got) != 0 {
		t.Fatalf("expected nil publisher scope for list root restart, got %v", got)
	}
	if _, err := fixture.ParseAllowedScopePrefixes("- ```\n```\n### Scope\n- secrets/\n"); err == nil {
		t.Fatal("expected ErrScopeMissing for list root fence restart, got nil")
	}
}

func verifyListFenceIndentedCloserPositive(t *testing.T) {
	posForm1 := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- ```\n  ```\n### Scope\n- src/\n"
	if err := intake.ValidateForm(posForm1, taskMarker); err != nil {
		t.Fatalf("expected ValidateForm accept for indented closer, got err: %v", err)
	}
	if got := publisher.ScopePrefixes(posForm1); !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for indented closer, got %v", got)
	}
}

func verifyListFenceUnindentedHeadingPositive(t *testing.T) {
	posForm2 := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- ```\n### Scope\n- src/\n"
	if err := intake.ValidateForm(posForm2, taskMarker); err != nil {
		t.Fatalf("expected ValidateForm accept for unindented heading, got err: %v", err)
	}
	if got := publisher.ScopePrefixes(posForm2); !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for unindented heading, got %v", got)
	}
}

func verifyIndentedFenceInListEndedByHeading(t *testing.T) {
	posForm3 := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- item\n   ```\n### Scope\n- src/\n"
	if err := intake.ValidateForm(posForm3, taskMarker); err != nil {
		t.Fatalf("expected ValidateForm accept for indented fence in list item, got err: %v", err)
	}
	if got := publisher.ScopePrefixes(posForm3); !reflect.DeepEqual(got, []string{"src"}) {
		t.Fatalf("expected [src] for indented fence in list item, got %v", got)
	}
}

func TestSF_BR9_SOL61_02_TabExpansion(t *testing.T) {
	verifyTabsFenceContentNegative(t)
	verifyTabsDoubleIndentFenceContentNegative(t)
	verifyTabsListOpenerNegative(t)
	verifyTabsFenceCloserPositive(t)
}

func verifyTabsFenceContentNegative(t *testing.T) {
	raw := "- ```\n\t- ```\n  ### Scope\n  - docs/\n"
	body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- ```\n\t- ```\n  ### Scope\n  - docs/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(raw); err == nil {
		t.Fatal("expected ErrScopeMissing for tabs fence content, got nil")
	}
	if err := intake.ValidateForm(body, taskMarker); err == nil {
		t.Fatal("expected ValidateForm rejection for tabs fence content, got nil")
	}
	if got := publisher.ScopePrefixes(body); len(got) != 0 {
		t.Fatalf("expected nil publisher scope for tabs fence content, got %v", got)
	}
}

func verifyTabsDoubleIndentFenceContentNegative(t *testing.T) {
	raw := "- ```\n\t\t### Scope\n\t\t- docs/\n"
	body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- ```\n\t\t### Scope\n\t\t- docs/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(raw); err == nil {
		t.Fatal("expected ErrScopeMissing for double-tab fence content, got nil")
	}
	if err := intake.ValidateForm(body, taskMarker); err == nil {
		t.Fatal("expected ValidateForm rejection for double-tab fence content, got nil")
	}
	if got := publisher.ScopePrefixes(body); len(got) != 0 {
		t.Fatalf("expected nil publisher scope for double-tab fence content, got %v", got)
	}
}

func verifyTabsListOpenerNegative(t *testing.T) {
	raw := "- item\n\t```\n  ### Scope\n  - docs/\n"
	body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- item\n\t```\n  ### Scope\n  - docs/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(raw); err == nil {
		t.Fatal("expected ErrScopeMissing for tabs list opener, got nil")
	}
	if err := intake.ValidateForm(body, taskMarker); err == nil {
		t.Fatal("expected ValidateForm rejection for tabs list opener, got nil")
	}
	if got := publisher.ScopePrefixes(body); len(got) != 0 {
		t.Fatalf("expected nil publisher scope for tabs list opener, got %v", got)
	}
}

func verifyTabsFenceCloserPositive(t *testing.T) {
	raw := "- ```\n\t```\n  ### Scope\n  - docs/\n"
	body := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- ```\n\t```\n  ### Scope\n  - docs/\n"
	if _, err := fixture.ParseAllowedScopePrefixes(raw); err == nil {
		t.Fatal("expected refusal for raw tabs fence with non-root heading, got nil")
	}
	if err := intake.ValidateForm(body, taskMarker); err == nil {
		t.Fatal("expected ValidateForm rejection for tabs fence with non-root heading, got nil")
	}
	if gotScope := publisher.ScopePrefixes(body); len(gotScope) != 0 {
		t.Fatalf("expected empty publisher scope for tabs fence closer, got %v", gotScope)
	}
}

func TestSF_BR9_01_and_SF_BR9_SOL61_01_LinkReferenceDefinitions(t *testing.T) {
	verifyLinkRefNegativeCases(t)
	verifyLinkRefPositiveControls(t)
}

func verifyLinkRefNegativeCases(t *testing.T) {
	cases := []struct {
		name  string
		block string
	}{
		{"link_ref_with_nextline_title", "[x]: /url\n  \"title\"\n"},
		{"link_ref_two_line_with_thirdline_title", "[x]:\n  /url\n  \"title\"\n"},
		{"multiline_ref_label", "[x\ny]: /url\n"},
		{"incomplete_ref_comment", "[x]:\n<!--\n"},
		{"incomplete_ref_script", "[x]:\n<script type=x>\n"},
	}
	for _, tc := range cases {
		verifyBlockElementHidesScope(t, tc.name, tc.block)
	}
}

func verifyLinkRefPositiveControls(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			"incomplete_ref_visible_heading",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]:\n### Scope\n- src/\n",
		},
		{
			"invalid_dest_url_visible_heading",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]:\nnot a valid url\n<custom>\n### Scope\n- secrets/\n",
		},
		{
			"invalid_title_trailing_visible_heading",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /u junk\n<custom>\n### Scope\n- secrets/\n",
		},
	}
	for _, tc := range cases {
		verifyLazyNegativeCase(t, tc.name, tc.body)
	}
}

func TestSF_BR9_02_NestedContainerPrefixPeeling(t *testing.T) {
	cases := []struct {
		name  string
		block string
	}{
		{"quote_empty_list_custom", "> -\n"},
		{"nested_list_empty_marker_custom", "- -\n"},
	}
	for _, tc := range cases {
		verifyBlockElementHidesScope(t, tc.name, tc.block)
	}
}

func TestSF_BR9_02b_ThematicBreakAfterScopeList(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			"thematic_hyphen_after_list",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- src/\n---\n",
		},
		{
			"thematic_star_after_list",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- src/\n***\n",
		},
		{
			"thematic_underscore_after_list",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- src/\n___\n",
		},
		{
			"thematic_hyphen_continues_scope_before_secrets",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- src/\n---\n- secrets/\n",
		},
		{
			"thematic_star_continues_scope_before_secrets",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- src/\n***\n- secrets/\n",
		},
		{
			"thematic_underscore_continues_scope_before_secrets",
			"### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n### Scope\n- src/\n___\n- secrets/\n",
		},
	}
	for _, tc := range cases {
		verifyLazyNegativeCase(t, tc.name, tc.body)
	}
}

func TestSF_BR10_SOL61_01_TrailingBackslash(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"trailing_backslash_same_line", "[x]: /url\\\n### Scope\n- docs/\n"},
		{"trailing_backslash_next_line", "[x]:\n/url\\\n### Scope\n- docs/\n"},
	}
	for _, tc := range cases {
		if _, err := fixture.ParseAllowedScopePrefixes(tc.body); err == nil {
			t.Fatalf("%s: expected refusal, got nil", tc.name)
		}
		fullForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n" + tc.body
		verifyLazyNegativeCase(t, tc.name, fullForm)
	}
}

func TestSF_BR10_SOL61_01_NoPanicPropertyTest(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		chars := []rune{'[', ']', ':', '\\', '<', '>', '"', '\'', '(', ')', '\r', '\n', '\t', 'a', ' ', '-', '#', '/'}
		s := rapid.StringOf(rapid.RuneFrom(chars)).Draw(rt, "scope_input")
		_, _ = fixture.ParseAllowedScopePrefixes(s)
		_ = intake.ValidateForm(s, taskMarker)
		_ = publisher.ScopePrefixes(s)
	})
}

func TestSF_BR10_02_LoneCarriageReturn(t *testing.T) {
	cases := []struct {
		name  string
		block string
	}{
		{"lone_cr_blank_line", "Paragraph.\r\r"},
		{"lone_cr_link_title", "[x]: /u\r\"title\"\n"},
	}
	for _, tc := range cases {
		verifyBlockElementHidesScope(t, tc.name, tc.block)
	}
}

func TestSF_BR10_SOL61_02_and_SF_BR10_01_CommonMarkLinkRefDef(t *testing.T) {
	hidingCases := []struct {
		name  string
		block string
	}{
		{"unicode_label_accent", "[" + strings.Repeat("é", 600) + "]: /url\n"},
		{"unicode_label_han", "[" + strings.Repeat("中", 400) + "]: /url\n"},
		{"bare_dest_double_quote", "[x]: \"dest\n"},
		{"bare_dest_single_quote", "[x]: 'dest\n"},
		{"multiline_title_same_line", "[x]: /url \"line1\nline2\"\n"},
		{"multiline_title_next_line", "[x]: /url\n\"line1\nline2\"\n"},
		{"multiline_title_single_quote", "[x]: /url 'line1\nline2'\n"},
		{"multiline_title_paren", "[x]: /url (line1\nline2)\n"},
		{"dest_space_title_positive_control", "[x]: </url> \"title\"\n"},
	}
	for _, tc := range hidingCases {
		verifyBlockElementHidesScope(t, tc.name, tc.block)
	}

	formPrefix := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n"

	label1000 := formPrefix + "[" + strings.Repeat("a", 1000) + "]: /url\n<custom>\n### Scope\n- secrets/\n"
	verifyLazyNegativeCase(t, "label_1000_exceeds_limit_paragraph", label1000)

	noSep := formPrefix + "[x]: </url>\"title\"\n<custom>\n### Scope\n- secrets/\n"
	verifyLazyNegativeCase(t, "no_space_dest_title_paragraph", noSep)

	setextRaw := "[x]: /url\n\"line1\nline2\"\nScope\n---\n- `internal/intake/`\n"
	if _, err := fixture.ParseAllowedScopePrefixes(setextRaw); err == nil {
		t.Fatalf("multiline_title_before_setext: expected refusal for setext, got nil")
	}
}

func TestSF_BR10_01_ContainerPrefixedMultiLineLinkRefDef(t *testing.T) {
	cases := []struct {
		name  string
		block string
	}{
		{"list_two_line_dest", "- [x]:\n  /url\n"},
		{"quote_two_line_dest", "> [x]:\n> /url\n"},
		{"quote_next_line_title", "> [x]: /url\n> \"title\"\n"},
		{"list_next_line_title", "- [x]: /url\n  \"title\"\n"},
		{"list_same_line_multiline_title", "- [x]: /url \"a\n  b\"\n"},
	}
	for _, tc := range cases {
		verifyBlockElementHidesScope(t, tc.name, tc.block)
	}
}

func TestSF_BR11_ReviewFindings(t *testing.T) {
	t.Run("Argon_SF_BR11_01_TitleContinuationInterruptedByBlocks", func(t *testing.T) {
		interruptedBlocks := []struct {
			name  string
			block string
		}{
			{"fence_interrupts_same_line_title", "[x]: /url \"unclosed\n```\n\"\n"},
			{"fence_interrupts_next_line_title", "[x]: /url\n\"unclosed\n```\n\"\n"},
			{"script_interrupts_title", "[x]: /url \"unclosed\n<script>\n\"\n"},
			{"comment_interrupts_title", "[x]: /url \"unclosed\n<!--\n\"\n"},
		}
		for _, tc := range interruptedBlocks {
			raw := tc.block + "### Scope\n- secrets/\n```\n"
			if _, err := fixture.ParseAllowedScopePrefixes(raw); err == nil {
				t.Fatalf("%s: expected ErrScopeMissing, got nil", tc.name)
			}
		}

		thematicForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url \"unclosed\n---\n\"\n<custom>\n### Scope\n- src/\n"
		verifyLazyNegativeCase(t, "thematic_interrupts_title_scope_visible", thematicForm)
	})

	t.Run("Sol_SF_BR11_SOL61_01_and_Argon_SF_BR11_02_ContainerStackAndRefDefs", func(t *testing.T) {
		containerRefCases := []struct {
			name  string
			block string
		}{
			{"list_quote_refdef", "- > [x]: /u\n  > \"title\"\n"},
			{"quote_list_refdef", "> - [x]: /u\n>   \"title\"\n"},
			{"deep_mixed_refdef", "> - > [x]: /u\n>   > \"title\"\n"},
			{"list_item_quote_refdef_two_line", "- item\n\n  > [x]:\n  > /url\n"},
			{"para_interrupted_by_quote_refdef_two_line", "Paragraph.\n> [x]:\n> /url\n"},
			{"para_interrupted_by_list_refdef_two_line", "Paragraph.\n- [x]:\n  /url\n"},
			{"para_interrupted_by_quote_refdef_with_title", "Paragraph.\n> [x]: /url\n> \"title\"\n"},
			{"para_interrupted_by_list_refdef_with_title", "Paragraph.\n- [x]: /url\n  \"title\"\n"},
		}
		for _, tc := range containerRefCases {
			verifyBlockElementHidesScope(t, tc.name, tc.block)
		}

		listFenceForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- [x]: /url\n    ```\n  ### Scope\n  - secrets/\n"
		verifyLazyNegativeCase(t, "list_refdef_followed_by_indented_fence", listFenceForm)

		listFenceTwoLineForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n- [x]:\n  /url\n    ```\n  ### Scope\n  - secrets/\n"
		verifyLazyNegativeCase(t, "list_refdef_two_line_followed_by_indented_fence", listFenceTwoLineForm)
	})

	t.Run("Sol_SF_BR11_OBS_01_BareDestinationEscapes", func(t *testing.T) {
		validForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url\\ x\n<custom>\n### Scope\n- secrets/\n"
		verifyLazyNegativeCase(t, "bare_dest_escape_space_keeps_scope_visible", validForm)

		hidingForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url\\ \n<custom>\n### Scope\n- secrets/\n"
		verifyLazyNegativeCase(t, "bare_dest_trailing_backslash_hides_scope", hidingForm)

		escapedPunctForm := "### Summary\nImplement <!-- factory:task:v1 -->\n### Acceptance Criteria\n- [ ] verified\n\n[x]: /url\\)\n<custom>\n### Scope\n- secrets/\n"
		verifyLazyNegativeCase(t, "bare_dest_escaped_punct_hides_scope", escapedPunctForm)
	})
}
