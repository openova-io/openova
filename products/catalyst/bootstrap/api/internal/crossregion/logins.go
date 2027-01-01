package crossregion

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/deploymentbearer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/kubeconfigrules"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/released"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller"
)

// The logins of the further regions. This API keeps one kubeconfig for every
// further region of its Sovereign, reads that region with it, and gives the
// same documents to the Sovereign's services and Jobs as one Secret. Until the
// release they carry a login that the parent passed on. The cutover step
// parent-release makes a login of the Sovereign's own in each region and hands
// them here (LoginRoute); it ends the former login afterwards.
//
// A new login takes the place of the old one only when all of them open their
// regions: until then no document is changed.
const (
	// loginAccount is the account of the new logins, kube-system/region-peer
	// (core/cmd/sovereign-ops/internal/release/regionpeer.go). A login proves
	// itself by reading its own account, which needs the rights it is made for.
	loginAccount = "region-peer"
	// loginCaller is the ServiceAccount of the cutover step.
	loginCaller = "sovereign-ops"

	loginProbeFor = 15 * time.Second
	maxLogins     = 1 << 20
)

// LoginStore is where the kubeconfigs of the further regions are kept.
type LoginStore interface {
	// Files names the stored kubeconfig of every further region by its key.
	Files() (map[string]string, error)
	// Store replaces the kubeconfig of one further region and has this process
	// read the region with it from then on.
	Store(region, path string, doc []byte) error
	// Publish gives every stored kubeconfig to the services and Jobs.
	Publish(ctx context.Context) error
}

// LoginRoute serves POST /api/v1/internal/region-logins/renew.
type LoginRoute struct {
	Kept    LoginStore
	Clients func() (kubernetes.Interface, error)
	Log     *slog.Logger

	// probe asks a region with a document; nil is probeLogin.
	probe func(ctx context.Context, doc []byte) error
	mu    sync.Mutex
}

// Renewed is the answer of the route.
type Renewed struct {
	Regions []string `json:"regions"`
	Changed []string `json:"changed"`
}

