package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The intent-lock report of one region: per stage of the lock, what it would
// refuse. It judges nothing; check CTL-G04 does.
//
// A stage is a ValidatingAdmissionPolicyBinding of the policy
// catalyst-intent-lock, named catalyst-intent-lock-<stage>. The audit count of a
// stage is the sum, over every endpoint of the Service default/kubernetes, of
// apiserver_validating_admission_policy_check_total with this policy, the
// stage's binding and enforcement_action="audit". The "warn" series is not
// counted: audit mode adds one to both for each request it would refuse.
//
// Each API server counts for itself, so a sum over a part of them is not the
// count of the region: the audit count is null unless every endpoint was read,
// and auditCountOfRead then says what the endpoints that were read counted.
const (
	lockMetric     = "apiserver_validating_admission_policy_check_total"
	lockForwardNS  = "kube-system" // the namespace of the host network Pods that a port forward goes through
	lockTLSName    = "kubernetes"  // a name every API server certificate holds
	lockMetricPath = "/metrics"
)

var (
	lockSeriesRE = regexp.MustCompile(`^` + lockMetric + `\{(.*)\}\s+(\S+)\s*$`)
	lockLabelRE  = regexp.MustCompile(`(\w+)="((?:[^"\\]|\\.)*)"`)
	lockFlux     = []string{"kustomize-controller", "helm-controller"}
)

// lockRegionReport is the report of one region.
type lockRegionReport struct {
	Policy    string        `json:"policy"`
	Endpoints lockEndpoints `json:"endpoints"`
	Stages    []lockStage   `json:"stages"`
}

// lockEndpoints says how many API servers the region has and how many were read.
type lockEndpoints struct {
	Total  int      `json:"total"`
	Read   int      `json:"read"`
	Unread []string `json:"unread,omitempty"` // each endpoint that was not read, with the reason
}

// missing says which API servers the audit counts lack, and "" when every one was
// read.
func (e lockEndpoints) missing() string {
	switch {
	case e.Total == 0:
		return "the region lists no API server"
	case e.Read < e.Total:
		return fmt.Sprintf("read %d of %d API servers, not read: %s", e.Read, e.Total, strings.Join(e.Unread, ", "))
	}
	return ""
}

// lockStage is one stage of the report.
type lockStage struct {
	Stage     string         `json:"stage"`
	Action    string         `json:"action"`    // deny when its validationActions hold Deny, else audit
	Resources []string       `json:"resources"` // the kinds it matches, as <resource>.<group>
	Objects   int            `json:"objects"`   // the live objects of those kinds; a kind that is not served has none
	Managers  map[string]int `json:"nonFluxSpecManagers"`
	Audit     *int           `json:"auditCount"` // null unless every endpoint was read
	AuditRead *int           `json:"auditCountOfRead,omitempty"`
}

// audit says the audit count in words, and whether it is zero. It is zero only
// when every API server of the region was read and none of them counted a request
// that the stage would refuse: a count of a part of them, or of none, is not.
func (s lockStage) audit() (count string, zero bool) {
	switch {
	case s.Audit != nil:
		return strconv.Itoa(*s.Audit), *s.Audit == 0
	case s.AuditRead != nil:
		return fmt.Sprintf("null (%d on the API servers that were read)", *s.AuditRead), false
	}
	return "null", false
}

// lockBinding is the part of a ValidatingAdmissionPolicyBinding the report reads.
type lockBinding struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		PolicyName        string   `json:"policyName"`
		ValidationActions []string `json:"validationActions"`
		MatchResources    struct {
			ResourceRules []struct {
				APIGroups []string `json:"apiGroups"`
				Resources []string `json:"resources"`
			} `json:"resourceRules"`
		} `json:"matchResources"`
	} `json:"spec"`
}

// lockManaged is the part of an object the report reads.
type lockManaged struct {
	Metadata struct {
		ManagedFields []struct {
			Manager  string                     `json:"manager"`
			FieldsV1 map[string]json.RawMessage `json:"fieldsV1"`
		} `json:"managedFields"`
	} `json:"metadata"`
}

