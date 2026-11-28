# Optional quality controls

The scripts in this directory are standalone adapters for duplication,
vulnerability and mutation analysis. They accept explicit tool paths.

| Entry point | Control | Exit codes |
| --- | --- | --- |
| `duplication.sh DUPL REPO` | `dupl -files -t 100` over an immutable copy of the non-generated Go population | 0 judged clean; 1 finding; 11 unjudged |
| `vulncheck.sh GOVULNCHECK VULNDB MAX_AGE_H BINARY...` | govulncheck v1.9.0 in binary mode against a local `file://` database snapshot only | same |
| `mutation.sh GREMLINS GO REPO FLOOR` | Gremlins v0.6.0 over a fresh scratch copy, one worker, floor 80–100 per target | same |
| `controls_test.py DUPL GOVULNCHECK GREMLINS GO` | planted-defect and fault-injection witnesses for the three adapters | unittest |

Exit 11 (unjudged) must fail the surrounding gate, never map to a skip.
Tool paths are explicit absolute paths from the trusted build; nothing is
installed or downloaded.
