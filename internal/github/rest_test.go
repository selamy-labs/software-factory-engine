package github_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// fakeGitHub is an in-process GitHub: the REST routes the Client uses,
// the GraphQL draft toggle and smart-HTTP receive-pack, over one object
// store. It is strict about authentication: the App JWT on the
// installation lookup and the token mint, an installation token
// everywhere else.
type fakeGitHub struct {
	mu            sync.Mutex
	srv           *httptest.Server
	installation  int64
	mints         int
	tokenExpiry   time.Time
	defaultBranch string
	refs          map[string]string
	trees         map[string][]github.TreeEntry
	truncated     bool
	issues        map[int64]map[string]any
	pulls         map[int64]*fakePull
	nextPull      int64
	comments      []map[string]any
	reviewComment []map[string]any
	reviews       []map[string]any
	checkRuns     map[string][]map[string]any
	objects       *memory.Storage
	// refuse, when set, is the report-status line returned for any push.
	refuse string
	// pages splits list answers into pages of this size when positive.
	pages int
	// nextBase, when set, replaces the server's URL in `Link: rel="next"`.
	nextBase   string
	graphqlErr string
	files      map[string][]byte
	compares   map[string]map[string]any
}

type fakePull struct {
	Number int64
	State  string
	Draft  bool
	Merged bool
	Head   string
	Labels map[string]bool
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{
		installation: 7, tokenExpiry: time.Now().Add(time.Hour), defaultBranch: "main",
		refs: map[string]string{}, trees: map[string][]github.TreeEntry{}, issues: map[int64]map[string]any{},
		pulls: map[int64]*fakePull{}, checkRuns: map[string][]map[string]any{}, objects: memory.NewStorage(),
		files: map[string][]byte{}, compares: map[string]map[string]any{},
	}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitHub) client(t *testing.T) *github.Client {
	t.Helper()
	app := &github.App{ID: 42, KeySecret: keySecret, Secrets: github.FakeSecrets{keySecret: pkcs1PEM(testKey)}, APIBase: g.srv.URL}
	return &github.Client{App: app, APIBase: g.srv.URL, GitBase: g.srv.URL}
}

var (
	repoPath = regexp.MustCompile(`^/repos/([^/]+)/([^/]+)(.*)$`)
	pullPath = regexp.MustCompile(`^/(\d+)(.*)$`)
)

func (g *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	auth := r.Header.Get("Authorization")
	switch {
	case r.URL.Path == "/graphql":
		g.graphql(w, r, auth)
	case strings.HasPrefix(r.URL.Path, "/app/installations/"):
		g.mint(w, r, auth)
	case strings.HasSuffix(r.URL.Path, "/installation"):
		g.installationLookup(w, auth)
	case strings.HasSuffix(r.URL.Path, "/git-receive-pack"):
		g.receivePack(w, r, auth)
	case strings.HasSuffix(r.URL.Path, "/info/refs"):
		w.WriteHeader(http.StatusNotImplemented)
	default:
		if !strings.HasPrefix(auth, "Bearer ghs_") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		g.rest(w, r)
	}
}

func (g *fakeGitHub) mint(w http.ResponseWriter, r *http.Request, auth string) {
	if !strings.HasPrefix(auth, "Bearer ey") || r.Method != http.MethodPost {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	g.mints++
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("ghs_%d", g.mints), "expires_at": g.tokenExpiry})
}

func (g *fakeGitHub) installationLookup(w http.ResponseWriter, auth string) {
	if !strings.HasPrefix(auth, "Bearer ey") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if g.installation == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"id": g.installation})
}

