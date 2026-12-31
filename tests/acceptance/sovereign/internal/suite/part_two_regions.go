package suite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// What part two reads of every region through the console's API. The API
// answers from its own caches of the clusters, and it leaves out, without a
// word, a region it cannot read. So every read is held against the regions
// part one ran on, and a region without a row fails.

// clusterRow is one object with the cluster it was read in.
type clusterRow struct {
	cluster string
	kube.Object
}

// rows reads every object of kind. clusters are the clusters the answer names.
func (p *partTwo) rows(ctx context.Context, kind string, ev Evidence) (rows []clusterRow, clusters []string, err error) {
	return readRows(ctx, p.get, p.r.dep, kind, ev)
}

// readRows reads every object of kind that the console of deployment dep lists,
// with get, a GET of the console's API.
func readRows(ctx context.Context, get func(ctx context.Context, path string, v any) (*api.Response, error), dep, kind string, ev Evidence) (rows []clusterRow, clusters []string, err error) {
	path := "/api/v1/sovereigns/" + url.PathEscape(dep) + "/k8s/" + kind
	ev["source"] = "GET " + path
	next := ""
	for page := 1; ; page++ {
		if page > 100 {
			return nil, nil, fmt.Errorf("GET %s: more than 100 pages", path)
		}
		q := "?limit=5000"
		if next != "" {
			q += "&continue=" + url.QueryEscape(next)
		}
		var body struct {
			Cluster  string        `json:"cluster"`
			Items    []kube.Object `json:"items"`
			Continue string        `json:"continue"`
			Age      float64       `json:"ageSeconds"`
			Clusters []string      `json:"clusters"`
		}
		if _, err := get(ctx, path+q, &body); err != nil {
			return nil, nil, err
		}
		ev[kind+"_age_seconds"] = body.Age
		if page == 1 {
			clusters = body.Clusters
			if len(clusters) == 0 && body.Cluster != "" {
				clusters = []string{body.Cluster}
			}
		}
		for _, o := range body.Items {
			c := o.Str("cluster")
			if c == "" && len(clusters) == 1 {
				c = clusters[0]
			}
			rows = append(rows, clusterRow{cluster: c, Object: o})
		}
		if body.Continue == "" || body.Continue == next {
			return rows, clusters, nil
		}
		next = body.Continue
	}
}

// clustersOfRegions ties each region to the cluster its rows carry: a further
// region's cluster is <deployment>-<region>, and the one region left is the
// cluster left. The cluster of workload, the region that only carries workloads
// ("" when there is none), holds no control plane and is tied to no region. Any
// other shape is an error.
func clustersOfRegions(dep string, regions, clusters []string, workload string) (map[string]string, error) {
	if workload != "" {
		clusters = slices.DeleteFunc(slices.Clone(clusters), func(c string) bool { return c == dep+"-"+workload })
	}
	out := map[string]string{}
	var left []string
	for _, r := range regions {
		if c := dep + "-" + r; slices.Contains(clusters, c) {
			out[c] = r
		} else {
			left = append(left, r)
		}
	}
	var free []string
	for _, c := range clusters {
		if _, taken := out[c]; !taken {
			free = append(free, c)
		}
	}
	if len(left) != 1 || len(free) != 1 {
		return nil, fmt.Errorf("the answer covers %d clusters; no rows can be tied to the regions %s", len(clusters), strings.Join(left, ", "))
	}
	out[free[0]] = left[0]
	return out, nil
}

// perRegion counts rows by region and names every region without one.
func (p *partTwo) perRegion(rows []clusterRow) (map[string]int, []string) {
	n := map[string]int{}
	for _, row := range rows {
		if r := p.clusters[row.cluster]; r != "" {
			n[r]++
		}
	}
	var none []string
	for _, r := range p.one.Regions {
		if n[r] == 0 {
			none = append(none, r)
		}
	}
	return n, none
}

