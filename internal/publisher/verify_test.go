package publisher_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/memory"
	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const (
	itemName   = "items/item-a"
	repository = "example-org/pilot"
	owner      = "example-org"
	repo       = "pilot"
	branch     = "factory/item-a"
	coAuthor   = "Software Factory <factory@example.invalid>"
	operator   = "patrick"
	ciName     = "ci"
	ciApp      = int64(123456)
)

var baseFiles = map[string]github.File{
	"README.md":        {Content: "hello\n"},
	"pkg/a.go":         {Content: "package pkg\n"},
	"pkg/sub/b.go":     {Content: "package sub\n"},
	"docs/guide.md":    {Content: "guide\n"},
	"tools/run.sh":     {Content: "#!/bin/sh\n", Mode: filemode.Executable},
	"infra/secret.txt": {Content: "none\n"},
}

// testingT is the slice of testing.TB that *testing.T and *rapid.T share.
type testingT interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

func decidedPolicy() publisher.TenantPolicy {
	p := publisher.TenantPolicy{
		Policy:                feedback.Policy{OperatorAccounts: []string{operator}, CICheckName: ciName, CIAppID: ciApp},
		Owner:                 owner,
		PublisherApp:          "factory-publisher",
		CommitAuthor:          publisher.CommitIdentity{Name: github.Identity.Name, Email: github.Identity.Email},
		CommitTrailers:        []string{publisher.TrailerItem, publisher.TrailerAttempt, publisher.TrailerCoAuthored},
		CoAuthoredBy:          coAuthor,
		CriticCommentIdentity: "factory-critic[bot]",
	}
	p.BillingSecret.Secret = "projects/p/secrets/parent"
	return p
}

