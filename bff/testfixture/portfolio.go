package main

import (
	"github.com/selamy-labs/software-factory-engine/internal/board"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/protobuf/proto"
)

func sceneProjects(scene string) []*factoryv1.BoardProject {
	if scene != "hosted-story-portfolio" {
		return nil
	}
	return sanitizeProjects([]*factoryv1.BoardProject{samplePortfolioProject()})
}

func samplePortfolioProject() *factoryv1.BoardProject {
	return &factoryv1.BoardProject{
		Key:     "fictional/project",
		Title:   "fictional/project — Sample Delivery Portfolio",
		Summary: "Credentialless synthetic project proving epic, story, task, ordered PR stack, and proof inspection via Connect BFF.",
		Url:     "https://github.com/fictional/project/issues/2",
		Epics:   []*factoryv1.BoardEpic{sampleOutcomeEpic()},
	}
}

func sampleOutcomeEpic() *factoryv1.BoardEpic {
	return &factoryv1.BoardEpic{
		Key:     "epic/2",
		Title:   "Outcome Epic #2: Verify software delivery from issue to proof",
		Outcome: "Maintainers inspect story acceptance tests, tasks, ordered PRs, and proof without private credentials.",
		Status:  "In progress — 1 story in review, 2 stories queued (missing stack/proof & stale receipt)",
		Url:     "https://github.com/fictional/project/issues/2",
		Stories: []*factoryv1.BoardStory{sampleInspectedStory(), sampleQueuedStory(), sampleStaleProofStory()},
	}
}

func sampleInspectedStory() *factoryv1.BoardStory {
	return &factoryv1.BoardStory{
		Key:            "story/3",
		Title:          "Story #3: Inspect sample story tasks, PR order, and proof",
		Status:         "Review / CI — PR #204 green; planned layer 2 queued behind layer 1",
		Owner:          "selamy-labs-bot",
		AcceptanceTest: "Exercise Connect BFF acceptance: open project, expand epic, verify story tasks, owner, dependencies, next action, ordered PRs, and proof.",
		NextAction:     "Merge PR #204 and open planned PR layer engine-inspect-synthetic-story/2",
		Url:            "https://github.com/fictional/project/issues/3",
		Dependencies:   []string{"Epic #2 outcome contract", "Pinned base commit a1b2c3d4"},
		Tasks: []*factoryv1.BoardTask{
			{
				Key:              "task/4-1",
				Title:            "Task #4a: Add synthetic epic, story, task, and stack fixture",
				Owner:            "selamy-labs-bot",
				Status:           "In review — PR #204",
				NextAction:       "Keep Connect BFF fixture green in CI",
				PullRequestLayer: "1 · engine-inspect-synthetic-story/1 (PR #204)",
				Url:              "https://github.com/fictional/project/issues/4",
				Dependencies:     []string{"Epic #2"},
			},
			{
				Key:              "task/4-2",
				Title:            "Task #4b: Exercise Connect BFF acceptance in hosted CI",
				Owner:            "lane-hosted-ci",
				Status:           "Planned — layer 2",
				NextAction:       "Attach hosted CI run, MP4, GIF, and Bright Ratio receipt",
				PullRequestLayer: "2 · engine-inspect-synthetic-story/2 (planned)",
				Url:              "https://github.com/fictional/project/issues/4",
				Dependencies:     []string{"Task #4a (PR #204)"},
			},
		},
		PullRequests: []*factoryv1.BoardPullRequest{
			{
				Order:             1,
				Layer:             "engine-inspect-synthetic-story/1",
				Title:             "PR #204: Synthetic epic, story, task, and stack Connect BFF fixture",
				Status:            "existing · open · checks green",
				PullRequestNumber: 204,
				HeadSha:           testCommitSHA,
				Url:               "https://github.com/fictional/project/pull/204",
			},
			{
				Order:        2,
				Layer:        "engine-inspect-synthetic-story/2",
				Title:        "Planned PR: Attach hosted CI walkthrough proof for Story #3",
				Status:       "planned · waiting on layer 1",
				Dependencies: []string{"engine-inspect-synthetic-story/1"},
			},
		},
		Proof: &factoryv1.BoardProof{
			ExpectedHeadSha: testCommitSHA,
			TestedRevision:  testCommitSHA,
			Stale:           false,
			Status:          "Current — verified on head a1b2c3d4",
			CiRun:           "https://github.com/fictional/project/actions/runs/461034871",
			Mp4Artifact:     "hosted-16-synthetic-story-inspection.mp4",
			GifArtifact:     "hosted-16-synthetic-story-inspection.gif",
			BrightRatio:     "0.9240 (32 frames)",
		},
	}
}

func sampleQueuedStory() *factoryv1.BoardStory {
	return &factoryv1.BoardStory{
		Key:            "story/105",
		Title:          "Story #105: Queued story missing PR stack and proof",
		Status:         "Queued — missing stack & missing proof",
		Owner:          "unassigned",
		AcceptanceTest: "Queued story identifies missing PR stack and states what proof is still needed.",
		NextAction:     "Create PR stack and run credentialless hosted CI to attach proof",
		Url:            "https://github.com/fictional/project/issues/105",
		Queued:         true,
		Dependencies:   []string{"Story #3 synthetic portfolio fixture"},
		Tasks: []*factoryv1.BoardTask{
			{
				Key:              "task/106",
				Title:            "Task #106: Open planned stack and attach initial proof",
				Owner:            "unassigned",
				Status:           "Queued — missing PR stack",
				NextAction:       "Assign owner, open layer 1 PR, and attach hosted CI proof",
				PullRequestLayer: "Missing stack (no PR layer opened)",
				Url:              "https://github.com/fictional/project/issues/106",
				Dependencies:     []string{"Story #3 (PR #204)"},
			},
		},
		StillNeeded: []string{
			"Missing stack: no planned or existing PR layers linked to this story",
			"Missing proof: hosted CI run, MP4, GIF, and Bright Ratio still needed",
		},
	}
}