// regions finds every region of part one again, with its releases and nodes.
func (p *partTwo) regions(ctx context.Context) bool {
	return p.r.step("D0", "D0.26", "the console's API answers for every region of part one: its releases and its nodes", func(ev Evidence) error {
		path := "/api/v1/sovereigns/" + url.PathEscape(p.r.dep) + "/regions"
		res, err := p.get(ctx, path, nil)
		if err != nil {
			return err
		}
		listed := regionIDsFromRegistry(res.Body)
		ev["regions_of_part_one"], ev["regions_listed"] = p.one.Regions, listed
		for _, r := range p.one.Regions {
			if !slices.Contains(listed, r) {
				return fmt.Errorf("region %s is missing from GET %s", r, path)
			}
		}
		var clusters []string
		if p.releaseRows, clusters, err = p.rows(ctx, "helmrelease", ev); err != nil {
			return err
		}
		if p.clusters, err = clustersOfRegions(p.r.dep, p.one.Regions, clusters, p.workload); err != nil {
			return err
		}
		if p.workload != "" {
			ev["region_without_a_control_plane"] = p.workload
		}
		n, none := p.perRegion(p.releaseRows)
		ev["releases"] = n
		if len(none) > 0 {
			return fmt.Errorf("no releases of region %s in the answer", strings.Join(none, ", "))
		}
		if err := p.heard(ctx, ev); err != nil {
			return err
		}
		// The releases are read again: the first rows may be older than that proof.
		p.releaseRows, _, err = p.rows(ctx, "helmrelease", ev)
		return err
	})
}

// The console's list route keeps a region's last rows, without a word, after
// it lost the region, and its ageSeconds is the time since the last change of
// an object, not the age of the answer. So the rows must prove their own age:
// a kubelet writes the time of its last word into the Ready condition of its
// Node, at least every five minutes.
const (
	nodeHeardWithin = 15 * time.Minute
	nodeClockAhead  = 5 * time.Minute // the clocks of a Node and of the gate may differ
	nodeHeardWait   = 10 * time.Minute
)

// heard waits until every region shows one Node that is Ready and was heard
// after the parent release ended, a few minutes ago at most.
func (p *partTwo) heard(ctx context.Context, ev Evidence) error {
	key := parentReleaseStep + "finishedAt"
	released, err := time.Parse(time.RFC3339, p.status.Raw[key])
	if err != nil {
		return fmt.Errorf("%s of the status record is %q, not a time: no answer can be shown to be younger", key, p.status.Raw[key])
	}
	return p.until(ctx, nodeHeardWait, partTwoPoll, func() (bool, string) {
		nodes, _, err := p.rows(ctx, "node", ev)
		if err != nil {
			return false, err.Error()
		}
		n, _ := p.perRegion(nodes)
		ev["nodes"] = n
		last, silent := map[string]string{}, []string{}
		for _, r := range p.one.Regions {
			why := "no nodes of region " + r + " in the answer"
			for _, row := range nodes {
				if p.clusters[row.cluster] != r {
					continue
				}
				var at string
				if at, why = nodeHeard(row.Object, released, p.now()); why == "" {
					last[r] = at
					break
				}
				why = "region " + r + ": Node " + row.Name() + " " + why
			}
			if why != "" {
				silent = append(silent, why)
			}
		}
		ev["last_heard"] = last
		return len(silent) == 0, strings.Join(silent, "; ")
	})
}

// nodeHeard says when the Node was last heard, and why that proves nothing: ""
// when it is Ready and was heard after released and lately.
func nodeHeard(node kube.Object, released, now time.Time) (at, why string) {
	for _, c := range node.Objects("status", "conditions") {
		if c.Str("type") != "Ready" {
			continue
		}
		at = c.Str("lastHeartbeatTime")
		t, err := time.Parse(time.RFC3339, at)
		switch {
		case c.Str("status") != "True":
			return at, fmt.Sprintf("is Ready=%s, last heard at %q", c.Str("status"), at)
		case err != nil:
			return at, fmt.Sprintf("was last heard at %q, which is no time", at)
		case !t.After(released):
			return at, "was last heard at " + at + ", before the parent release ended"
		case now.Sub(t) > nodeHeardWithin || t.Sub(now) > nodeClockAhead:
			return at, "was last heard at " + at + ", not within " + nodeHeardWithin.String()
		}
		return at, ""
	}
	return "", "has no Ready condition"
}

