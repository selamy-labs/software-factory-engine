package fixture_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const (
	item = "items/fixture-one"
	// specPath is the pinned task description inside the repository; its
	// Scope is the evidence file's directory.
	specPath = "specs/002-single-worker-batch-pilot/fixture-task.md"
	spec     = "### Summary\n\nFixture.\n\n### Acceptance Criteria\n\n- [ ] one line\n\n### Scope\n\n- `specs/002-single-worker-batch-pilot/evidence/`\n"
	rubric   = "# Rubric\n\n| ID | Criterion | Default class |\n| --- | --- | --- |\n" +
		"| C01 | Every path in the diff is inside the issue's declared Scope | `ACCEPTANCE` |\n" +
		"| C07 | No secret | `SECURITY` |\n" +
		"| C11 | Commit carries trailers; subject follows `type(scope): subject` | `STYLE` |\n"
)

// coAuthor is a tenant's `Co-Authored-By` text, deliberately not the
// fixture identity: the trailers come from the request, never a default.
const coAuthor = "Tenant Bot <tenant-bot@example.dev>"

// trailers is the policy block the controller renders for item at epoch.
func trailers(epoch int64, coAuthor string) []*factoryv1.CommitTrailer {
	return []*factoryv1.CommitTrailer{
		{Key: fixture.TrailerItem, Value: item},
		{Key: fixture.TrailerAttempt, Value: strconv.FormatInt(epoch, 10)},
		{Key: fixture.TrailerCoAuthor, Value: coAuthor},
	}
}

// work is the WorkInput of item at epoch with the default trailers.
func work(dir string, epoch int64) fixture.WorkInput {
	return fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: dir, Item: item, Epoch: epoch, Trailers: trailers(epoch, coAuthor)}
}

// initRepo creates a repository with one commit holding the spec and the
// rubric and returns its path and head.
func initRepo(t *testing.T) (dir, head string) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	g := fixture.Git{Dir: dir}
	ctx := context.Background()
	for _, args := range [][]string{{"init", "--quiet", "-b", "main"}, {"config", "commit.gpgsign", "false"}} {
		if _, err := g.Run(ctx, args...); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, dir, specPath, spec)
	writeFile(t, dir, "specs/002-single-worker-batch-pilot/rubric.md", rubric)
	writeFile(t, dir, "README.md", "fixture\n")
	for _, args := range [][]string{{"add", "."}, {"commit", "--quiet", "-m", "chore(repo): seed"}} {
		if _, err := g.Run(ctx, args...); err != nil {
			t.Fatal(err)
		}
	}
	head, err := g.Run(ctx, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return dir, head
}

func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestValidateWork_Invalid(t *testing.T) {
	in := fixture.WorkInput{
		Dir:         t.TempDir(),
		Item:        "item-1",
		Epoch:       1,
		AuthorName:  "",
		AuthorEmail: "a@b.com",
	}
	if _, err := fixture.Work(context.Background(), in); err == nil {
		t.Fatal("expected error for empty author name")
	}
}

func TestWorkCommitsOneLineWithTrailers(t *testing.T) {
	// Arrange
	dir, head := initRepo(t)
	ctx := context.Background()
	in := work(dir, 3)

	// Act
	res, err := fixture.Work(ctx, in)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	if res.ParentSHA != head || res.CommitSHA == head {
		t.Fatalf("parent %s commit %s head %s", res.ParentSHA, res.CommitSHA, head)
	}
	g := fixture.Git{Dir: dir}
	message, err := g.Run(ctx, "log", "-1", "--format=%B", res.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	parsed := fixture.ParseCommitMessage(message)
	if parsed.Trailers[fixture.TrailerItem] != item || parsed.Trailers[fixture.TrailerAttempt] != "3" || parsed.Trailers[fixture.TrailerCoAuthor] != coAuthor {
		t.Fatalf("trailers %v", parsed.Trailers)
	}
	if !fixture.SubjectOK(parsed.Subject) {
		t.Fatalf("subject %q", parsed.Subject)
	}
	author, err := g.Run(ctx, "log", "-1", "--format=%an <%ae>|%cn <%ce>", res.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	if identity := fixture.IdentityName + " <" + fixture.IdentityEmail + ">"; author != identity+"|"+identity {
		t.Fatalf("identity %q", author)
	}
	changed, err := g.Run(ctx, "diff", "--name-only", head, res.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	if changed != fixture.EvidencePath {
		t.Fatalf("changed %q", changed)
	}
}

func TestWorkAppendsToExistingEvidenceAndHonoursCoAuthor(t *testing.T) {
	// Arrange
	dir, _ := initRepo(t)
	ctx := context.Background()
	first, err := fixture.Work(ctx, work(dir, 1))
	if err != nil {
		t.Fatal(err)
	}

	// Act
	second, err := fixture.Work(ctx, fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: dir, Item: item, Epoch: 2, Trailers: trailers(2, "Operator <op@example.com>")})

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	if second.ParentSHA != first.CommitSHA {
		t.Fatalf("second parent %s, first commit %s", second.ParentSHA, first.CommitSHA)
	}
	content, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(fixture.EvidencePath)))
	if err != nil {
		t.Fatal(err)
	}
	want := "- items/fixture-one attempt 1\n- items/fixture-one attempt 2\n"
	if string(content) != want {
		t.Fatalf("evidence %q", content)
	}
	if second.Message.Trailers[fixture.TrailerCoAuthor] != "Operator <op@example.com>" {
		t.Fatalf("co-author %v", second.Message.Trailers)
	}
}

