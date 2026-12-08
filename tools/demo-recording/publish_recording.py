"""Run one trusted Factory publication with the App credential on a private pipe."""

import argparse
import json
import sys
import tempfile
from pathlib import Path


def positive(value):
    number = int(value)
    if number <= 0:
        raise argparse.ArgumentTypeError("expected a positive identifier")
    return number


def arguments(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", required=True)
    parser.add_argument("--app-slug", required=True)
    parser.add_argument("--app-id", type=positive, required=True)
    parser.add_argument("--pr", type=positive, required=True)
    parser.add_argument("--run", type=positive, required=True)
    parser.add_argument("--attempt", type=positive, required=True)
    parser.add_argument("--workflow-blob-sha")
    parser.add_argument("--required-workflow-id", action="append", type=positive, default=[])
    parser.add_argument("--workflow-id", type=positive, required=True)
    parser.add_argument("--artifact", required=True)
    parser.add_argument("--prefix", default="")
    parser.add_argument("--checkout", choices=["head", "merge"], required=True)
    return parser.parse_args(argv)


def run(args, token_pipe, *, make_api, load_run, publish, **options):
    verify_current = options.pop("verify_current")
    if options:
        unexpected = ", ".join(sorted(options))
        raise TypeError(f"Unexpected keyword argument(s): {unexpected}")
    credential = token_pipe.read(8193)
    if not 1 <= len(credential) <= 8192 or any(ch.isspace() for ch in credential):
        raise ValueError("invalid installation credential on the launch pipe")
    api = make_api(credential)
    api.verify_bot(args.app_slug, args.app_id)
    with tempfile.TemporaryDirectory(prefix="recording-publisher-") as tmp:
        directory = Path(tmp)
        gate_versions = {}
        required_ids = tuple(args.required_workflow_id)
        workflow_override = (
            {"workflow_blob_sha": args.workflow_blob_sha}
            if args.workflow_blob_sha
            else {}
        )
        evidence, created, head, conclusion = load_run(
            api, repo=args.repo, pr_number=args.pr, run_id=args.run, attempt=args.attempt,
            workflow_id=args.workflow_id, artifact_name=args.artifact, evidence_prefix=args.prefix,
            destination=directory, checkout_mode=args.checkout,
            required_workflow_ids=required_ids, gate_versions=gate_versions,
            **workflow_override,
        )
        expected_gates = dict(gate_versions)

        def freshness_check():
            verify_current(
                api, repo=args.repo, pr_number=args.pr, run_id=args.run, attempt=args.attempt,
                workflow_id=args.workflow_id, checkout_mode=args.checkout,
                required_workflow_ids=required_ids,
                expected_head=head, expected_tested=evidence["tested_sha"],
                expected_conclusion=conclusion, expected_gate_versions=expected_gates,
                **workflow_override,
            )

        return publish(api, args.repo, args.pr, evidence, directory, app_id=args.app_id,
                       run_created_at=created, current_head=head, conclusion=conclusion,
                       gate_versions=gate_versions, freshness_check=freshness_check)


def main(argv):
    from app_run import GitHubAPI, load_run, verify_current
    from app_writer import publish

    args = arguments(argv)
    try:
        result = run(
            args,
            sys.stdin,
            make_api=GitHubAPI,
            load_run=load_run,
            publish=publish,
            verify_current=verify_current,
        )
    except Exception as exc:
        # HTTP errors can contain expiring artifact redirect URLs. Keep logs
        # useful without serializing provider bodies, URLs or untrusted text.
        print(f"Recording publication failed ({type(exc).__name__}).", file=sys.stderr)
        return 1
    print(json.dumps({key: result[key] for key in ("comment_id", "status", "media_commit")}))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
