"""Authenticate a recording bundle against GitHub's current PR and native Actions attempt."""

import hashlib
import json
import os
import re
import stat
import struct
import tempfile
import zipfile
from datetime import datetime, timedelta
from email.utils import parsedate_to_datetime
from pathlib import Path
from urllib import error, parse, request

import evidence_schema


MAX_ARCHIVE = 256 << 20
MAX_EXPANDED = 512 << 20
MAX_FILES = 4096
TERMINAL = {
    "success",
    "failure",
    "cancelled",
    "timed_out",
    "action_required",
    "neutral",
    "skipped",
    "stale",
    "startup_failure",
}
MEDIA = re.compile(r"[A-Za-z0-9][A-Za-z0-9_-]{0,127}\.(?:webm|gif)\Z")
REPO = re.compile(r"[a-zA-Z0-9][a-zA-Z0-9-]{0,38}/[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,99}\Z")


class NoRedirect(request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def _api_url(path):
    path = path.removeprefix("/")
    parts = parse.urlsplit(path)
    if (
        parts.scheme
        or parts.netloc
        or parts.fragment
        or not path.startswith(("repos/", "users/", "apps/"))
    ):
        raise ValueError("invalid GitHub repository API path")
    if any(
        segment in ("", ".", "..") for segment in parse.unquote(parts.path).split("/")
    ):
        raise ValueError("invalid API path segment")
    return "https://api.github.com/" + path


def _asset_url(location):
    parts = parse.urlsplit(location)
    allowed = (
        ".blob.core.windows.net",
        ".githubusercontent.com",
        ".actions.githubusercontent.com",
    )
    if (
        parts.scheme != "https"
        or parts.username
        or parts.password
        or parts.port not in (None, 443)
        or not (parts.hostname or "").endswith(allowed)
    ):
        raise ValueError("unexpected artifact download host")
    return location


class GitHubAPI:
    """Installation-authenticated GitHub JSON requests and bounded artifact downloads."""

    def __init__(self, installation_token):
        if not installation_token:
            raise ValueError("missing installation token")
        self.server_time = None
        self._token = installation_token
        self._open = request.build_opener(NoRedirect()).open

    def _request(self, method, path, payload=None):
        headers = {
            "Authorization": "Bearer " + self._token,
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
            "User-Agent": "factory-recording-publisher",
        }
        data = None
        if payload is not None:
            headers["Content-Type"] = "application/json"
            data = json.dumps(payload).encode()
        return request.Request(
            _api_url(path), data=data, headers=headers, method=method
        )

    def request(self, method, path, payload=None):
        self.server_time = None
        with self._open(self._request(method, path, payload), timeout=45) as response:
            date = response.headers.get("Date")
            if date:
                try:
                    stamp = parsedate_to_datetime(date)
                    if stamp.utcoffset() == timedelta(0):
                        self.server_time = int(stamp.timestamp())
                except (ValueError, OverflowError):
                    pass
            data = response.read((12 << 20) + 1)
        if len(data) > 12 << 20:
            raise ValueError("GitHub JSON response exceeds cap")
        return json.loads(data) if data else None

    def verify_bot(self, app_slug, app_id):
        if not re.fullmatch(r"[a-z0-9][a-z0-9-]*", app_slug):
            raise ValueError("invalid GitHub App slug")
        app = self.request("GET", "/apps/" + app_slug)
        if app["id"] != app_id or app["slug"] != app_slug:
            raise ValueError("configured App identity mismatch")
        bot = self.request("GET", "/users/" + parse.quote(app_slug + "[bot]", safe=""))
        if (
            bot["type"] != "Bot"
            or bot["login"] != app_slug + "[bot]"
            or type(bot["id"]) is not int
        ):
            raise ValueError("unexpected publisher Bot account")
        self.bot_user_id = bot["id"]
        return self.bot_user_id

    def pages(self, path):
        parts = parse.urlsplit(path)
        query = dict(parse.parse_qsl(parts.query))
        for page in range(1, 101):
            query.update(page=page, per_page=100)
            value = self.request("GET", parts.path + "?" + parse.urlencode(query))
            if isinstance(value, dict):
                rows = (
                    value["workflow_runs"]
                    if parts.path.endswith("/runs")
                    else value["artifacts"]
                )
            else:
                rows = value
            if not isinstance(rows, list):
                raise ValueError("unexpected GitHub collection")
            yield from rows
            if len(rows) < 100:
                return
        raise ValueError("too many pages")

    def download(self, path, output):
        # Only GitHub's initial API request receives the installation token. A
        # signed asset URL must never be logged, even when object storage errs.
        try:
            response = self._open(self._request("GET", path), timeout=60)
        except error.HTTPError as exc:
            with exc:
                if exc.code != 302:
                    raise
                url = _asset_url(exc.headers["Location"])
            try:
                response = self._open(request.Request(url), timeout=60)
            except error.URLError:
                raise ValueError("could not download signed artifact") from None
        with response:
            digest = hashlib.sha256()
            total = 0
            while chunk := response.read(1 << 20):
                total += len(chunk)
                if total > MAX_ARCHIVE:
                    raise ValueError("archive exceeds byte limit")
                digest.update(chunk)
                output.write(chunk)
        return total, "sha256:" + digest.hexdigest()


def _timestamp(value):
    stamp = datetime.fromisoformat(value.replace("Z", "+00:00"))
    if stamp.utcoffset() != timedelta(0):
        raise ValueError("invalid GitHub UTC timestamp")
    return stamp


def _sha(value):
    if not isinstance(value, str) or not re.fullmatch(r"[0-9a-f]{40}", value):
        raise ValueError("invalid native SHA")
    return value


def _workflow_blob(api, root, path, revision):
    resource = root + "/contents/" + path + "?" + parse.urlencode({"ref": revision})
    blob = api.request("GET", resource)
    if blob.get("type") != "file" or blob.get("path") != path:
        raise ValueError("workflow is not a repository file")
    return _sha(blob["sha"])


def _native_binding(
    api,
    root,
    repo,
    pr_number,
    run_id,
    attempt,
    workflow_id,
    checkout_mode,
    workflow_blob_sha=None,
    *,
    require_terminal=True,
):
    pr = api.request("GET", f"{root}/pulls/{pr_number}")
    runs = f"{root}/actions/runs/{run_id}"
    latest = api.request("GET", runs)
    run = api.request("GET", f"{runs}/attempts/{attempt}")
    head = _sha(pr["head"]["sha"])
    repo_id = pr["base"]["repo"]["id"]
    head_id = (pr["head"].get("repo") or {}).get("id")
    if head_id != repo_id:
        raise ValueError("publication requires a same-repository pull request")
    if (
        pr["number"] != pr_number
        or pr["state"] != "open"
        or pr["base"]["repo"]["full_name"] != repo
        or latest["id"] != run_id
        or latest["run_attempt"] != attempt
        or run["workflow_id"] != workflow_id
        or run["id"] != run_id
        or run["run_attempt"] != attempt
        or run["event"] != "pull_request"
        or run["repository"]["full_name"] != repo
        or run["repository"]["id"] != repo_id
        or run["head_repository"]["id"] != head_id
        or run["head_sha"] != head
    ):
        raise ValueError("run is not the current attempt of the authorized PR workflow")
    base = _sha((pr.get("base") or {}).get("sha"))
    links = [
        p
        for p in run["pull_requests"]
        if p["number"] == pr_number and p["id"] == pr["id"]
    ]
    if (
        len(links) != 1
        or links[0]["head"]["repo"]["id"] != head_id
        or links[0]["head"]["sha"] != head
        or links[0]["base"]["repo"]["id"] != repo_id
        or _sha(links[0]["base"]["sha"]) != base
    ):
        raise ValueError("run is not associated with the native PR/head/base")
    if checkout_mode not in ("head", "merge"):
        raise ValueError("unknown trusted checkout strategy")
    tested = _sha(pr["merge_commit_sha"])
    commit = api.request("GET", f"{root}/git/commits/{tested}")
    if commit["sha"] != tested or [p["sha"] for p in commit["parents"]] != [
        _sha(links[0]["base"]["sha"]),
        head,
    ]:
        raise ValueError("native test merge parents do not match this workflow run")
    # A workflow ID survives PR edits to the YAML. Verify the bytes GitHub
    # used on pull_request (the native test merge), including when checkout
    # inside that workflow explicitly tested the PR head.
    path = run["path"]
    if not re.fullmatch(r"\.github/workflows/[A-Za-z0-9_.-]+\.ya?ml", path):
        raise ValueError("unsupported workflow path")
    expected_blob = (
        _sha(workflow_blob_sha)
        if workflow_blob_sha is not None
        else _workflow_blob(api, root, path, pr["base"]["repo"]["default_branch"])
    )
    if _workflow_blob(api, root, path, tested) != expected_blob:
        raise ValueError("workflow differs from the reviewed repository policy")
    if require_terminal and (
        run["status"] != "completed" or run["conclusion"] not in TERMINAL
    ):
        raise ValueError("workflow does not have a known terminal conclusion")
    return run, head, tested if checkout_mode == "merge" else head


def _linked_pr(run, *, number=None, native_id=None):
    matches = [
        pr
        for pr in run["pull_requests"]
        if (number is None or pr["number"] == number)
        and (native_id is None or pr["id"] == native_id)
    ]
    if len(matches) != 1:
        raise ValueError(
            f"workflow run {run['id']} lacks an unambiguous native pull request"
        )
    return matches[0]


def _latest_for_pr(api, root, workflow_id, head, native_pr, *, allow_missing=False):
    path = f"{root}/actions/workflows/{workflow_id}/runs?event=pull_request&head_sha={head}"
    matches = []
    for run in api.pages(path):
        # A head can appear on multiple PRs. An unassociated run cannot
        # safely be ignored in favour of an older green attempt.
        if not run["pull_requests"]:
            raise ValueError(f"workflow {workflow_id} has an unbound run")
        if any(pr["id"] == native_pr["id"] for pr in run["pull_requests"]):
            matches.append(run)
    if not matches:
        if allow_missing:
            return None
        raise ValueError(f"workflow {workflow_id} has no current PR run")
    return max(matches, key=lambda run: (_timestamp(run["created_at"]), run["id"]))


def _required_gates(api, root, repo, pr_number, producer, required_ids):
    head = producer["head_sha"]
    source_pr = _linked_pr(producer, number=pr_number)
    latest_producer = _latest_for_pr(
        api, root, producer["workflow_id"], head, source_pr
    )
    if (latest_producer["id"], latest_producer["run_attempt"]) != (
        producer["id"],
        producer["run_attempt"],
    ):
        raise ValueError("a newer recording workflow run or attempt exists")
    versions = {}
    conclusion = producer["conclusion"]
    producer_succeeded = conclusion == "success"
    for workflow_id in sorted(required_ids):
        latest = _latest_for_pr(
            api,
            root,
            workflow_id,
            head,
            source_pr,
            allow_missing=not producer_succeeded,
        )
        if latest is None:
            continue
        try:
            gate, current_head, _ = _native_binding(
                api,
                root,
                repo,
                pr_number,
                latest["id"],
                latest["run_attempt"],
                workflow_id,
                "head",
                require_terminal=producer_succeeded,
            )
        except ValueError as exc:
            raise ValueError(
                f"required workflow {workflow_id} run {latest['id']}: {exc}"
            ) from exc
        gate_pr = _linked_pr(gate, native_id=source_pr["id"])
        if current_head != head or gate_pr["base"]["sha"] != source_pr["base"]["sha"]:
            raise ValueError(
                f"required workflow {workflow_id} was tested on a different revision"
            )
        if gate["status"] == "completed" and gate["conclusion"] in TERMINAL:
            versions[str(workflow_id)] = [gate["id"], gate["run_attempt"]]
        if conclusion == "success":
            conclusion = gate["conclusion"]
    return conclusion, versions


def _artifact(api, root, run, name):
    rows = [
        row
        for row in api.pages(f"{root}/actions/runs/{run['id']}/artifacts")
        if row["name"] == name
    ]
    if not rows:
        return None
    if len(rows) != 1:
        raise ValueError("duplicate named run artifact")
    item = rows[0]
    binding = item["workflow_run"]
    if (
        item["expired"]
        or type(item["id"]) is not int
        or item["id"] <= 0
        or not 0 < item["size_in_bytes"] <= MAX_ARCHIVE
        or binding["id"] != run["id"]
        or binding["head_sha"] != run["head_sha"]
        or binding["repository_id"] != run["repository"]["id"]
        or binding["head_repository_id"] != run["head_repository"]["id"]
        or not _timestamp(run["run_started_at"])
        <= _timestamp(item["created_at"])
        <= _timestamp(run["updated_at"])
        or not re.fullmatch(r"sha256:[0-9a-f]{64}", item["digest"] or "")
    ):
        raise ValueError("artifact provenance does not match this attempt")
    return item


def _index(archive):
    infos = archive.infolist()
    if len(infos) > MAX_FILES or sum(i.file_size for i in infos) > MAX_EXPANDED:
        raise ValueError("expanded archive exceeds limits")
    rows = {}
    for item in infos:
        name = item.filename.rstrip("/")
        kind = stat.S_IFMT(item.external_attr >> 16)
        if (
            not name
            or "\\" in name
            or item.orig_filename != item.filename
            or any(part in ("", ".", "..") for part in name.split("/"))
            or name in rows
            or any(ord(c) < 32 for c in name)
            or item.flag_bits & 1
            or kind not in (0, stat.S_IFREG, stat.S_IFDIR)
        ):
            raise ValueError("unsafe or duplicate ZIP entry")
        rows[name] = item
    return rows


def _bound_directory(stream):
    # Check the conventional ZIP end record *before* Python allocates an
    # object for each central-directory entry. ZIP64/multivolume archives
    # are unnecessary under these limits. Artifact service ZIPs have no
    # user comments.
    stream.seek(-22, os.SEEK_END)
    tag, disk, first_disk, local_count, count, size, offset, comment = struct.unpack(
        "<4s4H2IH", stream.read(22)
    )
    if (
        tag != b"PK\x05\x06"
        or disk
        or first_disk
        or comment
        or count != local_count
        or count > MAX_FILES
        or size > 4 << 20
        or offset + size != stream.tell() - 22
    ):
        raise ValueError("invalid or oversized ZIP central directory")
    stream.seek(0)


def _unpack(stream, prefix, stage):
    _bound_directory(stream)
    with zipfile.ZipFile(stream) as archive:
        rows = _index(archive)
        manifest = rows.get(prefix + "evidence.json")
        if not manifest or manifest.is_dir() or manifest.file_size > 1 << 20:
            raise ValueError("missing or oversized evidence manifest")
        raw = archive.read(manifest)
        (stage / "evidence.json").write_bytes(raw)
        stories = json.loads(raw)["stories"]
        if not isinstance(stories, list) or len(stories) > 100:
            raise ValueError("invalid story list")
        total = 0
        for story in stories:
            if story.get("status") != "verified":
                continue
            for kind in ("webm", "gif"):
                name = story[kind]
                if (
                    not isinstance(name, str)
                    or not MEDIA.fullmatch(name)
                    or not name.endswith("." + kind)
                ):
                    raise ValueError("invalid media name")
                item = rows.get(prefix + name)
                if (
                    not item
                    or item.is_dir()
                    or not 0 < item.file_size <= evidence_schema.MAX_MEDIA_BYTES
                ):
                    raise ValueError("invalid media entry")
                total += item.file_size
                if total > evidence_schema.MAX_TOTAL_BYTES:
                    raise ValueError("media exceeds byte limit")
                with archive.open(item) as src, (stage / name).open("xb") as dst:
                    while chunk := src.read(1 << 20):
                        dst.write(chunk)
    return evidence_schema.load(stage / "evidence.json", stage)


def _validate_selectors(repo, selectors, required_workflow_ids):
    if not REPO.fullmatch(repo) or any(
        type(i) is not int or i <= 0 for i in selectors
    ):
        raise ValueError("invalid selectors")
    if (
        not isinstance(required_workflow_ids, (list, tuple))
        or any(type(w) is not int or w <= 0 for w in required_workflow_ids)
        or len(set(required_workflow_ids)) != len(required_workflow_ids)
    ):
        raise ValueError("invalid required workflow IDs")


def verify_current(api, *, repo, pr_number, run_id, **opts):
    """Verify native PR, test merge, producer attempt, and gates are current."""
    attempt = opts.pop("attempt")
    workflow_id = opts.pop("workflow_id")
    checkout_mode = opts.pop("checkout_mode", "head")
    workflow_blob_sha = opts.pop("workflow_blob_sha", None)
    required_workflow_ids = opts.pop("required_workflow_ids", ())
    expected_head = opts.pop("expected_head", None)
    expected_tested = opts.pop("expected_tested", None)
    expected_conclusion = opts.pop("expected_conclusion", None)
    expected_gate_versions = opts.pop("expected_gate_versions", None)
    if opts:
        raise TypeError(f"unexpected options: {sorted(opts)}")
    _validate_selectors(
        repo, (pr_number, run_id, attempt, workflow_id), required_workflow_ids
    )
    root = "/repos/" + repo
    run, head, tested = _native_binding(
        api,
        root,
        repo,
        pr_number,
        run_id,
        attempt,
        workflow_id,
        checkout_mode,
        workflow_blob_sha,
    )
    conclusion, versions = _required_gates(
        api, root, repo, pr_number, run, required_workflow_ids
    )
    if expected_head is not None and head != expected_head:
        raise ValueError("PR head changed before publication")
    if expected_tested is not None and tested != expected_tested:
        raise ValueError("tested revision changed before publication")
    if expected_conclusion is not None and conclusion != expected_conclusion:
        raise ValueError("native workflow conclusion changed before publication")
    if expected_gate_versions is not None and versions != expected_gate_versions:
        raise ValueError("required workflow run or attempt changed before publication")
    return run, head, tested, conclusion, versions


def load_run(
    api,
    *,
    repo,
    pr_number,
    run_id,
    attempt,
    workflow_id,
    artifact_name,
    evidence_prefix,
    destination,
    checkout_mode="head",
    workflow_blob_sha=None,
    required_workflow_ids=(),
    gate_versions=None,
):
    """Stage verified evidence in an empty or nonexistent destination on a trusted host.

    workflow_id, artifact_name, evidence_prefix and checkout_mode are selected
    by trusted configuration. If the base advances and GitHub regenerates
    the test merge, the recorded base/head parents no longer match. Publication
    fails closed until CI runs against the current merge.
    By default the workflow must match the repository default branch. A
    trusted policy can pin a reviewed workflow blob SHA. The returned
    timestamp is creation of the run,
    which does not change when GitHub increments its attempt number.
    """
    prefix = evidence_prefix.rstrip("/")
    if prefix and not re.fullmatch(r"[a-zA-Z0-9_-]+(?:/[a-zA-Z0-9_-]+)*", prefix):
        raise ValueError("invalid artifact prefix")
    root = "/repos/" + repo
    run, head, tested, conclusion, versions = verify_current(
        api,
        repo=repo,
        pr_number=pr_number,
        run_id=run_id,
        attempt=attempt,
        workflow_id=workflow_id,
        checkout_mode=checkout_mode,
        workflow_blob_sha=workflow_blob_sha,
        required_workflow_ids=required_workflow_ids,
    )
    expected = dict(
        repo=repo,
        pr_number=pr_number,
        run_id=str(run_id),
        run_attempt=attempt,
        pr_head_sha=head,
        tested_sha=tested,
    )
    empty = dict(schema_version="v1", **expected, stories=[])
    item = _artifact(api, root, run, artifact_name) if conclusion == "success" else None
    dest = Path(destination)
    with tempfile.TemporaryDirectory(dir=dest.parent) as temporary:
        staging = Path(temporary) / "evidence"
        staging.mkdir(mode=0o700)
        if item is None:
            # A terminal failure or a genuinely absent artifact has no eligible
            # recordings. Only native metadata may enter the stale-proof notice.
            evidence = empty
            (staging / "evidence.json").write_text(json.dumps(evidence))
        else:
            with tempfile.TemporaryFile(dir=temporary) as stream:
                size, digest = api.download(
                    f"{root}/actions/artifacts/{item['id']}/zip", stream
                )
                if digest != item["digest"] or size != item["size_in_bytes"]:
                    raise ValueError("downloaded artifact digest or size mismatch")
                stream.seek(0)
                evidence = _unpack(stream, prefix + "/" if prefix else "", staging)
            if any(evidence[k] != v for k, v in expected.items()):
                raise ValueError(
                    "evidence metadata contradicts GitHub run or checkout strategy"
                )
        _timestamp(run["created_at"])
        os.replace(staging, dest)
    if gate_versions is not None:
        gate_versions.clear()
        gate_versions.update(versions)
    return evidence, run["created_at"], head, conclusion