// sameRelease holds the chart versions that run now against those part one
// recorded: the two parts must have judged one installation of one release.
// What must be there is part one's own sealed list of this installation. A
// release of it that is gone fails, but in the namespace of an Organization,
// which its people change at will; part one recorded those namespaces too.
func (p *partTwo) sameRelease() bool {
	return p.r.step("D0", "D0.27", "every region still runs the chart versions part one recorded", func(ev Evidence) error {
		if p.one.Artifacts == nil || len(p.one.Artifacts.Charts) == 0 {
			return errors.New("part one recorded no chart, so its release cannot be recognised")
		}
		now := map[string]string{}
		for _, row := range p.releaseRows {
			now[p.clusters[row.cluster]+"/"+row.Namespace()+"/"+row.Name()] = deployedChartVersion(row.Object)
		}
		same := map[string]int{}
		other, gone, theirs := []string{}, []string{}, []string{}
		for _, c := range p.one.Artifacts.Charts {
			key := c.Region + "/" + c.Namespace + "/" + c.Release
			switch v, ok := now[key]; {
			case !ok && slices.Contains(p.one.OrganizationNamespaces[c.Region], c.Namespace):
				theirs = append(theirs, key)
			case !ok:
				gone = append(gone, key)
			case v != c.Version:
				other = append(other, key+" "+nonEmpty(c.Version, "none deployed")+" -> "+nonEmpty(v, "none deployed"))
			default:
				same[c.Region]++
			}
		}
		slices.Sort(other)
		slices.Sort(gone)
		slices.Sort(theirs)
		ev["same"], ev["gone"], ev["gone_in_organizations"], ev["other_version"] = same, gone, theirs, other
		if len(gone) > 0 {
			return fmt.Errorf("%d releases that part one recorded are gone: %s", len(gone), trunc(strings.Join(gone, "; "), 600))
		}
		if len(other) > 0 {
			return fmt.Errorf("%d releases run another version than in part one: %s", len(other), strings.Join(other, "; "))
		}
		for _, r := range p.one.Regions {
			if same[r] == 0 {
				return fmt.Errorf("no release of region %s could be compared", r)
			}
		}
		return nil
	})
}

// releases is FND-G04 on the rows of the API: every release Ready, no
// container of the platform in a crash loop or restarted too often.
func (p *partTwo) releases(ctx context.Context, _ *CheckContext) error {
	const id = "FND-G04"
	releases, _, rerr := p.rows(ctx, "helmrelease", Evidence{})
	namespaces, _, nerr := p.rows(ctx, "namespace", Evidence{})
	pods, _, perr := p.rows(ctx, "pod", Evidence{})
	ofOrganization := map[string]bool{}
	for _, ns := range namespaces {
		if _, ok := ns.Get("metadata", "labels", kube.OrganizationLabel).(string); ok {
			ofOrganization[ns.cluster+"/"+ns.Name()] = true
		}
	}
	for cluster, region := range swapped(p.clusters, p.one.Regions) {
		p.judge(id, "every release of region "+region+" is Ready", func(ev Evidence) error {
			if rerr != nil {
				return rerr
			}
			n, suspended, bad := 0, 0, []string{}
			for _, hr := range releases {
				if hr.cluster != cluster {
					continue
				}
				n++
				if on, _ := hr.Get("spec", "suspend").(bool); on {
					suspended++
					continue
				}
				if why := notReady(hr.Object); why != "" {
					bad = append(bad, hr.Namespace()+"/"+hr.Name()+": "+why)
				}
			}
			slices.Sort(bad)
			ev["releases"], ev["suspended"], ev["not_ready"] = n, suspended, bad
			return listed(n, bad, "releases are not Ready")
		})
		p.judge(id, "no container of the platform in region "+region+" is in a crash loop or restarted more than "+strconv.Itoa(maxRestarts)+" times", func(ev Evidence) error {
			if err := errors.Join(nerr, perr); err != nil {
				return err
			}
			if _, none := p.perRegion(namespaces); slices.Contains(none, region) {
				return errors.New("no namespace of the region is in the answer, so the platform's cannot be told from an Organization's")
			}
			n, bad := 0, []string{}
			for _, pod := range pods {
				if pod.cluster != cluster || ofOrganization[cluster+"/"+pod.Namespace()] {
					continue
				}
				n++
				for _, c := range containerStatuses(pod.Object) {
					name := pod.Namespace() + "/" + pod.Name() + "/" + c.Str("name")
					if c.Str("state", "waiting", "reason") == "CrashLoopBackOff" {
						bad = append(bad, name+" CrashLoopBackOff")
					}
					if k := c.Int("restartCount"); k > maxRestarts && pod.Str("status", "phase") != "Succeeded" {
						bad = append(bad, name+" ("+strconv.Itoa(k)+" restarts)")
					}
				}
			}
			slices.Sort(bad)
			ev["pods"], ev["bad"] = n, bad
			return listed(n, bad, "containers crash or restarted too often")
		})
	}
	return nil
}