func TestWorkCommitsACoAuthorWithoutEmail(t *testing.T) {
	// Arrange: the decided example-org text (D-B) has no "<email>" part.
	const decided = "Example Factory Assistant"
	dir, _ := initRepo(t)
	ctx := context.Background()
	in := fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: dir, Item: item, Epoch: 1, Trailers: trailers(1, decided)}
	if err := fixture.ValidateTrailers(in.Trailers); err != nil {
		t.Fatal(err)
	}

	// Act
	res, err := fixture.Work(ctx, in)

	// Assert: the committed message parses back to exactly that text.
	if err != nil {
		t.Fatal(err)
	}
	message, err := fixture.Git{Dir: dir}.Run(ctx, "log", "-1", "--format=%B", res.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	if got := fixture.ParseCommitMessage(message).Trailers[fixture.TrailerCoAuthor]; got != decided {
		t.Fatalf("co-author %q", got)
	}
}

func TestWorkRejectsInvalidInputAndMissingRepository(t *testing.T) {
	// Arrange
	ctx := context.Background()
	cases := []struct {
		name string
		in   fixture.WorkInput
		want error
	}{
		{"no dir", fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Item: item, Epoch: 1, Trailers: trailers(1, coAuthor)}, fixture.ErrInvalidWork},
		{"no item", fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: t.TempDir(), Epoch: 1, Trailers: trailers(1, coAuthor)}, fixture.ErrInvalidWork},
		{"epoch 0", fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: t.TempDir(), Item: item, Trailers: trailers(1, coAuthor)}, fixture.ErrInvalidWork},
		{"no trailers", fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: t.TempDir(), Item: item, Epoch: 1}, fixture.ErrInvalidWork},
		{"empty trailer value", fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: t.TempDir(), Item: item, Epoch: 1, Trailers: trailers(1, "")}, fixture.ErrInvalidWork},
		{"multi-line trailer", fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: t.TempDir(), Item: item, Epoch: 1, Trailers: trailers(1, "a\nFactory-Item: b")}, fixture.ErrInvalidWork},
		{"carriage return", fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: t.TempDir(), Item: item, Epoch: 1, Trailers: trailers(1, "a\rb")}, fixture.ErrInvalidWork},
		{"padded value", fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: t.TempDir(), Item: item, Epoch: 1, Trailers: trailers(1, "a ")}, fixture.ErrInvalidWork},
		{"bad key", fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: t.TempDir(), Item: item, Epoch: 1, Trailers: []*factoryv1.CommitTrailer{{Key: "Bad Key", Value: "x"}}}, fixture.ErrInvalidWork},
		{"not a repository", work(t.TempDir(), 1), fixture.ErrGit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")

			// Act
			_, err := fixture.Work(ctx, tc.in)

			// Assert
			if !errors.Is(err, tc.want) {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
		})
	}
}

func TestPackIsSelfContainedAndImportable(t *testing.T) {
	// Arrange
	dir, head := initRepo(t)
	ctx := context.Background()
	res, err := fixture.Work(ctx, work(dir, 1))
	if err != nil {
		t.Fatal(err)
	}
	// A second clone at the parent is the publisher's side.
	other := t.TempDir()
	if _, err := (fixture.Git{Dir: other}).Run(ctx, "clone", "--quiet", dir, "import"); err != nil {
		t.Fatal(err)
	}
	importDir := filepath.Join(other, "import")
	if _, err := (fixture.Git{Dir: importDir}).Run(ctx, "reset", "--quiet", "--hard", head); err != nil {
		t.Fatal(err)
	}

	// Act
	pack, err := fixture.Pack(ctx, dir, head, res.CommitSHA)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(pack, []byte("PACK")) {
		t.Fatalf("pack starts with %q", pack[:min(4, len(pack))])
	}
	if _, err := (fixture.Git{Dir: importDir}).RunRaw(ctx, pack, "unpack-objects", "-q"); err != nil {
		t.Fatalf("import: %v", err)
	}
	if _, err := (fixture.Git{Dir: importDir}).Run(ctx, "cat-file", "-e", res.CommitSHA+"^{commit}"); err != nil {
		t.Fatalf("commit not imported: %v", err)
	}
	parent, err := (fixture.Git{Dir: importDir}).Run(ctx, "rev-parse", res.CommitSHA+"^")
	if err != nil || parent != head {
		t.Fatalf("parent %q err %v", parent, err)
	}
}

