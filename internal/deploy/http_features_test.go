package deploy

import (
	"strings"
	"testing"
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
