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

	"github.com/selamy-labs/software-factory-engine/internal/github"
)

const (
	evidenceMarker   = "<!-- story-evidence:v1 -->"
	reservationFence = 75 * time.Minute
)

var (
	evidenceMetaPattern = regexp.MustCompile(`<!-- story-evidence-meta:(.*?) -->`)
	workflowPathPattern = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9_.-]+\.ya?ml$`)
	terminalConclusions = map[string]bool{
		"success":         true,
		"failure":         true,
		"cancelled":       true,
		"timed_out":       true,
		"action_required": true,
		"neutral":         true,
		"skipped":         true,
		"stale":           true,
		"startup_failure": true,
	}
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
	now         func() time.Time
	log         *slog.Logger
}

type pollSummary struct {
	Targets    int `json:"targets"`
	Dispatched int `json:"dispatched"`
}

func (p poller) currentTime() time.Time {
	if p.now != nil {
		return p.now().UTC()
	}
	return time.Now().UTC()
}

func mix64(z uint64) uint64 {
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func seedForKey(base uint64, key string) uint64 {
	if base == 0 {
		return 0
	}
	h := base
	for i := 0; i < len(key); i++ {
		h = mix64(h ^ uint64(key[i]))
	}
	if h == 0 {
		return 1
	}
	return h
}

func permuteSlice[T any](items []T, seed uint64) []T {
	if len(items) <= 1 || seed == 0 {
		return items
	}
	out := slices.Clone(items)
	state := mix64(seed)
	for i := len(out) - 1; i > 0; i-- {
		state = mix64(state)
		j := int(state % uint64(i+1))
		out[i], out[j] = out[j], out[i]
	}
	return out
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
	seed := uint64(p.currentTime().Unix())
	var errs []error
	for _, item := range permuteSlice(targets, seed) {
		if summary.Dispatched >= p.maxDispatch {
			break
		}
		n, err := p.pollTarget(ctx, item.repo, item.target, p.maxDispatch-summary.Dispatched, seed)
		summary.Dispatched += n
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", item.repo, err))
		}
	}
	return summary, errors.Join(errs...)
}

func (p poller) pollTarget(ctx context.Context, repoFull string, t target, budget int, seed uint64) (int, error) {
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
	eligible := permuteSlice(filterAndSortPRs(prs, repoFull), seedForKey(seed, repoFull))
	dispatched := 0
	var errs []error
	for _, pr := range eligible {
		if dispatched >= budget {
			break
		}
		ok, err := p.maybeDispatchPR(ctx, gh, owner, repo, repoFull, t, pr, botID)
		if err != nil {
			p.logWarn("PR evaluation or dispatch failed", "repo", repoFull, "pr", pr.Number, "error", err.Error())
			errs = append(errs, fmt.Errorf("pr #%d: %w", pr.Number, err))
			continue
		}
		if ok {
			dispatched++
		}
	}
	return dispatched, errors.Join(errs...)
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
	if pr.State != "open" || pr.ID < 1 || pr.Number < 1 || !shaPattern.MatchString(pr.Head.SHA) {
		return false
	}
	if pr.Base.Repo.FullName != repoFull || pr.Base.Repo.ID <= 0 {
		return false
	}
	return pr.Head.Repo != nil && pr.Head.Repo.ID == pr.Base.Repo.ID
}

func (p poller) maybeDispatchPR(ctx context.Context, gh *ghClient, owner, repo, repoFull string, t target, pr pullRequest, botID int64) (bool, error) {
	run, cand, allSuccess, ok, err := evaluatePRCandidate(ctx, gh, owner, repo, repoFull, t, pr)
	if err != nil || !ok {
		return false, err
	}
	comments, err := gh.issueComments(ctx, owner, repo, pr.Number)
	if err != nil {
		return false, err
	}
	dispatch, err := shouldDispatchComment(comments, p.appID, botID, cand, allSuccess)
	if err != nil || !dispatch {
		return false, err
	}
	inFlight, err := p.isPublicationInFlight(ctx, gh, owner, repo, pr.Number)
	if err != nil || inFlight {
		return false, err
	}
	return p.dispatchRun(ctx, repoFull, pr.Number, run)
}

func evaluatePRCandidate(ctx context.Context, gh *ghClient, owner, repo, repoFull string, t target, pr pullRequest) (workflowRun, candidateObservation, bool, bool, error) {
	run, linked, ok, err := latestTerminalRun(ctx, gh, owner, repo, repoFull, t.WorkflowID, pr)
	if err != nil || !ok {
		return workflowRun{}, candidateObservation{}, false, false, err
	}
	pinOK, err := verifyWorkflowPin(ctx, gh, owner, repo, t, pr, run.Path)
	if err != nil || !pinOK {
		return workflowRun{}, candidateObservation{}, false, false, err
	}
	gates, gatesOK, gatesReady, err := verifyRequiredWorkflows(ctx, gh, owner, repo, repoFull, t.RequiredWorkflows, pr, linked.Base.SHA)
	if err != nil {
		return workflowRun{}, candidateObservation{}, false, false, err
	}
	if run.Conclusion == "success" && !gatesReady {
		return workflowRun{}, candidateObservation{}, false, false, nil
	}
	startedAt := run.RunStartedAt
	if startedAt.IsZero() {
		startedAt = run.CreatedAt
	}
	cand := candidateObservation{
		headSHA:      pr.Head.SHA,
		runStartedAt: startedAt,
		runID:        run.ID,
		runAttempt:   run.RunAttempt,
		gateVersions: gates,
	}
	return run, cand, run.Conclusion == "success" && gatesOK, true, nil
}

func (p poller) dispatchRun(ctx context.Context, repoFull string, prNumber int64, run workflowRun) (bool, error) {
	args := []string{
		repoFull,
		strconv.FormatInt(prNumber, 10),
		strconv.FormatInt(run.ID, 10),
		strconv.FormatInt(run.RunAttempt, 10),
	}
	op, err := p.runJob(ctx, p.jobName, args)
	if err != nil {
		return false, err
	}
	p.logInfo("dispatched recording-publisher", "repo", repoFull, "pr", prNumber, "run_id", run.ID, "run_attempt", run.RunAttempt, "operation", op)
	return true, nil
}

func (p poller) isPublicationInFlight(ctx context.Context, gh *ghClient, owner, repo string, prNumber int64) (bool, error) {
	commit, exists, err := gh.recordingRefCommit(ctx, owner, repo, prNumber)
	if err != nil || !exists {
		return false, err
	}
	const prefix = "Factory recording publication\n\n"
	if !strings.HasPrefix(commit.Message, prefix) {
		return false, errors.New("reserved recording ref contains an unknown commit")
	}
	var state struct {
		Phase string `json:"phase"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(commit.Message, prefix)), &state); err != nil {
		return false, fmt.Errorf("invalid recording reservation state: %w", err)
	}
	if state.Phase != "posting" || commit.Committer.Date.IsZero() {
		return false, nil
	}
	return p.currentTime().Sub(commit.Committer.Date.UTC()) <= reservationFence, nil
}

