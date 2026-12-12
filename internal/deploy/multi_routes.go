package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/nchapman/vamos/internal/config"
	"github.com/nchapman/vamos/internal/lifecycle"
)

// ServiceURL returns the generated public URL. Callers validate DNS lengths
// before accepting a deployment; private services must not expose this URL.
func ServiceURL(app, service, domain string) string {
	if service != "web" {
		app += "-" + service
	}
	return "https://" + app + "." + domain
}

func routeDomain(j *journal) (string, error) {
	if j == nil || !label.MatchString(j.App) || len(j.App) > 63 || !operation.MatchString(j.HostID) {
		return "", errors.New("invalid app journal identity")
	}
	prefix := "https://" + j.App + "."
	if !strings.HasPrefix(j.URL, prefix) {
		return "", errors.New("invalid app journal URL")
	}
	domain := strings.TrimPrefix(j.URL, prefix)
	if lifecycle.ValidateConfig(lifecycle.Config{Name: "host", Domain: domain}) != nil {
		return "", errors.New("invalid app journal domain")
	}
	return domain, nil
}

// Include the persisted own journal as well as the prospective journal: neither
// an unfinished request nor a superseding request can release effective claims.
func (m *Manager) routeJournals(j *journal) ([]*journal, string, error) {
	return m.appJournals(j, true)
}

func (m *Manager) appJournals(j *journal, includePersistedOwn bool) ([]*journal, string, error) {
	domain, e := routeDomain(j)
	if e != nil {
		return nil, "", e
	}
	appsDir := m.path("/var/lib/vamos/apps")
	if e := safe(appsDir); e != nil {
		return nil, "", e
	}
	entries, e := os.ReadDir(appsDir)
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return nil, "", e
	}
	all := []*journal{}
	for _, entry := range entries {
		if !entry.IsDir() {
			return nil, "", errors.New("unexpected app journal entry")
		}
		if entry.Name() == j.App && !includePersistedOwn {
			continue
		}
		other, e := m.load(entry.Name())
		if errors.Is(e, os.ErrNotExist) && (entry.Name() == j.App || m.MutationLock != nil) {
			continue
		}
		if e != nil {
			return nil, "", e
		}
		if other.HostID != j.HostID {
			return nil, "", errors.New("foreign app journal")
		}
		if other.Phase == "destroyed" {
			continue
		}
		d, e := routeDomain(other)
		if e != nil {
			return nil, "", e
		}
		if d != domain {
			return nil, "", errors.New("foreign app journal domain")
		}
		all = append(all, other)
	}
	all = append(all, j)
	return all, domain, nil
}

type hostnameOwner struct{ app, service string }

func claimHostname(claims map[string]hostnameOwner, app, service, domain string) error {
	if !label.MatchString(service) || len(service) > 63 {
		return errors.New("invalid service hostname claim")
	}
	hostname := strings.TrimPrefix(ServiceURL(app, service, domain), "https://")
	return claimNamedHostname(claims, app, service, hostname)
}

func claimNamedHostname(claims map[string]hostnameOwner, app, service, hostname string) error {
	if !config.ValidDomain(hostname) {
		return errors.New("invalid public hostname claim")
	}
	owner := hostnameOwner{app, service}
	if prev, ok := claims[hostname]; ok && prev != owner {
		return fmt.Errorf("public hostname %s is claimed by both %s/%s and %s/%s", hostname, prev.app, prev.service, app, service)
	}
	claims[hostname] = owner
	return nil
}

func reserveJournalHostnames(all []*journal, domain string) error {
	claims := map[string]hostnameOwner{}
	claim := func(app, service string, cfg *config.Service) error {
		if !label.MatchString(service) || len(service) > 63 {
			return errors.New("invalid service hostname claim")
		}
		names, err := serviceHostnames(app, service, domain, cfg)
		if err != nil {
			return err
		}
		for _, host := range names {
			if err := claimNamedHostname(claims, app, service, host); err != nil {
				return err
			}
		}
		return nil
	}
	for _, j := range all {
		if j.Phase == "destroyed" {
			continue
		}
		if j.Config == nil || j.Config.Name != j.App {
			return errors.New("invalid app hostname claims")
		}
		for name, cfg := range j.Config.Services {
			if cfg.HTTP != nil {
				if e := claim(j.App, name, &cfg); e != nil {
					return e
				}
			}
		}
		if !isMulti(j) {
			if j.Current != nil || j.Candidate != nil {
				if e := claimHostname(claims, j.App, "web", domain); e != nil {
					return e
				}
			}
			continue
		}
		for name, slot := range j.ServiceStates {
			if slot == nil {
				return errors.New("invalid service slot")
			}
			for _, r := range []*release{slot.Current, slot.Candidate, slot.Retiring} {
				if r == nil {
					continue
				}
				if r.Config == nil {
					return errors.New("missing effective service config")
				}
				if r.Config.HTTP != nil {
					if e := claim(j.App, name, r.Config); e != nil {
						return e
					}
				}
			}
		}
	}
	return nil
}