func sampleStaleProofStory() *factoryv1.BoardStory {
	const currentHead = "b2c3d4e5f60718293a4b5c6d7e8f901234567890"
	const staleHead = "0000111122223333444455556666777788889999"
	return &factoryv1.BoardStory{
		Key:            "story/107",
		Title:          "Story #107: Queued story with stale old-head proof receipt",
		Status:         "Queued — stale old-head proof",
		Owner:          "lane-stale-check",
		AcceptanceTest: "Verify that an old-head receipt is visibly stale and states current-head proof needed.",
		NextAction:     "Re-run credentialless hosted CI on current head b2c3d4e5",
		Url:            "https://github.com/fictional/project/issues/107",
		Queued:         true,
		Dependencies:   []string{"Story #3 synthetic portfolio fixture"},
		Tasks: []*factoryv1.BoardTask{
			{
				Key:              "task/108",
				Title:            "Task #108: Refresh old-head receipt after rebase",
				Owner:            "lane-stale-check",
				Status:           "Waiting — proof stale against current head",
				NextAction:       "Capture fresh CI run, MP4, GIF, and Bright Ratio for b2c3d4e5",
				PullRequestLayer: "1 · engine-stale-proof/1 (PR #208)",
				Url:              "https://github.com/fictional/project/issues/108",
				Dependencies:     []string{"Story #3 (PR #204)"},
			},
		},
		PullRequests: []*factoryv1.BoardPullRequest{
			{
				Order:             1,
				Layer:             "engine-stale-proof/1",
				Title:             "PR #208: Rebased story branch awaiting fresh proof",
				Status:            "existing · open · proof stale",
				PullRequestNumber: 208,
				HeadSha:           currentHead,
				Url:               "https://github.com/fictional/project/pull/208",
			},
		},
		Proof: &factoryv1.BoardProof{
			ExpectedHeadSha: currentHead,
			TestedRevision:  staleHead,
			Stale:           true,
			Status:          "STALE — receipt bound to old head 00001111 (current head b2c3d4e5)",
			CiRun:           "https://github.com/fictional/project/actions/runs/460000001",
			Mp4Artifact:     "old-head-story-107.mp4",
			GifArtifact:     "old-head-story-107.gif",
			BrightRatio:     "0.8420 (24 frames)",
		},
		StillNeeded: []string{
			"Stale proof receipt: old-head receipt 00001111 does not match current head b2c3d4e5",
			"Fresh proof still needed: hosted CI run, MP4, GIF, and Bright Ratio for head b2c3d4e5",
		},
	}
}

func attachSceneProjects(view *factoryv1.BoardView, projects []*factoryv1.BoardProject) {
	if view == nil || len(projects) == 0 {
		return
	}
	view.Projects = cloneProjects(projects)
}

func cloneProjects(projects []*factoryv1.BoardProject) []*factoryv1.BoardProject {
	out := make([]*factoryv1.BoardProject, 0, len(projects))
	for _, project := range projects {
		out = append(out, proto.Clone(project).(*factoryv1.BoardProject))
	}
	return out
}

func sanitizeProjects(projects []*factoryv1.BoardProject) []*factoryv1.BoardProject {
	out := make([]*factoryv1.BoardProject, 0, len(projects))
	for _, p := range projects {
		cp := proto.Clone(p).(*factoryv1.BoardProject)
		repo := cp.GetKey()
		cp.Url = board.SafeLink(cp.GetUrl(), repo)
		for _, epic := range cp.GetEpics() {
			sanitizeEpic(epic, repo)
		}
		out = append(out, cp)
	}
	return out
}

func sanitizeEpic(epic *factoryv1.BoardEpic, repo string) {
	epic.Url = board.SafeLink(epic.GetUrl(), repo)
	for _, story := range epic.GetStories() {
		sanitizeStory(story, repo)
	}
}

func sanitizeStory(story *factoryv1.BoardStory, repo string) {
	story.Url = board.SafeLink(story.GetUrl(), repo)
	for _, task := range story.GetTasks() {
		task.Url = board.SafeLink(task.GetUrl(), repo)
	}
	for _, pr := range story.GetPullRequests() {
		pr.Url = board.SafeLink(pr.GetUrl(), repo)
	}
	sanitizeProof(story.GetProof(), repo)
}

func sanitizeProof(proof *factoryv1.BoardProof, repo string) {
	if proof == nil {
		return
	}
	if proof.GetCiRun() != "" {
		proof.CiRun = board.SafeLink(proof.GetCiRun(), repo)
	}
	if proof.GetTestedRevision() != "" && proof.GetExpectedHeadSha() != "" && proof.GetTestedRevision() != proof.GetExpectedHeadSha() {
		proof.Stale = true
	}
}
