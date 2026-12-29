package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// Every form RFC 8288 allows, and what worked before without being valid.
func TestLinkHeaderForms(t *testing.T) {
	for name, links := range map[string][]string{
		"single":            {`<%s/?page=2>; rel="next"`},
		"relative":          {`</?page=2>; rel="next"`},
		"no quotes":         {`<%s/?page=2>; rel=next`},
		"no semicolon":      {`<%s/?page=2> rel="next"`},
		"prev and next":     {`<%s/?page=0>; rel="prev", <%s/?page=2>; rel="next"`},
		"comma in the URL":  {`<%s/?fields=a,b&page=2>; rel="next"`},
		"two Link headers":  {`<%s/?page=0>; rel="prev"`, `<%s/?page=2>; rel="next"`},
		"capitalised rel":   {`<%s/?page=2>; Rel="Next"`},
		"several relations": {`<%s/?page=2>; rel="last  next"`},
		"other parameters":  {`<%s/?page=2>; title="a, \"b\"; rel=prev"; rel = "next"; type=x`},
		"after a bad link":  {`nonsense, <%s/?page=2>; rel="next"`},
	} {
		t.Run(name, func(t *testing.T) {
			res := fetchWithLinks(t, links)
			if len(res.Devices) != 2 || res.Truncated {
				t.Errorf("%d devices, truncated %t; want 2 and false", len(res.Devices), res.Truncated)
			}
		})
	}
	for name, links := range map[string][]string{
		"only other relations": {`<%s/?page=0>; rel="prev", <%s/?page=2>; rel="last"`},
		"next in a title":      {`<%s/?page=2>; rel="last"; title="rel=next"`},
		"only the first rel":   {`<%s/?page=2>; rel="last"; rel="next"`},
		"similar relation":     {`<%s/?page=2>; rel="next-archive"`},
		"empty target":         {`<>; rel="next"`},
		"nonsense":             {`,;<>"`},
	} {
		t.Run(name, func(t *testing.T) {
			res := fetchWithLinks(t, links)
			if len(res.Devices) != 1 || res.Truncated {
				t.Errorf("%d devices, truncated %t; want 1 and false", len(res.Devices), res.Truncated)
			}
		})
	}
	for name, links := range map[string][]string{
		"no brackets":   {`%s/?page=2; rel="next"`},
		"open bracket":  {`<%s/?page=2; rel="next"`},
		"open quote":    {`<%s/?page=2>; title="x; rel=next`},
		"second header": {`<%s/?page=0>; rel="prev"`, `<%s/?page=2; rel="next"`},
	} {
		t.Run("unreadable, "+name, func(t *testing.T) {
			res := fetchWithLinks(t, links)
			if len(res.Devices) != 1 || !res.Truncated {
				t.Errorf("%d devices, truncated %t; want 1 and true", len(res.Devices), res.Truncated)
			}
		})
	}
}

// fetchWithLinks reads a source whose first page has the Link headers; %s is its URL.
func fetchWithLinks(t *testing.T, links []string) Result {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprint(w, `[{"name": "b", "address": "10.0.0.2"}]`)
			return
		}
		for _, link := range links {
			w.Header().Add("Link", strings.ReplaceAll(link, "%s", server.URL))
		}
		fmt.Fprint(w, `[{"name": "a", "address": "10.0.0.1"}]`)
	}))
	defer server.Close()
	res, err := httpProvider{}.Fetch(context.Background(), httpRequest(server.URL, nil, fakeResolver{}))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A redirect is followed, but takes the credentials along only while it stays on the
// source's host and does not leave https.
func TestRedirectsAndCredentials(t *testing.T) {
	ref := gnmicv1alpha1.SecretKeyReference{Name: "api", Key: "password"}
	resolver := fakeResolver{secrets: map[string]map[string][]byte{
		"api": {"username": []byte("operator"), "password": []byte("hunter2")},
	}}
	for method, auth := range map[string]*gnmicv1alpha1.AuthSpec{
		"basic":  {Basic: &gnmicv1alpha1.BasicAuth{SecretRef: gnmicv1alpha1.LocalSecretReference{Name: "api"}}},
		"token":  {Token: &gnmicv1alpha1.TokenAuth{SecretRef: ref}},
		"header": {Header: &gnmicv1alpha1.HeaderAuth{Name: "X-Auth-Token", SecretRef: ref}},
	} {
		// h is a host the server listens on as 127.0.0.1, other as localhost
		for name, tt := range map[string]struct {
			hops []string
			keep bool
		}{
			"same host":              {[]string{"http://h", "http://h"}, true},
			"http to https":          {[]string{"http://h", "https://h"}, true},
			"https to http":          {[]string{"https://h", "http://h"}, false},
			"other host":             {[]string{"http://h", "http://other"}, false},
			"other host and back":    {[]string{"http://h", "http://other", "http://h"}, false},
			"http and back to https": {[]string{"https://h", "http://h", "https://h"}, false},
		} {
			t.Run(method+", "+name, func(t *testing.T) {
				var urls []string
				reached, sent := false, false
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var hop int
					fmt.Sscanf(r.URL.Path, "/%d", &hop)
					if hop+1 < len(tt.hops) {
						http.Redirect(w, r, fmt.Sprintf("%s/%d", urls[hop+1], hop+1), http.StatusFound)
						return
					}
					reached = true
					sent = r.Header.Get("Authorization")+r.Header.Get("X-Auth-Token") != ""
					fmt.Fprint(w, `[]`)
				})
				plain, secure := httptest.NewServer(handler), httptest.NewTLSServer(handler)
				defer plain.Close()
				defer secure.Close()
				for _, hop := range tt.hops {
					base := plain.URL
					if strings.HasPrefix(hop, "https") {
						base = secure.URL
					}
					if strings.HasSuffix(hop, "other") {
						base = strings.Replace(base, "127.0.0.1", "localhost", 1)
					}
					urls = append(urls, base)
				}
				_, err := httpProvider{}.Fetch(context.Background(), httpRequest(urls[0]+"/0", func(s *gnmicv1alpha1.HTTPSource) {
					s.Auth = auth
					s.TLS = &gnmicv1alpha1.ClientTLSSpec{InsecureSkipVerify: true}
				}, resolver))
				if err != nil || !reached {
					t.Fatalf("redirect not followed: %v", err)
				}
				if sent != tt.keep {
					t.Errorf("credentials sent: %t, want %t", sent, tt.keep)
				}
			})
		}
	}
}

func TestInDomain(t *testing.T) {
	for _, tt := range []struct {
		host, domain string
		want         bool
	}{
		{"inv", "INV", true}, {"a.inv", "inv", true}, {"badinv", "inv", false}, {"inv", "a.inv", false},
		{"::1", "::1", true}, {"fe80::1%.inv", "inv", false}, {"other", "inv", false},
	} {
		if got := inDomain(tt.host, tt.domain); got != tt.want {
			t.Errorf("inDomain(%q, %q) = %t", tt.host, tt.domain, got)
		}
	}
}
