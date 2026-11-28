package fixture

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
)

// ErrScopeMissing is returned when a spec lacks a non-empty Scope section.
var ErrScopeMissing = errors.New("spec lacks a non-empty Scope section (## Scope or ### Scope)")

// ErrScopeInvalid is returned when a spec Scope section is present but invalid.
var ErrScopeInvalid = errors.New("spec Scope section is invalid")

// ParseAllowedScopePrefixes parses the allowed path prefixes declared in the `## Scope`
// or `### Scope` section of body under the W-20261103T0809Z-sfscope Option (i) contract
// (conservative refusal over renderer parity: admit only when goldmark's AST has a single
// root-level ATX Scope heading followed by flat scope entries, and conservatively refuse
// any body containing raw HTML tags/blocks, link reference definitions, Setext headings,
// non-root headings, or nested/ambiguous containers; false refusals are acceptable and the
// operator fixes the issue text).
func ParseAllowedScopePrefixes(body string) ([]string, error) {
	source := NormalizeLoneCR([]byte(body))
	md := goldmark.New(goldmark.WithExtensions(extension.GFM))
	doc := md.Parser().Parse(text.NewReader(source))

	if err := ValidateConservativeMarkdown(doc, source); err != nil {
		return nil, err
	}

	headings, err := collectScopeHeadings(doc, source)
	if err != nil {
		return nil, err
	}

	scopeH := headings[0]
	scopeLines, err := collectScopeContentLines(scopeH, source)
	if err != nil {
		return nil, err
	}
	return extractScopePrefixes(scopeLines)
}

// NormalizeLoneCR converts lone \r (not followed by \n) into \n while preserving byte length.
func NormalizeLoneCR(source []byte) []byte {
	if !bytes.ContainsRune(source, '\r') {
		return source
	}
	out := make([]byte, len(source))
	copy(out, source)
	for i := 0; i < len(out); i++ {
		if out[i] == '\r' && (i+1 == len(out) || out[i+1] != '\n') {
			out[i] = '\n'
		}
	}
	return out
}

// ValidateConservativeMarkdown validates that doc complies with the fail-closed conservative
// refusal contract: no raw HTML blocks or tags (except pure HTML comments <!-- ... -->), no link
// reference definitions, no Setext headings, no non-root headings, and no raw tag openers in text.
func ValidateConservativeMarkdown(doc ast.Node, source []byte) error {
	var refusalErr error
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering || refusalErr != nil {
			return ast.WalkContinue, nil
		}
		if err := checkNodeConservative(n, doc, source); err != nil {
			refusalErr = err
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	if refusalErr != nil {
		return refusalErr
	}
	return checkLinesForLinkRefDefs(doc, source)
}

func checkNodeConservative(n, doc ast.Node, source []byte) error {
	switch n.Kind() {
	case ast.KindHTMLBlock, ast.KindRawHTML:
		return checkHTMLNode(n, source)
	case ast.KindLinkReferenceDefinition:
		return fmt.Errorf("%w: link reference definition not allowed", ErrScopeInvalid)
	case ast.KindHeading:
		return checkHeadingNode(n.(*ast.Heading), doc, source)
	case ast.KindText:
		return checkTextNode(n.(*ast.Text), source)
	default:
		return nil
	}
}

func checkHTMLNode(n ast.Node, source []byte) error {
	raw := nodeBytes(n, source)
	if !isPureHTMLComment(raw) {
		return fmt.Errorf("%w: raw HTML tag or block not allowed", ErrScopeInvalid)
	}
	return nil
}

func checkHeadingNode(h *ast.Heading, doc ast.Node, source []byte) error {
	if h.Parent() != doc {
		return fmt.Errorf("%w: non-root heading not allowed", ErrScopeInvalid)
	}
	if isSetextHeading(h, source) {
		return fmt.Errorf("%w: Setext heading not allowed", ErrScopeInvalid)
	}
	return nil
}

func checkTextNode(t *ast.Text, source []byte) error {
	if hasAncestorKind(t, ast.KindCodeSpan) {
		return nil
	}
	if !isNonCodeBlockParent(t) {
		return nil
	}
	start := t.Segment.Start
	if start < len(source) && source[start] == '<' {
		rem := source[start:]
		if !bytes.HasPrefix(rem, []byte("<!--")) && isTagStartAt(rem, 1) {
			return fmt.Errorf("%w: raw HTML tag opener in text not allowed", ErrScopeInvalid)
		}
	}
	val := t.Segment.Value(source)
	if hasRawTagOpener(val) {
		return fmt.Errorf("%w: raw HTML tag opener in text not allowed", ErrScopeInvalid)
	}
	return nil
}

func isNonCodeBlockParent(n ast.Node) bool {
	for p := n.Parent(); p != nil; p = p.Parent() {
		if p.Kind() == ast.KindParagraph || p.Kind() == ast.KindTextBlock || p.Kind() == ast.KindHeading {
			return true
		}
	}
	return false
}

func checkLinesForLinkRefDefs(doc ast.Node, source []byte) error {
	var errRef error
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering || errRef != nil {
			return ast.WalkContinue, nil
		}
		if n.Kind() == ast.KindParagraph || n.Kind() == ast.KindTextBlock {
			if err := checkBlockLinesForLinkRefDefs(n, source); err != nil {
				errRef = err
				return ast.WalkStop, nil
			}
		}
		return ast.WalkContinue, nil
	})
	return errRef
}

