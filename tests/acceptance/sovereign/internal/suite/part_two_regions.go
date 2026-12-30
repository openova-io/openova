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
	path := "/api/v1/sovereigns/" + url.PathEscape(p.r.dep) + "/k8s/" + kind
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
		if _, err := p.r.api.Get(ctx, path+q, &body); err != nil {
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
// cluster left. Any other shape is an error.
func clustersOfRegions(dep string, regions, clusters []string) (map[string]string, error) {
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
		res, err := p.r.api.Get(ctx, path, nil)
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
		if p.clusters, err = clustersOfRegions(p.r.dep, p.one.Regions, clusters); err != nil {
			return err
		}
		nodes, _, err := p.rows(ctx, "node", ev)
		if err != nil {
			return err
		}
		var errs []error
		for kind, rows := range map[string][]clusterRow{"releases": p.releaseRows, "nodes": nodes} {
			n, none := p.perRegion(rows)
			ev[kind] = n
			if len(none) > 0 {
				errs = append(errs, fmt.Errorf("no %s of region %s in the answer", kind, strings.Join(none, ", ")))
			}
		}
		return errors.Join(errs...)
	})
}

// sameRelease holds the chart versions that run now against those part one
// recorded: the two parts must have judged one installation of one release.
func (p *partTwo) sameRelease() bool {
	return p.r.step("D0", "D0.27", "every region still runs the chart versions part one recorded", func(ev Evidence) error {
		if p.one.Artifacts == nil || len(p.one.Artifacts.Charts) == 0 {
			return errors.New("part one recorded no chart, so its release cannot be recognised")
		}
		now := map[string]string{}
		for _, row := range p.releaseRows {
			if v := deployedChartVersion(row.Object); v != "" {
				now[p.clusters[row.cluster]+"/"+row.Namespace()+"/"+row.Name()] = v
			}
		}
		same := map[string]int{}
		var other, gone []string
		for _, c := range p.one.Artifacts.Charts {
			key := c.Region + "/" + c.Namespace + "/" + c.Release
			switch v, ok := now[key]; {
			case !ok:
				gone = append(gone, key)
			case v != c.Version:
				other = append(other, key+" "+c.Version+" -> "+v)
			default:
				same[c.Region]++
			}
		}
		slices.Sort(other)
		slices.Sort(gone)
		ev["same"], ev["not_found"], ev["other_version"] = same, gone, other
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
	if err := (frontDoorsCheck{transport: p.http.Transport}).Run(ctx, &seen, partTwoRecorder{p, frontDoorsID}); err != nil {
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
