package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/testutil"
)

// Link headers that RFC 8288 allows but the parser misses. The rest of the inventory is
// then silently dropped: the result is not marked Truncated, so pruning goes ahead.
func TestKnownBug_LinkHeaderForms(t *testing.T) {
	for name, tt := range map[string]struct {
		links []string // %s is the server's URL
		works bool
	}{
		"single":            {links: []string{`<%s/?page=2>; rel="next"`}, works: true},
		"prev and next":     {links: []string{`<%s/?page=0>; rel="prev", <%s/?page=2>; rel="next"`}, works: true},
		"comma in the URL":  {links: []string{`<%s/?fields=a,b&page=2>; rel="next"`}},
		"two Link headers":  {links: []string{`<%s/?page=0>; rel="prev"`, `<%s/?page=2>; rel="next"`}},
		"capitalised rel":   {links: []string{`<%s/?page=2>; Rel="next"`}},
		"several relations": {links: []string{`<%s/?page=2>; rel="next last"`}},
	} {
		t.Run(name, func(t *testing.T) {
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					fmt.Fprint(w, `[{"name": "b", "address": "10.0.0.2"}]`)
					return
				}
				for _, link := range tt.links {
					w.Header().Add("Link", strings.ReplaceAll(link, "%s", server.URL))
				}
				fmt.Fprint(w, `[{"name": "a", "address": "10.0.0.1"}]`)
			}))
			defer server.Close()

			res, err := httpProvider{}.Fetch(context.Background(), httpRequest(server.URL, nil, fakeResolver{}))
			if err != nil {
				t.Fatal(err)
			}
			if res.Truncated {
				t.Error("marked truncated")
			}
			if tt.works {
				if len(res.Devices) != 2 {
					t.Errorf("%d devices, want 2", len(res.Devices))
				}
				return
			}
			testutil.KnownBug(t, len(res.Devices), 1, 2)
		})
	}
}

// Pagination never leaves the source's host, but an HTTP redirect may. Go drops the
// Authorization header then; it does not know that a custom header holds a Secret.
func TestKnownBug_RedirectLeaksTheHeaderSecret(t *testing.T) {
	const secret = "hunter2"
	ref := gnmicv1alpha1.SecretKeyReference{Name: "api", Key: "password"}
	for name, auth := range map[string]*gnmicv1alpha1.AuthSpec{
		"basic":  {Basic: &gnmicv1alpha1.BasicAuth{SecretRef: gnmicv1alpha1.LocalSecretReference{Name: "api"}}},
		"token":  {Token: &gnmicv1alpha1.TokenAuth{SecretRef: ref}},
		"header": {Header: &gnmicv1alpha1.HeaderAuth{Name: "X-Auth-Token", SecretRef: ref}},
	} {
		t.Run(name, func(t *testing.T) {
			reached, received := false, ""
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached = true
				received = r.Header.Get("Authorization") + r.Header.Get("X-Auth-Token")
				fmt.Fprint(w, `[]`)
			}))
			defer other.Close()
			// same listener address, but another host name
			elsewhere := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
			source := httptest.NewServer(http.RedirectHandler(elsewhere, http.StatusFound))
			defer source.Close()

			resolver := fakeResolver{secrets: map[string]map[string][]byte{
				"api": {"username": []byte("operator"), "password": []byte(secret)},
			}}
			_, err := httpProvider{}.Fetch(context.Background(),
				httpRequest(source.URL, func(s *gnmicv1alpha1.HTTPSource) { s.Auth = auth }, resolver))
			if name == "header" {
				if err != nil || !reached {
					t.Fatalf("redirect not followed (err %v): if redirects are now refused, assert that instead", err)
				}
				testutil.KnownBug(t, received, secret, "")
			} else if received != "" {
				t.Errorf("credentials sent to the other host: %q", received)
			}
		})
	}
}