// lockEndpoint is one address of the Service default/kubernetes.
type lockEndpoint struct {
	ip   string
	port int
}

func (e lockEndpoint) String() string { return net.JoinHostPort(e.ip, strconv.Itoa(e.port)) }

// lockItems reads the items of a `kubectl get -o json`.
func lockItems[T any](ctx context.Context, c ctlLockCheck, region kube.Region, args ...string) ([]T, error) {
	out, err := c.kubectl(region, ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items *[]T `json:"items"`
	}
	if err = json.Unmarshal(out, &list); err == nil && list.Items == nil {
		err = errors.New("the answer has no items")
	}
	if err != nil {
		return nil, fmt.Errorf("kubectl %s: %w", strings.Join(args, " "), err)
	}
	return *list.Items, nil
}

// report builds the report of one region. An error means that the bindings, the
// endpoints or a list of a served kind could not be read.
func (c ctlLockCheck) report(ctx context.Context, region kube.Region) (*lockRegionReport, error) {
	bindings, err := lockItems[lockBinding](ctx, c, region, "get", "validatingadmissionpolicybindings", "-o", "json")
	if err != nil {
		return nil, err
	}
	endpoints, err := c.lockEndpoints(ctx, region)
	if err != nil {
		return nil, err
	}
	rep := &lockRegionReport{Policy: ctlLockPolicy, Endpoints: lockEndpoints{Total: len(endpoints)}, Stages: []lockStage{}}
	sums := map[string]int{}
	for _, e := range endpoints {
		page, err := c.lockMetrics(ctx, region, e, len(endpoints) == 1)
		var of map[string]int
		if err == nil {
			of, err = lockAuditSums(page)
		}
		if err != nil {
			rep.Endpoints.Unread = append(rep.Endpoints.Unread, e.String()+": "+err.Error())
			continue
		}
		rep.Endpoints.Read++
		for binding, n := range of {
			sums[binding] += n
		}
	}
	slices.SortFunc(bindings, func(a, b lockBinding) int { return strings.Compare(a.Metadata.Name, b.Metadata.Name) })
	for _, b := range bindings {
		if b.Spec.PolicyName != ctlLockPolicy {
			continue
		}
		s, err := c.lockStage(ctx, region, b)
		if err != nil {
			return nil, err
		}
		n := sums[b.Metadata.Name]
		switch rep.Endpoints.Read {
		case 0:
		case rep.Endpoints.Total:
			s.Audit = &n
		default:
			s.AuditRead = &n
		}
		rep.Stages = append(rep.Stages, s)
	}
	return rep, nil
}

// lockStage reads the live objects of the kinds of one binding and counts each
// managedFields entry that has f:spec and whose manager is not Flux.
func (c ctlLockCheck) lockStage(ctx context.Context, region kube.Region, b lockBinding) (lockStage, error) {
	s := lockStage{Stage: strings.TrimPrefix(b.Metadata.Name, ctlLockPolicy+"-"), Action: "audit", Resources: []string{}, Managers: map[string]int{}}
	if slices.Contains(b.Spec.ValidationActions, "Deny") {
		s.Action = "deny"
	}
	for _, rule := range b.Spec.MatchResources.ResourceRules {
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				if group != "" {
					resource += "." + group
				}
				s.Resources = append(s.Resources, resource)
			}
		}
	}
	slices.Sort(s.Resources)
	s.Resources = slices.Compact(s.Resources)
	for _, kind := range s.Resources {
		items, err := lockItems[lockManaged](ctx, c, region, "get", kind, "-A", "-o", "json", "--show-managed-fields")
		if err != nil && strings.Contains(err.Error(), notServed) {
			continue
		}
		if err != nil {
			return s, err
		}
		s.Objects += len(items)
		for _, item := range items {
			for _, entry := range item.Metadata.ManagedFields {
				if _, spec := entry.FieldsV1["f:spec"]; spec && !slices.Contains(lockFlux, entry.Manager) {
					s.Managers[entry.Manager]++
				}
			}
		}
	}
	return s, nil
}