func message(subject string, epoch int64) string {
	return subject + "\n\nFactory-Item: " + itemName + "\nFactory-Attempt: " + itoa(epoch) + "\nCo-Authored-By: " + coAuthor + "\n"
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// changed returns baseFiles with overrides applied (an empty File with
// Content "" and Mode 0 deletes nothing; use delete on the map instead).
func changed(overrides map[string]github.File) map[string]github.File {
	out := map[string]github.File{}
	for k, v := range baseFiles {
		out[k] = v
	}
	for k, v := range overrides {
		out[k] = v
	}
	return out
}

func withoutFile(files map[string]github.File, path string) map[string]github.File {
	delete(files, path)
	return files
}

// artifact commits files on parent in s and returns the commit and the
// worker's pack.
func artifact(t testingT, s storer.EncodedObjectStorer, parent plumbing.Hash, files map[string]github.File, msg string) (plumbing.Hash, []byte) {
	t.Helper()
	c, err := github.Commit(s, parent, files, msg)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := github.Pack(s, c, parent)
	if err != nil {
		t.Fatal(err)
	}
	return c, pack
}

func listing(t testingT, s storer.EncodedObjectStorer, commit plumbing.Hash) []github.TreeEntry {
	t.Helper()
	c, err := object.GetCommit(s, commit)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := c.Tree()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := github.ListTree(s, tree, "")
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestF18VerifyRejectsEachBadArtifact(t *testing.T) {
	// Arrange: a base commit and one artifact per rejection reason.
	s := memory.NewStorage()
	base, err := github.Commit(s, plumbing.ZeroHash, baseFiles, "base\n")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := artifact(t, s, base, changed(map[string]github.File{"pkg/a.go": {Content: "other\n"}}), message("other", 1))
	scope := []string{"pkg/", "docs/guide.md"}
	item := &factoryv1.Item{Name: itemName, Epoch: 2}
	good := changed(map[string]github.File{"pkg/a.go": {Content: "package pkg // v2\n"}})
	cases := []struct {
		name   string
		files  map[string]github.File
		msg    string
		parent plumbing.Hash
		pack   func([]byte) []byte
		want   publisher.Reason
	}{
		{"clean", good, message("ok", 2), base, nil, ""},
		{"clean nested", changed(map[string]github.File{"pkg/sub/b.go": {Content: "v2\n"}, "pkg/sub/c.go": {Content: "new\n"}}), message("ok", 2), base, nil, ""},
		{"clean deletion in scope", withoutFile(changed(nil), "pkg/sub/b.go"), message("ok", 2), base, nil, ""},
		{"out of scope", changed(map[string]github.File{"README.md": {Content: "x\n"}}), message("x", 2), base, nil, publisher.ReasonOutOfScope},
		{"out of scope deletion", withoutFile(changed(nil), "README.md"), message("x", 2), base, nil, publisher.ReasonOutOfScope},
		{"symlink", changed(map[string]github.File{"pkg/link": {Content: "a.go", Mode: filemode.Symlink}}), message("x", 2), base, nil, publisher.ReasonSymlink},
		{"gitlink", changed(map[string]github.File{"pkg/vendor": {Mode: filemode.Submodule, Gitlink: base}}), message("x", 2), base, nil, publisher.ReasonGitlink},
		{"mode change", changed(map[string]github.File{"pkg/a.go": {Content: "package pkg\n", Mode: filemode.Executable}}), message("x", 2), base, nil, publisher.ReasonModeChange},
		{"secret", changed(map[string]github.File{"pkg/a.go": {Content: "key := \"sk-or-v1-abcdefghijklmnopqrstuvwxyz\"\n"}}), message("x", 2), base, nil, publisher.ReasonSecret},
		{"private key", changed(map[string]github.File{"pkg/k.pem": {Content: "-----BEGIN RSA PRIVATE KEY-----\n"}}), message("x", 2), base, nil, publisher.ReasonSecret},
		{"wrong parent", good, message("x", 2), other, nil, publisher.ReasonParent},
		{"missing trailer", good, "x\n\nFactory-Item: " + itemName + "\n", base, nil, publisher.ReasonTrailer},
		{"wrong attempt", good, message("x", 1), base, nil, publisher.ReasonTrailer},
		{"wrong item", good, strings.Replace(message("x", 2), itemName, "items/other", 1), base, nil, publisher.ReasonTrailer},
		{"wrong co-author", good, strings.Replace(message("x", 2), coAuthor, "someone", 1), base, nil, publisher.ReasonTrailer},
		{"duplicate trailer", good, message("x", 2) + "Factory-Attempt: 3\n", base, nil, publisher.ReasonTrailer},
		{"junk pack", good, message("x", 2), base, func([]byte) []byte { return []byte("junk") }, publisher.ReasonPackInvalid},
		{"commit missing", good, message("x", 2), base, func([]byte) []byte { return packOf(t, s, other, base) }, publisher.ReasonCommitMissing},
		{"thin pack", good, message("x", 2), base, func([]byte) []byte { return thinPack(t, s, good, base) }, publisher.ReasonPackThin},
		{"tree missing", good, message("x", 2), base, func([]byte) []byte { return partialPack(t, s, good, base, plumbing.CommitObject) }, publisher.ReasonObjectMissing},
		{"subtree missing", good, message("x", 2), base, func([]byte) []byte {
			return partialPack(t, s, good, base, plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TreeObject)
		}, publisher.ReasonObjectMissing},
		{"blob missing", good, message("x", 2), base, func([]byte) []byte { return partialPack(t, s, good, base, plumbing.CommitObject, plumbing.TreeObject) }, publisher.ReasonObjectMissing},
	}
	parentTree := listing(t, s, base)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange.
			scratch := memory.NewStorage()
			copyObjects(t, s, scratch)
			commit, pack := artifact(t, scratch, tc.parent, tc.files, tc.msg)
			if tc.pack != nil {
				pack = tc.pack(pack)
			}
			// Act.
			rej := publisher.Verify(publisher.VerifyInput{
				Item: item, Epoch: 2, Artifact: &publisher.Artifact{CommitSHA: commit.String()}, Pack: pack,
				ExpectedParent: base.String(), ParentTree: parentTree, Scope: scope, Policy: decidedPolicy(),
			})
			// Assert.
			switch {
			case tc.want == "" && rej != nil:
				t.Fatalf("rejected: %v", rej)
			case tc.want != "" && (rej == nil || rej.Reason != tc.want):
				t.Fatalf("got %v, want %s", rej, tc.want)
			}
		})
	}
}

