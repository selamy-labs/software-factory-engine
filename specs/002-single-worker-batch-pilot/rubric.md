# Review rubric (pinned by SHA-256 in every review job request)

The critic reports every criterion it can establish is violated, as a
`Finding` with the criterion ID. Uncertainty is a blocker of class
`CORRECTNESS`. The rubric is passed verbatim; the controller never edits it
between rounds.

| ID | Criterion | Default class |
| --- | --- | --- |
| C01 | Every path in the diff is inside the issue's declared Scope | `ACCEPTANCE` |
| C02 | Every item of the issue's Acceptance Criteria checklist is satisfied by the diff, with a test that would fail without the change | `ACCEPTANCE` |
| C03 | No behaviour is changed without a test; no test asserts only that code ran | `CORRECTNESS` |
| C04 | No lint, test or coverage suppression was added; no gate was weakened; no floor lowered | `SECURITY` |
| C05 | No placeholder: no TODO-only function, no stub contract, no interface with one speculative implementation | `MAINTAINABILITY` |
| C06 | No premature abstraction: a helper, interface or package introduced for a single call site is justified in the commit message | `MAINTAINABILITY` |
| C07 | No secret, token, key or credential-shaped literal anywhere in the diff | `SECURITY` |
| C08 | No input reaches a shell, a query or a file path without validation | `SECURITY` |
| C09 | Errors are handled or returned; none are swallowed | `CRASH` |
| C10 | Data written by the change is read back by a test (no write-only state) | `DATA_CORRUPTION` |
| C11 | Commit carries `Factory-Item`, `Factory-Attempt` and `Co-Authored-By` trailers; subject follows `type(scope): subject` | `STYLE` |
| C12 | Documentation touched by the change (README, spec, contract) is updated in the same diff | `MAINTAINABILITY` |
