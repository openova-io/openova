# bp-huawei-cloud-controller

**Status**: Bootstrap-kit slot 55c, listed only by the Huawei provider overlay
(`clusters/_template/providers/huawei/kustomization.yaml`). Default off.

1. **What it is.** The Huawei plug-in of the cloud controller of a Sovereign on
   Huawei Cloud Stack, where no cloud controller manager runs. Today it carries
   one job: the VPC route reconciler of the pod address ranges
   (`chart/templates/vpc-podcidr-route-reconciler.yaml`). Each node's pod
   address range (`Node.spec.podCIDR`) gets one route in the cluster's own VPC
   route table whose next hop is the node's ECS, so traffic from a Pod in one
   region reaches the node that owns the destination Pod. The routes it writes
   carry a marker in their description; routes without it are never touched.
2. **Its role in Catalyst.** Control plane, host cluster only (namespace
   `kube-system`). It used to live in `bp-cilium`; it moved here so the shared
   network chart holds no Huawei wiring. The objects keep their names and their
   component label `vpc-podcidr-route-reconciler`, which the kube-system
   network policy of `bp-network-policies` selects.
3. **Canonical docs.** [`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md)
   (bootstrap-kit slots, provider packs) and
   [`docs/GLOSSARY.md`](../../docs/GLOSSARY.md).
4. **Configuration.**

   | Value | Default | Meaning |
   |---|---|---|
   | `enabled` | `false` | Master gate; the release of slot 55c sets it true. |
   | `cloud` | none, required | The cloud's API domain; the VPC endpoint is `https://vpc.<huaweiRegion>.<cloud>/`. The release sets it from `${CLOUD_API_DOMAIN}`. |
   | `huaweiRegion` | none, required | The region, lifted by the release from Secret `flux-system/cloud-credentials` (key `huawei-region`) through `valuesFrom`. |
   | `huaweiAccessKey`, `huaweiSecretKey`, `huaweiProjectId` | none, required | The credentials, lifted by the release from Secret `flux-system/cloud-credentials` (keys `huawei-ak`, `huawei-sk`, `huawei-project-id`) through `valuesFrom`; plaintext never lands in git. |
   | `image` | `harbor.openova.io/proxy-dockerhub/alpine/k8s:1.30.0` | The toolbox image the reconcile script runs in. |
   | `intervalSeconds` | `30` | Seconds between two reconcile passes. |

   Switched on, a render without any of the five required values fails with
   the name of the missing value.
5. **Operations.** One replica (`Recreate`), stateless: the VPC route table is
   the state, read again on every pass. Each region's cluster runs its own copy
   against its own route table. On a cloud other than Huawei the chart is never
   installed, so pod routing there is untouched. Chart test:
   `bash chart/tests/render.sh chart`.
