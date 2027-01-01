package intent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// recordKept is how long the record keeps a value that neither the file of
// before nor the written one holds: a commit that did not land, or one that
// waits in a pull request.
const recordKept = 30 * 24 * time.Hour

// ApplicationRecords keeps, outside Git, what this API wrote into the files of
// the Applications itself: digests in one ConfigMap per Application
// (validate.RecordName), in the platform's own namespace. The
// application-controller asks it which values of the platform's names, and
// which Blueprint that is not listed, came from here; a commit made by hand in
// the Organization's repository looks the same in Git and is not in it
// (ADR-0078).
type ApplicationRecords struct {
	Client    func() (kubernetes.Interface, error)
	Namespace string
	Now       func() time.Time // nil: time.Now
}

type adoptedKey struct{}

// asFound marks the commits of an adoption: it writes down what the cluster
// runs, so nothing in it is recorded as the platform's.
func asFound(ctx context.Context) context.Context { return context.WithValue(ctx, adoptedKey{}, true) }

// before records what change writes that the files do not hold yet, so that the
// controller never sees a value of this API ahead of its record. A value the
// file holds already is not recorded: it may come from a person's own commit,
// and an edit from the console that leaves it alone does not make it the
// platform's. When it cannot be recorded nothing is committed. The returned
// function drops the records of the deleted Applications once the change is
// committed.
func (a *ApplicationRecords) before(ctx context.Context, git gitwrite.Writer, org string, change gitwrite.Change) (committed func(), err error) {
	if a == nil {
		return func() {}, nil
	}
	var gone []corev1.ConfigMap
	for _, f := range change.Files {
		name, isApplication := applicationOfPath(f.Path)
		if !isApplication {
			continue
		}
		if f.Op == gitwrite.OpDelete {
			if cm := a.get(ctx, org, name); cm != nil {
				gone = append(gone, *cm)
			}
			continue
		}
		if ctx.Value(adoptedKey{}) != nil {
			continue
		}
		now, err := valuesOf(f.Content)
		if err != nil {
			return nil, fmt.Errorf("intent: record %s: %w", f.Path, err)
		}
		// The file as the commit will find it: another one fails the commit's
		// own precondition, and judged against it a value of somebody else
		// could be taken for new.
		content, sha, err := git.Read(ctx, change.Scope, change.Repo, f.Path)
		if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
			return nil, err
		}
		if f.IfMatch != "" && f.IfMatch != sha && (f.IfMatch != gitwrite.AbsentSHA || sha != "") {
			return nil, &gitwrite.ConflictError{Path: f.Path, Want: f.IfMatch, Current: sha}
		}
		// A file that cannot be read holds nothing this API wrote.
		was, _ := valuesOf(content)
		if err := a.write(ctx, org, name, was, now); err != nil {
			return nil, fmt.Errorf("intent: the record of Application %s cannot be written, nothing is committed: %w", name, err)
		}
	}
	return func() { a.drop(ctx, gone) }, nil
}

// applicationOfPath is the Application whose file path is.
func applicationOfPath(path string) (string, bool) {
	name, ok := strings.CutPrefix(path, ApplicationsDir+"/")
	if !ok || strings.Contains(name, "/") {
		return "", false
	}
	if yml, ok := strings.CutSuffix(name, ".yml"); ok {
		return yml, true
	}
	return strings.CutSuffix(name, ".yaml")
}

// valuesOf are the digests of an Application file: its Blueprint and each of
// its parameters. Numbers keep their digits. Empty content holds none.
func valuesOf(content []byte) (map[string]bool, error) {
	if len(content) == 0 {
		return nil, nil
	}
	raw, err := yaml.YAMLToJSON(content)
	if err != nil {
		return nil, err
	}
	var file struct {
		Spec struct {
			BlueprintRef struct {
				Name string `json:"name"`
			} `json:"blueprintRef"`
			Parameters map[string]interface{} `json:"parameters"`
		} `json:"spec"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&file); err != nil {
		return nil, err
	}
	blueprint := file.Spec.BlueprintRef.Name
	out := map[string]bool{validate.BlueprintDigest(blueprint): true}
	for _, leaf := range validate.Leaves(blueprint, file.Spec.Parameters) {
		out[leaf.Digest] = true
	}
	return out, nil
}

// write brings the record of one Application to now: what now holds and was
// does not is the platform's from here on. An older entry stays while one of
// the two files holds it, and recordKept after it was written otherwise.
func (a *ApplicationRecords) write(ctx context.Context, org, name string, was, now map[string]bool) error {
	client, err := a.Client()
	if err != nil {
		return err
	}
	at := time.Now()
	if a.Now != nil {
		at = a.Now()
	}
	stamp := at.UTC().Format(time.RFC3339)
	records := client.CoreV1().ConfigMaps(a.Namespace)
	changed := func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) || apierrors.IsNotFound(err)
	}
	return retry.OnError(retry.DefaultBackoff, changed, func() error {
		cm, err := records.Get(ctx, validate.RecordName(org, name), metav1.GetOptions{})
		missing := apierrors.IsNotFound(err)
		if missing {
			cm = &corev1.ConfigMap{ObjectMeta: a.meta(validate.RecordName(org, name))}
		} else if err != nil {
			return err
		}
		data := map[string]string{}
		for digest, written := range cm.Data {
			when, err := time.Parse(time.RFC3339, written)
			if was[digest] || now[digest] || (err == nil && at.Sub(when) < recordKept) {
				data[digest] = written
			}
		}
		for digest := range now {
			if _, known := data[digest]; !was[digest] && !known {
				data[digest] = stamp
			}
		}
		if maps.Equal(data, cm.Data) || (missing && len(data) == 0) {
			return nil
		}
		cm.Data = data
		if missing {
			return a.create(ctx, client, cm)
		}
		_, err = records.Update(ctx, cm, metav1.UpdateOptions{})
		return err
	})
}

func (a *ApplicationRecords) meta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: a.Namespace,
		Labels: map[string]string{"app.kubernetes.io/managed-by": "catalyst-api", "app.kubernetes.io/component": "application-record"}}
}

func (a *ApplicationRecords) create(ctx context.Context, client kubernetes.Interface, cm *corev1.ConfigMap) error {
	_, err := client.CoreV1().ConfigMaps(a.Namespace).Create(ctx, cm, metav1.CreateOptions{})
	return err
}

// get is the record of one Application, nil when there is none or it cannot be
// read: then it stays behind.
func (a *ApplicationRecords) get(ctx context.Context, org, name string) *corev1.ConfigMap {
	client, err := a.Client()
	if err != nil {
		return nil
	}
	cm, err := client.CoreV1().ConfigMaps(a.Namespace).Get(ctx, validate.RecordName(org, name), metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return cm
}

// drop deletes the records of Applications whose files are gone, each as it was
// read before the commit: an Application of the same name created since keeps
// its own. A record that stays behind allows only what this API once wrote for
// an Application of this name, and the next one of that name takes it over.
func (a *ApplicationRecords) drop(ctx context.Context, gone []corev1.ConfigMap) {
	for _, cm := range gone {
		client, err := a.Client()
		if err != nil {
			return
		}
		_ = client.CoreV1().ConfigMaps(a.Namespace).Delete(ctx, cm.Name, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &cm.UID, ResourceVersion: &cm.ResourceVersion}})
	}
}