func copyObjects(t *testing.T, from, to *memory.Storage) {
	t.Helper()
	iter, err := from.IterEncodedObjects(plumbing.AnyObject)
	if err != nil {
		t.Fatal(err)
	}
	if err := iter.ForEach(func(o plumbing.EncodedObject) error { _, err := to.SetEncodedObject(o); return err }); err != nil {
		t.Fatal(err)
	}
}

func packOf(t *testing.T, s *memory.Storage, commit, parent plumbing.Hash) []byte {
	t.Helper()
	pack, err := github.Pack(s, commit, parent)
	if err != nil {
		t.Fatal(err)
	}
	return pack
}

// thinPack is a pack whose one object is a REF_DELTA against the parent
// (not in the pack): what `git bundle` writes, and what the publisher
// refuses as thin. The entry is header (PACK, version 2, one object), a
// type-7 entry of size 1 naming the base, zlib("\x00") and the SHA-1
// trailer.
func thinPack(t *testing.T, _ *memory.Storage, _ map[string]github.File, parent plumbing.Hash) []byte {
	t.Helper()
	var out []byte
	out = append(out, "PACK"...)
	out = append(out, 0, 0, 0, 2, 0, 0, 0, 1)
	out = append(out, 0x71)
	out = append(out, parent[:]...)
	out = append(out, 0x78, 0x9c, 0x63, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01)
	sum := sha1.Sum(out)
	return append(out, sum[:]...)
}

// partialPack packs only the new objects of the kinds listed, in walk
// order: the commit alone leaves its root tree out; commit and trees leave
// the changed blob out; the fourth kind keeps the root tree but drops the
// changed subtree (the first tree after the root).
func partialPack(t *testing.T, s *memory.Storage, files map[string]github.File, parent plumbing.Hash, kinds ...plumbing.ObjectType) []byte {
	t.Helper()
	scratch := memory.NewStorage()
	copyObjects(t, s, scratch)
	commit, err := github.Commit(scratch, parent, files, message("x", 2))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := github.Reachable(scratch, commit)
	have, _ := github.Reachable(scratch, parent)
	keep := map[plumbing.ObjectType]bool{}
	for _, k := range kinds[:min(len(kinds), 3)] {
		keep[k] = true
	}
	root, _ := object.GetCommit(scratch, commit)
	var hashes []plumbing.Hash
	for h := range want {
		o, _ := scratch.EncodedObject(plumbing.AnyObject, h)
		if have[h] || !keep[o.Type()] {
			continue
		}
		if len(kinds) == 4 && o.Type() == plumbing.TreeObject && h != root.TreeHash {
			continue
		}
		hashes = append(hashes, h)
	}
	pack, err := github.EncodePack(scratch, hashes)
	if err != nil {
		t.Fatal(err)
	}
	return pack
}

func testTrailersAndInScope(t *testing.T) {
	// Arrange / Act / Assert: trailers come from the last paragraph only.
	tr := publisher.Trailers("subject\n\nbody: not a trailer\n\nKey: v1\nKey: v2\nOther:x\nno colon\nBad key: y\n")
	if len(tr["Key"]) != 2 || tr["Other"][0] != "x" || tr["body"] != nil || tr["Bad key"] != nil {
		t.Fatalf("trailers %v", tr)
	}
	// A Co-Authored-By value without an email (D-B) parses back unchanged.
	if got := publisher.Trailers("subject\n\nCo-Authored-By: Example Factory Assistant\n")["Co-Authored-By"]; len(got) != 1 || got[0] != "Example Factory Assistant" {
		t.Fatalf("co-author %v", got)
	}
	for path, want := range map[string]bool{"pkg/a.go": true, "pkg": true, "pkgx/a": false, "docs/guide.md": true, "docs/other.md": false, "": false} {
		if got := publisher.InScope(path, []string{"pkg/", "docs/guide.md"}); got != want {
			t.Fatalf("InScope(%q) = %v", path, got)
		}
	}
	if publisher.InScope("pkg/a.go", nil) {
		t.Fatal("empty scope allows")
	}
}

