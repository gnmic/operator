// Package testutil holds helpers shared by the unit tests.
package testutil

import (
	"reflect"
	"testing"
)

// KnownBug records behaviour that is wrong today without failing the build. got is what
// the code does now, buggy what it is known to do and correct what it should do.
//
// It fails as soon as got is no longer buggy. When got is correct the bug is fixed:
// replace the call with a plain assertion, so it stays fixed.
func KnownBug[T any](t testing.TB, got, buggy, correct T) {
	t.Helper()
	switch {
	case reflect.DeepEqual(got, correct):
		t.Errorf("fixed: got the correct %+v; replace KnownBug with a plain assertion", got)
	case reflect.DeepEqual(got, buggy):
		t.Logf("known bug: got %+v, should be %+v", got, correct)
	default:
		t.Errorf("got %+v: neither the known bug (%+v) nor correct (%+v)", got, buggy, correct)
	}
}