func (g *fakeGitHub) graphql(w http.ResponseWriter, r *http.Request, auth string) {
	if !strings.HasPrefix(auth, "Bearer ghs_") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body struct {
		Query     string            `json:"query"`
		Variables map[string]string `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if g.graphqlErr != "" {
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"message": g.graphqlErr}}})
		return
	}
	n, _ := strconv.ParseInt(strings.TrimPrefix(body.Variables["id"], "PR_"), 10, 64)
	if p := g.pulls[n]; p != nil {
		p.Draft = strings.Contains(body.Query, "convertPullRequestToDraft")
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{}})
}

// rest routes /repos/{owner}/{repo}{rest}.
func (g *fakeGitHub) rest(w http.ResponseWriter, r *http.Request) {
	m := repoPath.FindStringSubmatch(r.URL.Path)
	if m == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	rest := m[3]
	switch {
	case rest == "":
		g.json(w, map[string]any{"default_branch": g.defaultBranch})
	case strings.HasPrefix(rest, "/git/ref/heads/"):
		g.ref(w, strings.TrimPrefix(rest, "/git/ref/heads/"))
	case strings.HasPrefix(rest, "/git/trees/"):
		g.tree(w, strings.TrimPrefix(rest, "/git/trees/"))
	case strings.HasPrefix(rest, "/issues/comments/"):
		g.editComment(w, r, strings.TrimPrefix(rest, "/issues/comments/"))
	case strings.HasPrefix(rest, "/issues/"):
		g.issue(w, r, strings.TrimPrefix(rest, "/issues/"))
	case rest == "/pulls" && r.Method == http.MethodPost:
		g.createPull(w, r)
	case rest == "/pulls":
		g.findPull(w, r)
	case strings.HasPrefix(rest, "/pulls/"):
		g.pull(w, r, strings.TrimPrefix(rest, "/pulls"))
	case strings.HasPrefix(rest, "/commits/"):
		g.commitCheckRuns(w, r, strings.TrimPrefix(rest, "/commits/"))
	case strings.HasPrefix(rest, "/compare/"):
		g.compare(w, r, strings.TrimPrefix(rest, "/compare/"))
	case strings.HasPrefix(rest, "/contents/"):
		g.contents(w, r, strings.TrimPrefix(rest, "/contents/"))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *fakeGitHub) json(w http.ResponseWriter, v any) {
	_ = json.NewEncoder(w).Encode(v)
}

// list writes rows, paginated through Link headers when pages is set.
func (g *fakeGitHub) list(w http.ResponseWriter, r *http.Request, rows []map[string]any, wrap string) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 1)
	if g.pages > 0 {
		start := min((page-1)*g.pages, len(rows))
		end := min(start+g.pages, len(rows))
		if end < len(rows) {
			q := r.URL.Query()
			q.Set("page", strconv.Itoa(page+1))
			base := g.srv.URL
			if g.nextBase != "" {
				base = g.nextBase
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next"`, base, r.URL.Path, q.Encode()))
		}
		rows = rows[start:end]
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	if wrap != "" {
		g.json(w, map[string]any{wrap: rows})
		return
	}
	g.json(w, rows)
}

func (g *fakeGitHub) ref(w http.ResponseWriter, branch string) {
	sha, ok := g.refs[branch]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	g.json(w, map[string]any{"object": map[string]any{"sha": sha}})
}

func (g *fakeGitHub) tree(w http.ResponseWriter, rest string) {
	sha := strings.TrimSuffix(rest, "?recursive=1")
	entries, ok := g.trees[sha]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	g.json(w, map[string]any{"truncated": g.truncated, "tree": entries})
}

func (g *fakeGitHub) compare(w http.ResponseWriter, r *http.Request, spec string) {
	if res, ok := g.compares[spec]; ok {
		g.json(w, res)
		return
	}
	parts := strings.Split(spec, "...")
	if len(parts) == 2 && parts[0] == parts[1] {
		g.json(w, map[string]any{"status": "identical", "ahead_by": 0, "behind_by": 0})
		return
	}
	g.json(w, map[string]any{"status": "ahead", "ahead_by": 1, "behind_by": 0})
}

func (g *fakeGitHub) contents(w http.ResponseWriter, r *http.Request, path string) {
	filePath, _, _ := strings.Cut(path, "?")
	data, ok := g.files[filePath]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	g.json(w, map[string]any{
		"type":     "file",
		"encoding": "base64",
		"content":  encoded,
	})
}

