#!/usr/bin/env bash
# commit-msg hook: `type(scope): subject` on the first line, a blank second
# line, a wrapped body, and no secret-shaped trailer. Kept deliberately small;
# authorship trailers are a repository policy, not a format rule.
set -euo pipefail

file="${1:?commit message file}"
subject=$(sed -n '1p' "$file")
second=$(sed -n '2p' "$file")

pattern='^(build|chore|ci|docs|feat|fix|perf|refactor|revert|spec|test)(\([a-z0-9./-]+\))?!?: [^ ].{0,70}$'
if ! [[ "$subject" =~ $pattern ]]; then
  echo "commit-msg: first line must be 'type(scope): subject' (<= 72 chars); got: $subject" >&2
  exit 1
fi
if [ -n "$second" ]; then
  echo "commit-msg: second line must be blank" >&2
  exit 1
fi
if grep -nE '^.{101,}$' "$file" | grep -vE '^[0-9]+:(https?://|[A-Za-z-]+: )' >/dev/null; then
  echo "commit-msg: body lines must wrap at 100 columns" >&2
  exit 1
fi
if grep -qiE '(api[_-]?key|token|secret)\s*[:=]\s*[A-Za-z0-9_-]{16,}' "$file"; then
  echo "commit-msg: message contains a secret-shaped value" >&2
  exit 1
fi
