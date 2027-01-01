// server.go: what the owner says about his machine, read from the credential
// fields of the cloud profile.

package givenserver

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// The credential fields of infra/providers/given-server/profile.yaml.
const (
	fieldAddress     = "server_address"
	fieldHostKey     = "server_host_key"
	fieldUser        = "server_user"
	fieldKey         = "server_key"
	fieldDisks       = "server_disks"
	fieldNodeIP      = "server_node_ip"
	fieldNameServers = "server_name_servers"
	fieldPermissive  = "server_selinux_permissive"
	fieldPodCIDR     = "server_pod_cidr"
	fieldServiceCIDR = "server_service_cidr"
	fieldEndpoint    = "object_storage_endpoint"
	fieldRegion      = "object_storage_region"
	fieldBucket      = "object_storage_bucket"
	fieldAccessKey   = "object_storage_access_key"
	fieldSecretKey   = "object_storage_secret_key" // #nosec G101 -- the name of a field, not a credential
)

// The ranges inside the cluster when the owner names none: the defaults of
// the module (infra/providers/given-server/main.tf).
const (
	defaultPodCIDR     = "10.42.0.0/16"
	defaultServiceCIDR = "10.96.0.0/16"
)

var (
	hostKeyForm = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)
	userForm    = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	diskForm    = regexp.MustCompile(`^/dev/disk/by-(id|path)/[A-Za-z0-9._:+@=-]+$`)
	serviceForm = regexp.MustCompile(`^10\.(9[6-9]|10[0-9]|11[01])\.0\.0/16$`)
)

// server is the machine as its owner describes it.
type server struct {
	address     netip.Addr
	port        uint16
	hostKey     string
	user        string
	nodeIP      netip.Addr
	disks       []string
	nameServers []string
	permissive  bool
	podCIDR     string
	serviceCIDR string
}

func bad(field, format string, a ...any) error {
	return &providers.FieldError{Field: "credentials." + field, Message: fmt.Sprintf(format, a...)}
}

// parseServer reads the fields and refuses, on its field, what can not be.
// No message holds the key.
func parseServer(creds providers.ProviderCreds) (server, error) {
	get := func(k string) string { return strings.TrimSpace(creds.Get(k)) }
	s := server{port: 22, hostKey: get(fieldHostKey), user: get(fieldUser), podCIDR: get(fieldPodCIDR), serviceCIDR: get(fieldServiceCIDR)}
	host := get(fieldAddress)
	if h, p, ok := strings.Cut(host, ":"); ok {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return s, bad(fieldAddress, "%q is not an IPv4 address, or one with :port", host)
		}
		host, s.port = h, uint16(n)
	}
	var err error
	if s.address, err = netip.ParseAddr(host); err != nil || !s.address.Is4() {
		return s, bad(fieldAddress, "%q is not an IPv4 address, or one with :port", get(fieldAddress))
	}
	if !hostKeyForm.MatchString(s.hostKey) {
		return s, bad(fieldHostKey, "is not a fingerprint: run ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub on the server and give the word that begins with SHA256:")
	}
	if s.user == "" {
		s.user = "root"
	}
	if !userForm.MatchString(s.user) {
		return s, bad(fieldUser, "%q is not a user name", s.user)
	}
	s.nodeIP = s.address
	if v := get(fieldNodeIP); v != "" {
		if s.nodeIP, err = netip.ParseAddr(v); err != nil || !s.nodeIP.Is4() {
			return s, bad(fieldNodeIP, "%q is not an IPv4 address", v)
		}
	}
	for _, d := range words(get(fieldDisks)) {
		if !strings.HasPrefix(d, "/") {
			d = "/dev/disk/by-id/" + d
		}
		if !diskForm.MatchString(d) || slices.Contains(s.disks, d) {
			return s, bad(fieldDisks, "%q is not the name of one more disk under /dev/disk/by-id (ls -l /dev/disk/by-id shows them)", d)
		}
		s.disks = append(s.disks, d)
	}
	if len(s.disks) < 1 || len(s.disks) > 2 {
		return s, bad(fieldDisks, "name one or two empty disks for the data")
	}
	s.nameServers = words(get(fieldNameServers))
	if len(s.nameServers) > 3 {
		return s, bad(fieldNameServers, "at most three name servers")
	}
	for _, n := range s.nameServers {
		if ip, err := netip.ParseAddr(n); err != nil || !ip.Is4() || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
			return s, bad(fieldNameServers, "%q is not the IPv4 address of a name server on another machine", n)
		}
	}
	switch v := get(fieldPermissive); v {
	case "", "false":
	case "true":
		s.permissive = true
	default:
		return s, bad(fieldPermissive, "%q is neither true nor false", v)
	}
	if s.podCIDR == "" {
		s.podCIDR = defaultPodCIDR
	}
	if s.serviceCIDR == "" {
		s.serviceCIDR = defaultServiceCIDR
	}
	pods, err := netip.ParsePrefix(s.podCIDR)
	if err != nil || !pods.Addr().Is4() || pods != pods.Masked() || pods.Bits() > 20 {
		return s, bad(fieldPodCIDR, "%q is not an IPv4 network of prefix length 20 or less", s.podCIDR)
	}
	if !serviceForm.MatchString(s.serviceCIDR) {
		return s, bad(fieldServiceCIDR, "%q is not one of 10.96.0.0/16 to 10.111.0.0/16", s.serviceCIDR)
	}
	for field, n := range map[string]netip.Prefix{fieldPodCIDR: pods, fieldServiceCIDR: netip.MustParsePrefix(s.serviceCIDR)} {
		if n.Contains(s.address) || n.Contains(s.nodeIP) {
			return s, bad(field, "%s holds the server's own address: choose another range", n)
		}
	}
	if pods.Overlaps(netip.MustParsePrefix(s.serviceCIDR)) {
		return s, bad(fieldPodCIDR, "%s overlaps the range of the Services %s", s.podCIDR, s.serviceCIDR)
	}
	return s, nil
}

