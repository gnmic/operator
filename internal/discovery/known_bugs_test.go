package discovery

import (
	"testing"

	"github.com/gnmic/operator/internal/discovery/provider"
	"github.com/gnmic/operator/internal/testutil"
)

func TestDeviceAddressForms(t *testing.T) {
	for address, want := range map[string]string{
		"10.0.0.1":            "10.0.0.1:57400",
		"10.0.0.1:6030":       "10.0.0.1:6030",
		"leaf1.lab":           "leaf1.lab:57400",
		"2001:db8::1":         "[2001:db8::1]:57400",
		"[2001:db8::1]:6030":  "[2001:db8::1]:6030",
		"10.0.0.1:":           "",
		"10.0.0.1:70000":      "",
		"https://leaf1.lab":   "",
		"[2001:db8::1]:70000": "",
	} {
		if got, _ := hostPort(address, 57400); got != want {
			t.Errorf("hostPort(%q) = %q, want %q", address, got, want)
		}
	}
}

// An IPv6 address in brackets but without a port gets a second pair of brackets, and
// the Target can never connect.
func TestKnownBug_BracketedIPv6WithoutPort(t *testing.T) {
	got, _ := hostPort("[2001:db8::1]", 57400)
	testutil.KnownBug(t, got, "[[2001:db8::1]]:57400", "[2001:db8::1]:57400")
}

// Label values are formatted from decoded JSON: numbers of seven digits and more turn
// into scientific notation, whose "+" then becomes "-", and null becomes "nil".
func TestKnownBug_LabelValuesFromJSON(t *testing.T) {
	devices, failures, err := provider.Parse([]byte(
		`[{"name": "leaf1", "address": "10.0.0.1", "labels": {"rack": 42, "spare": true, "asset": 12345678, "site": null}}]`), nil)
	if err != nil || len(failures) > 0 {
		t.Fatalf("parse: %v %v", failures, err)
	}
	built := Build(source("inv"), devices)
	if len(built.Desired) != 1 {
		t.Fatalf("built %+v", built)
	}
	labels := built.Desired[0].Labels
	if labels["rack"] != "42" || labels["spare"] != "true" {
		t.Errorf("labels = %v", labels)
	}
	testutil.KnownBug(t, labels["asset"], "1.2345678e-07", "12345678")
	testutil.KnownBug(t, labels["site"], "nil", "")
}
