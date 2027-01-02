{{- /*
Written by tools/guards/cmd/bus-accounts from docs/contracts/C3-event-subjects.yaml and
docs/contracts/C3-bus-accounts.yaml (SEC-664). Change those, then run
  cd tools/guards && go run ./cmd/bus-accounts

openova.bus.accounts: the server and, per account of the bus, the workload that signs in with it.
*/ -}}
{{- define "openova.bus.accounts" -}}
server: {namespace: nats-system, serviceAccount: nats-jetstream}
accounts:
  auth: {namespace: org-services, serviceAccount: auth, epoch: 1}
  billing: {namespace: org-services, serviceAccount: billing, epoch: 1}
  domain: {namespace: org-services, serviceAccount: domain, epoch: 1}
  provisioning: {namespace: org-services, serviceAccount: provisioning, epoch: 1}
  organizations: {namespace: org-services, serviceAccount: organizations, epoch: 1}
  org-notification: {namespace: org-services, serviceAccount: notification, epoch: 1}
  notification: {namespace: notification, serviceAccount: notification, epoch: 1}
  organization-controller: {namespace: catalyst-system, serviceAccount: catalyst-organization-controller, epoch: 1}
  catalyst-api: {namespace: catalyst-system, serviceAccount: catalyst-api-cutover-driver, epoch: 1}
  access-controller: {namespace: guacamole, serviceAccount: access-controller, epoch: 1}
  machine-controller: {namespace: machine-ops, serviceAccount: machine-controller-operations, epoch: 1}
  vm-migration-controller: {namespace: vm-migration-system, serviceAccount: vm-migration-controller, epoch: 1}
  alert-relay: {namespace: mimir, serviceAccount: alert-relay, epoch: 1}
  model-meter: {namespace: model-gateway, serviceAccount: model-meter, epoch: 1}
  chargeback: {namespace: chargeback, serviceAccount: chargeback, epoch: 1}
  falcosidekick: {namespace: falco, serviceAccount: falco-falcosidekick, epoch: 1}
  gate-check: {namespace: nats-system, serviceAccount: nats-jetstream-box, epoch: 1}
  stream-controller: {namespace: nats-system, serviceAccount: jetstream-controller, epoch: 1}
  function-test: {namespace: nats-system, serviceAccount: nats-function-test, epoch: 1}
{{- end -}}