func checkBlockLinesForLinkRefDefs(n ast.Node, source []byte) error {
	lines := n.Lines()
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		val := string(seg.Value(source))
		if isLinkRefDefLine(val) {
			return fmt.Errorf("%w: link reference definition not allowed", ErrScopeInvalid)
		}
	}
	return nil
}

func hasAncestorKind(n ast.Node, k ast.NodeKind) bool {
	for p := n.Parent(); p != nil; p = p.Parent() {
		if p.Kind() == k {
			return true
		}
	}
	return false
}

func nodeBytes(n ast.Node, source []byte) []byte {
	if n.Type() == ast.TypeBlock {
		return blockNodeBytes(n, source)
	}
	if raw, ok := n.(*ast.RawHTML); ok && raw.Segments != nil {
		return rawHTMLBytes(raw, source)
	}
	return []byte(ExtractNodeText(n, source))
}

func blockNodeBytes(n ast.Node, source []byte) []byte {
	var buf bytes.Buffer
	lines := n.Lines()
	if lines != nil {
		for i := 0; i < lines.Len(); i++ {
			seg := lines.At(i)
			buf.Write(seg.Value(source))
		}
	}
	if hb, ok := n.(*ast.HTMLBlock); ok && hb.HasClosure() {
		buf.Write(hb.ClosureLine.Value(source))
	}
	return buf.Bytes()
}

func rawHTMLBytes(raw *ast.RawHTML, source []byte) []byte {
	var buf bytes.Buffer
	for i := 0; i < raw.Segments.Len(); i++ {
		seg := raw.Segments.At(i)
		buf.Write(seg.Value(source))
	}
	return buf.Bytes()
}

func isPureHTMLComment(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 7 {
		return false
	}
	for len(trimmed) > 0 {
		if !bytes.HasPrefix(trimmed, []byte("<!--")) {
			return false
		}
		end := bytes.Index(trimmed, []byte("-->"))
		if end == -1 {
			return false
		}
		trimmed = bytes.TrimSpace(trimmed[end+3:])
	}
	return true
}

func hasRawTagOpener(b []byte) bool {
	for i := 0; i < len(b); i++ {
		if b[i] != '<' {
			continue
		}
		if bytes.HasPrefix(b[i:], []byte("<!--")) {
			continue
		}
		if isTagStartAt(b, i+1) {
			return true
		}
	}
	return false
}

