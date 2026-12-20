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
| - | Commerce offer | BSS (commerce and billing) | `docs/contracts/commerce-offer.schema.json`; the default offer `core/controllers/pkg/offer/default-offer.json` is checked against it by `tools/guards/cmd/check-commerce-offer` (job tree-guards) |

How to read the table:

- The file column gives the path at which the owning area publishes the
  contract. A file is present once the work package that publishes it has
  merged. Until then the row says where it will be.
- "not published yet" means that no path is fixed for that contract.
- The contract file of every area lives in this folder, beside this index.
  There are two exceptions. The gate manifest lives with the plan, in
  `docs/ledger/`. The two schemas of C2 live in `infra/providers/_contract/`,
  because the API image and the provider modules read them there.
- Only the owning area changes a contract file.

C7, the gate manifest, is checked on every pull request by the workflow
`gate-manifest`. Its rules are written at the head of
`scripts/acceptance-gate.py`.

C3 is checked on every pull request by the workflow `check-contracts-ctl`. Its
rules are written at the head of `scripts/check-event-subjects.py`.

C9 is checked on every pull request by the workflow `check-generated-docs`,
and on every change to catalyst-api by the test `TestMutatingRoutesContract`.
Its rules are written at the head of `scripts/generators/mutating-routes.py`.

C2 is checked on every pull request by the workflow `check-provider-contract`.
Its rules are written at the head of `scripts/check-provider-contract.sh`.

C5's kit keys have two writers. First boot writes most of them into the
ConfigMap `sovereign-variables`. A few are given from Git instead, because
they are a fact of the cloud and not of one Sovereign: the provider pack of
each cloud holds them in its ConfigMap `pack-substitutes`
(`clusters/_template/providers/<cloud>/pack-substitutes.yaml`), which the
Kustomization `bootstrap-kit` reads before `sovereign-variables`, so a value
first boot writes wins. Those keys are `UPSTREAM_RESOLVERS_YAML` on every
cloud and `CLOUD_API_DOMAIN` on the first cloud (the second cloud's first
boot writes its own). The test `TestProviderPack_OverlayRules`
(`tests/e2e/bootstrap-kit/provider_pack_cld144_test.go`) refuses a pack key
that is not in `c5-kit-keys.txt`.