func latestTerminalRun(ctx context.Context, gh *ghClient, owner, repo, repoFull string, workflowID int64, pr pullRequest) (workflowRun, linkedPull, bool, error) {
	runs, err := gh.workflowRuns(ctx, owner, repo, workflowID, pr.Head.SHA)
	if err != nil {
		return workflowRun{}, linkedPull{}, false, err
	}
	best, linked, found := pickLatestRunForPR(runs, workflowID, repoFull, pr)
	if !found {
		return workflowRun{}, linkedPull{}, false, nil
	}
	if best.Status != "completed" || !terminalConclusions[best.Conclusion] || best.RunAttempt < 1 {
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
	if r.Event != "pull_request" || r.HeadSHA != pr.Head.SHA || r.WorkflowID != workflowID {
		return linkedPull{}, false
	}
	if r.Repository.FullName != repoFull || pr.Base.Repo.ID <= 0 || r.HeadRepository.ID != pr.Base.Repo.ID {
		return linkedPull{}, false
	}
	return findLinkedPR(r.PullRequests, pr)
}

func findLinkedPR(links []linkedPull, pr pullRequest) (linkedPull, bool) {
	var matched linkedPull
	count := 0
	for _, link := range links {
		if link.Number != pr.Number || link.ID <= 0 || link.ID != pr.ID {
			continue
		}
		matched = link
		count++
	}
	return matched, count == 1
}

func workflowBlobForRef(ctx context.Context, gh *ghClient, owner, repo, path, ref string) (string, bool, error) {
	sha, err := gh.workflowBlobSHA(ctx, owner, repo, path, ref)
	if err == nil {
		return sha, true, nil
	}
	if github.IsStatus(err, http.StatusNotFound) {
		return "", false, nil
	}
	return "", false, err
}

func expectedWorkflowBlob(ctx context.Context, gh *ghClient, owner, repo string, t target, pr pullRequest, path string) (string, bool, error) {
	if t.WorkflowBlobSHA != "" {
		return t.WorkflowBlobSHA, true, nil
	}
	if pr.Base.Repo.DefaultBranch == "" {
		return "", false, nil
	}
	return workflowBlobForRef(ctx, gh, owner, repo, path, pr.Base.Repo.DefaultBranch)
}

func verifyWorkflowPin(ctx context.Context, gh *ghClient, owner, repo string, t target, pr pullRequest, path string) (bool, error) {
	if !workflowPathPattern.MatchString(path) || !shaPattern.MatchString(pr.MergeCommitSHA) {
		return false, nil
	}
	expected, ok, err := expectedWorkflowBlob(ctx, gh, owner, repo, t, pr, path)
	if err != nil || !ok {
		return false, err
	}
	actual, ok, err := workflowBlobForRef(ctx, gh, owner, repo, path, pr.MergeCommitSHA)
	if err != nil || !ok {
		return false, err
	}
	return actual == expected, nil
}

func verifyRequiredWorkflows(ctx context.Context, gh *ghClient, owner, repo, repoFull string, required []int64, pr pullRequest, baseSHA string) (map[string][2]int64, bool, bool, error) {
	if len(required) == 0 {
		return nil, true, true, nil
	}
	versions := make(map[string][2]int64, len(required))
	allSuccess := true
	for _, wfID := range required {
		run, linked, ok, err := latestTerminalRun(ctx, gh, owner, repo, repoFull, wfID, pr)
		if err != nil || !ok {
			return nil, false, false, err
		}
		if baseSHA != "" && linked.Base.SHA != "" && linked.Base.SHA != baseSHA {
			return nil, false, false, nil
		}
		versions[strconv.FormatInt(wfID, 10)] = [2]int64{run.ID, run.RunAttempt}
		if run.Conclusion != "success" {
			allSuccess = false
		}
	}
	return versions, allSuccess, true, nil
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

func shouldDispatchComment(comments []issueComment, appID, botUserID int64, cand candidateObservation, allSuccess bool) (bool, error) {
	var owned []issueComment
	for _, c := range comments {
		if commentOwnedByApp(c, appID, botUserID) && strings.Contains(c.Body, evidenceMarker) {
			owned = append(owned, c)
		}
	}
	if len(owned) == 0 {
		return allSuccess, nil
	}
	if len(owned) > 1 {
		return false, errors.New("multiple Factory App recording comments")
	}
	prior, ok := parseCommentMeta(owned[0].Body)
	if !ok {
		return false, errors.New("malformed Factory App recording comment metadata")
	}
	return observationAdvances(cand, prior), nil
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
	if cand.runID == prior.runID {
		if cand.runAttempt != prior.runAttempt {
			return cand.runAttempt > prior.runAttempt
		}
		return gateVersionsAdvance(cand.gateVersions, prior.gateVersions)
	}
	return differentRunAdvances(cand, prior)
}

func differentRunAdvances(cand candidateObservation, prior parsedMeta) bool {
	if !cand.runStartedAt.IsZero() && !prior.runStartedAt.IsZero() {
		if !cand.runStartedAt.Equal(prior.runStartedAt) {
			return cand.runStartedAt.After(prior.runStartedAt)
		}
	} else if cand.headSHA != prior.prHeadSHA {
		return true
	}
	return cand.runID > prior.runID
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
