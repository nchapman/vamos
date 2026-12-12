package deploy

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/nchapman/vamos/internal/config"
)

func TestHTTPFeaturesAreIndependentPerRoute(t *testing.T) {
	for _, feature := range []string{"waf", "cache", "compression", "redirect_https"} {
		t.Run(feature, func(t *testing.T) {
			m, _ := setup(t)
			j := routeTestJournal("notes")
			disabled := false
			h := *j.ServiceStates["api"].Candidate.Config.HTTP
			switch feature {
			case "waf":
				h.WAF = &disabled
			case "cache":
				h.Cache = &disabled
			case "compression":
				h.Compression = &disabled
			case "redirect_https":
				h.RedirectHTTPS = &disabled
			}
			cfg := *j.ServiceStates["api"].Candidate.Config
			cfg.HTTP = &h
			j.ServiceStates["api"].Candidate.Config = &cfg
			routes, err := m.routes(j, true)
			if err != nil {
				t.Fatal(err)
			}
			for _, setting := range []string{"default_cache_control no-store", "max_cacheable_body_bytes 10485760", "headers Authorization", "hide"} {
				if !strings.Contains(routes, setting) {
					t.Fatalf("missing global cache setting %q in rendered Caddyfile: %s", setting, routes)
				}
			}
			// The opted-in site keeps both schemes; every other site keeps its
			// default address and therefore its automatic HTTPS redirect.
			apiAddress, webAddress := "\nnotes-api.example.com {\n", "\nnotes.example.com {\n"
			if feature == "redirect_https" {
				apiAddress = "\nhttp://notes-api.example.com, https://notes-api.example.com {\n"
				if strings.Contains(routes, "http://notes.example.com") {
					t.Fatalf("redirect opt-in leaked into unaffected web route: %s", routes)
				}
			}
			api := strings.Split(strings.Split(routes, apiAddress)[1], "\n}\n")[0]
			web := strings.Split(strings.Split(routes, webAddress)[1], "\n}\n")[0]
			for name, directive := range map[string]string{"waf": "\tcoraza_waf {", "cache": "\tcache\n", "compression": "\tencode zstd gzip\n"} {
				if strings.Contains(api, directive) != (name != feature) {
					t.Fatalf("unexpected %s in API route: %s", name, api)
				}
				if !strings.Contains(web, directive) {
					t.Fatalf("missing %s in unaffected web route: %s", name, web)
				}
			}
			// The handler chain itself is identical for the opted-in site; only
			// its address line differs. Compare against the same service rendered
			// with defaults rather than a hand-written expectation.
			if feature == "redirect_https" {
				defaultRoutes, err := m.routes(routeTestJournal("notes"), true)
				if err != nil {
					t.Fatal(err)
				}
				body := func(routes, address string) string {
					return strings.Split(strings.Split(routes, address)[1], "\n}\n")[0]
				}
				if api != body(defaultRoutes, "\nnotes-api.example.com {\n") {
					t.Fatalf("redirect opt-in changed the handler chain: %q", api)
				}
			}
		})
	}
}

// Default sites must render exactly as before the redirect opt-in existed:
// the adapted Caddyfile is compared against live state for drift detection.
func TestDefaultSitesKeepAutomaticHTTPSRedirectAddress(t *testing.T) {
	m, _ := setup(t)
	j := routeTestJournal("notes")
	routes, err := m.routes(j, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"notes.example.com", "notes-api.example.com"} {
		if !strings.Contains(routes, "\n"+host+" {\n") || strings.Contains(routes, "http://"+host) {
			t.Fatalf("default site %s changed address: %s", host, routes)
		}
	}
	if strings.Contains(routes, "http://") {
		t.Fatalf("default routes mention plain HTTP: %s", routes)
	}
}

