"""Canonical product feature-to-scene traceability generator with explicit gaps."""
from typing import Any, Dict, List, Mapping, Sequence

CATALOG: List[Dict[str, Any]] = [
    {
        "id": "001-US1",
        "spec": "001-factory-spec-map",
        "title": "Operator sees what exists, delivery stages and verification",
        "role": "Operator",
        "status": "Architecture / Governance",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": [],
        "walkthrough": "Engine specification and current source",
        "assertion": "Engine specification, design review",
        "gap": "Missing interactive UI roadmap/spec explorer screen (documentation-only governance).",
    },
    {
        "id": "001-US2",
        "spec": "001-factory-spec-map",
        "title": "New request admitted or refused by contract",
        "role": "Operator / Caller",
        "status": "Enabled Product Feature",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-cli-guardrails", "chapter-cli-admission"],
        "walkthrough": "cli-walkthrough, software-factory-walkthrough",
        "assertion": "Core gRPC `SubmitJob` returns `OUTCOME_ADMITTED`; non-loopback & bad auth fail closed (`//tools/demo-recording:cli_test`, `//core:core_test`)",
        "gap": "Live Batch uses privately configured tenant policy. The board is read-only.",
    },
    {
        "id": "001-US3",
        "spec": "001-factory-spec-map",
        "title": "Pilot vs Initiative vs Deferred scope boundary",
        "role": "Operator",
        "status": "Architecture / Governance",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-gap-inventory"],
        "walkthrough": "software-factory-walkthrough (closing gap card)",
        "assertion": "`//tools/go/archcheck:archcheck_test` + engine specification",
        "gap": "Governance boundary only; no standalone screen.",
    },
    {
        "id": "002-Local-Pilot-Auth",
        "spec": "002-single-worker-batch-pilot (M0)",
        "title": "Loopback Core gRPC & core.token fail-closed enforcement",
        "role": "Operator",
        "status": "Enabled Product Feature",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-cli-guardrails"],
        "walkthrough": "cli-walkthrough, software-factory-walkthrough",
        "assertion": "Missing token -> `Unauthenticated`; wrong token -> `Unauthenticated`; `192.0.2.1:8080` -> `loopback` local refusal; secrets redacted (`cli_test`)",
        "gap": "None on gRPC transport.",
    },
    {
        "id": "002-Local-Pilot-Admit",
        "spec": "002-single-worker-batch-pilot (M0)",
        "title": "Keyed idempotent submit & conflicting payload rejection",
        "role": "Operator",
        "status": "Enabled Product Feature",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-cli-admission"],
        "walkthrough": "cli-walkthrough, software-factory-walkthrough",
        "assertion": "`items/missing` -> `NotFound`; issue #42 -> `OUTCOME_ADMITTED`; replay -> idempotent `items/job-1`; issue #43 on same key -> `AlreadyExists`",
        "gap": "None in Core gRPC contract.",
    },
    {
        "id": "002-Local-Pilot-Result",
        "spec": "002-single-worker-batch-pilot (M0)",
        "title": "Settled attempt inspection & artifact retrieval",
        "role": "Worker -> Core -> Operator",
        "status": "Enabled Product Feature",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-cli-artifacts"],
        "walkthrough": "cli-walkthrough, software-factory-walkthrough",
        "assertion": "`status` reaches `OUTCOME_SUCCEEDED` (`STATE_AWAITING_PUBLISH`); `result` returns `patch`, `test-result`, `manifest`, `launcher-log`, while missing `worker-log` fails `NotFound`",
        "gap": "No web job-detail/log viewer screen; CLI-only.",
    },
    {
        "id": "002-Local-Pilot-Failure",
        "spec": "002-single-worker-batch-pilot (M0)",
        "title": "Worker semantic failure park & log diagnostic recovery",
        "role": "Failing Worker -> Operator -> Recovery",
        "status": "Enabled Product Feature",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-cli-failure-recovery"],
        "walkthrough": "cli-walkthrough, software-factory-walkthrough",
        "assertion": "Failing launcher settles `OUTCOME_SEMANTIC_FAILURE` + `STATE_PARKED`; `result --artifact test-result` exposes failure; corrected submit recovers",
        "gap": "M0 live Podman real-repo issue execution (`SC-LOCAL-001`/`002`) pending Linux host run.",
    },
    {
        "id": "002-US1",
        "spec": "002-single-worker-batch-pilot (M1/M2)",
        "title": "Labelled issue -> Worker -> Critic -> Publisher -> Merged PR",
        "role": "Operator -> Worker -> Publisher -> Reviewer",
        "status": "Enabled Engine (Simulated) / Live Cloud Held",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-board-released-handoff", "chapter-gap-inventory"],
        "walkthrough": "board-walkthrough, software-factory-walkthrough",
        "assertion": "11 simulated `internal/e2e` tests + board renders 4-column role progression (`Up next` -> `Building` -> `Review / CI` -> `Done today` main-bound SHA)",
        "gap": "Cloud execution and release are configured and verified by each operator.",
    },
    {
        "id": "002-US2",
        "spec": "002-single-worker-batch-pilot",
        "title": "Reviewer PR feedback loops item back to retry",
        "role": "Reviewer -> Publisher -> Controller",
        "status": "Enabled Engine (Simulated)",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-gap-inventory"],
        "walkthrough": "Gap card; simulated unit/e2e only (`internal/e2e`, `internal/feedback`)",
        "assertion": "Unauthenticated comment ignored (`SOURCE_IGNORED`); head-keyed disposition carry-forward & `feedback.json` injection tested in `internal/e2e`",
        "gap": "GAP: Live GitHub feedback roundtrip unrun; no dedicated PR feedback triage UI screen (`#31`).",
    },
    {
        "id": "002-US3",
        "spec": "002-single-worker-batch-pilot",
        "title": "Model policy refusal & recovery + factoryctl admit/park CLI",
        "role": "Request Caller / Operator",
        "status": "Enabled Policy Gate / Live Admit Held",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-cli-failure-recovery", "chapter-gap-inventory"],
        "walkthrough": "cli-walkthrough, software-factory-walkthrough",
        "assertion": "Unlisted `--model-key` returns `OUTCOME_REJECTED` (`REJECTION_REASON_MODEL_KEY_NOT_ALLOWED`), followed by recovery `OUTCOME_ADMITTED` with allowlisted key",
        "gap": "GAP: Standalone `factoryctl admit` & `factoryctl park` GCS+GitHub path unit-tested (`dryrun_test.go`, `park_test.go`) but unrecorded live (`#31`, `#796`).",
    },
    {
        "id": "002-US4",
        "spec": "002-single-worker-batch-pilot",
        "title": "Enforced quality baseline, CI parity & initiative backlog",
        "role": "Developer -> CI -> Publication Gate",
        "status": "Enabled Baseline + Open Initiative Gaps",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-cli-failure-recovery", "chapter-gap-inventory"],
        "walkthrough": "software-factory-walkthrough (plus CI `//:check` & `coverage.check`)",
        "assertion": "`//:buildifier_test`, `archcheck_test`, `coverage_test`, `complexity_test`, `workflow_policy_test` pass; full `//:check` + Bright Ratio + GIF run in Linux CI",
        "gap": "GAP: Open D39/D46 initiative items `T037` (`U1000`), `T039` (mutation), `T040` (`dupl`), `T041` (branch cov), `T051` (SBOM), `T062` (`govulncheck`).",
    },
    {
        "id": "002-US5",
        "spec": "002-single-worker-batch-pilot",
        "title": "Per-task reservation & settled cost query",
        "role": "Operator",
        "status": "Backend Record Only / Missing UI",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-cli-artifacts", "chapter-gap-inventory"],
        "walkthrough": "cli-walkthrough (`factoryctl status` JSON)",
        "assertion": "`A4`/`F14` settled cost invariants verified in `//internal/controller:controller_test`",
        "gap": "GAP / MISSING UI: No per-task or per-attempt cost dashboard screen in `web/app/`.",
    },
    {
        "id": "003-US1..3",
        "spec": "003-remote-build-cache",
        "title": "Worker BuildBuddy remote build cache & budget guard",
        "role": "Worker / Controller / Operator",
        "status": "Proposal / Unimplemented (Fails Closed)",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-gap-inventory"],
        "walkthrough": "Explicit gap card in `board-walkthrough` & `software-factory-walkthrough`",
        "assertion": "`JobRequest.cache` protobuf field fails closed (`RC01`/`RC05`) until Slice 003 begins",
        "gap": "GAP: Unimplemented (`003/plan.md` & `tasks.md` absent; deferred until M1 `002` is verified).",
    },
    {
        "id": "004-AS1",
        "spec": "004-fleet-operating-model",
        "title": "Board Sign-In, invalid-token rejection & ambient cookie block",
        "role": "Operator -> Connect BFF -> Core",
        "status": "Enabled Product Feature",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-board-signin", "chapter-board-desktop-lifecycle"],
        "walkthrough": "board-walkthrough, software-factory-walkthrough (+ baseline `board-denied`)",
        "assertion": "Invalid token renders alert (`Access was not accepted`) with 0 columns; valid `core.token` loads Connect view without cookies or web storage",
        "gap": "None.",
    },
    {
        "id": "004-AS2",
        "spec": "004-fleet-operating-model",
        "title": "PAUSED operating mode, 4-column board & XSS text escaping",
        "role": "Operator / Observer",
        "status": "Enabled Product Feature",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-board-paused-triage", "chapter-board-desktop-lifecycle"],
        "walkthrough": "board-walkthrough, software-factory-walkthrough (+ baseline `board-paused`)",
        "assertion": "Renders `PAUSED`, `Observation only`, 4 columns, active worker heartbeat, and treats `<script>`/`javascript:` fixture payloads as escaped text",
        "gap": "No pause/release mutation button in UI (by read-only spec design).",
    },
    {
        "id": "004-AS3",
        "spec": "004-fleet-operating-model",
        "title": "Degraded stale source & stale worker heartbeat retention",
        "role": "Observer -> Connect BFF -> Board UI",
        "status": "Enabled Product Feature",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-board-desktop-lifecycle"],
        "walkthrough": "board-walkthrough, software-factory-walkthrough",
        "assertion": "`film-stale` renders `fictional/project: stale`, `worker-1 (stale heartbeat)`, and preserves retained column cards",
        "gap": "None.",
    },
    {
        "id": "004-AS4",
        "spec": "004-fleet-operating-model",
        "title": "RELEASED read-only multi-role handoff view",
        "role": "Controller -> Publisher -> Reviewer -> Operator",
        "status": "Enabled Product Feature",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-board-desktop-lifecycle", "chapter-board-released-handoff"],
        "walkthrough": "board-walkthrough, software-factory-walkthrough (+ `film-released-readonly`)",
        "assertion": "`film-released` renders `RELEASED - board remains read-only`, fresh RFC3339 source timestamp, and `Merged into main. Required checks passed.`",
        "gap": "Single-root lock sharing between `factoryd` and `factoryboard` documented as `004/plan.md` foundation limitation; autonomous fleet scheduling held.",
    },
    {
        "id": "004-AS5",
        "spec": "004-fleet-operating-model",
        "title": "Tablet 1024x768 2-column responsive layout",
        "role": "Operator (Tablet)",
        "status": "Enabled Product Feature",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-board-tablet"],
        "walkthrough": "board-walkthrough, software-factory-walkthrough (+ `film-tablet-grid`)",
        "assertion": "1024x768 viewport renders `@media (max-width: 1100px)` 2-column grid cleanly",
        "gap": "None.",
    },
    {
        "id": "004-AS6",
        "spec": "004-fleet-operating-model",
        "title": "Phone 390x844 layout, BFF outage retention, restart recovery & sign-out",
        "role": "Operator (Mobile)",
        "status": "Enabled Product Feature",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-board-phone-recovery"],
        "walkthrough": "board-walkthrough, software-factory-walkthrough (+ baseline `board-mobile`, `board-outage`)",
        "assertion": "`scrollWidth <= innerWidth` at 390x844; stopped BFF shows `Showing the last received view`; restart token rotation recovers cleanly on re-auth",
        "gap": "None.",
    },
    {
        "id": "004-A03",
        "spec": "004-fleet-operating-model",
        "title": "Amendment A-03 read-only CLI observation qualification",
        "role": "Governance / Operator",
        "status": "Proposal / Deployment Blocker",
        "owning_issue": "specs/002-single-worker-batch-pilot/spec.md",
        "chapter_ids": ["chapter-gap-inventory"],
        "walkthrough": "Explicit gap card in `software-factory-walkthrough`",
        "assertion": "Runtime controls require an operator deployment policy",
        "gap": "Runtime controls require an operator deployment policy.",
    },
]


