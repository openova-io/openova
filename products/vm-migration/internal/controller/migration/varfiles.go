package migration

// The pack's variable files (landing.varFiles) name ConfigMaps by name alone,
// and a Workspace reads a ConfigMap of its own namespace only. Their writers
// keep them in the namespace of the Sovereign's infrastructure, while the
// landing Workspaces live in the controller's namespace (contract C6). So,
// before it makes a landing Workspace and before it moves one to its server,
// the controller keeps in the Workspace's namespace a copy of each ConfigMap
// a variable file names, read by name from InfraNamespace. It copies no
// Secret: the controller holds no credential, and a variable file of a Secret
// is refused when the controller starts.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// InfraNamespace is the namespace the writers keep the documents in
	// that the pack's variable files name.
	InfraNamespace = "catalyst-infra"
	// LabelCopyOf marks a ConfigMap the controller keeps as a copy; its value
	// is the namespace of the source. A ConfigMap without it is never
	// overwritten.
	LabelCopyOf = "migration.openova.io/copy-of"
)

// The sources of a variable file of a Workspace.
const (
	varFileConfigMap = "ConfigMapKey"
	varFileSecret    = "SecretKey"
)

// varFile is what the copy reads of one variable file entry.
type varFile struct {
	Source          string `json:"source"`
	ConfigMapKeyRef *struct {
		Name string `json:"name"`
	} `json:"configMapKeyRef"`
}

// VarFileConfigMaps returns the names of the ConfigMaps the variable files
// read, each once, in their order. It refuses a variable file of a Secret and
// one of a ConfigMap without a name; an inline one names nothing.
func VarFileConfigMaps(files []json.RawMessage) ([]string, error) {
	var names []string
	seen := map[string]bool{}
	for i, raw := range files {
		var f varFile
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, fmt.Errorf("landing.varFiles[%d] is not a variable file: %w", i, err)
		}
		switch f.Source {
		case varFileSecret:
			return nil, fmt.Errorf("landing.varFiles[%d] reads a Secret: the migration controller holds no credential, so a landing variable file is a ConfigMap or inline", i)
		case varFileConfigMap:
			if f.ConfigMapKeyRef == nil || f.ConfigMapKeyRef.Name == "" {
				return nil, fmt.Errorf("landing.varFiles[%d] reads a ConfigMap and names none", i)
			}
			if !seen[f.ConfigMapKeyRef.Name] {
				seen[f.ConfigMapKeyRef.Name] = true
				names = append(names, f.ConfigMapKeyRef.Name)
			}
		}
	}
	return names, nil
}

// copyVarFiles keeps in the Migration's namespace a copy of each ConfigMap
// the variable files read, equal to its source in InfraNamespace. Both are
// read by name from the API server, never listed. A non-empty problem says
// why the copies are not all there: a source that does not exist, or a
// ConfigMap of that name that is not a copy.
func (p *pass) copyVarFiles(ctx context.Context) (string, error) {
	names, err := VarFileConfigMaps(p.r.Config.VarFiles)
	if err != nil {
		return err.Error(), nil
	}
	for _, name := range names {
		source := &corev1.ConfigMap{}
		err := p.r.Reader.Get(ctx, client.ObjectKey{Namespace: InfraNamespace, Name: name}, source)
		if notFound(err) {
			return fmt.Sprintf("the ConfigMap %s/%s that the landing variable files read does not exist", InfraNamespace, name), nil
		}
		if err != nil {
			return "", err
		}
		copied := &corev1.ConfigMap{}
		err = p.r.Reader.Get(ctx, client.ObjectKey{Namespace: p.mig.Namespace, Name: name}, copied)
		switch {
		case notFound(err):
			copied = &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: p.mig.Namespace, Name: name, Labels: map[string]string{LabelCopyOf: InfraNamespace}},
				Data:       source.Data,
				BinaryData: source.BinaryData,
			}
			if err := p.r.Client.Create(ctx, copied); err != nil {
				return "", err
			}
		case err != nil:
			return "", err
		case copied.Labels[LabelCopyOf] != InfraNamespace:
			return fmt.Sprintf("the ConfigMap %s/%s is not a copy of %s/%s (no label %s=%s), so it is not overwritten",
				p.mig.Namespace, name, InfraNamespace, name, LabelCopyOf, InfraNamespace), nil
		case !maps.Equal(copied.Data, source.Data) || !maps.EqualFunc(copied.BinaryData, source.BinaryData, bytes.Equal):
			copied.Data, copied.BinaryData = source.Data, source.BinaryData
			if err := p.r.Client.Update(ctx, copied); err != nil {
				return "", err
			}
		}
	}
	return "", nil
}