// A custom alias on an opted-in service serves both schemes too, since the
// whole site (all its hostnames) shares one handler chain.
func TestRedirectOptInCoversCustomAliases(t *testing.T) {
	m, _ := setup(t)
	j := routeTestJournal("notes")
	disabled := false
	slot := j.ServiceStates["web"]
	for _, r := range []*release{slot.Current, slot.Candidate} {
		cfg := *r.Config
		h := *cfg.HTTP
		h.RedirectHTTPS = &disabled
		h.Domains = []string{"notes.example.net"}
		cfg.HTTP = &h
		r.Config = &cfg
	}
	routes, err := m.routes(j, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"notes.example.net", "notes.example.com"} {
		if !strings.Contains(routes, "\nhttp://"+host+", https://"+host+" {\n") {
			t.Fatalf("alias %s did not render with both schemes: %s", host, routes)
		}
	}
	// The sibling service was not opted in and keeps its redirect.
	if !strings.Contains(routes, "\nnotes-api.example.com {\n") || strings.Contains(routes, "http://notes-api.example.com") {
		t.Fatalf("sibling service inherited the redirect opt-in: %s", routes)
	}
}

// A service unavailable during replacement still honors its redirect opt-out,
// so plain-HTTP clients receive the 503 directly instead of a 308 first.
// Default services keep their bare address for the unavailable window.
func TestUnavailableSiteKeepsRedirectOptOut(t *testing.T) {
	m, _ := setup(t)
	disabled := false
	optOut := routeTestJournal("notes")
	// A real redeploy opts out both the serving release and its replacement;
	// the stable and candidate views must then agree on the site address. The
	// service under test is not the one mid-promotion, so it is unavailable in
	// both views.
	for _, r := range []*release{optOut.ServiceStates["web"].Current, optOut.ServiceStates["web"].Candidate} {
		cfg := *r.Config
		h := *cfg.HTTP
		h.RedirectHTTPS = &disabled
		cfg.HTTP = &h
		r.Config = &cfg
	}
	optOut.ServiceStates["web"].Unavailable = true
	want := "\nhttp://notes.example.com, https://notes.example.com {\n\trespond \"Service unavailable\" 503\n}\n"
	for _, candidate := range []bool{false, true} {
		routes, err := m.routes(optOut, candidate)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(routes, want) {
			t.Fatalf("candidate=%v: unavailable site ignored redirect opt-out:\n%s", candidate, routes)
		}
		// api is default and available: it renders as a live site with its bare
		// address, so the opt-out stays scoped to the unavailable service.
		if !strings.Contains(routes, "\nnotes-api.example.com {\n") || strings.Contains(routes, "http://notes-api.example.com") {
			t.Fatalf("candidate=%v: default live site wrong:\n%s", candidate, routes)
		}
	}
}

// A replacement that flips the flag has no single right address mid-window,
// so the site keeps the redirect until promotion settles the new release.
func TestUnavailableSiteIgnoresHalfChangedRedirectOptOut(t *testing.T) {
	m, _ := setup(t)
	disabled := false
	half := routeTestJournal("notes")
	cfg := *half.ServiceStates["web"].Candidate.Config
	h := *cfg.HTTP
	h.RedirectHTTPS = &disabled
	cfg.HTTP = &h
	half.ServiceStates["web"].Candidate.Config = &cfg
	half.ServiceStates["web"].Unavailable = true
	for _, candidate := range []bool{false, true} {
		routes, err := m.routes(half, candidate)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(routes, "http://notes.example.com") {
			t.Fatalf("candidate=%v: unavailable site changed address on a half-changed opt-out:\n%s", candidate, routes)
		}
		if !strings.Contains(routes, "\nnotes.example.com {\n\trespond \"Service unavailable\" 503\n}\n") {
			t.Fatalf("candidate=%v: unavailable site lost its 503 block:\n%s", candidate, routes)
		}
	}
}