func TestPackFailsOutsideRepository(t *testing.T) {
	// Arrange
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")

	// Act
	_, err := fixture.Pack(context.Background(), t.TempDir(), "a", "b")

	// Assert
	if !errors.Is(err, fixture.ErrGit) {
		t.Fatalf("err %v", err)
	}
}

func TestMessageRoundTripsProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		// Arrange
		name := "items/" + rapid.StringMatching(`[a-z0-9-]{1,20}`).Draw(t, "item")
		epoch := rapid.Int64Range(1, 1<<40).Draw(t, "epoch")
		author := rapid.StringMatching(`[A-Za-z]{1,12} <[a-z]{1,8}@[a-z]{1,8}\.dev>`).Draw(t, "coauthor")
		in := fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail,
			Dir: "unused", Item: name, Epoch: epoch,
			Trailers: []*factoryv1.CommitTrailer{
				{Key: fixture.TrailerItem, Value: name},
				{Key: fixture.TrailerAttempt, Value: strconv.FormatInt(epoch, 10)},
				{Key: fixture.TrailerCoAuthor, Value: author},
			},
		}

		// Act
		parsed := fixture.ParseCommitMessage(fixture.Message(in))

		// Assert
		if len(parsed.MissingTrailers()) != 0 || !fixture.SubjectOK(parsed.Subject) {
			t.Fatalf("message %q parsed %+v", fixture.Message(in), parsed)
		}
		if parsed.Trailers[fixture.TrailerItem] != in.Item || parsed.Trailers[fixture.TrailerCoAuthor] != author {
			t.Fatalf("trailers %v", parsed.Trailers)
		}
	})
}

func TestParseCommitMessageShapes(t *testing.T) {
	// Arrange
	cases := []struct {
		name     string
		message  string
		subject  string
		trailers int
		missing  int
		subjects bool
	}{
		{"subject only", "feat(x): y", "feat(x): y", 0, 3, true},
		{"body without trailers", "feat(x): y\n\nbody text", "feat(x): y", 0, 3, true},
		{"mixed last paragraph", "feat(x): y\n\nFactory-Item: a\nnot a trailer", "feat(x): y", 0, 3, true},
		{"bad subject with trailers", "wip\n\nFactory-Item: a\nFactory-Attempt: 1\nCo-Authored-By: b <c@d>", "wip", 3, 0, false},
		{"crlf", "fix(y): z\r\n\r\nFactory-Item: a\r\n", "fix(y): z", 1, 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			parsed := fixture.ParseCommitMessage(tc.message)

			// Assert
			if parsed.Subject != tc.subject || len(parsed.Trailers) != tc.trailers || len(parsed.MissingTrailers()) != tc.missing || fixture.SubjectOK(parsed.Subject) != tc.subjects {
				t.Fatalf("parsed %+v missing %v subjectOK %v", parsed, parsed.MissingTrailers(), fixture.SubjectOK(parsed.Subject))
			}
		})
	}
	if !strings.Contains(fixture.Message(work("", 1)), fixture.EvidencePath) {
		t.Fatal("message does not name the evidence path")
	}
}

type scopeTestCase struct {
	name                 string
	spec                 string
	wantPrefixes         []string
	wantErr              error
	checkEvidenceInScope bool
}

