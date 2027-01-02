# vm-migration-kinds

The platform's part of moving virtual machines: everything of [`bp-vm-migration`](../../products/vm-migration/README.md) that is not inside that product's own namespace.

- **Role in Catalyst:** an optional part of the platform, installed by the sovereign-admin together with the product, never part of the bootstrap kit. It is not an Application: an Organization's release runs as an account that may write no cluster-wide object ([ADR-0070](../../docs/adr/0070-an-applications-release-runs-as-the-account-of-its-namespace.md), [ADR-0078](../../docs/adr/0078-the-rules-for-an-applications-release-hold-for-every-way-it-is-written.md)).
- **What it brings:** the six definitions of `migration.openova.io` (generated from `products/vm-migration/api`), the controller's ClusterRole, its Role in `catalyst-infra` for the pack's variable files, and the two landing rules.
- **Values:** `namespace`, the product's namespace; `landing.enabled`, `landing.moduleSource` and `landing.varFiles`, from the same ConfigMap `provider-values-vm-migration` the product reads.

## Operation

- **Install** both files of `products/vm-migration/deploy/`. The product's release depends on this one, so the definitions and the landing rules stand before the controller starts.
- **Upgrade of an installation whose product chart still brought these objects:** apply this release first. Its objects have names of their own, so both sets stand side by side; the product's upgrade then removes its old ones. The definitions stay as they are: Helm never deletes a definition of a chart's folder `crds`, and with it no migration object.
- **Uninstall:** the product first, then this one. The definitions and the objects of their kinds stay.