// The unavailable window falls back to the redirect whenever the opt-out is not
// positively established by every release involved: missing releases, a missing
// service config, or a service without public HTTP.
func TestUnavailableSiteFallsBackToRedirectWithoutPositiveOptOut(t *testing.T) {
	disabled := false
	optedOut := &config.HTTP{Port: 8080, RedirectHTTPS: &disabled}
	withHTTP := func(h *config.HTTP) *release {
		r := &release{}
		if h != nil {
			r.Config = &config.Service{HTTP: h}
		}
		return r
	}
	for name, slot := range map[string]*serviceState{
		"no releases":          {},
		"current only default": {Current: withHTTP(&config.HTTP{Port: 8080})},
		"current opted out, candidate missing config": {Current: withHTTP(optedOut), Candidate: withHTTP(nil)},
		"current opted out, candidate has no http": {Current: withHTTP(optedOut),
			Candidate: &release{Config: &config.Service{}}},
	} {
		t.Run(name, func(t *testing.T) {
			if keepsRedirectOptOut(slot) {
				t.Fatal("treated an unestablished opt-out as established")
			}
		})
	}
	// Positive cases, so the table above is not vacuous. A missing release is
	// not a disagreement: when only a candidate exists it is the sole release
	// involved, so its opt-out stands.
	for name, slot := range map[string]*serviceState{
		"both releases":  {Current: withHTTP(optedOut), Candidate: withHTTP(optedOut)},
		"current only":   {Current: withHTTP(optedOut)},
		"candidate only": {Candidate: withHTTP(optedOut)},
	} {
		t.Run(name, func(t *testing.T) {
			if !keepsRedirectOptOut(slot) {
				t.Fatal("opt-out present in every release was not honored")
			}
		})
	}
}

// Rate limits group IPv6 clients by network prefix so that rotating addresses
// inside a /64 cannot mint fresh buckets. A rule without a prefix is how every
// journal written before this feature looks: it must keep rendering exactly as
// before, zone name included, or the first deploy after upgrading would be
// refused as Caddyfile drift. An explicit 0 is the same policy and renders the
// same way; a positive prefix is a new policy and therefore a new zone.
func TestRateLimitIPv6PrefixRendering(t *testing.T) {
	m, _ := setup(t)
	render := func(prefix *int) string {
		j := routeTestJournal("notes")
		cfg := *j.ServiceStates["web"].Current.Config
		h := *cfg.HTTP
		h.RateLimit = []config.RateRule{{Path: "/login", Requests: new(10), Window: new("1m"), IPv6Prefix: prefix}}
		cfg.HTTP = &h
		j.ServiceStates["web"].Current.Config = &cfg
		j.ServiceStates["web"].Candidate.Config = &cfg
		routes, err := m.routes(j, false)
		if err != nil {
			t.Fatal(err)
		}
		return routes
	}
	legacy := render(nil)
	zone := func(routes string) string {
		return regexp.MustCompile(`zone (vamos_\w+) \{`).FindStringSubmatch(routes)[1]
	}
	if strings.Contains(legacy, "ipv6_prefix") {
		t.Fatalf("a rule without a prefix must render as before:\n%s", legacy)
	}
	if zero := render(new(0)); zero != legacy {
		t.Fatalf("ipv6_prefix 0 is the per-address policy and must render like a legacy rule")
	}
	grouped := render(new(64))
	want := "\t\t\t\tkey {http.request.remote.host}\n\t\t\t\tipv6_prefix 64\n\t\t\t\tevents 10\n\t\t\t\twindow 1m0s\n"
	if !strings.Contains(grouped, want) {
		t.Fatalf("missing ipv6_prefix beside the zone key:\n%s", grouped)
	}
	if zone(grouped) == zone(legacy) {
		t.Fatal("grouping by prefix is a different policy and must use a fresh zone")
	}
}

