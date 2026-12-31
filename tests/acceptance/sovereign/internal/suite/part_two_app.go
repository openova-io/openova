package suite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/wordpress"
)

// The journey P2: after the parent is gone the owner installs an Application,
// opens it and removes it. It is what an owner can do, and nothing of it is
// read in a cluster. The Application is removed on every way out, also when
// the run is cut or the create call gave no answer.

// application runs the journey P2.
func (p *partTwo) application(ctx context.Context) {
	r := p.r
	r.app = app{Name: "accept-p2-" + strconv.FormatInt(p.now().Unix(), 10)}
	r.run.Subject["application_part_two"] = r.app.Name
	if !r.step(partTwoJourney, "P2.1", "the owner's Organization and Environment (GET /api/v1/organizations)", func(ev Evidence) error {
		return p.pickEnvironment(ctx, ev)
	}) {
		return
	}
	defer p.removeApplication(context.WithoutCancel(ctx))
	if !r.step(partTwoJourney, "P2.2", "install an Application (POST /catalyst/v1/apps/instances)", func(ev Evidence) error {
		body := r.createBody(r.app.Name, r.org.Subdomain, r.env.Name, r.appRegionIDs())
		ev["request"] = body
		res, err := r.api.Do(ctx, http.MethodPost, "/catalyst/v1/apps/instances", body)
		if err != nil {
			return withoutAddress(err)
		}
		ev["http"] = res.Status
		r.app.Created = res.Status >= 200 && res.Status < 300
		return installAccepted(res)
	}) {
		return
	}
	if !r.step(partTwoJourney, "P2.3", "the Application is Ready", func(ev Evidence) error {
		return p.until(ctx, r.cfg.InstallTimeout, 10*time.Second, func() (bool, string) {
			if ok, why := p.findApplication(ctx); !ok {
				return false, why
			}
			var a appView
			if _, err := r.api.Get(ctx, r.appPath(r.app.Name)+r.nsQuery(), &a); err != nil {
				return false, err.Error()
			}
			r.app.UID = a.UID
			st, why := a.ready()
			ev["phase"], ev["ready"], ev["namespace"] = a.Phase, st, r.app.Namespace
			return st == "True" && a.UID != "", "Ready=" + st + " " + why
		})
	}) {
		return
	}
	r.step(partTwoJourney, "P2.4", "the Application opens at its own address", func(ev Evidence) error {
		return p.openApplication(ctx, ev)
	})
}

func (p *partTwo) pickEnvironment(ctx context.Context, ev Evidence) error {
	r := p.r
	var orgs struct {
		Items []OrgItem `json:"items"`
	}
	if _, err := r.api.Get(ctx, "/api/v1/organizations", &orgs); err != nil {
		return err
	}
	org, err := PickOwnOrg(orgs.Items, r.cfg.Org, strings.ReplaceAll(r.fqdn, ".", "-"))
	if err != nil {
		return err
	}
	envs, _, err := r.listEnvironments(ctx)
	if err != nil {
		return err
	}
	pick := PickEnvironment
	if r.oneRegionApp() {
		pick = pickOneRegionEnvironment
	}
	env, err := pick(envs, org.Subdomain, r.cfg.Environment)
	if err != nil {
		return err
	}
	r.org, r.env = org, env
	ev["organization"], ev["environment"] = org.Subdomain, env.Name
	return nil
}

// findApplication looks for the Application in the list and learns its
// namespace.
func (p *partTwo) findApplication(ctx context.Context) (found bool, why string) {
	var list struct {
		Items []struct{ Name, Namespace string } `json:"items"`
	}
	if _, err := p.r.api.Get(ctx, "/api/v1/sovereigns/"+url.PathEscape(p.r.dep)+"/applications", &list); err != nil {
		return false, err.Error()
	}
	for _, a := range list.Items {
		if a.Name == p.r.app.Name {
			p.r.app.Namespace = a.Namespace
			return true, ""
		}
	}
	return false, "not listed"
}

func (p *partTwo) openApplication(ctx context.Context, ev Evidence) error {
	r := p.r
	if err := p.until(ctx, 5*time.Minute, 10*time.Second, func() (bool, string) {
		var eps struct {
			Items []struct {
				Hostname      string `json:"hostname"`
				LaunchDefault bool   `json:"launchDefault"`
			} `json:"items"`
		}
		if _, err := r.api.Get(ctx, "/catalyst/v1/apps/"+url.PathEscape(r.app.UID)+"/endpoints", &eps); err != nil {
			return false, err.Error()
		}
		for _, e := range eps.Items {
			if e.Hostname != "" && (e.LaunchDefault || r.app.FQDN == "") {
				r.app.FQDN = e.Hostname
			}
		}
		return r.app.FQDN != "", "no address"
	}); err != nil {
		return err
	}
	ev["fqdn"] = r.app.FQDN
	site := p.site(r.app.FQDN)
	installed := false
	return p.until(ctx, 10*time.Minute, 10*time.Second, func() (bool, string) {
		home, err := site.Get(ctx, "/")
		if err != nil {
			return false, err.Error()
		}
		ev["http"] = home.Status
		if wordpress.NeedsInstall(home) && !installed {
			password := randHex(16)
			p.secrets.add(password)
			ev["installer_shown"], installed = true, true
			if err := site.Install(ctx, "acceptance part two", "accept-admin", password, "accept-admin@acceptance.invalid"); err != nil {
				installed = false
				return false, "the installer did not finish"
			}
			return false, "installed, not opened yet"
		}
		ok, why := wordpress.IsConfiguredHome(home)
		return ok, why
	})
}

// removeApplication deletes what P2.2 may have made and proves it gone.
func (p *partTwo) removeApplication(ctx context.Context) {
	r := p.r
	r.step(partTwoJourney, "P2.5", "remove the Application: deleted, then neither served nor listed", func(ev Evidence) error {
		if r.app.Namespace == "" {
			err := p.until(ctx, 3*time.Minute, 10*time.Second, func() (bool, string) { return p.findApplication(ctx) })
			ev["ever_listed"] = err == nil
			if err != nil && !r.app.Created {
				return nil // the create call was refused, and nothing appeared
			}
			if err != nil {
				return fmt.Errorf("the created Application %s cannot be found to remove it: %w", r.app.Name, err)
			}
		}
		if err := p.until(ctx, 2*time.Minute, 10*time.Second, func() (bool, string) {
			res, err := r.api.Do(ctx, http.MethodDelete, r.appPath(r.app.Name)+r.nsQuery(), nil)
			if err != nil {
				return false, withoutAddress(err).Error()
			}
			ev["http"] = res.Status
			return res.Status >= 200 && res.Status < 300 || res.Status == http.StatusNotFound, fmt.Sprintf("HTTP %d", res.Status)
		}); err != nil {
			return errors.New("the Application " + r.app.Name + " could not be deleted and is left behind: " + err.Error())
		}
		return p.until(ctx, r.cfg.DeleteTimeout, 10*time.Second, func() (bool, string) {
			res, err := r.api.Do(ctx, http.MethodGet, r.appPath(r.app.Name)+r.nsQuery(), nil)
			if err != nil {
				return false, withoutAddress(err).Error()
			}
			if res.Status != http.StatusNotFound {
				return false, fmt.Sprintf("GET gives HTTP %d", res.Status)
			}
			listed, why := p.findApplication(ctx)
			return !listed && why == "not listed", "still listed, or the list gave no answer"
		})
	})
}
