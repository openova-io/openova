package gitops

// The Secrets of one Organization that the organization-controller reads, each
// by its name. Their names are made with the Organization, so no Role of the
// chart can hold them; the Roles come with the Organization's boundary tree,
// which every region's Flux applies, and go with it. The Secrets whose names
// are fixed stand in the chart
// (products/catalyst/chart/templates/controllers/organization-controller-secrets-role.yaml).
const controllerSecretsRBACDoc = "controller-secrets-rbac.yaml" //nolint:gosec // G101: a file name

// controllerSecretsRBACTemplate: the two copies that the controller judges by
// their metadata (secret_copies.go of package controller).
const controllerSecretsRBACTemplate = `apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: organization-controller-{{ .Slug }}
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["ghcr-pull"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: organization-controller-{{ .Slug }}
  namespace: {{ .Slug }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: organization-controller-{{ .Slug }}
subjects:
  - kind: ServiceAccount
    name: {{ .ControllerServiceAccount }}
    namespace: {{ .ControllerNamespace }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: organization-controller-{{ .Slug }}
  namespace: flux-system
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["tenant-{{ .Slug }}-kubeconfig"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: organization-controller-{{ .Slug }}
  namespace: flux-system
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: organization-controller-{{ .Slug }}
subjects:
  - kind: ServiceAccount
    name: {{ .ControllerServiceAccount }}
    namespace: {{ .ControllerNamespace }}
`

// consoleCertificateRBACTemplate: the issued certificate of the Organization's
// console, which the controller copies into the other regions.
const consoleCertificateRBACTemplate = `---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: organization-controller-{{ .Slug }}-console
  namespace: {{ .ConsoleCertificateNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["{{ .ConsoleCertificate }}"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: organization-controller-{{ .Slug }}-console
  namespace: {{ .ConsoleCertificateNamespace }}
  labels:
    openova.io/organization: {{ .Slug }}
    openova.io/managed-by: catalyst
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: organization-controller-{{ .Slug }}-console
subjects:
  - kind: ServiceAccount
    name: {{ .ControllerServiceAccount }}
    namespace: {{ .ControllerNamespace }}
`