func isTagStartAt(b []byte, pos int) bool {
	if pos >= len(b) {
		return false
	}
	if b[pos] == '/' {
		return pos+1 < len(b) && isASCIILetter(b[pos+1])
	}
	return isASCIILetter(b[pos]) || b[pos] == '!' || b[pos] == '?'
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isSetextHeading(h *ast.Heading, source []byte) bool {
	lines := h.Lines()
	if lines == nil || lines.Len() != 1 {
		return true
	}
	start, end := headingPhysicalLineBounds(lines.At(0), source)
	line := source[start:end]
	if !isATXHeadingLine(line, h.Level) {
		return true
	}
	return hasNextLineSetextUnderline(source, end, h.Level)
}

func headingPhysicalLineBounds(seg text.Segment, source []byte) (int, int) {
	start := seg.Start
	for start > 0 && source[start-1] != '\n' && source[start-1] != '\r' {
		start--
	}
	end := seg.Stop
	for end < len(source) && source[end] != '\n' && source[end] != '\r' {
		end++
	}
	return start, end
}

func isATXHeadingLine(line []byte, level int) bool {
	pos := 0
	for pos < len(line) && line[pos] == ' ' && pos < 3 {
		pos++
	}
	k := 0
	for pos+k < len(line) && line[pos+k] == '#' {
		k++
	}
	if k < 1 || k > 6 || k != level {
		return false
	}
	after := pos + k
	if after < len(line) && line[after] != ' ' && line[after] != '\t' {
		return false
	}
	return true
}

func hasNextLineSetextUnderline(source []byte, end, level int) bool {
	if level != 1 && level != 2 {
		return false
	}
	return isSetextUnderline(nextPhysicalLine(source, end), level)
}

func nextPhysicalLine(source []byte, end int) []byte {
	start := skipTrailingNewline(source, end)
	stop := start
	for stop < len(source) && source[stop] != '\n' && source[stop] != '\r' {
		stop++
	}
	return source[start:stop]
}

func skipTrailingNewline(source []byte, pos int) int {
	if pos < len(source) && source[pos] == '\r' {
		pos++
	}
	if pos < len(source) && source[pos] == '\n' {
		pos++
	}
	return pos
}

func isSetextUnderline(line []byte, level int) bool {
	ch := expectedUnderlineChar(level)
	if ch == 0 {
		return false
	}
	spaces := headingIndentSpaces(line)
	if spaces > 3 {
		return false
	}
	u := bytes.TrimRight(line[spaces:], " \t")
	if len(u) == 0 {
		return false
	}
	for _, c := range u {
		if c != ch {
			return false
		}
	}
	return true
}

func expectedUnderlineChar(level int) byte {
	switch level {
	case 1:
		return '='
	case 2:
		return '-'
	default:
		return 0
	}
}

func headingIndentSpaces(b []byte) int {
	for i, c := range b {
		if c != ' ' {
			return i
		}
	}
	return len(b)
}

func isLinkRefDefLine(line string) bool {
	t := strings.TrimSpace(line)
	if strings.HasPrefix(t, "[") {
		idx := strings.Index(t, "]:")
		return idx > 0
	}
	return false
}

func collectScopeHeadings(doc ast.Node, source []byte) ([]*ast.Heading, error) {
	var headings []*ast.Heading
	for c := doc.FirstChild(); c != nil; c = c.NextSibling() {
		h, ok := c.(*ast.Heading)
		if ok && (h.Level == 2 || h.Level == 3) {
			title := ExtractNodeText(h, source)
			if isScopeHeadingText(title) {
				headings = append(headings, h)
			}
		}
	}
	if len(headings) == 0 {
		return nil, ErrScopeMissing
	}
	if len(headings) > 1 {
		return nil, fmt.Errorf("%w: duplicate Scope section", ErrScopeInvalid)
	}
	return headings, nil
}

func isScopeHeadingText(title string) bool {
	return strings.EqualFold(strings.TrimSpace(title), "Scope")
}

func collectScopeContentLines(scopeH *ast.Heading, source []byte) ([]string, error) {
	var lines []string
	for sib := scopeH.NextSibling(); sib != nil; sib = sib.NextSibling() {
		if isNextSectionHeading(sib) {
			break
		}
		if err := collectScopeSibling(sib, source, &lines); err != nil {
			return nil, err
		}
	}
	return lines, nil
}

func isNextSectionHeading(n ast.Node) bool {
	h, ok := n.(*ast.Heading)
	return ok && (h.Level == 2 || h.Level == 3)
}

func collectScopeSibling(sib ast.Node, source []byte, lines *[]string) error {
	switch sib.Kind() {
	case ast.KindList:
		return collectListLines(sib, source, lines)
	case ast.KindParagraph, ast.KindTextBlock:
		collectBlockLines(sib, source, lines)
		return nil
	case ast.KindHTMLBlock:
		return nil
	default:
		return fmt.Errorf("%w: invalid block kind inside Scope: %s", ErrScopeInvalid, sib.Kind().String())
	}
}

func collectListLines(list ast.Node, source []byte, lines *[]string) error {
	for item := list.FirstChild(); item != nil; item = item.NextSibling() {
		itemLines, err := collectSingleListItemLines(item, source)
		if err != nil {
			return err
		}
		*lines = append(*lines, itemLines...)
	}
	return nil
}

func collectSingleListItemLines(item ast.Node, source []byte) ([]string, error) {
	if item.FirstChild() == nil {
		return nil, fmt.Errorf("%w: empty list item in Scope", ErrScopeInvalid)
	}
	var lines []string
	for c := item.FirstChild(); c != nil; c = c.NextSibling() {
		if c.Kind() != ast.KindParagraph && c.Kind() != ast.KindTextBlock {
			return nil, fmt.Errorf("%w: list item contains invalid child kind: %s", ErrScopeInvalid, c.Kind().String())
		}
		if err := collectListItemBlockLines(c, source, &lines); err != nil {
			return nil, err
		}
	}
	if !hasNonEmptyListItemLine(lines) {
		return nil, fmt.Errorf("%w: empty list item in Scope", ErrScopeInvalid)
	}
	return lines, nil
}

func hasNonEmptyListItemLine(lines []string) bool {
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t != "" && !strings.HasPrefix(t, "<!--") {
			return true
		}
	}
	return false
}

