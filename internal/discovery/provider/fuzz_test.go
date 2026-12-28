package provider

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// An inventory document is somebody else's output. Every item of a list is accounted for,
// as a device or as a failure, and nothing in it panics.
func FuzzParse(f *testing.F) {
	for _, doc := range []string{``, `null`, `[]`, `{}`, `[{"name":"a","address":"b","port":"57400","labels":{"x":null}}]`,
		"- name: a\n  address: b\n  port: 1e3\n", `[null, 1, [], {"name": 5}]`, `{"items":[{"name":"a"}]}`, "&a [*a]", "\xff", "a: 1\na: 2"} {
		for i := range uint8(4) {
			f.Add([]byte(doc), i)
		}
	}
	mappings := []*gnmicv1alpha1.MappingSpec{nil, {},
		{Items: "self.items", Name: "item.name", Address: "item.address + ':1'", Port: "item.port", Labels: "item.labels"},
		{Name: "item.name", Address: "string(item.address)", OnError: gnmicv1alpha1.MappingErrorFail}}
	f.Fuzz(func(t *testing.T, doc []byte, which uint8) {
		mapping := mappings[int(which)%len(mappings)]
		devices, failures, err := Parse(doc, mapping)
		if err != nil {
			return
		}
		for _, d := range devices {
			if d.Name == "" || d.Address == "" || d.Port < 0 || d.Port > 65535 {
				t.Errorf("unusable device %+v", d)
			}
		}
		if raw, err := Decode(doc); err == nil && (mapping == nil || mapping.Items == "") {
			if items, _ := raw.([]any); len(items) != len(devices)+len(failures) {
				t.Errorf("%d items, %d devices, %d failures", len(items), len(devices), len(failures))
			}
		}
	})
}

// Credentials go to the source's host only, whatever the server names as the next page.
func FuzzNextPage(f *testing.F) {
	for _, link := range []string{`</?page=2>; rel="next"`, `<https://evil/>; rel="next"`, `<//evil/>; rel="next"`, `<http:evil>; rel="next"`,
		`<http://inv@evil/>; rel="next"`, `<\\evil/>; rel="next"`, `<http://inv:80/2>; rel="next"`, `<HTTP://INV/2>; rel="next"`, `<`, `;`, `<>;rel=next`} {
		f.Add(link)
	}
	f.Fuzz(func(t *testing.T, link string) {
		next, err := nextPage(nil, nil, nil, http.Header{"Link": []string{link}}, "http://inv/devices", "http://inv/devices?page=1")
		if err != nil || next == "" {
			return
		}
		u, err := url.Parse(next)
		if err != nil {
			t.Fatalf("next page %q: %v", next, err)
		}
		if !strings.EqualFold(u.Hostname(), "inv") || (u.Port() != "" && u.Port() != "80") || !strings.EqualFold(u.Scheme, "http") {
			t.Errorf("%q leads to %q", link, next)
		}
	})
}
