"""Export only successful scenario video attachments from the Bazel test output."""
import argparse
import json
from pathlib import Path, PurePosixPath
from zipfile import ZipFile

SCENARIOS = {
    "generated client renders Core's paused view and escapes source text": "board-paused",
    "generated client reports typed authentication failure": "board-denied",
    "mobile columns fit the viewport and sign-out clears private observations": "board-mobile",
    "a real BFF outage retains observations with an explicit refresh error": "board-outage",
}

FILM_SCENARIOS = {
    "film scene sign-in screen": "film-signin",
    "film scene populated paused board": "film-populated-paused",
    "film scene released read-only board": "film-released-readonly",
    "film scene tablet 2-column grid": "film-tablet-grid",
    "board walkthrough desktop": "board-walkthrough-desktop",
    "board walkthrough phone": "board-walkthrough-phone",
}

GAP_SCENARIOS = {
    "gap cross-repo sources stale worker and readiness": "gap-cross-repo-stale-readiness",
    "gap board reload and core restart recovery": "gap-board-reload-restart",
}


def specs_under(suite):
    yield from suite.get("specs", [])
    for child in suite.get("suites", []):
        yield from specs_under(child)


def export(archive, destination, mapping=SCENARIOS):
    destination.mkdir(parents=True, exist_ok=True)
    scenarios = set()
    with ZipFile(archive) as bundle:
        report = json.loads(bundle.read("report.json"))
        for suite in report["suites"]:
            for spec in specs_under(suite):
                if spec["title"] not in mapping:
                    continue
                name = mapping[spec["title"]]
                result, = spec["tests"][0]["results"]
                if result["status"] != "passed" or name in scenarios:
                    raise ValueError(f"Expected exactly one passing result for {name}")
                attachment, = [a for a in result["attachments"] if a["name"] == "video"]
                source = PurePosixPath(attachment["path"])
                member = str(PurePosixPath("playwright", source.parent.name, source.name))
                (destination / (name + ".webm")).write_bytes(bundle.read(member))
                scenarios.add(name)
    if scenarios != set(mapping.values()):
        raise ValueError("Missing a required recorded board scenario")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("archive", type=Path)
    parser.add_argument("destination", type=Path)
    group = parser.add_mutually_exclusive_group()
    group.add_argument("--film-scenes", action="store_true")
    group.add_argument("--gap-scenes", action="store_true")
    args = parser.parse_args()
    selected = GAP_SCENARIOS if args.gap_scenes else (FILM_SCENARIOS if args.film_scenes else SCENARIOS)
    export(args.archive, args.destination, selected)