func scopePrefixCases() []scopeTestCase {
	return []scopeTestCase{
		{
			name:                 "fenced code block with # Scope / - secret/ ignored",
			spec:                 "# Spec Title\n\n```markdown\n# Scope\n- secret/\n```\n\n## Scope\n- `specs/002-single-worker-batch-pilot/`\n",
			wantPrefixes:         []string{"specs/002-single-worker-batch-pilot"},
			checkEvidenceInScope: true,
		},
		{
			name:    "4-space indented code block inside ## Scope refused",
			spec:    "# Spec Title\n\n## Scope\n    - secret/\n- `specs/002-single-worker-batch-pilot/`\n",
			wantErr: fixture.ErrScopeInvalid,
		},
		{
			name:    "#### Scope heading ignored",
			spec:    "# Spec Title\n\n#### Scope\n- `specs/002-single-worker-batch-pilot/`\n",
			wantErr: fixture.ErrScopeMissing,
		},
		{
			name:                 "## Scope stopped by ## Non-Goals",
			spec:                 "# Spec Title\n\n## Scope\n- `specs/002-single-worker-batch-pilot/`\n\n## Non-Goals\n- secret/\n",
			wantPrefixes:         []string{"specs/002-single-worker-batch-pilot"},
			checkEvidenceInScope: true,
		},
		{
			name:                 "## Scope stopped by ### Out of Scope",
			spec:                 "# Spec Title\n\n## Scope\n- `specs/002-single-worker-batch-pilot/`\n\n### Out of Scope\n- secret/\n",
			wantPrefixes:         []string{"specs/002-single-worker-batch-pilot"},
			checkEvidenceInScope: true,
		},
		{
			name:                 "HTML comment <!-- comment --> ignored",
			spec:                 "# Spec Title\n\n## Scope\n<!-- comment -->\n- `specs/002-single-worker-batch-pilot/`\n<!-- trailing comment -->\n",
			wantPrefixes:         []string{"specs/002-single-worker-batch-pilot"},
			checkEvidenceInScope: true,
		},
		{
			name:    "prose line without bullets rejected",
			spec:    "# Spec Title\n\n## Scope\nThis is an unstructured prose line describing scope without any bullet items.\n",
			wantErr: fixture.ErrScopeInvalid,
		},
		{
			name:    "comment only scope rejected",
			spec:    "# Spec Title\n\n## Scope\n<!-- only an HTML comment here -->\n",
			wantErr: fixture.ErrScopeMissing,
		},
		{
			name:                 "InScope EvidencePath check",
			spec:                 "# Spec Title\n\n## Scope\n- `specs/002-single-worker-batch-pilot/`\n",
			wantPrefixes:         []string{"specs/002-single-worker-batch-pilot"},
			checkEvidenceInScope: true,
		},
	}
}

func runScopePrefixCase(t *testing.T, tc scopeTestCase) {
	prefixes, err := fixture.ParseAllowedScopePrefixes(tc.spec)
	if tc.wantErr != nil {
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("ParseAllowedScopePrefixes err = %v, want %v", err, tc.wantErr)
		}
		return
	}
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !reflect.DeepEqual(prefixes, tc.wantPrefixes) {
		t.Fatalf("prefixes = %v, want %v", prefixes, tc.wantPrefixes)
	}
	if tc.checkEvidenceInScope && !fixture.InScope(fixture.EvidencePath, prefixes) {
		t.Fatalf("expected EvidencePath %q to be InScope(%v)", fixture.EvidencePath, prefixes)
	}
}

func TestParseAllowedScopePrefixesTable(t *testing.T) {
	for _, tc := range scopePrefixCases() {
		t.Run(tc.name, func(t *testing.T) {
			runScopePrefixCase(t, tc)
		})
	}
}

func TestWork_InstalledHooksRun(t *testing.T) {
	dir, _ := initRepo(t)
	hooksDir := filepath.Join(dir, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Failing pre-commit hook causes fixture.Work to fail
	preCommitPath := filepath.Join(hooksDir, "pre-commit")
	if err := os.WriteFile(preCommitPath, []byte("#!/bin/sh\necho 'pre-commit rejected' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	in := work(dir, 1)
	if _, err := fixture.Work(ctx, in); err == nil {
		t.Fatal("expected fixture.Work to fail when pre-commit hook fails")
	}

	// 2. Passing pre-commit hook, but failing commit-msg hook causes fixture.Work to fail
	if err := os.WriteFile(preCommitPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	commitMsgPath := filepath.Join(hooksDir, "commit-msg")
	if err := os.WriteFile(commitMsgPath, []byte("#!/bin/sh\necho 'commit-msg rejected' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.Work(ctx, in); err == nil {
		t.Fatal("expected fixture.Work to fail when commit-msg hook fails")
	}

	// 3. Passing hooks allow fixture.Work to succeed
	if err := os.WriteFile(commitMsgPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := fixture.Work(ctx, in)
	if err != nil {
		t.Fatalf("expected fixture.Work to succeed with passing hooks, got: %v", err)
	}
	if res.CommitSHA == "" {
		t.Fatal("expected non-empty commit SHA")
	}

	// 4. Git with AllowHooks: false skips hooks
	if err := os.WriteFile(preCommitPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	noHookGit := fixture.Git{Dir: dir, AllowHooks: false}
	if _, err := noHookGit.Run(ctx, "status"); err != nil {
		t.Fatalf("expected git status with AllowHooks: false to succeed, got: %v", err)
	}
}
