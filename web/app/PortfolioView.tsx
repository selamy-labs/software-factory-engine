import { useState } from "react";
import type {
  BoardEpic,
  BoardProject,
  BoardProof,
  BoardPullRequest,
  BoardStory,
  BoardTask,
} from "../../proto/selamy/factory/v1/board_service_pb.js";

function ExternalTitle({ title, url }: { title: string; url: string }) {
  if (!url) return <span>{title}</span>;
  return (
    <a href={url} rel="noreferrer">
      {title}
    </a>
  );
}

function TaskRow({ task }: { task: BoardTask }) {
  return (
    <li className="task-item">
      <div className="task-header">
        <strong>
          <ExternalTitle title={task.title} url={task.url} />
        </strong>
        <span className="pill">{task.status}</span>
      </div>
      <p className="detail-meta">
        Owner: {task.owner || "unassigned"} · PR layer:{" "}
        {task.pullRequestLayer || "unassigned"}
      </p>
      <p className="detail-meta">
        Dependencies:{" "}
        {task.dependencies.length > 0 ? task.dependencies.join(", ") : "None"}
      </p>
      <p className="detail-meta">Next action: {task.nextAction}</p>
    </li>
  );
}

function PullRequestRow({ pr }: { pr: BoardPullRequest }) {
  const head = pr.headSha ? pr.headSha.slice(0, 8) : "unassigned";
  return (
    <li className="pr-item">
      <div className="task-header">
        <strong>
          #{pr.order} · {pr.layer} ·{" "}
          <ExternalTitle title={pr.title} url={pr.url} />
        </strong>
        <span className="pill">{pr.status}</span>
      </div>
      <p className="detail-meta">
        Head: {head} · Depends on:{" "}
        {pr.dependencies.length > 0 ? pr.dependencies.join(", ") : "Base"}
      </p>
    </li>
  );
}

function ProofPanel({ proof }: { proof: BoardProof | undefined }) {
  if (!proof) {
    return (
      <div className="proof-card proof-missing">
        <p>
          <strong>Missing proof</strong> — no CI run, MP4, GIF, or Bright Ratio
          recorded.
        </p>
      </div>
    );
  }
  return (
    <div
      className={
        proof.stale ? "proof-card proof-stale" : "proof-card proof-current"
      }
    >
      <div className="task-header">
        <strong>{proof.status}</strong>
        {proof.stale && <span className="stale-badge">STALE RECEIPT</span>}
      </div>
      <p className="detail-meta">
        Tested revision: <code>{proof.testedRevision}</code> · Expected head:{" "}
        <code>{proof.expectedHeadSha}</code>
      </p>
      <p className="detail-meta">
        CI run: <ExternalTitle title={proof.ciRun || "None"} url={proof.ciRun} />{" "}
        · MP4: <code>{proof.mp4Artifact}</code> · GIF:{" "}
        <code>{proof.gifArtifact}</code> · Bright Ratio:{" "}
        <code>{proof.brightRatio}</code>
      </p>
    </div>
  );
}

function StoryDetail({ story }: { story: BoardStory }) {
  return (
    <article className="story-detail" aria-label={story.title}>
      <header className="story-header">
        <div>
          <h4>
            <ExternalTitle title={story.title} url={story.url} />
          </h4>
          <p className="detail-meta">{story.status}</p>
        </div>
        {story.queued && <span className="pill pill-queued">Queued</span>}
      </header>
      <dl className="story-meta-grid">
        <div>
          <dt>Owner</dt>
          <dd>{story.owner || "unassigned"}</dd>
        </div>
        <div>
          <dt>Dependencies</dt>
          <dd>
            {story.dependencies.length > 0
              ? story.dependencies.join(", ")
              : "None"}
          </dd>
        </div>
        <div>
          <dt>Next action</dt>
          <dd>{story.nextAction}</dd>
        </div>
        <div>
          <dt>Acceptance test</dt>
          <dd>{story.acceptanceTest}</dd>
        </div>
      </dl>
      {story.stillNeeded.length > 0 && (
        <div
          className="still-needed"
          role="region"
          aria-label="What is still needed"
        >
          <h5>Still needed</h5>
          <ul>
            {story.stillNeeded.map((item) => (
              <li key={item}>{item}</li>
            ))}
          </ul>
        </div>
      )}
      <div className="story-columns">
        <section>
          <h5>Tasks ({story.tasks.length})</h5>
          <ul className="detail-list">
            {story.tasks.map((task) => (
              <TaskRow key={task.key} task={task} />
            ))}
          </ul>
        </section>
        <section>
          <h5>PR stack order ({story.pullRequests.length})</h5>
          {story.pullRequests.length === 0 ? (
            <p className="missing-evidence">
              Missing PR stack — no planned or existing PR layers linked.
            </p>
          ) : (
            <ol className="detail-list">
              {story.pullRequests.map((pr) => (
                <PullRequestRow key={`${pr.order}-${pr.layer}`} pr={pr} />
              ))}
            </ol>
          )}
        </section>
      </div>
      <section>
        <h5>Proof</h5>
        <ProofPanel proof={story.proof} />
      </section>
    </article>
  );
}

