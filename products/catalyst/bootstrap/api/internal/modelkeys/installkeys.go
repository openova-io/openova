package modelkeys

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	// InstallVaultAddrEnv is the address of the secret store that keeps the keys
	// given for an installation. It is a setting of its own: CATALYST_OPENBAO_ADDR
	// stays empty on a control plane that has no Sovereign FQDN.
	InstallVaultAddrEnv = "CATALYST_INSTALL_VAULT_ADDR"
	// InstallVaultCAFileEnv is the file of the authority that signed that store's
	// listener certificate.
	InstallVaultCAFileEnv = "CATALYST_INSTALL_VAULT_CA_FILE"
	// InstallVaultNamespaceEnv is the namespace of this pod, the first segment of
	// the path; catalyst-system when it is not set.
	InstallVaultNamespaceEnv = "CATALYST_INSTALL_VAULT_NAMESPACE"

	// installKeysPath, below the namespace, lies in the subtree the role workload
	// reads for this service account; bp-openbao lets the producer catalyst-api
	// write install-keys-* there (its values, producers).
	installKeysPath = "/sa/catalyst-api-cutover-driver/install-keys-"
	// installKeysField holds the whole entry as one text.
	installKeysField = "keys"
)

// deploymentID is the grammar of the one variable part of the path.
var deploymentID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// InstallKeys is the provisioner.KeyVault in OpenBao: one entry per deployment
// below mounted/, written and removed as the producer catalyst-api and read as
// the workload role, which reads its own subtree only.
type InstallKeys struct {
	Bao       *Bao
	Namespace string
}

var _ provisioner.KeyVault = InstallKeys{}

// NewInstallKeys reads the settings. Without an address every call answers
// an error, so nothing is installed with keys that would be lost.
func NewInstallKeys(getenv func(string) string) InstallKeys {
	return InstallKeys{Namespace: cmp.Or(strings.TrimSpace(getenv(InstallVaultNamespaceEnv)), "catalyst-system"), Bao: &Bao{
		Addr:      strings.TrimRight(strings.TrimSpace(getenv(InstallVaultAddrEnv)), "/"),
		TokenFile: TokenFile,
		HTTP:      openbao.NewHTTPClient(strings.TrimSpace(getenv(InstallVaultCAFileEnv)), 15*time.Second),
	}}
}

// UseInstallKeys registers NewInstallKeys of the environment as the vault.
func UseInstallKeys() { provisioner.SetKeyVault(NewInstallKeys(os.Getenv)) }

func (v InstallKeys) path(id string) (string, error) {
	if v.Bao == nil || v.Bao.Addr == "" {
		return "", fmt.Errorf("%s is not set", InstallVaultAddrEnv)
	}
	if !deploymentID.MatchString(id) {
		return "", fmt.Errorf("the deployment id %q is not [a-z0-9-]+", id)
	}
	return v.Namespace + installKeysPath + id + "/e1", nil
}

// Seal implements provisioner.KeyVault.
func (v InstallKeys) Seal(ctx context.Context, id string, sealed []byte) error {
	path, err := v.path(id)
	if err != nil {
		return fmt.Errorf("%w: %w", provisioner.ErrNothingSealed, err)
	}
	version, _, err := v.Bao.Current(ctx, path)
	if err != nil {
		return fmt.Errorf("%w: %w", provisioner.ErrNothingSealed, err)
	}
	return v.Bao.Write(ctx, path, version, map[string]string{installKeysField: string(sealed)})
}

// Open implements provisioner.KeyVault. OpenBao answers 404 for an absent entry
// and for a mount that is not there: only the entry's versions say which.
func (v InstallKeys) Open(ctx context.Context, id string) ([]byte, error) {
	path, err := v.path(id)
	if err != nil {
		return nil, err
	}
	reader := *v.Bao
	reader.Role = intent.RobotTokenRole
	c, err := reader.login(ctx)
	if err != nil {
		return nil, err
	}
	data, err := c.GetKVv2(ctx, "mounted", path)
	if errors.Is(err, openbao.ErrSecretNotFound) {
		_, alive, cerr := v.Bao.Current(ctx, path)
		switch {
		case cerr != nil:
			return nil, cerr
		case alive:
			return nil, fmt.Errorf("openbao: mounted/%s holds a value that was not given", path)
		}
		return nil, provisioner.ErrNoKeptKeys
	}
	if err != nil {
		return nil, err
	}
	text, _ := data[installKeysField].(string)
	if text == "" {
		return nil, fmt.Errorf("openbao: mounted/%s holds no field %s", path, installKeysField)
	}
	return []byte(text), nil
}

// Remove implements provisioner.KeyVault. A 404 of a mount that is not there is
// not a removal: afterwards the path has to hold no version.
func (v InstallKeys) Remove(ctx context.Context, id string) error {
	path, err := v.path(id)
	if err != nil {
		return err
	}
	if err := v.Bao.Erase(ctx, path); err != nil {
		return err
	}
	version, _, err := v.Bao.Current(ctx, path)
	if err == nil && version != 0 {
		err = fmt.Errorf("openbao: mounted/%s still holds version %d", path, version)
	}
	return err
}