func words(list string) []string {
	var out []string
	for _, w := range strings.Split(list, ",") {
		if w = strings.TrimSpace(w); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// login adds the owner's key, which lives in the memory of this run alone.
func (s server) login(creds providers.ProviderCreds) (login, error) {
	signer, err := parseKey(creds.Get(fieldKey))
	if err != nil {
		return login{}, err
	}
	return login{addr: netip.AddrPortFrom(s.address, s.port).String(), user: s.user, hostKey: s.hostKey, signer: signer}, nil
}

// oneLineKey is a key without its line breaks: a field of one line in a
// browser drops them when a key is pasted, or puts spaces in their place.
var oneLineKey = regexp.MustCompile(`^(-----BEGIN [A-Z ]+-----)([A-Za-z0-9+/= ]+)(-----END [A-Z ]+-----)$`)

// parseKey never says what it was given.
func parseKey(key string) (ssh.Signer, error) {
	if k := strings.TrimSpace(key); k == "" || k == provisioner.RedactedMarker {
		return nil, bad(fieldKey, "the key of the server is needed again: no copy of it is kept")
	}
	key = strings.TrimSpace(strings.ReplaceAll(key, "\r\n", "\n"))
	if m := oneLineKey.FindStringSubmatch(key); m != nil {
		key = m[1] + "\n" + strings.ReplaceAll(m[2], " ", "") + "\n" + m[3]
	}
	signer, err := ssh.ParsePrivateKey([]byte(key + "\n"))
	var locked *ssh.PassphraseMissingError
	if errors.As(err, &locked) {
		return nil, bad(fieldKey, "the key has a passphrase: give one without")
	}
	if err != nil {
		return nil, bad(fieldKey, "is not a private SSH key")
	}
	return signer, nil
}

// checkBackup asks for the object store outside the machine, whole. The store
// inside the kit is no answer: it knows one key for every purpose, so the
// backups, the database archives and the images would share it with whatever
// else is stored there. Until it gives a key per purpose, limited to its own
// buckets, an installation without a store of its owner is refused.
func checkBackup(creds providers.ProviderCreds) error {
	get := func(k string) string { return strings.TrimSpace(creds.Get(k)) }
	endpoint := get(fieldEndpoint)
	if endpoint == "" {
		return bad(fieldEndpoint, "is missing: give the https address of an S3 object store outside this server, with its region, bucket and keys, because the backups, the database archives and the images of the installation are kept there")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || endpoint != "https://"+u.Host {
		return bad(fieldEndpoint, "is not an https address without a path")
	}
	for _, k := range []string{fieldRegion, fieldBucket, fieldAccessKey, fieldSecretKey} {
		if get(k) == "" {
			return bad(k, "is missing: the object store for the backups needs its region, bucket, access key and secret key")
		}
	}
	return nil
}