func collectListItemBlockLines(b ast.Node, source []byte, lines *[]string) error {
	nodeLines := b.Lines()
	for i := 0; i < nodeLines.Len(); i++ {
		seg := nodeLines.At(i)
		val := string(seg.Value(source))
		trimmed := strings.TrimLeft(val, " \t")
		if startsWithNestedBullet(trimmed) {
			return fmt.Errorf("%w: nested bullet in list item: %q", ErrScopeInvalid, val)
		}
		*lines = append(*lines, val)
	}
	return nil
}

func startsWithNestedBullet(trimmed string) bool {
	for _, b := range []string{"- ", "* ", "+ "} {
		if strings.HasPrefix(trimmed, b) {
			return true
		}
	}
	return startsWithOrderedMarker(trimmed)
}

func startsWithOrderedMarker(t string) bool {
	idx := strings.IndexAny(t, ". )")
	if idx <= 0 || idx > 9 || idx+1 >= len(t) {
		return false
	}
	if (t[idx] != '.' && t[idx] != ')') || (t[idx+1] != ' ' && t[idx+1] != '\t') {
		return false
	}
	for i := 0; i < idx; i++ {
		if t[i] < '0' || t[i] > '9' {
			return false
		}
	}
	return true
}

func collectBlockLines(b ast.Node, source []byte, lines *[]string) {
	nodeLines := b.Lines()
	for i := 0; i < nodeLines.Len(); i++ {
		seg := nodeLines.At(i)
		*lines = append(*lines, string(seg.Value(source)))
	}
}

