package intent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

const (
	// RobotTokenRole is the OpenBao Kubernetes auth role catalyst-api reads
	// robot tokens with: policy workload, a read of its own service
	// account's subtree of mounted/.
	RobotTokenRole = "workload"
	// RobotTokenFile is the projected service-account token of audience
	// openbao that RobotTokenRole requires.
	RobotTokenFile = "/var/run/secrets/openova-token/token" //nolint:gosec // G101: a file path, not a credential
	// RobotTokenTTL is how long a token read from OpenBao is used before it
	// is read again.
	RobotTokenTTL = 5 * time.Minute
)

// RobotTokenPath is the path below the mount mounted/ of the Gitea token of
// one robot. The organization-controller writes it when it creates the
// robot (core/controllers/organization/internal/iacbootstrap).
func RobotTokenPath(robot string) string {
	return "catalyst-system/sa/catalyst-api-cutover-driver/gitea-robot-" + robot + "/e1"
}

// RobotTokens is the gitwrite.TokenSource of catalyst-api: the token of each
// robot, read from OpenBao at run time and kept for RobotTokenTTL. A robot
// whose token is absent is an error; there is no shared token to fall back
// on, so every commit is made as the robot its scope names.
type RobotTokens struct {
	Addr      string           // OpenBao address; "" answers an error
	TokenFile string           // the projected service-account token
	HTTP      *http.Client     // the client of every OpenBao call
	Now       func() time.Time // the clock of the cache

	mu    sync.Mutex
	cache map[string]robotToken
}

type robotToken struct {
	value   string
	expires time.Time
}

var _ gitwrite.TokenSource = (*RobotTokens)(nil)

// NewRobotTokens is the production RobotTokens for the OpenBao address addr
// (CATALYST_OPENBAO_ADDR).
func NewRobotTokens(addr string) *RobotTokens {
	return &RobotTokens{Addr: strings.TrimSpace(addr), TokenFile: RobotTokenFile, HTTP: &http.Client{Timeout: 15 * time.Second}, Now: time.Now}
}

// Token returns the Gitea token of robot: from the cache while it is younger
// than RobotTokenTTL, else read from mounted/<RobotTokenPath(robot)>.
func (t *RobotTokens) Token(ctx context.Context, robot string) (string, error) {
	if !validRobot(robot) {
		return "", fmt.Errorf("intent: robot name %q is not [a-z0-9-]+", robot)
	}
	now := t.Now()
	t.mu.Lock()
	c, ok := t.cache[robot]
	t.mu.Unlock()
	if ok && now.Before(c.expires) {
		return c.value, nil
	}
	if t.Addr == "" {
		return "", errors.New("intent: the OpenBao address is empty, so no robot token can be read")
	}
	bao := openbao.New(t.Addr, "")
	bao.HTTP = t.HTTP
	if _, err := bao.LoginKubernetes(ctx, "kubernetes", RobotTokenRole, t.TokenFile); err != nil {
		return "", fmt.Errorf("intent: token of robot %s: %w", robot, err)
	}
	data, err := bao.GetKVv2(ctx, "mounted", RobotTokenPath(robot))
	if errors.Is(err, openbao.ErrSecretNotFound) {
		return "", fmt.Errorf("intent: robot %s has no token in OpenBao at mounted/%s", robot, RobotTokenPath(robot))
	}
	if err != nil {
		return "", fmt.Errorf("intent: token of robot %s: %w", robot, err)
	}
	value, _ := data["token"].(string)
	if value == "" {
		return "", fmt.Errorf("intent: robot %s has an empty token in OpenBao at mounted/%s", robot, RobotTokenPath(robot))
	}
	t.mu.Lock()
	if t.cache == nil {
		t.cache = map[string]robotToken{}
	}
	t.cache[robot] = robotToken{value: value, expires: now.Add(RobotTokenTTL)}
	t.mu.Unlock()
	return value, nil
}

// validRobot is the name grammar of a path of mounted/: [a-z0-9-]+.
func validRobot(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}