// HandleRenew takes {"logins": {"<region key>": "<token>"}}.
//
//   - 503 not-a-sovereign: SOVEREIGN_FQDN is empty.
//   - 401 missing-bearer, 502 token-review-failed, 403 unauthorized-sa: the
//     caller is not the ServiceAccount of the cutover step.
//   - 400 invalid-body, 404 unknown-region: nothing is changed.
//   - 502 region-not-reached: a region does not open with its new login, and
//     no kubeconfig is changed.
//   - 500 not-stored: the call is to be repeated.
//   - 200 Renewed: every named region is read with its new login. A repeat
//     changes nothing.
func (rt *LoginRoute) HandleRenew(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	bearer := deploymentbearer.Token(r.Header.Get("Authorization"))
	if bearer == "" {
		loginError(w, http.StatusUnauthorized, "missing-bearer", "Authorization: Bearer <serviceaccount-token> header is required")
		return
	}
	if strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) == "" {
		loginError(w, http.StatusServiceUnavailable, "not-a-sovereign", "SOVEREIGN_FQDN is empty: this process does not serve a Sovereign")
		return
	}
	core, err := rt.Clients()
	if err != nil {
		loginError(w, http.StatusBadGateway, "token-review-failed", err.Error())
		return
	}
	user, err := sacaller.Validate(r.Context(), core, released.CallerAudience, bearer)
	if err != nil {
		loginError(w, http.StatusBadGateway, "token-review-failed", err.Error())
		return
	}
	ns := strings.TrimSpace(os.Getenv("CATALYST_CUTOVER_NAMESPACE"))
	if ns == "" {
		ns = "catalyst"
	}
	if want := "system:serviceaccount:" + ns + ":" + loginCaller; user != want {
		rt.Log.Warn("region logins: refused a caller", "caller", user)
		loginError(w, http.StatusForbidden, "unauthorized-sa", fmt.Sprintf("token resolved to %q, not %q", user, want))
		return
	}
	var body struct {
		Logins map[string]string `json:"logins"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxLogins)).Decode(&body); err != nil || len(body.Logins) == 0 {
		loginError(w, http.StatusBadRequest, "invalid-body", `expect JSON {"logins": {"<region key>": "<token>"}}`)
		return
	}
	done, code, err := rt.renew(r.Context(), body.Logins)
	if err != nil {
		status := map[string]int{"unknown-region": http.StatusNotFound, "region-not-reached": http.StatusBadGateway}[code]
		if status == 0 {
			status = http.StatusInternalServerError
		}
		rt.Log.Error("region logins: not renewed", "reason", code, "err", err)
		loginError(w, status, code, err.Error())
		return
	}
	rt.Log.Info("region logins: every further region is read with the Sovereign's own login", "regions", done.Regions, "changed", done.Changed)
	loginJSON(w, http.StatusOK, done)
}

// renew proves every login first and changes a document only afterwards. The
// string names the refusal.
func (rt *LoginRoute) renew(ctx context.Context, logins map[string]string) (Renewed, string, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	files, err := rt.Kept.Files()
	if err != nil {
		return Renewed{}, "not-stored", err
	}
	probe := rt.probe
	if probe == nil {
		probe = probeLogin
	}
	out := Renewed{Regions: slices.Sorted(maps.Keys(logins)), Changed: []string{}}
	docs := map[string][]byte{}
	for _, region := range out.Regions {
		path, ok := files[region]
		if !ok {
			return Renewed{}, "unknown-region", fmt.Errorf("no kubeconfig of a region %q is stored", region)
		}
		raw, err := os.ReadFile(path) // #nosec G304 -- the path of a stored kubeconfig, from this API's own folder
		if err != nil {
			return Renewed{}, "not-stored", fmt.Errorf("region %s: %w", region, err)
		}
		doc, err := withLogin(raw, logins[region])
		if err != nil {
			return Renewed{}, "not-stored", fmt.Errorf("region %s: %w", region, err)
		}
		if err := probe(ctx, doc); err != nil {
			return Renewed{}, "region-not-reached", fmt.Errorf("region %s with its new login: %w", region, err)
		}
		if !bytes.Equal(raw, doc) {
			docs[region] = doc
		}
	}
	for _, region := range slices.Sorted(maps.Keys(docs)) {
		if err := rt.Kept.Store(region, files[region], docs[region]); err != nil {
			return Renewed{}, "not-stored", fmt.Errorf("region %s: %w", region, err)
		}
		out.Changed = append(out.Changed, region)
	}
	if err := rt.Kept.Publish(ctx); err != nil {
		return Renewed{}, "not-stored", err
	}
	return out, "", nil
}

// withLogin is the kubeconfig raw with token as the only login of its current
// context, and raw itself when it carries that token already.
func withLogin(raw []byte, token string) ([]byte, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("the login is empty")
	}
	cfg, err := kubeconfigrules.Load(raw)
	if err != nil {
		return nil, err
	}
	current := cfg.Contexts[cfg.CurrentContext]
	if current == nil || cfg.AuthInfos[current.AuthInfo] == nil {
		return nil, errors.New("the stored kubeconfig has no user in its current context")
	}
	user := cfg.AuthInfos[current.AuthInfo]
	if user.Token == token && len(user.ClientKeyData) == 0 && user.Password == "" {
		return raw, nil
	}
	user.Token, user.ClientCertificateData, user.ClientKeyData, user.Username, user.Password = token, nil, nil, "", ""
	return clientcmd.Write(*cfg)
}

// probeLogin asks the region of doc for the account of the login.
func probeLogin(ctx context.Context, doc []byte) error {
	cfg, err := kubeconfigrules.RESTConfig(doc)
	if err != nil {
		return err
	}
	cfg.Timeout = loginProbeFor
	core, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	_, err = core.CoreV1().ServiceAccounts(metav1.NamespaceSystem).Get(ctx, loginAccount, metav1.GetOptions{})
	return err
}

func loginJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func loginError(w http.ResponseWriter, status int, code, detail string) {
	loginJSON(w, status, map[string]string{"error": code, "detail": detail})
}