func extractScopePrefixes(scopeLines []string) ([]string, error) {
	var prefixes []string
	for _, rawLine := range scopeLines {
		t := strings.TrimSpace(rawLine)
		if isIgnoredScopeLine(t) {
			continue
		}
		cleaned, err := cleanScopeEntry(rawLine)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrScopeInvalid, err)
		}
		if cleaned != "" {
			prefixes = append(prefixes, cleaned)
		}
	}
	if len(prefixes) == 0 {
		return nil, ErrScopeMissing
	}
	return deduplicateStrings(prefixes), nil
}

func deduplicateStrings(items []string) []string {
	seen := make(map[string]bool, len(items))
	var res []string
	for _, it := range items {
		if !seen[it] {
			seen[it] = true
			res = append(res, it)
		}
	}
	return res
}

// ExtractNodeText extracts raw plain text content from an AST node.
func ExtractNodeText(n ast.Node, source []byte) string {
	var sb strings.Builder
	appendNodeText(&sb, n, source)
	return sb.String()
}

func appendNodeText(sb *strings.Builder, n ast.Node, source []byte) {
	switch n.Kind() {
	case ast.KindText:
		t := n.(*ast.Text)
		sb.Write(t.Segment.Value(source))
	case ast.KindString:
		s := n.(*ast.String)
		sb.Write(s.Value)
	default:
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			appendNodeText(sb, c, source)
		}
	}
}

func isIgnoredScopeLine(t string) bool {
	return t == "" || strings.HasPrefix(t, "<!--")
}

func stripListAndCodeMarkers(s string) string {
	t := strings.TrimSpace(s)
	t = stripUnorderedPrefix(t)
	t = stripOrderedPrefix(t)
	return stripBackticks(strings.TrimSpace(t))
}

func stripUnorderedPrefix(s string) string {
	trimmed := strings.TrimLeft(s, " \t")
	for _, m := range []string{"- ", "* ", "+ "} {
		if strings.HasPrefix(trimmed, m) {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, m))
		}
	}
	return trimmed
}

func stripOrderedPrefix(t string) string {
	idx := strings.IndexAny(t, ". )")
	if idx <= 0 || idx > 9 {
		return t
	}
	for i := 0; i < idx; i++ {
		if t[i] < '0' || t[i] > '9' {
			return t
		}
	}
	if idx+1 < len(t) && (t[idx+1] == ' ' || t[idx+1] == '\t') {
		return strings.TrimSpace(t[idx+2:])
	}
	return t
}

func stripBackticks(t string) string {
	if strings.HasPrefix(t, "`") && strings.HasSuffix(t, "`") && len(t) >= 2 {
		return strings.Trim(t, "`")
	}
	return t
}

func trimGlobSuffixes(t string) string {
	t = strings.TrimSuffix(t, "/**")
	t = strings.TrimSuffix(t, "/*")
	t = strings.TrimSuffix(t, "/")
	return strings.TrimSpace(t)
}

func isScopeEmptyOrPlaceholder(t string) bool {
	return t == "" || isPlaceholder(t)
}

func isPlaceholder(p string) bool {
	trimmed := strings.Trim(p, ".!?,:; \t\r\n")
	if trimmed == "" || trimmed == "-" || trimmed == "--" || trimmed == "---" {
		return true
	}
	lower := strings.ToLower(trimmed)
	switch lower {
	case "tbd", "none", "nothing", "todo", "n/a", "na", "placeholder", "pending", "everything", "all", "any", "nil", "null", "_no response_", "and/or", "and", "or", "etc":
		return true
	default:
		return false
	}
}

func cleanScopeEntry(rawLine string) (string, error) {
	t := stripListAndCodeMarkers(rawLine)
	if isScopeEmptyOrPlaceholder(t) {
		return "", fmt.Errorf("scope contains empty entry: %q", rawLine)
	}
	t = trimGlobSuffixes(t)
	if isScopeEmptyOrPlaceholder(t) {
		return "", fmt.Errorf("scope contains empty entry: %q", rawLine)
	}

	if err := validateScopeDotsAndSlashes(t, rawLine); err != nil {
		return "", err
	}

	cleaned := path.Clean(t)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("scope path %q: invalid path", rawLine)
	}

	if err := checkFirstSegmentWildcard(cleaned, rawLine); err != nil {
		return "", err
	}

	if err := validateScopeCharacters(t, rawLine); err != nil {
		return "", err
	}
	if strings.ContainsAny(t, "*?[") {
		if _, err := path.Match(t, ""); err != nil {
			return "", fmt.Errorf("scope path %q: invalid glob pattern: %w", rawLine, err)
		}
	}
	return cleaned, nil
}

