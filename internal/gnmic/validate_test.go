package gnmic

import (
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// Every problem is reported at once, always in the same order: the message ends up in
// a status, where a changing order would be a write on every reconcile.
func TestValidatePipelineReportsEverything(t *testing.T) {
	bad := apiextensionsv1.JSON{Raw: []byte(`[1]`)}
	data := promPipeline(map[string]string{"ns/p/b": `{"listen": 1}`, "ns/p/a": `{"listen": "nope"}`, "ns/p/ok": `{"listen": ":9900"}`})
	data.Outputs["ns/p/file"] = gnmicv1alpha1.OutputSpec{Type: "file", Config: apiextensionsv1.JSON{Raw: []byte(`{"listen": 1}`)}}
	data.Inputs["ns/p/in"] = gnmicv1alpha1.InputSpec{Type: "nats", Config: bad}
	data.OutputProcessors["ns/p/op"] = gnmicv1alpha1.ProcessorSpec{Type: "event-drop", Config: bad}
	data.InputProcessors["ns/p/ip"] = gnmicv1alpha1.ProcessorSpec{Type: "event-drop", Config: bad}

	first := ValidatePipeline(data)
	if first == nil {
		t.Fatal("expected errors")
	}
	lines := strings.Split(first.Error(), "\n")
	want := []string{`output "ns/p/a"`, `output "ns/p/b"`, `input "ns/p/in"`, `processor "ns/p/ip"`, `processor "ns/p/op"`}
	if len(lines) != len(want) {
		t.Fatalf("got %q", lines)
	}
	for i := range want {
		if !strings.HasPrefix(lines[i], want[i]) {
			t.Errorf("line %d = %q, want prefix %q", i, lines[i], want[i])
		}
	}
	for range 10 {
		if again := ValidatePipeline(data); again.Error() != first.Error() {
			t.Fatalf("order changed:\n%v\n%v", first, again)
		}
	}
	if err := ValidatePipeline(promPipeline(map[string]string{"ns/p/o": ""})); err != nil {
		t.Errorf("a valid pipeline was rejected: %v", err)
	}
}