func testSecretShaped(t *testing.T) {
	for text, want := range map[string]string{
		"ghp_" + strings.Repeat("a", 36): "github-token", "AKIA" + strings.Repeat("A", 16): "aws-access-key",
		"AIza" + strings.Repeat("b", 35): "google-api-key", strings.Join([]string{"xoxb", "1234567890", "abc"}, "-"): "slack-token",
		"sk-" + strings.Repeat("c", 40): "openai-key", "sha256:" + strings.Repeat("0", 64): "", "plain text": "",
	} {
		if got := publisher.SecretShaped([]byte(text)); got != want {
			t.Fatalf("SecretShaped(%q) = %q, want %q", text, got, want)
		}
	}
}

func testPublisherScopePrefixHelpers(t *testing.T) {
	body := "### Summary\n\nx\n\n### Scope\n\n- `pkg/`\n* docs/guide.md/**\n+ tools/\n\n### Acceptance Criteria\n\n- [ ] done\n"
	if got := publisher.ScopePrefixes(body); strings.Join(got, ",") != "pkg,docs/guide.md,tools" {
		t.Fatalf("scope %v", got)
	}
	// Escapes and malformed lines return empty (SF-BR3-02)
	invalidEscapes := "### Scope\n- `pkg/`\n/abs\n../up\n.\n"
	if got := publisher.ScopePrefixes(invalidEscapes); len(got) != 0 {
		t.Fatalf("escapes accepted: %v", got)
	}
	// Root files and bare directories (SF-BR3-02)
	rootFilesBody := "### Scope\n- Makefile\n- LICENSE\n- docs\n"
	if got := publisher.ScopePrefixes(rootFilesBody); strings.Join(got, ",") != "Makefile,LICENSE,docs" {
		t.Fatalf("root files scope %v, want Makefile,LICENSE,docs", got)
	}
	if got := publisher.ScopePrefixes("### Scope\n\n_No response_\n"); len(got) != 0 {
		t.Fatalf("no response scope %v", got)
	}
	if got := publisher.ScopePrefixes("no sections"); len(got) != 0 {
		t.Fatalf("no section scope %v", got)
	}
	// Valid scoped packages and globs
	validBody := "### Scope\n- `web/@scope/pkg/`\n- docs/*.md\n"
	if got := publisher.ScopePrefixes(validBody); strings.Join(got, ",") != "web/@scope/pkg,docs/*.md" {
		t.Fatalf("valid scope %v, want web/@scope/pkg,docs/*.md", got)
	}
	// Placeholders and invalid traversals
	invalidBody := "### Scope\n- ../outside/\n- Placeholder\n- TBD.\n- None.\n- Everything\n- ---\n- ...\n"
	if got := publisher.ScopePrefixes(invalidBody); len(got) != 0 {
		t.Fatalf("invalid scope prefixes accepted: %v", got)
	}
}

func TestTrailersAndScopeHelpers(t *testing.T) {
	t.Run("trailers and in scope", testTrailersAndInScope)
	t.Run("secret shaped", testSecretShaped)
	t.Run("scope prefix helpers", testPublisherScopePrefixHelpers)
}

