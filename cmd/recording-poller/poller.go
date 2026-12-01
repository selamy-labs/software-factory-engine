package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const evidenceMarker = "<!-- story-evidence:v1 -->"

var (
	evidenceMetaPattern = regexp.MustCompile(`<!-- story-evidence-meta:(.*?) -->`)
	workflowPathPattern = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9_.-]+\.ya?ml$`)
)

type poller struct {
	policyPath  string
	apiBase     string
	httpClient  *http.Client
	appID       int64
	jobName     string
	maxDispatch int
	mint        func(context.Context, string, string) (string, error)
	runJob      func(context.Context, string, []string) (string, error)
	log         *slog.Logger
}

type pollSummary struct {
	Targets    int `json:"targets"`
	Dispatched int `json:"dispatched"`
}

func (p poller) poll(ctx context.Context) (pollSummary, error) {
	raw, err := os.ReadFile(p.policyPath)
	if err != nil {
		return pollSummary{}, fmt.Errorf("read mounted target policy: %w", err)
	}
	targets, err := parseTargets(raw)
	if err != nil {
		return pollSummary{}, err
	}
	summary := pollSummary{Targets: len(targets)}
	var errs []error
	for _, item := range targets {
		if summary.Dispatched >= p.maxDispatch {
			break
		}
		n, err := p.pollTarget(ctx, item.repo, item.target, p.maxDispatch-summary.Dispatched)
		summary.Dispatched += n
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", item.repo, err))
		}
	}
	return summary, errors.Join(errs...)
}

func (p poller) pollTarget(ctx context.Context, repoFull string, t target, budget int) (int, error) {
	owner, repo, _ := strings.Cut(repoFull, "/")
	token, err := p.mint(ctx, owner, repo)
	if err != nil {
		return 0, errors.New("could not mint scoped recording poller token for configured repository")
	}
	gh := newGHClient(p.apiBase, p.httpClient, token)
	botID, err := gh.verifyBotUserID(ctx, t.AppSlug, p.appID)
	if err != nil {
		return 0, err
	}
	prs, err := gh.openPullRequests(ctx, owner, repo)
	if err != nil {
		return 0, err
	}
	eligible := filterAndSortPRs(prs, repoFull)
	dispatched := 0
	for _, pr := range eligible {
		if dispatched >= budget {
			break
		}
		ok, err := p.maybeDispatchPR(ctx, gh, owner, repo, repoFull, t, pr, botID)
		if err != nil {
			p.logWarn("skipping PR due to evaluation error", "repo", repoFull, "pr", pr.Number, "error", err.Error())
			continue
		}
		if ok {
			dispatched++
		}
	}
	return dispatched, nil
}

func (p poller) logWarn(msg string, args ...any) {
	if p.log != nil {
		p.log.Warn(msg, args...)
	}
}

func (p poller) logInfo(msg string, args ...any) {
	if p.log != nil {
		p.log.Info(msg, args...)
	}
}

func filterAndSortPRs(prs []pullRequest, repoFull string) []pullRequest {
	out := make([]pullRequest, 0, len(prs))
	for _, pr := range prs {
		if isEligiblePR(pr, repoFull) {
			out = append(out, pr)
		}
	}
	slices.SortFunc(out, func(a, b pullRequest) int {
		return cmp.Compare(a.Number, b.Number)
	})
	return out
}

func isEligiblePR(pr pullRequest, repoFull string) bool {
	if pr.State != "open" || pr.Number < 1 || !shaPattern.MatchString(pr.Head.SHA) {
		return false
	}
	if pr.Base.Repo.FullName != "" && pr.Base.Repo.FullName != repoFull {
		return false
	}
	return pr.Base.Repo.ID == 0 || (pr.Head.Repo != nil && pr.Head.Repo.ID == pr.Base.Repo.ID)
}

func (p poller) maybeDispatchPR(ctx context.Context, gh *ghClient, owner, repo, repoFull string, t target, pr pullRequest, botID int64) (bool, error) {
	run, linked, ok, err := latestSuccessRun(ctx, gh, owner, repo, repoFull, t.WorkflowID, pr)
	if err != nil || !ok {
		return false, err
	}
	if !verifyWorkflowPin(ctx, gh, owner, repo, t, pr, run.Path) {
		return false, nil
	}
	gates, ok, err := verifyRequiredWorkflows(ctx, gh, owner, repo, repoFull, t.RequiredWorkflows, pr, linked.Base.SHA)
	if err != nil || !ok {
		return false, err
	}
	comments, err := gh.issueComments(ctx, owner, repo, pr.Number)
	if err != nil {
		return false, err
	}
	cand := candidateObservation{
		headSHA:      pr.Head.SHA,
		runStartedAt: run.CreatedAt,
		runID:        run.ID,
		runAttempt:   run.RunAttempt,
		gateVersions: gates,
	}
	if !shouldDispatchComment(comments, p.appID, botID, cand) {
		return false, nil
	}
	args := []string{
		repoFull,
		strconv.FormatInt(pr.Number, 10),
		strconv.FormatInt(run.ID, 10),
		strconv.FormatInt(run.RunAttempt, 10),
	}
	op, err := p.runJob(ctx, p.jobName, args)
	if err != nil {
		return false, err
	}
	p.logInfo("dispatched recording-publisher", "repo", repoFull, "pr", pr.Number, "run_id", run.ID, "run_attempt", run.RunAttempt, "operation", op)
	return true, nil
}

func latestSuccessRun(ctx context.Context, gh *ghClient, owner, repo, repoFull string, workflowID int64, pr pullRequest) (workflowRun, linkedPull, bool, error) {
	runs, err := gh.workflowRuns(ctx, owner, repo, workflowID, pr.Head.SHA)
	if err != nil {
		return workflowRun{}, linkedPull{}, false, err
	}
	best, linked, found := pickLatestRunForPR(runs, workflowID, repoFull, pr)
	if !found {
		return workflowRun{}, linkedPull{}, false, nil
	}
	if best.Status != "completed" || best.Conclusion != "success" || best.RunAttempt < 1 {
		return workflowRun{}, linkedPull{}, false, nil
	}
	return best, linked, true, nil
}

func pickLatestRunForPR(runs []workflowRun, workflowID int64, repoFull string, pr pullRequest) (workflowRun, linkedPull, bool) {
	var best workflowRun
	var bestLinked linkedPull
	found := false
	for _, r := range runs {
		linked, ok := runMatchesPR(r, workflowID, repoFull, pr)
		if !ok {
			continue
		}
		if !found || isNewerRun(r, best) {
			best = r
			bestLinked = linked
			found = true
		}
	}
	return best, bestLinked, found
}

func isNewerRun(candidate, current workflowRun) bool {
	if !candidate.CreatedAt.Equal(current.CreatedAt) {
		return candidate.CreatedAt.After(current.CreatedAt)
	}
	return candidate.ID > current.ID
}

func runMatchesPR(r workflowRun, workflowID int64, repoFull string, pr pullRequest) (linkedPull, bool) {
	if r.Event != "pull_request" || r.HeadSHA != pr.Head.SHA {
		return linkedPull{}, false
	}
	if r.WorkflowID != 0 && r.WorkflowID != workflowID {
		return linkedPull{}, false
	}
	if r.Repository.FullName != "" && r.Repository.FullName != repoFull {
		return linkedPull{}, false
	}
	if pr.Base.Repo.ID != 0 && r.HeadRepository.ID != 0 && r.HeadRepository.ID != pr.Base.Repo.ID {
		return linkedPull{}, false
	}
	return findLinkedPR(r.PullRequests, pr)
}

func findLinkedPR(links []linkedPull, pr pullRequest) (linkedPull, bool) {
	var matched linkedPull
	count := 0
	for _, link := range links {
		if link.Number != pr.Number {
			continue
		}
		if pr.ID != 0 && link.ID != 0 && link.ID != pr.ID {
			continue
		}
		matched = link
		count++
	}
	return matched, count == 1
}

func verifyWorkflowPin(ctx context.Context, gh *ghClient, owner, repo string, t target, pr pullRequest, path string) bool {
	if !workflowPathPattern.MatchString(path) || !shaPattern.MatchString(pr.MergeCommitSHA) {
		return false
	}
	expected := t.WorkflowBlobSHA
	if expected == "" {
		if pr.Base.Repo.DefaultBranch == "" {
			return false
		}
		var err error
		expected, err = gh.workflowBlobSHA(ctx, owner, repo, path, pr.Base.Repo.DefaultBranch)
		if err != nil {
			return false
		}
	}
	actual, err := gh.workflowBlobSHA(ctx, owner, repo, path, pr.MergeCommitSHA)
	return err == nil && actual == expected
}

func verifyRequiredWorkflows(ctx context.Context, gh *ghClient, owner, repo, repoFull string, required []int64, pr pullRequest, baseSHA string) (map[string][2]int64, bool, error) {
	if len(required) == 0 {
		return nil, true, nil
	}
	versions := make(map[string][2]int64, len(required))
	for _, wfID := range required {
		run, linked, ok, err := latestSuccessRun(ctx, gh, owner, repo, repoFull, wfID, pr)
		if err != nil || !ok {
			return nil, false, err
		}
		if baseSHA != "" && linked.Base.SHA != "" && linked.Base.SHA != baseSHA {
			return nil, false, nil
		}
		versions[strconv.FormatInt(wfID, 10)] = [2]int64{run.ID, run.RunAttempt}
	}
	return versions, true, nil
}

type candidateObservation struct {
	headSHA      string
	runStartedAt time.Time
	runID        int64
	runAttempt   int64
	gateVersions map[string][2]int64
}

type parsedMeta struct {
	prHeadSHA    string
	runStartedAt time.Time
	runID        int64
	runAttempt   int64
	gateVersions map[string][2]int64
}

func commentOwnedByApp(c issueComment, appID, botUserID int64) bool {
	if c.User.Type != "Bot" || c.User.ID != botUserID {
		return false
	}
	if c.PerformedViaGitHubApp != nil {
		return c.PerformedViaGitHubApp.ID == appID
	}
	return true
}

func shouldDispatchComment(comments []issueComment, appID, botUserID int64, cand candidateObservation) bool {
	var owned []issueComment
	for _, c := range comments {
		if commentOwnedByApp(c, appID, botUserID) && strings.Contains(c.Body, evidenceMarker) {
			owned = append(owned, c)
		}
	}
	if len(owned) == 0 {
		return true
	}
	if len(owned) > 1 {
		return false
	}
	prior, ok := parseCommentMeta(owned[0].Body)
	if !ok {
		return false
	}
	return observationAdvances(cand, prior)
}

func parseCommentMeta(body string) (parsedMeta, bool) {
	matches := evidenceMetaPattern.FindAllStringSubmatch(body, -1)
	if strings.Count(body, evidenceMarker) != 1 || len(matches) != 1 {
		return parsedMeta{}, false
	}
	var raw struct {
		PRHeadSHA    string              `json:"pr_head_sha"`
		RunStartedAt string              `json:"run_started_at"`
		RunID        json.RawMessage     `json:"run_id"`
		RunAttempt   int64               `json:"run_attempt"`
		GateVersions map[string][2]int64 `json:"gate_versions"`
	}
	if err := json.Unmarshal([]byte(matches[0][1]), &raw); err != nil {
		return parsedMeta{}, false
	}
	runID, ok := parseMetaRunID(raw.RunID)
	if !ok || !shaPattern.MatchString(raw.PRHeadSHA) || raw.RunAttempt < 1 {
		return parsedMeta{}, false
	}
	var started time.Time
	if raw.RunStartedAt != "" {
		t, err := time.Parse(time.RFC3339Nano, raw.RunStartedAt)
		if err != nil {
			return parsedMeta{}, false
		}
		started = t.UTC()
	}
	return parsedMeta{
		prHeadSHA:    raw.PRHeadSHA,
		runStartedAt: started,
		runID:        runID,
		runAttempt:   raw.RunAttempt,
		gateVersions: raw.GateVersions,
	}, true
}

func parseMetaRunID(raw json.RawMessage) (int64, bool) {
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil {
		n, err := strconv.ParseInt(asStr, 10, 64)
		return n, err == nil && n > 0
	}
	var asNum int64
	if err := json.Unmarshal(raw, &asNum); err == nil {
		return asNum, asNum > 0
	}
	return 0, false
}

func observationAdvances(cand candidateObservation, prior parsedMeta) bool {
	if !cand.runStartedAt.IsZero() && !prior.runStartedAt.IsZero() {
		if !cand.runStartedAt.Equal(prior.runStartedAt) {
			return cand.runStartedAt.After(prior.runStartedAt)
		}
	} else if cand.headSHA != prior.prHeadSHA {
		return true
	}
	if cand.runID != prior.runID {
		return cand.runID > prior.runID
	}
	if cand.runAttempt != prior.runAttempt {
		return cand.runAttempt > prior.runAttempt
	}
	return gateVersionsAdvance(cand.gateVersions, prior.gateVersions)
}

func gateVersionsAdvance(cand, prior map[string][2]int64) bool {
	if len(cand) != len(prior) {
		return false
	}
	advanced := false
	for key, pair := range cand {
		prev, ok := prior[key]
		if !ok || pair[0] < prev[0] || (pair[0] == prev[0] && pair[1] < prev[1]) {
			return false
		}
		if pair != prev {
			advanced = true
		}
	}
	return advanced
}
