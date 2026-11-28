#!/usr/bin/env bash
# Reject any plan action containing a delete, including a replacement.
#
# Usage: delete_guard.sh <plan.json>
#
# The input is the JSON output from `tofu show -json tfplan`.
set -euo pipefail

plan_json="${1:?plan.json}"
command -v jq >/dev/null || {
  echo "refuse: jq is not available in this build step" >&2
  exit 1
}

if ! jq -e '[.resource_changes[]?.change.actions[]?] | index("delete") | not' "$plan_json" >/dev/null; then
  echo "refuse: the plan contains a delete action:" >&2
  jq -r '.resource_changes[] | select(.change.actions | index("delete")) | "  \(.address): \(.change.actions | join(","))"' "$plan_json" >&2
  exit 1
fi
echo "delete guard: no delete action in $plan_json"