// A deploy records the IPv6 grouping default with the config it persists, so
// the promoted routes carry it and sending the same prefix-less manifest again
// is not a change. Executing a fresh request is the only place the default is
// applied; a journal never gains it by being loaded.
func TestDeployRecordsRateLimitIPv6PrefixDefault(t *testing.T) {
	f := newMultiFlow(t)
	manifest := func() *config.App {
		a := changedMultiApp("one")
		s := a.Services["web"]
		h := *s.HTTP
		h.RateLimit = []config.RateRule{{Path: "/login", Requests: new(10), Window: new("1m")}}
		s.HTTP = &h
		a.Services["web"] = s
		return a
	}
	if _, err := f.deploy(manifest(), strings.Repeat("1", 32)); err != nil {
		t.Fatal(err)
	}
	recorded := func(p *int) bool { return p != nil && *p == config.DefaultRateLimitIPv6Prefix }
	j := f.load()
	if !recorded(j.Config.Services["web"].HTTP.RateLimit[0].IPv6Prefix) {
		t.Fatalf("desired config did not record the default: %v", j.Config.Services["web"].HTTP.RateLimit[0].IPv6Prefix)
	}
	for name, s := range j.ServiceStates {
		if r := s.Current; r != nil && r.Config != nil && r.Config.HTTP != nil && len(r.Config.HTTP.RateLimit) > 0 && !recorded(r.Config.HTTP.RateLimit[0].IPv6Prefix) {
			t.Fatalf("%s: release config did not record the default", name)
		}
	}
	if !strings.Contains(string(f.live), "ipv6_prefix 64") {
		t.Fatalf("promoted routes lack ipv6_prefix:\n%s", f.live)
	}
	// Loading does not apply it. A journal from before the default existed has
	// no prefix anywhere; it must load unchanged and render as it always did.
	legacy := f.load()
	strip := func(c *config.Service) {
		if c != nil && c.HTTP != nil {
			for i := range c.HTTP.RateLimit {
				c.HTTP.RateLimit[i].IPv6Prefix = nil
			}
		}
	}
	for name, c := range legacy.Config.Services {
		strip(&c)
		legacy.Config.Services[name] = c
	}
	for _, s := range legacy.ServiceStates {
		for _, r := range []*release{s.Previous, s.Current, s.Candidate, s.Retiring} {
			if r != nil {
				strip(r.Config)
			}
		}
	}
	if legacy.Rollback != nil {
		for _, target := range legacy.Rollback.Targets {
			strip(target.Config)
		}
	}
	if legacy.Completed != nil {
		for _, r := range legacy.Completed.Services {
			strip(r.Config)
		}
	}
	if err := f.m.save(legacy); err != nil {
		t.Fatal(err)
	}
	if loaded := f.load(); loaded.Config.Services["web"].HTTP.RateLimit[0].IPv6Prefix != nil {
		t.Fatal("loading a journal materialized the default")
	}
	old, err := f.m.routes(f.load(), false)
	if err != nil || strings.Contains(old, "ipv6_prefix") {
		t.Fatalf("legacy journal renders with a prefix (err %v):\n%s", err, old)
	}
	// A host upgraded from the previous release: disk and live still hold the
	// rendering that release left for this journal.
	if err := os.WriteFile(f.m.path("/etc/caddy/Caddyfile"), []byte(old), 0644); err != nil {
		t.Fatal(err)
	}
	f.live, _ = json.Marshal(map[string]string{"text": old})
	// The same manifest again, still without a prefix: the deploy records the
	// grouping default and promotes over the legacy rendering without drift.
	if _, err := f.deploy(manifest(), strings.Repeat("2", 32)); err != nil {
		t.Fatal(err)
	}
	if j = f.load(); !recorded(j.Config.Services["web"].HTTP.RateLimit[0].IPv6Prefix) {
		t.Fatal("deploy over a legacy journal lost the default")
	}
	if !strings.Contains(string(f.live), "ipv6_prefix 64") {
		t.Fatalf("promoted routes lack ipv6_prefix:\n%s", f.live)
	}
}