def _chapter_location(entry: Mapping[str, Any], chapter_index: Mapping[str, Mapping[str, Any]]) -> str:
    hits = []
    for cid in entry["chapter_ids"]:
        ch = chapter_index.get(cid)
        if ch:
            gif = f" (`{ch['gif_file']}`)" if ch.get("gif_file") else ""
            hits.append(f"`{ch['title']}` [{ch['timestamp_range']}]{gif}")
        else:
            hits.append(f"`{cid}`")
    if hits:
        return "; ".join(hits)
    return entry["walkthrough"]


def _derive_revision_url(
    revision: str, run_url: str = "", explicit_url: str = ""
) -> str:
    if explicit_url:
        return explicit_url
    if run_url and "/actions/runs/" in run_url and revision:
        base = run_url.split("/actions/runs/", 1)[0].rstrip("/")
        return f"{base}/commit/{revision}"
    return ""


def render_feature_scene_map(
    manifest: Mapping[str, Any],
    chapters: Sequence[Mapping[str, Any]] = (),
    run_url: str = "",
    revision_url: str = "",
) -> str:
    """Build markdown mapping every product feature, story, and gap to scene timestamps & assertions."""
    sha = manifest["commit"]
    commit_url = (
        revision_url
        or manifest.get("commit_url")
        or _derive_revision_url(sha, run_url)
    )
    rev_text = f"[`{sha}`]({commit_url})" if commit_url else f"`{sha}`"
    run_text = f"[CI run]({run_url})" if run_url else "local"
    chapter_index = {c["id"]: c for c in chapters if c.get("id")}
    lines = [
        f"# Product Feature-to-Scene Map — Revision `{sha}`",
        "",
        f"- **Tested revision**: {rev_text}",
        f"- **Run**: {run_text}",
        "- **Walkthrough deliverables**: full editorial cut (`software-factory-walkthrough.webm` / `.gif`), board web walkthrough (`board-walkthrough.webm` / `.gif`), CLI walkthrough (`cli-walkthrough.webm` / `.gif` + `cli.cast`), individual chapter previews (`chapters/chapter-*.gif`).",
        "",
        "## Feature, User Story, Failure & Gap Traceability",
        "",
        "| ID | Role | Status | Walkthrough Chapter, Timestamp & Chapter GIF | Executable Assertion & Tested Revision | Explicit Gap / Owning Issue |",
        "| --- | --- | --- | --- | --- | --- |",
    ]
    for item in CATALOG:
        loc = _chapter_location(item, chapter_index)
        lines.append(
            f"| `{item['id']}` ({item['title']}) | {item['role']} | {item['status']} | "
            f"{loc} | {item['assertion']} (`{sha}`) | {item['gap']} (`{item['owning_issue']}`) |"
        )

    lines.extend([
        "",
        "## Explicit Completion & Publication Boundary",
        "",
        "- **Preview vs Complete Milestone**: This preview explicitly displays all unimplemented/unverified features (`#31` live Cloud Batch M1/M2, `#47` A-03, `003` BuildBuddy cache, live `factoryctl admit`/`park`, and missing web submit/cost/log screens). Milestone completion still requires human review of the finished cut plus live qualification.",
    ])
    return "\n".join(lines) + "\n"
