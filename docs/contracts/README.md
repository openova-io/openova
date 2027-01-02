# Contracts

A contract is an interface that more than one area builds against. It is fixed
before the work that depends on it starts, and it is published as a file. This
page is the index: one row for each of the nine numbered contracts, C1 to C9,
and one for each contract an area publishes beside them (no number).

| Contract | Name | Owning area | File |
|---|---|---|---|
| C1 | Blueprint schema | SVC (service model) | not published yet |
| C2 | Cloud profile | CLD (cloud abstraction) | `infra/providers/_contract/cloudprofile.schema.json` and `infra/providers/_contract/pack.schema.json` |
| C3 | Event subjects | CTL (control plane) | `docs/contracts/C3-event-subjects.yaml`, `docs/contracts/C3-alert-changed-v1.schema.json` and `docs/contracts/C3-entitlement-decision-v1.schema.json` |
| C4 | Git layout and commit library | CTL (control plane) | `docs/contracts/C4-git-layout-and-commit-library.md` |
| C5 | Upstream variables | SOV (Sovereign lifecycle) | `docs/contracts/c5-upstream-variables.schema.json` and `docs/contracts/c5-kit-keys.txt` |
| C6 | Crossplane 2 conventions | CLD (cloud abstraction) | `docs/contracts/c6-crossplane-conventions.md` |
| C7 | Gate manifest | FND (foundation gate and hygiene) | `docs/ledger/gates.yaml` |
| C8 | Seal provider | SEC (secrets and trust) | `docs/contracts/c8-seal-provider.md` |
| C9 | Mutating-route table | CTL (control plane) | `docs/contracts/C9-mutating-routes.yaml` |
| - | Given machine | INF (infrastructure) | `core/cmd/sovereign-ops/internal/firstboot/given-machine.schema.json`; the test `TestContractAgreesWithTheProgram` in `core/cmd/sovereign-ops/internal/firstboot` holds it to the program's own types |
| - | Commerce offer | BSS (commerce and billing) | `docs/contracts/commerce-offer.schema.json`; the default offer `core/controllers/pkg/offer/default-offer.json` is checked against it by `tools/guards/cmd/check-commerce-offer` (job tree-guards) |
| - | Notification API | BSS (commerce and billing) | `docs/contracts/notification-v1.openapi.yaml`; an operation marked `x-status: planned` is decided in `docs/adr/0044-notification-service-of-a-parent-sovereign.md` and not built yet |
| - | The parent's access | SOV (Sovereign lifecycle) | `docs/contracts/sovereign-parent-access.schema.json`; the test `TestTheContractNamesEveryField` of catalyst-api holds the answer against it |
| - | Sign-in, version 1 | SEC (secrets and trust) | `docs/contracts/sign-in-v1.md`; its section 10 says which parts are served today and which are decided and not built yet |

How to read the table:

- The file column gives the path at which the owning area publishes the
  contract. A file is present once the work package that publishes it has
  merged. Until then the row says where it will be.
- "not published yet" means that no path is fixed for that contract.
- The contract file of every area lives in this folder, beside this index.
  There are three exceptions. The gate manifest lives with the plan, in
  `docs/ledger/`. The two schemas of C2 live in `infra/providers/_contract/`,
  because the API image and the provider modules read them there. The schema of
  a given machine lives beside the program that reads it, so a change to it
  starts that program's tests.
- Only the owning area changes a contract file.

C7, the gate manifest, is checked on every pull request by the workflow
`gate-manifest`. Its rules are written at the head of
`scripts/acceptance-gate.py`.

C3 is checked on every pull request by the workflow `check-contracts-ctl`. Its
rules are written at the head of `scripts/check-event-subjects.py`.
`docs/contracts/C3-examples/` holds one stored example of each event that goes
through the outbox (`core/services/shared/outbox`): the relay's test
`TestOutboxEnvelopeMatchesC3` and the consumers' tests
`TestReadsOrganizationEvents` read the same files.

C9 is checked on every pull request by the workflow `tree-guards`,
and on every change to catalyst-api by the test `TestMutatingRoutesContract`.
Its rules are written at the head of `tools/guards/cmd/mutating-routes/main.go`.

C2 is checked on every pull request by the workflow `check-provider-contract`.
Its rules are written at the head of `scripts/check-provider-contract.sh`.