// lockEndpoints lists the API servers behind the Service default/kubernetes.
func (c ctlLockCheck) lockEndpoints(ctx context.Context, region kube.Region) ([]lockEndpoint, error) {
	out, err := c.kubectl(region, ctx, nil, "get", "endpoints", "kubernetes", "-n", "default", "-o", "json")
	var ep struct {
		Subsets []struct {
			Addresses []struct {
				IP string `json:"ip"`
			} `json:"addresses"`
			Ports []struct {
				Name string `json:"name"`
				Port int    `json:"port"`
			} `json:"ports"`
		} `json:"subsets"`
	}
	if err == nil {
		err = json.Unmarshal(out, &ep)
	}
	if err != nil {
		return nil, fmt.Errorf("the endpoints of Service default/kubernetes: %w", err)
	}
	found := []lockEndpoint{}
	for _, subset := range ep.Subsets {
		port := 443
		for i, p := range subset.Ports {
			if i == 0 || p.Name == "https" {
				port = p.Port
			}
			if p.Name == "https" {
				break
			}
		}
		for _, a := range subset.Addresses {
			found = append(found, lockEndpoint{ip: a.IP, port: port})
		}
	}
	return found, nil
}

// lockMetrics reads the metrics page of one API server. The address of an
// endpoint is of the region's own network, which the gate does not reach. A
// region with one API server is read through the server of its kubeconfig, which
// can be no other. With several, that server may be any of them, so each one is
// read through a port forward to a Pod on the host network of its own node: the
// call keeps the account of the kubeconfig, and the certificate is checked.
func (c ctlLockCheck) lockMetrics(ctx context.Context, region kube.Region, e lockEndpoint, only bool) (string, error) {
	args := []string{"get", "--raw", lockMetricPath}
	if !only {
		pod, err := c.lockHostPod(ctx, region, e.ip)
		if err != nil {
			return "", err
		}
		addr, stop, err := c.forward(ctx, region, lockForwardNS, "pod/"+pod, e.port)
		if err != nil {
			return "", err
		}
		defer stop()
		args = append([]string{"--server", "https://" + addr, "--tls-server-name", lockTLSName}, args...)
	}
	out, err := c.kubectl(region, ctx, nil, args...)
	return string(out), err
}

// lockHostPod names a running Pod on the host network of the node that has ip.
func (c ctlLockCheck) lockHostPod(ctx context.Context, region kube.Region, ip string) (string, error) {
	nodes, err := lockItems[kube.Object](ctx, c, region, "get", "nodes", "-o", "json")
	if err != nil {
		return "", err
	}
	at := slices.IndexFunc(nodes, func(n kube.Object) bool {
		return slices.ContainsFunc(n.Objects("status", "addresses"), func(a kube.Object) bool { return a.Str("address") == ip })
	})
	if at < 0 {
		return "", fmt.Errorf("no node has the address %s", ip)
	}
	pods, err := lockItems[kube.Object](ctx, c, region, "get", "pods", "-n", lockForwardNS, "-o", "json")
	if err != nil {
		return "", err
	}
	for _, p := range pods {
		if p.Str("spec", "nodeName") == nodes[at].Name() && p.Get("spec", "hostNetwork") == true && p.Str("status", "phase") == "Running" {
			return p.Name(), nil
		}
	}
	return "", fmt.Errorf("node %s runs no Pod of namespace %s on its host network", nodes[at].Name(), lockForwardNS)
}

// lockAuditSums sums the audit series of the policy in one metrics page, by binding.
func lockAuditSums(page string) (map[string]int, error) {
	sums := map[string]int{}
	for _, line := range strings.Split(page, "\n") {
		m := lockSeriesRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		labels := map[string]string{}
		for _, l := range lockLabelRE.FindAllStringSubmatch(m[1], -1) {
			labels[l[1]] = l[2]
		}
		if labels["policy"] != ctlLockPolicy || labels["enforcement_action"] != "audit" {
			continue
		}
		n, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			return nil, fmt.Errorf("the series %s has the value %q", lockMetric, m[2])
		}
		sums[labels["policy_binding"]] += int(n)
	}
	return sums, nil
}