func validateScopeCharacters(t, rawLine string) error {
	for _, r := range t {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '_' || r == '-' || r == '/' || r == '@' || r == '*' || r == '?' || r == '[' || r == ']') {
			return fmt.Errorf("scope path %q: contains invalid character %q", rawLine, string(r))
		}
	}
	return nil
}

func validateScopeDotsAndSlashes(t, rawLine string) error {
	if strings.HasPrefix(t, "/") {
		return fmt.Errorf("scope path %q: absolute paths not allowed", rawLine)
	}
	if strings.ContainsAny(t, " \t\r\n") {
		return fmt.Errorf("scope path %q: whitespace not allowed in path", rawLine)
	}
	if t == "." || strings.HasPrefix(t, "./") || strings.Contains(t, "/./") || strings.HasSuffix(t, "/.") {
		return fmt.Errorf("scope path %q: dot segments not allowed", rawLine)
	}
	if t == ".." || strings.HasPrefix(t, "../") || strings.Contains(t, "/../") || strings.HasSuffix(t, "/..") {
		return fmt.Errorf("scope path %q: directory traversal not allowed", rawLine)
	}
	if strings.Contains(t, "**") {
		return fmt.Errorf("scope path %q: recursive globstar ** not supported", rawLine)
	}
	return nil
}

func checkFirstSegmentWildcard(cleaned, rawLine string) error {
	firstSegment := cleaned
	if idx := strings.Index(cleaned, "/"); idx != -1 {
		firstSegment = cleaned[:idx]
	}
	if strings.ContainsAny(firstSegment, "*?[") {
		return fmt.Errorf("scope path %q: first path segment cannot contain wildcards", rawLine)
	}
	return nil
}

// InScope reports whether p (a repository-relative path) equals, lies
// under, or matches one of prefixes.
func InScope(p string, prefixes []string) bool {
	p = path.Clean(p)
	if p == "." || p == "" {
		return false
	}
	for _, prefix := range prefixes {
		if pathMatchesPrefix(p, prefix) {
			return true
		}
	}
	return false
}

func dirMatchesPrefix(prefix, p string) bool {
	dir := p
	for {
		dir = path.Dir(dir)
		if dir == "." || dir == "/" || dir == "" {
			return false
		}
		if matched, _ := path.Match(prefix, dir); matched {
			return true
		}
	}
}

func pathMatchesPrefix(p, prefix string) bool {
	prefix = path.Clean(strings.TrimSuffix(prefix, "/"))
	if prefix == "" || prefix == "." {
		return false
	}
	if p == prefix || strings.HasPrefix(p, prefix+"/") {
		return true
	}
	if !strings.ContainsAny(prefix, "*?[") {
		return false
	}
	if matched, _ := path.Match(prefix, p); matched {
		return true
	}
	return dirMatchesPrefix(prefix, p)
}

// ScopePrefixes returns the allowed path prefixes declared in the `## Scope`
// or `### Scope` section of body, cleaned and without trailing slashes.
// A body without the section or with invalid prefixes returns nil.
func ScopePrefixes(body string) []string {
	prefixes, err := ParseAllowedScopePrefixes(body)
	if err != nil {
		return nil
	}
	return prefixes
}

// ValidateSpecScope checks that body contains a valid Scope section.
func ValidateSpecScope(body string) error {
	_, err := ParseAllowedScopePrefixes(body)
	return err
}

// CleanScopeEntry validates and cleans a single raw scope line.
func CleanScopeEntry(rawLine string) (string, error) {
	return cleanScopeEntry(rawLine)
}
