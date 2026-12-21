package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Status is what the agent publishes: the node's public key, the listen port,
// readiness and each peer's measurement. It never holds the private key.
type Status struct {
	PublicKey  string
	ListenPort int
	Ready      bool
	// Reason says why the tunnel was not set up; empty when it was.
	Reason string
	Peers  []PeerStatus
}

// PeerStatus is the measurement of one peer.
type PeerStatus struct {
	Name      string `json:"name"`
	PublicKey string `json:"publicKey"`
	// LatestHandshake is the time of the latest handshake in RFC 3339, or
	// empty when there was none.
	LatestHandshake string `json:"latestHandshake"`
	HandshakeFresh  bool   `json:"handshakeFresh"`
	PeerReachable   bool   `json:"peerReachable"`
}

// StatusWriter publishes the status and removes it.
type StatusWriter interface {
	Write(ctx context.Context, st Status) error
	Delete(ctx context.Context) error
}

const statusLabel = "app.kubernetes.io/name"

// configMapStatus keeps the status in one ConfigMap: publicKey, listenPort,
// ready, reason, and peers as a JSON list.
type configMapStatus struct {
	Client    kubernetes.Interface
	Namespace string
	Name      string
}

func (st Status) data() (map[string]string, error) {
	peers := st.Peers
	if peers == nil {
		peers = []PeerStatus{}
	}
	p, err := json.Marshal(peers)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"publicKey":  st.PublicKey,
		"listenPort": strconv.Itoa(st.ListenPort),
		"ready":      strconv.FormatBool(st.Ready),
		"reason":     st.Reason,
		"peers":      string(p),
	}, nil
}

// Write creates the ConfigMap, or updates it when its data differs.
func (s configMapStatus) Write(ctx context.Context, st Status) error {
	data, err := st.data()
	if err != nil {
		return err
	}
	cms := s.Client.CoreV1().ConfigMaps(s.Namespace)
	cm, err := cms.Get(ctx, s.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = cms.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      s.Name,
				Namespace: s.Namespace,
				Labels:    map[string]string{statusLabel: "site-tunnel"},
			},
			Data: data,
		}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create the ConfigMap %s/%s: %w", s.Namespace, s.Name, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the ConfigMap %s/%s: %w", s.Namespace, s.Name, err)
	}
	if maps.Equal(cm.Data, data) && cm.Labels[statusLabel] == "site-tunnel" {
		return nil
	}
	cm = cm.DeepCopy()
	cm.Data = data
	if cm.Labels == nil {
		cm.Labels = map[string]string{}
	}
	cm.Labels[statusLabel] = "site-tunnel"
	if _, err := cms.Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update the ConfigMap %s/%s: %w", s.Namespace, s.Name, err)
	}
	return nil
}

// Delete removes the ConfigMap; a ConfigMap that is already gone is no error.
func (s configMapStatus) Delete(ctx context.Context) error {
	err := s.Client.CoreV1().ConfigMaps(s.Namespace).Delete(ctx, s.Name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete the ConfigMap %s/%s: %w", s.Namespace, s.Name, err)
	}
	return nil
}