// swapped yields cluster and region in the order of regions.
func swapped(clusters map[string]string, regions []string) func(yield func(string, string) bool) {
	return func(yield func(string, string) bool) {
		for _, r := range regions {
			for c, of := range clusters {
				if of == r && !yield(c, r) {
					return
				}
			}
		}
	}
}

func listed(n int, bad []string, what string) error {
	switch {
	case n == 0:
		return errors.New("the answer holds none of this region: nothing was measured")
	case len(bad) > 0:
		return fmt.Errorf("%d %s: %s", len(bad), what, trunc(strings.Join(bad, "; "), 600))
	}
	return nil
}

// notReady says why a release is not Ready, "" when it is.
func notReady(hr kube.Object) string {
	if s, reason, _, ok := hr.Condition("Stalled"); ok && s == "True" {
		return "Stalled " + reason
	}
	s, reason, _, ok := hr.Condition("Ready")
	switch {
	case !ok:
		return "no Ready condition"
	case s != "True":
		return "Ready=" + s + " " + reason
	}
	return ""
}

// frontDoors is FND-G06, and beside it the console's name asked at the public
// address of each region: a name that is served by one region alone would hide
// a region that serves nothing.
func (p *partTwo) frontDoors(ctx context.Context, cc *CheckContext) error {
	seen := *cc
	seen.Prior = append(slices.Clone(cc.Prior), &Step{Journey: "D0", ID: "D0.1", Evidence: Evidence{"sovereignFQDN": p.r.fqdn}})
	if err := (frontDoorsCheck{transport: p.http.Transport}).Run(ctx, &seen, &partTwoRecorder{p: p, check: frontDoorsID}); err != nil {
		return err
	}
	for _, region := range p.one.Regions {
		p.judge(frontDoorsID, "region "+region+" itself serves the console over HTTPS with a trusted certificate", func(ev Evidence) error {
			ips := p.r.regionIPs[region]
			ev["addresses"] = len(ips)
			if len(ips) == 0 {
				return notJudged("part one recorded no public address of the region")
			}
			for _, ip := range ips {
				code, issuer, err := askFrontDoor(ctx, p.viaIP(ip), "https://console."+p.r.fqdn+"/")
				if err != nil {
					return fmt.Errorf("an address of the region gives no answer: %s", dialWords(err))
				}
				ev["code"], ev["issuer"] = code, issuer
				if !slices.Contains(openCodes, code) {
					return fmt.Errorf("an address of the region answers HTTP %d", code)
				}
			}
			return nil
		})
	}
	return nil
}

// sessionInRegion asks one address of a region who the session is.
func (p *partTwo) sessionInRegion(ctx context.Context, ip, session string) (int, error) {
	c := p.client(p.r.cfg.Console, session)
	c.HTTP = p.viaIP(ip)
	res, err := c.Do(ctx, http.MethodGet, "/api/v1/whoami", nil)
	if err != nil {
		return 0, withoutAddress(err)
	}
	return res.Status, nil
}