function EpicCard({
  epic,
  expanded,
  selectedStoryKey,
  onToggleEpic,
  onSelectStory,
}: {
  epic: BoardEpic;
  expanded: boolean;
  selectedStoryKey: string;
  onToggleEpic: () => void;
  onSelectStory: (storyKey: string) => void;
}) {
  const selectedStory = epic.stories.find((s) => s.key === selectedStoryKey);
  return (
    <div className="epic-card">
      <div className="epic-header">
        <div>
          <h3>
            <ExternalTitle title={epic.title} url={epic.url} />
          </h3>
          <p className="detail-meta">{epic.outcome}</p>
          <p className="detail-meta">{epic.status}</p>
        </div>
        <button
          type="button"
          className="quiet-button"
          aria-expanded={expanded}
          onClick={onToggleEpic}
        >
          {expanded ? "Collapse epic" : "Expand epic"}
        </button>
      </div>
      {expanded && (
        <div className="epic-body">
          <div className="story-tabs" role="list" aria-label="Epic stories">
            {epic.stories.map((story) => (
              <button
                key={story.key}
                type="button"
                className={
                  selectedStoryKey === story.key
                    ? "story-tab story-tab-active"
                    : "story-tab"
                }
                aria-pressed={selectedStoryKey === story.key}
                onClick={() => onSelectStory(story.key)}
              >
                <span>{story.title}</span>
                <span className="story-tab-meta">
                  {story.status} · Owner: {story.owner || "unassigned"}
                </span>
              </button>
            ))}
          </div>
          {selectedStory && <StoryDetail story={selectedStory} />}
        </div>
      )}
    </div>
  );
}

function ProjectCard({ project }: { project: BoardProject }) {
  const [openProject, setOpenProject] = useState(false);
  const [expandedEpicKey, setExpandedEpicKey] = useState("");
  const [selectedStoryKey, setSelectedStoryKey] = useState("");
  return (
    <section className="project-card" aria-label={project.title}>
      <div className="epic-header">
        <div>
          <h2>
            <ExternalTitle title={project.title} url={project.url} />
          </h2>
          <p className="detail-meta">{project.summary}</p>
        </div>
        <button
          type="button"
          className="quiet-button"
          aria-expanded={openProject}
          onClick={() => setOpenProject((open) => !open)}
        >
          {openProject ? "Close project" : "Open project"}
        </button>
      </div>
      {openProject && (
        <div className="epic-list">
          {project.epics.map((epic) => (
            <EpicCard
              key={epic.key}
              epic={epic}
              expanded={expandedEpicKey === epic.key}
              selectedStoryKey={selectedStoryKey}
              onToggleEpic={() =>
                setExpandedEpicKey((curr) =>
                  curr === epic.key ? "" : epic.key,
                )
              }
              onSelectStory={(storyKey) => setSelectedStoryKey(storyKey)}
            />
          ))}
        </div>
      )}
    </section>
  );
}

export function PortfolioView({ projects }: { projects: BoardProject[] }) {
  if (projects.length === 0) return null;
  return (
    <section className="portfolio" aria-label="Sample delivery portfolio">
      {projects.map((project) => (
        <ProjectCard key={project.key} project={project} />
      ))}
    </section>
  );
}
