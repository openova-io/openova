// Package owntoken holds the path of this Pod's own projected token, the one file
// a stored kubeconfig may name (see kubeconfigrules). It is a package of its
// own so that only kubeconfigrules reads the value and only kubeconfigrulestest
// can set it.
package owntoken

// File is where the kubelet projects the service account token of a Pod.
var File = "/var/run/secrets/kubernetes.io/serviceaccount/token"
