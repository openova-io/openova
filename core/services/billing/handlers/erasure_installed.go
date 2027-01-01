package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
)

// clusterHost is a name every cluster's DNS answers. If it is not found, the
// resolver does not know the cluster's names and its "not found" proves nothing.
const clusterHost = "kubernetes.default.svc.cluster.local"

// OptionalServices are the services of store.ErasureServices that a Sovereign
// may run without, each with the host of its Service. Its Service object is
// what says that a service is installed: the cluster's DNS answers the name
// exactly while the object exists, whether or not a Pod is ready behind it.
type OptionalServices struct {
	hosts  map[string]string
	lookup func(ctx context.Context, host string) ([]string, error) // nil = the resolver of the Pod
}

// ParseOptionalServices reads "<service>=<host>,...". Empty means that every
// service is awaited.
func ParseOptionalServices(value string) (OptionalServices, error) {
	o := OptionalServices{hosts: map[string]string{}}
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		service, host, ok := strings.Cut(entry, "=")
		if !ok || strings.Trim(host, ".") == "" {
			return OptionalServices{}, fmt.Errorf("%q is not <service>=<host>", entry)
		}
		if service == store.ErasureServiceBilling || !slices.Contains(store.ErasureServices, service) {
			return OptionalServices{}, fmt.Errorf("%q is no service that can be absent from an erasure", service)
		}
		o.hosts[service] = host
	}
	return o, nil
}

// NotInstalled returns the services that are certainly not installed now. Any
// doubt, a DNS that does not answer included, leaves a service on the list of
// those that owe an answer: a report must never stand complete while a service
// that was not asked may hold the person's data.
func (o OptionalServices) NotInstalled(ctx context.Context) []string {
	if len(o.hosts) == 0 {
		return nil
	}
	lookup := o.lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// The final dot keeps the search list of the Pod out of it.
	if _, err := lookup(ctx, clusterHost+"."); err != nil {
		slog.Warn("erasure: the cluster's DNS does not answer; every service is awaited", "error", err)
		return nil
	}
	var absent []string
	for service, host := range o.hosts {
		_, err := lookup(ctx, strings.TrimSuffix(host, ".")+".")
		var dns *net.DNSError
		switch {
		case errors.As(err, &dns) && dns.IsNotFound:
			absent = append(absent, service)
		case err != nil:
			slog.Warn("erasure: it could not be read whether a service is installed; its answer is awaited", "service", service, "error", err)
		}
	}
	slices.Sort(absent)
	return absent
}
