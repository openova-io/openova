# UAT — Console regression list

The 286 rows of this list are no longer walked by hand. Each row has exactly one line in
[`uat-row-map.csv`](uat-row-map.csv), the frozen denominator of 286 (docs/PROTOCOL.md §10):

- `test:<check>,<test file>`: a browser test of the gate asserts the row's clause, in the check's folder under
  `products/catalyst/bootstrap/ui/e2e/gate/` or `core/marketplace/e2e/gate/`, titled with the row id;
- `covered:<check>`: another gate check asserts the row;
- `retire:ADR-<n>`: a decision record retires the row.

`python3 scripts/plan.py render` prints `Console regression: N of 286` at the head of `docs/ledger/TRACKER.md`:
N counts the rows whose check, or covering check, is green in the gate verdict
(`python3 scripts/acceptance-gate.py verdict`). `cd tools/guards && go run ./cmd/check-uat-row-map` holds the map
against this file and the gate's checks. The rows as they were last walked, with their evidence, are in the history
of this file (`git log -p -- docs/ledger/UAT.md`); the hand-walk tooling that wrote them was removed by FND-166.