func TestPoliciesParseAndRefuseTheUndecided(t *testing.T) {
	// Arrange: the D-B policy still lacks the required D-F identity, a copy of it
	// with co_authored_by blanked, and malformed ones.
	dir := t.TempDir()
	checked := readRunfile(t, "infra/profiles/tenants/example-org.json")
	if err := os.WriteFile(filepath.Join(dir, "example-org.json"), checked, 0o600); err != nil {
		t.Fatal(err)
	}
	undecidedDir := t.TempDir()
	undecided := bytes.Replace(checked, []byte(`"co_authored_by": "Example Factory Assistant"`), []byte(`"co_authored_by": ""`), 1)
	if bytes.Equal(undecided, checked) {
		t.Fatal("fixture: co_authored_by not found in the checked-in policy")
	}
	if err := os.WriteFile(filepath.Join(undecidedDir, "example-org.json"), undecided, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "other.json"), []byte(`{"owner":"someone-else"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte(`{"owner":"bad","unknown":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Act / Assert: the checked-in file parses and is decided following D1;
	// it retains the operator's D-B values; blanking one trust field makes it undecided;
	// the mismatching owner, unknown field, missing file and bad owner names
	// are ErrInvalidPolicy; a decided policy is not undecided.
	pol, err := publisher.DirPolicies{Dir: dir}.Policy(context.Background(), "example-org")
	if err != nil || pol.Undecided() || pol.CICheckName != "example-org-ci" || pol.PublisherApp != "example-publisher" ||
		pol.CoAuthoredBy != "Example Factory Assistant" || pol.CriticCommentIdentity != "example-critic" ||
		len(pol.OperatorAccounts) != 1 || pol.OperatorAccounts[0] != "example-operator" || pol.CIAppID != 123456 {
		t.Fatalf("checked-in policy %+v %v", pol, err)
	}
	wantAuthor := publisher.CommitIdentity{
		Name:  "example-publisher[bot]",
		Email: "100000+example-publisher[bot]@users.noreply.github.com",
	}
	if pol.CommitAuthor != wantAuthor {
		t.Fatalf("checked-in policy commit author %+v, want %+v", pol.CommitAuthor, wantAuthor)
	}
	blank, err := publisher.DirPolicies{Dir: undecidedDir}.Policy(context.Background(), "example-org")
	if err != nil || !blank.Undecided() {
		t.Fatalf("policy with a blank co_authored_by %+v %v", blank, err)
	}
	for _, name := range []string{"other", "bad", "missing", "../etc"} {
		if _, err := (publisher.DirPolicies{Dir: dir}).Policy(context.Background(), name); !errors.Is(err, publisher.ErrInvalidPolicy) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if decidedPolicy().Undecided() {
		t.Fatal("decided policy reported undecided")
	}
	for name, mutate := range map[string]func(*publisher.TenantPolicy){
		"owner":   func(p *publisher.TenantPolicy) { p.Owner = "" },
		"app":     func(p *publisher.TenantPolicy) { p.PublisherApp = "" },
		"billing": func(p *publisher.TenantPolicy) { p.BillingSecret.Secret = "" },
		"trailer": func(p *publisher.TenantPolicy) { p.CommitTrailers = nil },
		"coauth":  func(p *publisher.TenantPolicy) { p.CoAuthoredBy = "" },
		"critic":  func(p *publisher.TenantPolicy) { p.CriticCommentIdentity = "" },
		"ci":      func(p *publisher.TenantPolicy) { p.CIAppID = 0 },
	} {
		p := decidedPolicy()
		mutate(&p)
		if !p.Undecided() {
			t.Fatalf("%s unset but decided", name)
		}
	}
	if _, err := publisher.ParsePolicy([]byte("{")); !errors.Is(err, publisher.ErrInvalidPolicy) {
		t.Fatal("malformed JSON accepted")
	}
	if pol, _ := (publisher.FakePolicies{}).Policy(context.Background(), "x"); !pol.Undecided() {
		t.Fatal("absent fake policy is decided")
	}
}

// Round-3 S2: intake admits only for an owner whose tenant policy is
// present, decided and renderable (DirPolicies.Decided); a missing file is
// undecided, an unparsable one an error.
func TestDirPoliciesDecided(t *testing.T) {
	// Arrange
	dir := t.TempDir()
	write := func(owner string, p publisher.TenantPolicy) {
		p.Owner = owner
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, owner+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("decided", decidedPolicy())
	undecided := decidedPolicy()
	undecided.CoAuthoredBy = ""
	write("undecided", undecided)
	unknown := decidedPolicy()
	unknown.CommitTrailers = append(unknown.CommitTrailers, "Signed-off-by")
	write("unknown-trailer", unknown)
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := publisher.DirPolicies{Dir: dir}
	want := map[string]bool{"decided": true, "undecided": false, "unknown-trailer": false, "missing": false}

	// Act / Assert
	for owner, decided := range want {
		if got, err := d.Decided(context.Background(), owner); err != nil || got != decided {
			t.Fatalf("%s: decided %v err %v, want %v", owner, got, err, decided)
		}
	}
	if _, err := d.Decided(context.Background(), "broken"); !errors.Is(err, publisher.ErrInvalidPolicy) {
		t.Fatalf("broken: %v", err)
	}
	// A missing directory is a wrong path, not an undecided tenant (round 4).
	gone := publisher.DirPolicies{Dir: filepath.Join(dir, "no-such-dir")}
	if got, err := gone.Decided(context.Background(), "decided"); got || !errors.Is(err, publisher.ErrInvalidPolicy) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing directory: decided %v err %v", got, err)
	}
}

func readRunfile(t testingT, rel string) []byte {
	t.Helper()
	candidates := []string{rel, filepath.Join("..", "..", rel)}
	if dir := os.Getenv("TEST_SRCDIR"); dir != "" {
		candidates = append([]string{filepath.Join(dir, os.Getenv("TEST_WORKSPACE"), rel)}, candidates...)
	}
	for _, c := range candidates {
		if b, err := os.ReadFile(c); err == nil {
			return b
		}
	}
	t.Fatalf("runfile %s not found", rel)
	return nil
}

func TestIssueSourceChecksTheBodyDigest(t *testing.T) {
	// Arrange: an issue whose body hashes to the item's pin, and one
	// whose body changed.
	body := "### Scope\n\npkg/\n"
	sum := sha256.Sum256([]byte(body))
	reader := github.NewFakeReader()
	reader.Issues[github.IssueKey(owner, repo, 5)] = github.Issue{Number: 5, Title: "Fix it", Body: body}
	item := &factoryv1.Item{Name: itemName, Request: &factoryv1.IntakeRequest{Repository: repository, IssueNumber: 5}, IssueBodySha256: hex.EncodeToString(sum[:])}
	src := publisher.IssueSource{Reader: reader}

	// Act.
	title, scope, err := src.IssueFacts(context.Background(), item)

	// Assert.
	if err != nil || title != "Fix it" || len(scope) != 1 || scope[0] != "pkg" {
		t.Fatalf("%q %v %v", title, scope, err)
	}
	item.IssueBodySha256 = strings.Repeat("0", 64)
	if _, _, err := src.IssueFacts(context.Background(), item); !errors.Is(err, publisher.ErrIssueChanged) {
		t.Fatalf("changed body: %v", err)
	}
	item.Request.IssueNumber = 6
	if _, _, err := src.IssueFacts(context.Background(), item); !errors.Is(err, github.ErrIssueNotFound) {
		t.Fatalf("missing issue: %v", err)
	}
	item.Request.Repository = "bad"
	if _, _, err := src.IssueFacts(context.Background(), item); !errors.Is(err, publisher.ErrInvalidConfig) {
		t.Fatalf("bad repository: %v", err)
	}
	if _, _, err := (publisher.FakeIssueFacts{Err: errors.New("x")}).IssueFacts(context.Background(), item); err == nil {
		t.Fatal("fake error not returned")
	}
}

func TestConfigValidation(t *testing.T) {
	// Arrange / Act / Assert: each invalid field.
	valid := publisher.DefaultConfig()
	valid.Rubric = publisher.PinRubric(rubricPath, []byte(testRubric))
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*publisher.Config){
		"lease":  func(c *publisher.Config) { c.LeaseTTL = 0 },
		"caps":   func(c *publisher.Config) { c.SemanticCap = 0 },
		"ci":     func(c *publisher.Config) { c.CIBound = 0 },
		"branch": func(c *publisher.Config) { c.BaseBranch = "" },
	} {
		c := valid
		mutate(&c)
		if err := c.Validate(); !errors.Is(err, publisher.ErrInvalidConfig) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, bad := range []string{"", "owner", "owner/", "/repo", "a/b/c"} {
		if _, _, err := publisher.SplitRepository(bad); !errors.Is(err, publisher.ErrInvalidConfig) {
			t.Fatalf("%q accepted", bad)
		}
	}
}

// TestInScopeIsPrefixClosed is the rapid property behind the scope check:
// a path under a prefix stays in scope whatever is appended below it, and
// a sibling with a longer name never is.
func TestInScopeIsPrefixClosed(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange.
		seg := rapid.StringMatching(`[a-z]{1,5}`)
		prefix := seg.Draw(rt, "prefix")
		below := seg.Draw(rt, "below")
		// Act / Assert.
		if !publisher.InScope(prefix+"/"+below, []string{prefix}) || !publisher.InScope(prefix, []string{prefix + "/"}) {
			rt.Fatalf("%s/%s not under %s", prefix, below, prefix)
		}
		if publisher.InScope(prefix+below+"/x", []string{prefix}) {
			rt.Fatalf("%s%s/x under %s", prefix, below, prefix)
		}
	})
}

func TestIssueSourceUsesTheBodyAsAdmitted(t *testing.T) {
	// Arrange: the admitted body stored by intake, and a live issue that
	// was edited after admission (a ticked checkbox).
	ctx := context.Background()
	body := "### Scope\n\npkg/\n\n### Acceptance\n\n- [ ] works\n"
	sum := sha256.Sum256([]byte(body))
	reader := github.NewFakeReader()
	reader.Issues[github.IssueKey(owner, repo, 5)] = github.Issue{Number: 5, Title: "Fix it", Body: strings.Replace(body, "[ ]", "[x]", 1)}
	state := store.NewMemory()
	item := &factoryv1.Item{Name: itemName, Request: &factoryv1.IntakeRequest{Repository: repository, IssueNumber: 5}, IssueBodySha256: hex.EncodeToString(sum[:])}
	src := publisher.IssueSource{Reader: reader, State: state}

	// Act / Assert: without the admitted copy the edit is ErrIssueChanged;
	// with it the edit changes nothing.
	if _, _, err := src.IssueFacts(ctx, item); !errors.Is(err, publisher.ErrIssueChanged) {
		t.Fatalf("no admitted copy: %v", err)
	}
	if _, err := state.Put(ctx, publisher.IssueBodyName(itemName), []byte(body), 0); err != nil {
		t.Fatal(err)
	}
	title, scope, err := src.IssueFacts(ctx, item)
	if err != nil || title != "Fix it" || len(scope) != 1 || scope[0] != "pkg" {
		t.Fatalf("%q %v %v", title, scope, err)
	}
	// The issue deleted: the admitted scope and a fallback title.
	item.Request.IssueNumber = 6
	if title, scope, err := src.IssueFacts(ctx, item); err != nil || title != repository+"#6" || len(scope) != 1 {
		t.Fatalf("deleted issue: %q %v %v", title, scope, err)
	}
	// An admitted copy that does not hash to the digest, and a bucket
	// that fails.
	item.IssueBodySha256 = strings.Repeat("0", 64)
	if _, _, err := src.IssueFacts(ctx, item); !errors.Is(err, publisher.ErrIssueChanged) {
		t.Fatalf("corrupt admitted copy: %v", err)
	}
	broken := publisher.IssueSource{Reader: reader, State: failingStore{}}
	if _, _, err := broken.IssueFacts(ctx, item); err == nil || errors.Is(err, publisher.ErrIssueChanged) {
		t.Fatalf("bucket failure: %v", err)
	}
}

// failingStore fails every read.
type failingStore struct{ store.Store }

func (failingStore) Get(context.Context, string) ([]byte, int64, error) {
	return nil, 0, errors.New("bucket unavailable")
}

// TestF43CommitIdentity checks actual serialized commit headers with correct
// parent, scope and trailers. The global fake identity is never mutated.
func TestF43CommitIdentity(t *testing.T) {
	cases := []struct {
		name       string
		mutate     func(*object.Commit, *publisher.TenantPolicy)
		wantReject bool
	}{
		{"matching", func(_ *object.Commit, _ *publisher.TenantPolicy) {}, false},
		{"author name", func(c *object.Commit, _ *publisher.TenantPolicy) { c.Author.Name = "Other" }, true},
		{"author email", func(c *object.Commit, _ *publisher.TenantPolicy) { c.Author.Email = "other@example.invalid" }, true},
		{"committer name", func(c *object.Commit, _ *publisher.TenantPolicy) { c.Committer.Name = "Other" }, true},
		{"committer email", func(c *object.Commit, _ *publisher.TenantPolicy) { c.Committer.Email = "other@example.invalid" }, true},
		{"timestamps irrelevant", func(c *object.Commit, _ *publisher.TenantPolicy) { c.Committer.When = c.Author.When.Add(1e9) }, false},
		{"missing policy", func(_ *object.Commit, p *publisher.TenantPolicy) { p.CommitAuthor = publisher.CommitIdentity{} }, true},
		{"blank name", func(_ *object.Commit, p *publisher.TenantPolicy) { p.CommitAuthor.Name = "" }, true},
		{"blank email", func(_ *object.Commit, p *publisher.TenantPolicy) { p.CommitAuthor.Email = "" }, true},
		{"policy whitespace", func(_ *object.Commit, p *publisher.TenantPolicy) { p.CommitAuthor.Name = " " }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := memory.NewStorage()
			base, err := github.Commit(s, plumbing.ZeroHash, baseFiles, "base\n")
			if err != nil {
				t.Fatal(err)
			}
			head, _ := artifact(t, s, base, changed(map[string]github.File{
				"pkg/a.go": {Content: "package pkg // identity check\n"},
			}), message("feat: identity check", 2))
			c, err := object.GetCommit(s, head)
			if err != nil {
				t.Fatal(err)
			}
			p := decidedPolicy()
			// This synthetic policy is intentionally different from the fake's
			// global identity and the Co-Authored-By trailer.
			p.CommitAuthor = publisher.CommitIdentity{Name: "Tenant Bot", Email: "tenant@example.invalid"}
			c.Author.Name, c.Author.Email = p.CommitAuthor.Name, p.CommitAuthor.Email
			c.Committer.Name, c.Committer.Email = p.CommitAuthor.Name, p.CommitAuthor.Email
			tc.mutate(c, &p)
			encoded := s.NewEncodedObject()
			if err := c.Encode(encoded); err != nil {
				t.Fatal(err)
			}
			sha, err := s.SetEncodedObject(encoded)
			if err != nil {
				t.Fatal(err)
			}
			pack, err := github.Pack(s, sha, base)
			if err != nil {
				t.Fatal(err)
			}
			rejection := publisher.Verify(publisher.VerifyInput{
				Item: &factoryv1.Item{Name: itemName, Epoch: 2}, Epoch: 2,
				Artifact: &publisher.Artifact{CommitSHA: sha.String()}, Pack: pack,
				ExpectedParent: base.String(), ParentTree: listing(t, s, base),
				Scope: []string{"pkg/"}, Policy: p,
			})
			if (rejection != nil) != tc.wantReject {
				t.Fatalf("got %v, want rejection %v", rejection, tc.wantReject)
			}
			if rejection != nil && rejection.Reason != publisher.ReasonCommitIdentity {
				t.Fatalf("got %v, want commit identity rejection", rejection)
			}
		})
	}
}

func TestF43MissingOrMalformedPolicyIdentityIsUndecided(t *testing.T) {
	for _, fragment := range []string{
		"", `,"commit_author":null`, `,"commit_author":{}`,
		`,"commit_author":{"name":"","email":"a@b"}`,
		`,"commit_author":{"name":"Bot","email":" "}`,
		`,"commit_author":{"name":"Bot\nOther","email":"a@b"}`,
	} {
		p, err := publisher.ParsePolicy([]byte(`{"owner":"x"` + fragment + "}"))
		if err != nil {
			t.Fatal(err)
		}
		// Fill every other field so Undecided cannot pass for another reason.
		complete := decidedPolicy()
		complete.CommitAuthor = p.CommitAuthor
		if !complete.Undecided() {
			t.Fatalf("accepted undecided identity: %s", fragment)
		}
	}
	if _, err := publisher.ParsePolicy([]byte(`{"commit_author":{"name":"Bot","email":"a@b","other":true}}`)); !errors.Is(err, publisher.ErrInvalidPolicy) {
		t.Fatalf("unknown identity field accepted: %v", err)
	}
}