// reserveHostnames is a read-only global reservation check, including pending
// desired configs and the effective versions of partially updated apps.
func (m *Manager) reserveHostnames(ctx context.Context, j *journal) error {
	unlock, err := m.lockIngress(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	all, domain, e := m.routeJournals(j)
	if e != nil {
		return e
	}
	return reserveJournalHostnames(all, domain)
}

func (m *Manager) routes(j *journal, candidate bool) (string, error) {
	all, domain, e := m.routeJournals(j)
	if e != nil {
		return "", e
	}
	if e = reserveJournalHostnames(all, domain); e != nil {
		return "", e
	}
	type routeEntry struct {
		upstreams   string
		unavailable bool
		noRedirect  bool // unavailable sites only: keep the redirect opt-out's address
		http        config.HTTP
	}
	routes := map[string]routeEntry{}
	add := func(app, service string, r *release) error {
		if r == nil {
			return nil
		}
		upstreams := []string{}
		for _, ref := range runtimeRefs(r) {
			if !validPort(*ref.Port) {
				return errors.New("invalid public route port")
			}
			upstreams = append(upstreams, "127.0.0.1:"+*ref.Port)
		}
		hosts, err := serviceHostnames(app, service, domain, r.Config)
		if err != nil {
			return err
		}
		httpConfig := config.HTTP{}
		if r.Config != nil && r.Config.HTTP != nil {
			httpConfig = *r.Config.HTTP
		}
		for _, host := range hosts {
			if _, exists := routes[host]; exists {
				return errors.New("duplicate public route")
			}
			routes[host] = routeEntry{upstreams: strings.Join(upstreams, " "), http: httpConfig}
		}
		return nil
	}
	// Render the caller's own in-memory state, even before its first save. The
	// persisted own copy above is used only for identity/claim validation.
	for i, other := range all {
		if other.App == j.App && i != len(all)-1 {
			continue
		}
		if other.Phase == "destroyed" {
			continue
		}
		if other.App != j.App && other.NewCaddy != "" {
			return "", errors.New("another app has pending promotion; resume it first")
		}
		if !isMulti(other) {
			r := other.Current
			if other.App == j.App && candidate {
				r = j.Candidate
			}
			if e = add(other.App, "web", r); e != nil {
				return "", e
			}
			continue
		}
		for name, slot := range other.ServiceStates {
			r := slot.Current
			unavailable := slot.Unavailable
			if other.App == j.App && candidate && name == j.ActiveService {
				unavailable = slot.Phase == "withdrawing"
				r = slot.Candidate
			}
			if unavailable {
				hosts, err := unavailableHostnames(other, name, domain, slot)
				if err != nil {
					return "", err
				}
				entry := routeEntry{unavailable: true, noRedirect: keepsRedirectOptOut(slot)}
				for _, host := range hosts {
					if _, exists := routes[host]; exists {
						return "", errors.New("duplicate unavailable route")
					}
					routes[host] = entry
				}
				continue
			}
			if r == nil {
				continue
			}
			if r.Config == nil {
				return "", errors.New("missing effective service config")
			}
			if r.Config.HTTP == nil {
				continue
			}
			if e = add(other.App, name, r); e != nil {
				return "", e
			}
		}
	}
	keys := make([]string, 0, len(routes))
	for k := range routes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out strings.Builder
	out.WriteString(baseCaddy)
	for _, k := range keys {
		entry := routes[k]
		if entry.unavailable {
			address := k
			if entry.noRedirect {
				// Mirror writeCaddySite: Caddy only skips the automatic redirect
				// for a site whose address lists both schemes.
				address = "http://" + k + ", https://" + k
			}
			fmt.Fprintf(&out, "\n%s {\n\trespond \"Service unavailable\" 503\n}\n", address)
			continue
		}
		writeCaddySite(&out, k, entry.upstreams, entry.http)
	}
	return out.String(), nil
}

// keepsRedirectOptOut reports whether a service unavailable during replacement
// serves plain HTTP directly in every release involved, so the 503 site keeps
// the two-scheme address and plain-HTTP clients are not redirected first. A
// replacement that changes the flag has no single right answer mid-window,
// so the address only changes once promotion settles it.
func keepsRedirectOptOut(slot *serviceState) bool {
	releases := []*release{slot.Current, slot.Candidate}
	optedOut := false
	for _, r := range releases {
		if r == nil {
			continue
		}
		if r.Config == nil || r.Config.HTTP == nil {
			return false
		}
		if !r.Config.HTTP.HTTPRedirectEnabled() {
			optedOut = true
		} else {
			return false
		}
	}
	return optedOut
}

// verifyRoutes checks the stable effective routes, not an uncommitted intent.
// It never repairs disk/runtime drift or clears a promotion intent.
func (m *Manager) verifyRoutes(c context.Context, j *journal) error {
	unlock, err := m.lockIngress(c)
	if err != nil {
		return err
	}
	defer unlock()
	expected, e := m.routes(j, false)
	if e != nil {
		return e
	}
	p := m.path(lifecycle.CaddyfilePath)
	if e = safe(p); e != nil {
		return e
	}
	b, e := os.ReadFile(p)
	if e != nil {
		return e
	}
	if string(b) != expected {
		return errors.New("Caddyfile manual drift")
	}
	adapted, e := m.adapt(c, expected)
	if e != nil {
		return e
	}
	live, e := m.live(c)
	if e != nil {
		return e
	}
	if !sameJSON(live, adapted) {
		return errors.New("Caddy runtime drift")
	}
	return nil
}

func (m *Manager) routeCandidateHealthy(c context.Context, j *journal) error {
	if !isMulti(j) {
		return m.healthy(c, j, j.Candidate)
	}
	if e := validateRouteCandidate(j); e != nil {
		return e
	}
	slot := j.ServiceStates[j.ActiveService]
	if slot.Phase == "withdrawing" {
		return nil
	}
	return m.multiHealthy(c, j, slot.Candidate)
}

func validateRouteCandidate(j *journal) error {
	if !isMulti(j) {
		return nil
	}
	slot := j.ServiceStates[j.ActiveService]
	if j.Phase != "updating" || slot == nil || (slot.Phase != "promoting" && slot.Phase != "withdrawing") || slot.Candidate == nil || slot.Candidate.Config == nil || slot.Candidate.Config.HTTP == nil {
		return errors.New("invalid service promotion")
	}
	return nil
}