func (g *fakeGitHub) issue(w http.ResponseWriter, r *http.Request, rest string) {
	numText, tail, _ := strings.Cut(rest, "/")
	n, _ := strconv.ParseInt(numText, 10, 64)
	switch {
	case tail == "":
		issue, ok := g.issues[n]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		g.json(w, issue)
	case strings.HasPrefix(tail, "comments") && r.Method == http.MethodPost:
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		g.comments = append(g.comments, map[string]any{"id": int64(len(g.comments) + 1), "body": body["body"], "user": map[string]any{"login": "factory[bot]"}})
		w.WriteHeader(http.StatusCreated)
	case strings.HasPrefix(tail, "comments"):
		g.list(w, r, g.comments, "")
	case strings.HasPrefix(tail, "labels/"):
		if p := g.pulls[n]; p != nil && p.Labels[strings.TrimPrefix(tail, "labels/")] {
			delete(p.Labels, strings.TrimPrefix(tail, "labels/"))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	case tail == "labels":
		var body struct {
			Labels []string `json:"labels"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, l := range body.Labels {
			g.pulls[n].Labels[l] = true
		}
		g.json(w, []any{})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *fakeGitHub) editComment(w http.ResponseWriter, r *http.Request, id string) {
	n, _ := strconv.Atoi(id)
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	if r.Method != http.MethodPatch || n < 1 || n > len(g.comments) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	g.comments[n-1]["body"] = body["body"]
	g.json(w, g.comments[n-1])
}

func (g *fakeGitHub) createPull(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Head  string `json:"head"`
		Draft bool   `json:"draft"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if _, ok := g.refs[body.Head]; !ok {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	g.nextPull++
	g.pulls[g.nextPull] = &fakePull{Number: g.nextPull, State: "open", Draft: body.Draft, Head: body.Head, Labels: map[string]bool{}}
	w.WriteHeader(http.StatusCreated)
	g.json(w, g.pullJSON(g.pulls[g.nextPull]))
}

func (g *fakeGitHub) pullJSON(p *fakePull) map[string]any {
	return map[string]any{
		"number": p.Number, "state": p.State, "draft": p.Draft, "merged": p.Merged, "merge_commit_sha": "merge-" + g.refs[p.Head],
		"node_id": fmt.Sprintf("PR_%d", p.Number), "head": map[string]any{"sha": g.refs[p.Head]},
	}
}

func (g *fakeGitHub) findPull(w http.ResponseWriter, r *http.Request) {
	head := strings.TrimPrefix(r.URL.Query().Get("head"), owner+":")
	var rows []map[string]any
	for n := g.nextPull; n >= 1; n-- {
		if p := g.pulls[n]; p.Head == head {
			rows = append(rows, g.pullJSON(p))
		}
	}
	g.list(w, r, rows, "")
}

func (g *fakeGitHub) pull(w http.ResponseWriter, r *http.Request, rest string) {
	m := pullPath.FindStringSubmatch(rest)
	n, _ := strconv.ParseInt(m[1], 10, 64)
	p, ok := g.pulls[n]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch {
	case m[2] == "":
		g.json(w, g.pullJSON(p))
	case strings.HasPrefix(m[2], "/comments"):
		g.list(w, r, g.reviewComment, "")
	case strings.HasPrefix(m[2], "/reviews"):
		g.list(w, r, g.reviews, "")
	case m[2] == "/merge":
		g.merge(w, r, p)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *fakeGitHub) merge(w http.ResponseWriter, r *http.Request, p *fakePull) {
	var body struct {
		SHA         string `json:"sha"`
		MergeMethod string `json:"merge_method"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch {
	case p.State != "open":
		w.WriteHeader(http.StatusMethodNotAllowed)
	case body.SHA != g.refs[p.Head] || body.MergeMethod != "squash":
		w.WriteHeader(http.StatusConflict)
	default:
		p.State, p.Merged = "closed", true
		g.json(w, map[string]any{"sha": "merge-" + body.SHA, "merged": true})
	}
}

func (g *fakeGitHub) commitCheckRuns(w http.ResponseWriter, r *http.Request, rest string) {
	sha, _, _ := strings.Cut(rest, "/")
	name := r.URL.Query().Get("check_name")
	var rows []map[string]any
	for _, run := range g.checkRuns[sha] {
		if name == "" || run["name"] == name {
			rows = append(rows, run)
		}
	}
	g.list(w, r, rows, "check_runs")
}

// receivePack applies one command from a pack: the old hash must equal
// the ref (or the ref must be absent for a zero old hash).
func (g *fakeGitHub) receivePack(w http.ResponseWriter, r *http.Request, auth string) {
	if !strings.HasPrefix(auth, "Basic ") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	req := packp.NewReferenceUpdateRequest()
	if err := req.Decode(r.Body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	status := packp.NewReportStatus()
	status.UnpackStatus = "ok"
	if err := packfile.UpdateObjectStorage(g.objects, req.Packfile); err != nil {
		status.UnpackStatus = err.Error()
	}
	for _, cmd := range req.Commands {
		status.CommandStatuses = append(status.CommandStatuses, &packp.CommandStatus{ReferenceName: cmd.Name, Status: g.apply(cmd)})
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	_ = status.Encode(w)
}

func (g *fakeGitHub) apply(cmd *packp.Command) string {
	branch := cmd.Name.Short()
	current, exists := g.refs[branch]
	switch {
	case g.refuse != "":
		return g.refuse
	case (cmd.Old == plumbing.ZeroHash) == exists || (exists && current != cmd.Old.String()):
		return "failed to update ref"
	}
	if _, err := object.GetCommit(g.objects, cmd.New); err != nil {
		return "missing necessary objects"
	}
	g.refs[branch] = cmd.New.String()
	return "ok"
}

// --- tests ------------------------------------------------------------------

func TestReaderOverREST(t *testing.T) {
	// Arrange: a repository with an installation, one issue and a main.
	g := newFakeGitHub(t)
	g.refs["main"] = "abc"
	g.issues[5] = map[string]any{"number": 5, "state": "open", "title": "Fix it", "body": "### Scope\n\npkg/\n", "labels": []map[string]any{{"name": "factory"}}}
	g.issues[6] = map[string]any{"number": 6, "state": "open", "pull_request": map[string]any{}}
	c := g.client(t)
	ctx := context.Background()

	// Act / Assert: each Reader method and its not-found mapping.
	if id, err := c.InstallationForRepository(ctx, owner, repo); err != nil || id != 7 {
		t.Fatalf("installation %d %v", id, err)
	}
	issue, err := c.Issue(ctx, owner, repo, 5)
	if err != nil || issue.Title != "Fix it" || issue.Labels[0] != "factory" || issue.IsPullRequest {
		t.Fatalf("issue %+v %v", issue, err)
	}
	if issue, _ := c.Issue(ctx, owner, repo, 6); !issue.IsPullRequest {
		t.Fatal("PR not flagged")
	}
	if _, err := c.Issue(ctx, owner, repo, 9); !errors.Is(err, github.ErrIssueNotFound) {
		t.Fatalf("missing issue: %v", err)
	}
	if ok, _ := c.BranchExists(ctx, owner, repo, "main"); !ok {
		t.Fatal("main missing")
	}
	if ok, _ := c.BranchExists(ctx, owner, repo, "nope"); ok {
		t.Fatal("nope exists")
	}
	if sha, err := c.DefaultBranchHead(ctx, owner, repo); err != nil || sha != "abc" {
		t.Fatalf("default head %s %v", sha, err)
	}
	g.defaultBranch = "gone"
	if _, err := c.DefaultBranchHead(ctx, owner, repo); !errors.Is(err, github.ErrRepositoryNotFound) {
		t.Fatalf("missing default branch: %v", err)
	}
	if _, err := c.DefaultBranchHead(ctx, "other", repo); !errors.Is(err, github.ErrRepositoryNotFound) {
		t.Fatalf("unknown repo: %v", err)
	}
	g.installation = 0
	if _, err := c.InstallationForRepository(ctx, "x", "y"); !errors.Is(err, github.ErrNotInstalled) {
		t.Fatalf("not installed: %v", err)
	}
	if g.mints != 1 {
		t.Fatalf("mints %d", g.mints)
	}
}

func TestTreeOverREST(t *testing.T) {
	// Arrange.
	g := newFakeGitHub(t)
	g.trees["abc"] = []github.TreeEntry{{Path: "a", Mode: github.ModeFile, Type: github.TreeTypeBlob, SHA: "1"}}
	c := g.client(t)

	// Act / Assert: the listing, then not found, then truncated.
	entries, err := c.Tree(context.Background(), owner, repo, "abc")
	if err != nil || len(entries) != 1 || entries[0].Path != "a" {
		t.Fatalf("%+v %v", entries, err)
	}
	if _, err := c.Tree(context.Background(), owner, repo, "nope"); !errors.Is(err, github.ErrObjectNotFound) {
		t.Fatalf("missing: %v", err)
	}
	g.truncated = true
	if _, err := c.Tree(context.Background(), owner, repo, "abc"); !errors.Is(err, github.ErrRemote) {
		t.Fatalf("truncated: %v", err)
	}
}

func TestPullRequestsOverREST(t *testing.T) {
	// Arrange: a branch to open a PR from, paginated comment listing.
	g := newFakeGitHub(t)
	g.refs["main"], g.refs[branch] = "base", "h1"
	g.pages = 1
	c := g.client(t)
	ctx := context.Background()
	if _, found, err := c.FindPullRequest(ctx, owner, repo, branch); err != nil || found {
		t.Fatalf("find before create: %v %v", found, err)
	}

	// Act: create, find, state, ready on/off, comments, merge.
	n, err := c.CreateDraftPR(ctx, owner, repo, branch, "main", "t", "b")
	if err != nil || n != 1 {
		t.Fatalf("create %d %v", n, err)
	}
	if _, err := c.CreateDraftPR(ctx, owner, repo, "missing", "main", "t", "b"); !errors.Is(err, github.ErrRemote) {
		t.Fatalf("create on missing branch: %v", err)
	}
	if found, ok, _ := c.FindPullRequest(ctx, owner, repo, branch); !ok || found != 1 {
		t.Fatalf("find %d %v", found, ok)
	}
	pr, err := c.PRState(ctx, owner, repo, 1)
	if err != nil || !pr.Draft || !pr.Open || pr.Merged || pr.HeadSHA != "h1" {
		t.Fatalf("state %+v %v", pr, err)
	}
	if _, err := c.PRState(ctx, owner, repo, 2); !errors.Is(err, github.ErrPullRequestNotFound) {
		t.Fatalf("missing PR: %v", err)
	}
	if err := c.SetReady(ctx, owner, repo, 1, true); err != nil {
		t.Fatal(err)
	}
	if p := g.pulls[1]; p.Draft || !p.Labels[github.ReadyLabel] {
		t.Fatalf("after ready %+v", p)
	}
	if err := c.SetReady(ctx, owner, repo, 1, true); err != nil {
		t.Fatalf("ready twice: %v", err)
	}
	if err := c.SetReady(ctx, owner, repo, 1, false); err != nil {
		t.Fatal(err)
	}
	if err := c.SetReady(ctx, owner, repo, 1, false); err != nil {
		t.Fatalf("draft twice (label already gone): %v", err)
	}
	if p := g.pulls[1]; !p.Draft || p.Labels[github.ReadyLabel] {
		t.Fatalf("after draft %+v", p)
	}
	g.pulls[1].State = "closed"
	if pr, err := c.PRState(ctx, owner, repo, 1); err != nil || pr.Open || pr.Merged || pr.MergeSHA != "" {
		t.Fatalf("closed unmerged %+v %v", pr, err)
	}
	g.pulls[1].State = "open"
	g.comments = []map[string]any{{"id": int64(1), "body": "unrelated", "user": map[string]any{"login": "x"}}}
	for _, body := range []string{"<!-- m -->\nv1", "<!-- m -->\nv2"} {
		if err := c.UpsertConsolidatedComment(ctx, owner, repo, 1, "<!-- m -->", body); err != nil {
			t.Fatal(err)
		}
	}
	if len(g.comments) != 2 || g.comments[1]["body"] != "<!-- m -->\nv2" {
		t.Fatalf("comments %+v", g.comments)
	}
	if _, err := c.SquashMerge(ctx, owner, repo, 1, "other"); !errors.Is(err, github.ErrBranchMoved) {
		t.Fatalf("merge at wrong head: %v", err)
	}
	sha, err := c.SquashMerge(ctx, owner, repo, 1, "h1")
	if err != nil || sha != "merge-h1" {
		t.Fatalf("merge %s %v", sha, err)
	}

	// Assert: merged, closed; a second merge is forbidden; a missing PR
	// is not found.
	if pr, _ := c.PRState(ctx, owner, repo, 1); pr.Open || !pr.Merged || pr.MergeSHA != "merge-h1" {
		t.Fatalf("after merge %+v", pr)
	}
	if _, err := c.SquashMerge(ctx, owner, repo, 1, "h1"); !errors.Is(err, github.ErrForbidden) {
		t.Fatalf("second merge: %v", err)
	}
	if _, err := c.SquashMerge(ctx, owner, repo, 3, "h1"); !errors.Is(err, github.ErrPullRequestNotFound) {
		t.Fatalf("missing merge: %v", err)
	}
	g.graphqlErr = "boom"
	if err := c.SetReady(ctx, owner, repo, 1, true); !errors.Is(err, github.ErrRemote) {
		t.Fatalf("graphql error: %v", err)
	}
}

func TestFeedbackEventsAndCheckRunsOverREST(t *testing.T) {
	// Arrange: a PR with a comment, a review comment, two reviews (one
	// older than since) and two check runs on the head, over two pages.
	g := newFakeGitHub(t)
	g.refs[branch] = "h1"
	g.pulls[1] = &fakePull{Number: 1, State: "open", Draft: true, Head: branch, Labels: map[string]bool{}}
	g.nextPull = 1
	g.pages = 1
	since := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)
	g.comments = []map[string]any{{"id": int64(1), "body": "c", "user": map[string]any{"login": "op"}}}
	g.reviewComment = []map[string]any{{"id": int64(2), "body": "rc", "path": "a.go", "line": 3, "commit_id": "h1", "user": map[string]any{"login": "op"}}}
	g.reviews = []map[string]any{
		{"id": int64(3), "body": "", "state": "APPROVED", "commit_id": "h1", "submitted_at": since.Add(time.Hour), "user": map[string]any{"login": "op"}},
		{"id": int64(4), "body": "old", "state": "COMMENTED", "commit_id": "h0", "submitted_at": since.Add(-time.Hour), "user": map[string]any{"login": "op"}},
	}
	g.checkRuns["h1"] = []map[string]any{
		{"id": int64(10), "name": "ci", "status": "completed", "conclusion": "success", "app": map[string]any{"id": 123456}},
		{"id": int64(11), "name": "lint", "status": "in_progress", "conclusion": "", "app": map[string]any{"id": 1}},
	}
	c := g.client(t)
	ctx := context.Background()

	// Act.
	events, err := c.ListFeedbackEvents(ctx, owner, repo, 1, since)
	if err != nil {
		t.Fatal(err)
	}
	all, err := c.ListFeedbackEvents(ctx, owner, repo, 1, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	ci, err := c.CheckRun(ctx, owner, repo, "h1", "ci", 123456)
	if err != nil {
		t.Fatal(err)
	}
	pending, _ := c.CheckRun(ctx, owner, repo, "h1", "lint", 1)
	none, _ := c.CheckRun(ctx, owner, repo, "h1", "ci", 1)

	// Assert.
	kinds := []feedback.Kind{feedback.KindConversationComment, feedback.KindReviewComment, feedback.KindReview, feedback.KindCheckRun, feedback.KindCheckRun}
	if len(events) != len(kinds) {
		t.Fatalf("events %+v", events)
	}
	for i, k := range kinds {
		if events[i].Kind != k {
			t.Fatalf("event %d kind %d, want %d", i, events[i].Kind, k)
		}
	}
	if events[1].Path != "a.go" || events[1].Line != 3 || events[2].ReviewState != "APPROVED" || events[3].CheckName != "ci" || events[3].AppID != 123456 || events[3].HeadSHA != "h1" || events[3].Body != "success" {
		t.Fatalf("events %+v", events)
	}
	if len(all) != 6 {
		t.Fatalf("without since: %d events", len(all))
	}
	if ci.GetConclusion() != factoryv1.CiResult_CONCLUSION_SUCCESS || ci.GetCheckRunId() != 10 {
		t.Fatalf("ci %v", ci)
	}
	if pending.GetConclusion() != factoryv1.CiResult_CONCLUSION_UNSPECIFIED || none != nil {
		t.Fatalf("pending %v none %v", pending, none)
	}
	if _, err := c.ListFeedbackEvents(ctx, owner, repo, 2, since); !errors.Is(err, github.ErrPullRequestNotFound) {
		t.Fatalf("missing PR: %v", err)
	}
	if github.Conclusion("cancelled") != factoryv1.CiResult_CONCLUSION_OTHER || github.Conclusion("failure") != factoryv1.CiResult_CONCLUSION_FAILURE {
		t.Fatal("conclusion mapping")
	}
}

func TestRESTErrorsAreRemote(t *testing.T) {
	// Arrange: a server that answers 500 with a long body; a client whose
	// transport fails.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/installation") {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/app/") {
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_1", "expires_at": time.Now().Add(time.Hour)})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, strings.Repeat("x", 2000))
	}))
	defer srv.Close()
	app := &github.App{ID: 42, KeySecret: keySecret, Secrets: github.FakeSecrets{keySecret: pkcs1PEM(testKey)}, APIBase: srv.URL}
	c := &github.Client{App: app, APIBase: srv.URL}
	ctx := context.Background()

	// Act / Assert: ErrRemote with a bounded body on every path, including
	// the paginated one.
	for name, call := range map[string]func() error{
		"branch":   func() error { _, _, err := c.BranchHead(ctx, owner, repo, "main"); return err },
		"tree":     func() error { _, err := c.Tree(ctx, owner, repo, "x"); return err },
		"issue":    func() error { _, err := c.Issue(ctx, owner, repo, 1); return err },
		"default":  func() error { _, err := c.DefaultBranchHead(ctx, owner, repo); return err },
		"comments": func() error { return c.UpsertConsolidatedComment(ctx, owner, repo, 1, "m", "b") },
		"events":   func() error { _, err := c.ListFeedbackEvents(ctx, owner, repo, 1, time.Time{}); return err },
		"merge":    func() error { _, err := c.SquashMerge(ctx, owner, repo, 1, "h"); return err },
		"ready":    func() error { return c.SetReady(ctx, owner, repo, 1, true) },
		"push":     func() error { return c.PushFastForward(ctx, owner, repo, branch, "", "", nil) },
	} {
		err := call()
		var ae *github.APIError
		if !errors.Is(err, github.ErrRemote) && !errors.Is(err, github.ErrPackInvalid) {
			t.Fatalf("%s: got %v", name, err)
		}
		if errors.As(err, &ae) && len(ae.Body) > 512 {
			t.Fatalf("%s: body not bounded", name)
		}
	}
	broken := &github.Client{App: app, APIBase: "http://127.0.0.1:1"}
	if _, _, err := broken.BranchHead(ctx, owner, repo, "main"); !errors.Is(err, github.ErrRemote) {
		t.Fatalf("transport failure: %v", err)
	}
	if _, err := (&github.Client{App: &github.App{}}).Issue(ctx, owner, repo, 1); !errors.Is(err, github.ErrInvalidApp) {
		t.Fatal("invalid app not surfaced")
	}
}

func TestInstallationTokenIsRenewedNearExpiry(t *testing.T) {
	// Arrange: tokens that expire in 90 seconds, so every call renews.
	g := newFakeGitHub(t)
	g.tokenExpiry = time.Now().Add(90 * time.Second)
	g.refs["main"] = "abc"
	c := g.client(t)

	// Act: two reads.
	for range 2 {
		if _, _, err := c.BranchHead(context.Background(), owner, repo, "main"); err != nil {
			t.Fatal(err)
		}
	}

	// Assert: two mints (the margin is two minutes); with an hour's
	// expiry one mint serves both.
	if g.mints != 2 {
		t.Fatalf("mints %d", g.mints)
	}
	g.tokenExpiry = time.Now().Add(time.Hour)
	for range 2 {
		if _, _, err := c.BranchHead(context.Background(), owner, repo, "main"); err != nil {
			t.Fatal(err)
		}
	}
	if g.mints != 3 {
		t.Fatalf("mints %d", g.mints)
	}
}

// TestClientAgainstRepository runs the read-only part of the adapter
// against a real repository when FACTORY_GITHUB_TEST_REPO (`owner/name`),
// FACTORY_GITHUB_APP_ID and FACTORY_GITHUB_APP_KEY_FILE are set; the
// repository must have the App installed. It never writes.
func TestClientAgainstRepository(t *testing.T) {
	target := os.Getenv("FACTORY_GITHUB_TEST_REPO")
	if target == "" {
		t.Skip("set FACTORY_GITHUB_TEST_REPO, FACTORY_GITHUB_APP_ID and FACTORY_GITHUB_APP_KEY_FILE to run the adapter against GitHub")
	}
	appID, err := strconv.ParseInt(os.Getenv("FACTORY_GITHUB_APP_ID"), 10, 64)
	if err != nil {
		t.Fatalf("FACTORY_GITHUB_APP_ID: %v", err)
	}
	key, err := os.ReadFile(os.Getenv("FACTORY_GITHUB_APP_KEY_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	o, r, _ := strings.Cut(target, "/")
	c := &github.Client{App: &github.App{ID: appID, KeySecret: "key", Secrets: github.FakeSecrets{"key": key}}}
	sha, err := c.DefaultBranchHead(context.Background(), o, r)
	if err != nil || len(sha) != 40 {
		t.Fatalf("default head %q %v", sha, err)
	}
	entries, err := c.Tree(context.Background(), o, r, sha)
	if err != nil || len(entries) == 0 {
		t.Fatalf("tree %d %v", len(entries), err)
	}
	t.Logf("%s@%s: %d entries", target, sha, len(entries))
}

func TestMalformedAnswersAreRemote(t *testing.T) {
	// Arrange: a server that authenticates but answers everything with
	// text that is not JSON.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7})
		case strings.HasPrefix(r.URL.Path, "/app/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_1", "expires_at": time.Now().Add(time.Hour)})
		default:
			_, _ = io.WriteString(w, "not json")
		}
	}))
	defer srv.Close()
	app := &github.App{ID: 42, KeySecret: keySecret, Secrets: github.FakeSecrets{keySecret: pkcs1PEM(testKey)}, APIBase: srv.URL}
	c := &github.Client{App: app, APIBase: srv.URL}
	ctx := context.Background()

	// Act / Assert.
	for name, call := range map[string]func() error{
		"branch":   func() error { _, _, err := c.BranchHead(ctx, owner, repo, "main"); return err },
		"comments": func() error { return c.UpsertConsolidatedComment(ctx, owner, repo, 1, "m", "b") },
		"checks":   func() error { _, err := c.CheckRun(ctx, owner, repo, "h", "ci", 1); return err },
		"find":     func() error { _, _, err := c.FindPullRequest(ctx, owner, repo, branch); return err },
	} {
		if err := call(); !errors.Is(err, github.ErrRemote) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// A mint that answers with text is ErrRemote too; an uninstalled
	// repository stops a push before any request.
	bm := &github.BranchMovedError{Branch: "b", Expected: "e", Observed: "o"}
	if !strings.Contains(bm.Error(), "expected \"e\" observed \"o\"") {
		t.Fatalf("message %q", bm.Error())
	}
	g := newFakeGitHub(t)
	g.installation = 0
	if err := g.client(t).PushFastForward(ctx, owner, repo, branch, "", "", nil); !errors.Is(err, github.ErrPackInvalid) {
		t.Fatalf("push without pack: %v", err)
	}
}

func TestPaginationNeverLeavesTheAPIBase(t *testing.T) {
	// Arrange: a two-page comment listing whose next link points at another
	// host, which records any request it receives (and its token).
	var leaked []string
	var mu sync.Mutex
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		leaked = append(leaked, r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(other.Close)
	g := newFakeGitHub(t)
	g.refs[branch] = "h1"
	g.pulls[1] = &fakePull{Number: 1, State: "open", Draft: true, Head: branch, Labels: map[string]bool{}}
	g.nextPull = 1
	g.pages = 1
	g.comments = []map[string]any{
		{"id": int64(1), "body": "c1", "user": map[string]any{"login": "op"}},
		{"id": int64(2), "body": "c2", "user": map[string]any{"login": "op"}},
	}
	c := g.client(t)

	// Act and assert: a foreign host, a foreign scheme and credentials in
	// the link are refused without a request.
	for _, base := range []string{other.URL, strings.Replace(g.srv.URL, "http://", "https://", 1), strings.Replace(g.srv.URL, "http://", "http://user:pw@", 1)} {
		g.nextBase = base
		if _, err := c.ListFeedbackEvents(context.Background(), owner, repo, 1, time.Time{}); !errors.Is(err, github.ErrRemote) {
			t.Fatalf("next on %s: %v", base, err)
		}
	}
	g.nextBase = ""
	mu.Lock()
	defer mu.Unlock()
	if len(leaked) != 0 {
		t.Fatalf("token sent to another host: %v", leaked)
	}
	// The base's own next link is followed.
	if events, err := c.ListFeedbackEvents(context.Background(), owner, repo, 1, time.Time{}); err != nil || len(events) < 2 {
		t.Fatalf("same-host pagination: %v %v", events, err)
	}
}

func TestClient_CheckAncestry(t *testing.T) {
	ctx := context.Background()
	g := newFakeGitHub(t)
	c := g.client(t)
	repo := "example-org/software-factory"
	ancestorSHA := "1111111111111111111111111111111111111111"
	desc := "3333333333333333333333333333333333333333"

	// Same commit
	ok, err := c.CheckAncestry(ctx, repo, ancestorSHA, ancestorSHA)
	if err != nil || !ok {
		t.Fatalf("CheckAncestry same = %v, %v; want true, nil", ok, err)
	}

	// Ahead (descendant)
	g.compares[ancestorSHA+"..."+desc] = map[string]any{"status": "ahead", "ahead_by": 5, "behind_by": 0}
	ok, err = c.CheckAncestry(ctx, repo, ancestorSHA, desc)
	if err != nil || !ok {
		t.Fatalf("CheckAncestry ahead = %v, %v; want true, nil", ok, err)
	}

	// Diverged (not a pure descendant)
	diverged := "4444444444444444444444444444444444444444"
	g.compares[ancestorSHA+"..."+diverged] = map[string]any{"status": "diverged", "ahead_by": 5, "behind_by": 2}
	ok, err = c.CheckAncestry(ctx, repo, ancestorSHA, diverged)
	if err != nil || ok {
		t.Fatalf("CheckAncestry diverged = %v, %v; want false, nil", ok, err)
	}

	// Behind (ancestor descends from descendant, not vice versa)
	behind := "2222222222222222222222222222222222222222"
	g.compares[ancestorSHA+"..."+behind] = map[string]any{"status": "behind", "ahead_by": 0, "behind_by": 3}
	ok, err = c.CheckAncestry(ctx, repo, ancestorSHA, behind)
	if err != nil || ok {
		t.Fatalf("CheckAncestry behind = %v, %v; want false, nil", ok, err)
	}
}

func TestClient_GetConfigHash(t *testing.T) {
	ctx := context.Background()
	g := newFakeGitHub(t)
	c := g.client(t)
	repo := "example-org/software-factory"
	commit := "3333333333333333333333333333333333333333"

	// Missing config
	_, err := c.GetConfigHash(ctx, repo, commit)
	if err == nil {
		t.Fatal("GetConfigHash missing config want error, got nil")
	}

	// Valid single config file (.pre-commit-config.yaml)
	content := []byte("repos: []\n")
	g.files[".pre-commit-config.yaml"] = content
	h := sha256.Sum256(content)
	wantHash := hex.EncodeToString(h[:])

	gotHash, err := c.GetConfigHash(ctx, repo, commit)
	if err != nil || gotHash != wantHash {
		t.Fatalf("GetConfigHash = %q, %v; want %q, nil", gotHash, err, wantHash)
	}

	// Multiple config files -> error
	g.files["prek.toml"] = []byte("[hooks]\n")
	_, err = c.GetConfigHash(ctx, repo, commit)
	if err == nil {
		t.Fatal("GetConfigHash multiple configs want error, got nil")
	}
}

func TestTokenScopedHelpersAndPaginationLimits(t *testing.T) {
	if got := github.EscapePath("a/b c/d"); got != "a/b%20c/d" {
		t.Fatalf("EscapePath = %q, want %q", got, "a/b%20c/d")
	}
	if !github.IsStatus(&github.APIError{Status: http.StatusNotFound}, http.StatusNotFound) ||
		github.IsStatus(&github.APIError{Status: http.StatusInternalServerError}, http.StatusNotFound) ||
		github.IsStatus(errors.New("plain"), http.StatusNotFound) {
		t.Fatal("IsStatus mismatch")
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/apps/test":
			_ = json.NewEncoder(w).Encode(map[string]any{"slug": "test"})
		case "/loop":
			w.Header().Set("Link", fmt.Sprintf(`<%s/loop?next=1>; rel="next"`, srv.URL))
			_, _ = w.Write([]byte("[]"))
		case "/badlink":
			w.Header().Set("Link", `<://bad>; rel="next"`)
			_, _ = w.Write([]byte("[]"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &github.Client{APIBase: srv.URL + "/"}
	ctx := context.Background()
	if err := c.GetJSON(ctx, "tok", "no-slash", nil); !errors.Is(err, github.ErrRemote) {
		t.Fatalf("GetJSON invalid path: %v", err)
	}
	if err := c.GetPages(ctx, "tok", "no-slash", nil); !errors.Is(err, github.ErrRemote) {
		t.Fatalf("GetPages invalid path: %v", err)
	}
	var out struct {
		Slug string `json:"slug"`
	}
	if err := c.GetJSON(ctx, "tok", "/apps/test", &out); err != nil || out.Slug != "test" {
		t.Fatalf("GetJSON = %+v, %v", out, err)
	}
	if err := c.GetJSON(ctx, "tok", "/missing", &out); !github.IsStatus(err, http.StatusNotFound) {
		t.Fatalf("expected 404 APIError, got %v", err)
	}
	pages := 0
	err := c.GetPages(ctx, "tok", "/loop", func([]byte) error { pages++; return nil })
	if !errors.Is(err, github.ErrRemote) || pages != 100 {
		t.Fatalf("GetPages cap: pages=%d err=%v", pages, err)
	}
	if err := c.GetPages(ctx, "tok", "/badlink", func([]byte) error { return nil }); !errors.Is(err, github.ErrRemote) {
		t.Fatalf("GetPages bad link: %v", err)
	}
	stopErr := errors.New("stop")
	if err := c.GetPages(ctx, "tok", "/loop", func([]byte) error { return stopErr }); !errors.Is(err, stopErr) {
		t.Fatalf("GetPages callback error: %v", err)
	}
}
