## What and why

<!-- One paragraph. Link the relevant specification under specs/ (see specs/README.md). -->

Spec:

## How verified

<!-- Exact commands and the head SHA they ran on. A clean exit is not evidence. -->

```bash
bazelisk test //...
bazelisk run //:check -- --base-sha <base>
```

## Evidence

<!-- CI run URL, test/check output, or "none needed" with a reason. -->

## Checklist

- [ ] CI green on this exact head
- [ ] Docs touched by this change updated in this PR
- [ ] No suppression added, or each one listed in `tools/quality/suppression_allowlist.txt` with the reason below
- [ ] No floor lowered
- [ ] For a new gate: a representative bad change was shown to be rejected (where?)
- [ ] For a proto change: no field number or JSON name changed; `buf breaking` passed
