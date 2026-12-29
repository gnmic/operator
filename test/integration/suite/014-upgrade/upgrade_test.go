//go:build integration

// Package upgrade installs a released operator with its Helm chart, upgrades it to this
// tree and rolls it back, while collectors stream from simulated devices.
//
// It owns the operator of its cluster, so it is skipped unless RUN_UPGRADE=1 and has a
// cluster of its own: make run-upgrade-tests.
//
//	UPGRADE_FROM_CHART  chart to start from, an OCI reference or a file
//	UPGRADE_FROM        its version, e.g. 0.6.0
//	UPGRADE_TO_IMAGE    image of this tree, loaded into the cluster
//
// The tests are stages of one story and run in order.
package upgrade

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/test/integration/harness"
)

const (
	plain   = "plain"
	secured = "secured"
	clash   = "clash"
	dotted  = "dotted.name"
	stopped = "stopped"
	release = "gnmic-operator"
)

var (
	s       *harness.Suite
	devices = map[string][]string{plain: {"leaf1", "leaf2", "leaf3"}, secured: {"leaf4", "leaf5"}}

	// before is what the old release left, stage what has been reached.
	before state
	stage  = "installed"
)

func TestMain(m *testing.M) {
	if os.Getenv("RUN_UPGRADE") != "1" {
		fmt.Fprintln(os.Stderr, "014-upgrade: skipped (run make run-upgrade-tests)")
		os.Exit(0)
	}
	os.Exit(harness.RunSuite(m, harness.Options{
		Name:           "014-upgrade",
		RequireTargets: append(slices.Clone(devices[plain]), devices[secured]...),
		BeforeGnmiGen: func(*harness.Suite) error {
			_, err := helm("install", release, os.Getenv("UPGRADE_FROM_CHART"), "--version", os.Getenv("UPGRADE_FROM"),
				"--create-namespace", "--wait", "--timeout", "3m")
			return err
		},
		Baseline: []string{"fixtures/baseline.yaml"},
		BaselineVars: map[string]any{
			"Clusters": []string{plain, secured},
			"Idle":     []string{dotted, stopped},
			"Fleets": []map[string]any{
				{"Target": "leaf1", "Cluster": plain, "Port": 57400},
				{"Target": "leaf2", "Cluster": plain, "Port": 57401},
				{"Target": "leaf4", "Cluster": secured, "Port": 57403},
				{"Target": "leaf5", "Cluster": secured, "Port": 57404},
			},
		},
	}, &s))
}

// helm runs one command against the suite's cluster and the operator's namespace.
func helm(args ...string) (string, error) {
	kubeContext := os.Getenv("IT_CONTEXT")
	if kubeContext == "" {
		return "", fmt.Errorf("IT_CONTEXT is not set; refusing to guess a cluster")
	}
	args = append(args, "--kube-context", kubeContext, "--namespace", harness.OperatorNamespace)
	out, err := exec.Command("helm", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("helm %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

// reach fails the test unless the stage it builds on was reached, and records its own.
func reach(t *testing.T, from, to string) {
	t.Helper()
	if stage != from {
		t.Skipf("needs stage %q, but the suite stopped at %q", from, stage)
	}
	stage = from + " (failed on the way to " + to + ")"
	t.Cleanup(func() {
		if !t.Failed() {
			stage = to
		}
	})
}

// state is what an upgrade must not change behind the user's back.
type state struct {
	pods        map[string]types.UID // by name
	restarts    map[string]int32
	established map[string]time.Time // when each device's stream was opened
	services    map[string]string    // name to labels, selector, type, address and ports
	targets     map[string]string    // name to labels and spec
}

func observe(t *testing.T) state {
	t.Helper()
	st := state{
		pods: map[string]types.UID{}, restarts: map[string]int32{}, established: map[string]time.Time{},
		services: map[string]string{}, targets: map[string]string{},
	}
	for _, cluster := range []string{plain, secured} {
		for _, pod := range s.K8s.ClusterPods(t, cluster) {
			st.pods[pod.Name] = pod.UID
		}
		maps.Copy(st.restarts, s.K8s.RestartCounts(t, cluster))
		for _, device := range devices[cluster] {
			st.established[device] = s.GnmiGen.EstablishedAt(device)
		}
	}
	describe := func(parts ...any) string {
		b, err := json.Marshal(parts)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var services corev1.ServiceList
	list(t, &services)
	for _, svc := range services.Items {
		if strings.HasPrefix(svc.Name, "gnmic-") {
			st.services[svc.Name] = describe(svc.Labels, svc.Spec.Selector, svc.Spec.Type, svc.Spec.ClusterIP, svc.Spec.Ports)
		}
	}
	var targets gnmicv1alpha1.TargetList
	list(t, &targets)
	for _, target := range targets.Items {
		st.targets[target.Name] = describe(target.Labels, target.Annotations, target.Spec, target.UID)
	}
	return st
}

func list(t *testing.T, into client.ObjectList) {
	t.Helper()
	if err := s.K8s.Client.List(s.Ctx, into, client.InNamespace(s.Namespace)); err != nil {
		t.Fatal(err)
	}
}

func assertSame[V comparable](t *testing.T, what string, got, want map[string]V) {
	t.Helper()
	for name, w := range want {
		if g, ok := got[name]; !ok {
			t.Errorf("%s %s is gone", what, name)
		} else if g != w {
			t.Errorf("%s %s changed:\n from %v\n to   %v", what, name, w, g)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s %s is new", what, name)
		}
	}
}

// only keeps the entries of one cluster's pods or devices.
func only[V any](all map[string]V, cluster string) map[string]V {
	out := map[string]V{}
	for name, v := range all {
		if strings.HasPrefix(name, harness.StatefulSetName(cluster)+"-") || slices.Contains(devices[cluster], name) {
			out[name] = v
		}
	}
	return out
}

// waitCollecting waits until a cluster is rolled out and streams from its devices, each
// exactly once.
func waitCollecting(t *testing.T, cluster string) {
	t.Helper()
	s.K8s.WaitStatefulSetRolledOut(t, cluster, 2)
	harness.WaitClusterCondition(t, s.K8s, cluster, harness.CondReady, metav1.ConditionTrue, harness.Long)
	s.GnmiGen.WaitFleetStreams(t, harness.Long, 1, devices[cluster])
	s.GnmiGen.ConsistentlyFleetCollectedOnce(t, 5*time.Second, 1, devices[cluster])
	for _, device := range devices[cluster] {
		s.GnmiGen.WaitNotificationsAdvance(t, device)
	}
}

// assertUndisturbed checks that the plain cluster never noticed: same pods, same
// containers, and the very same gNMI streams. It watches long enough for the operator
// to have reconciled everything and polled its pods.
func assertUndisturbed(t *testing.T) {
	t.Helper()
	harness.Consistently(t, 25*time.Second, time.Second, "the plain cluster is left alone", func() (bool, string) {
		for device, since := range only(before.established, plain) {
			if now := s.GnmiGen.EstablishedAt(device); !now.Equal(since) {
				return false, fmt.Sprintf("%s was reconnected: %s, was %s", device, now, since)
			}
		}
		return true, ""
	})
	now := observe(t)
	assertSame(t, "pod", only(now.pods, plain), only(before.pods, plain))
	assertSame(t, "restart count of", only(now.restarts, plain), only(before.restarts, plain))
}

// operatorImage waits for a single, ready operator pod and returns what it runs.
func operatorImage(t *testing.T) string {
	t.Helper()
	image := ""
	harness.Wait(t, harness.Long, "one operator pod", func() (bool, string) {
		pods := s.K8s.OperatorPods(t)
		if len(pods) != 1 {
			return false, fmt.Sprintf("%d pods", len(pods))
		}
		image = pods[0].Spec.Containers[0].Image
		return pods[0].Status.Phase == corev1.PodRunning, string(pods[0].Status.Phase)
	})
	return image
}

func certificates(t *testing.T) []string {
	t.Helper()
	var certs certmanagerv1.CertificateList
	list(t, &certs)
	var names []string
	for _, c := range certs.Items {
		names = append(names, c.Name)
	}
	slices.Sort(names)
	return names
}

// TestUpgrade001_OldReleaseCollects is the starting point: the released chart and image,
// everything collecting.
func TestUpgrade001_OldReleaseCollects(t *testing.T) {
	reach(t, "installed", "collecting")
	if image := operatorImage(t); !strings.HasSuffix(image, ":"+os.Getenv("UPGRADE_FROM")) {
		t.Fatalf("operator runs %s, want release %s", image, os.Getenv("UPGRADE_FROM"))
	}
	harness.Wait(t, harness.Medium, "the TargetSource made its Target", func() (bool, string) {
		_, err := s.K8s.TargetQuiet("inv-leaf3")
		return err == nil, fmt.Sprint(err)
	})
	waitCollecting(t, plain)
	waitCollecting(t, secured)
	s.K8s.WaitReadyPods(t, stopped, 1, harness.Long)
	s.K8s.Scale(t, stopped, 0)
	s.K8s.WaitExists(t, harness.PromServiceName(plain, plain, "prom"), &corev1.Service{})
	before = observe(t)
	if len(before.pods) != 4 || len(before.targets) != 5 {
		t.Fatalf("baseline is incomplete: %d pods, %d targets", len(before.pods), len(before.targets))
	}
}

// TestUpgrade002_PlainClusterIsUndisturbed: the documented helm upgrade, with the values
// of the old release and without touching the CRDs, does not interrupt collection.
func TestUpgrade002_PlainClusterIsUndisturbed(t *testing.T) {
	reach(t, "collecting", "upgraded")
	values, err := helm("get", "values", release, "--output", "yaml")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(file, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	image := os.Getenv("UPGRADE_TO_IMAGE")
	repository, tag, ok := strings.Cut(image, ":")
	if !ok {
		t.Fatalf("UPGRADE_TO_IMAGE = %q, want repository:tag", image)
	}
	if _, err := helm("upgrade", release, "../../../../helm", "--values", file,
		"--set", "image.repository="+repository, "--set", "image.tag="+tag, "--wait", "--timeout", "3m"); err != nil {
		t.Fatal(err)
	}
	if got := operatorImage(t); got != image {
		t.Fatalf("operator runs %s, want %s", got, image)
	}
	assertUndisturbed(t)
	waitCollecting(t, plain)
}

// TestUpgrade003_SecuredClusterRollsOnce: 0.6.0 gave each pod its own certificate, later
// releases one to the cluster. That takes one rollout, after which everything is back.
func TestUpgrade003_SecuredClusterRollsOnce(t *testing.T) {
	reach(t, "upgraded", "rolled")
	harness.Wait(t, harness.Long, "only the cluster-wide certificate is left", func() (bool, string) {
		names := certificates(t)
		return slices.Equal(names, []string{harness.TunnelCertName(secured)}), strings.Join(names, ", ")
	})
	waitCollecting(t, secured)

	now := observe(t)
	for name, uid := range only(before.pods, secured) {
		if now.pods[name] == uid {
			t.Errorf("pod %s was not replaced", name)
		}
	}
	for name, restarts := range only(now.restarts, secured) {
		if restarts != 0 {
			t.Errorf("a container of %s restarted %d times", name, restarts)
		}
	}
	var revisions appsv1.ControllerRevisionList
	if err := s.K8s.Client.List(s.Ctx, &revisions, client.InNamespace(s.Namespace),
		client.MatchingLabels{harness.LabelClusterName: secured}); err != nil {
		t.Fatal(err)
	}
	if len(revisions.Items) != 2 {
		t.Errorf("%d pod template revisions, want 2: one rollout", len(revisions.Items))
	}
}

// TestUpgrade004_NothingIsRenamed: Services keep their name and address, and Targets their
// identity. Dashboards, scrape configs and metric labels depend on them.
func TestUpgrade004_NothingIsRenamed(t *testing.T) {
	reach(t, "rolled", "compared")
	now := observe(t)
	assertSame(t, "Service", now.services, before.services)
	assertSame(t, "Target", now.targets, before.targets)
	for _, cluster := range []string{plain, secured} {
		for _, c := range s.K8s.Cluster(t, cluster).Status.Conditions {
			healthy := metav1.ConditionTrue
			if c.Type == harness.CondCapacityExhausted {
				healthy = metav1.ConditionFalse
			}
			if c.Status != healthy {
				t.Errorf("%s: %+v", cluster, c)
			}
		}
		if ready := meta.FindStatusCondition(s.K8s.Pipeline(t, cluster).Status.Conditions, harness.CondReady); ready == nil ||
			ready.Status != metav1.ConditionTrue {
			t.Errorf("pipeline %s: %+v", cluster, ready)
		}
	}
}

// TestUpgrade005_OldObjectsStayUsable: whatever the old release accepted can still be
// edited and deleted, including specs that newer checks refuse. The edit leaves the spec
// alone, as a tool that only sets labels does.
func TestUpgrade005_OldObjectsStayUsable(t *testing.T) {
	reach(t, "compared", "edited")
	kinds := []client.ObjectList{
		&gnmicv1alpha1.ClusterList{}, &gnmicv1alpha1.PipelineList{}, &gnmicv1alpha1.TargetList{},
		&gnmicv1alpha1.TargetSourceList{}, &gnmicv1alpha1.TargetProfileList{}, &gnmicv1alpha1.SubscriptionList{},
		&gnmicv1alpha1.OutputList{}, &gnmicv1alpha1.ProcessorList{},
	}
	for _, kind := range kinds {
		list(t, kind)
		objects, err := meta.ExtractList(kind)
		if err != nil {
			t.Fatal(err)
		}
		if len(objects) == 0 {
			t.Errorf("no %T to edit", kind)
		}
		for _, o := range objects {
			obj := o.(client.Object)
			patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"edited":"yes"}}}`))
			if err := s.K8s.Client.Patch(s.Ctx, obj, patch); err != nil {
				t.Errorf("editing %T %s: %v", obj, obj.GetName(), err)
			}
		}
	}

	for _, obj := range []client.Object{
		&gnmicv1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: clash, Namespace: s.Namespace}},
		&gnmicv1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: dotted, Namespace: s.Namespace}},
		&gnmicv1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: stopped, Namespace: s.Namespace}},
		&gnmicv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "inverted-history", Namespace: s.Namespace}},
	} {
		if err := s.K8s.Client.Delete(s.Ctx, obj); err != nil {
			t.Errorf("deleting %s: %v", obj.GetName(), err)
		}
		harness.Wait(t, harness.Medium, obj.GetName()+" is deleted", func() (bool, string) {
			err := s.K8s.Client.Get(s.Ctx, client.ObjectKeyFromObject(obj), obj)
			return apierrors.IsNotFound(err), fmt.Sprintf("finalizers %v, err %v", obj.GetFinalizers(), err)
		})
	}

	// and the new operator still acts on changes
	repoint(t, "leaf1", secured)
	waitTargets(t, plain, 2)
	waitTargets(t, secured, 3)
	s.GnmiGen.WaitFleetStreams(t, harness.Medium, 1, []string{"leaf1"})
	repoint(t, "leaf1", plain)
	waitTargets(t, secured, 2)
	waitTargets(t, plain, 3)
	waitCollecting(t, plain)
}

func waitTargets(t *testing.T, cluster string, n int32) {
	t.Helper()
	harness.WaitClusterCounts(t, s.K8s, cluster, harness.ClusterCounts{TargetsCount: harness.I32(n)})
}

func repoint(t *testing.T, target, cluster string) {
	t.Helper()
	s.K8s.Patch(t, s.K8s.Target(t, target), fmt.Sprintf(`{"metadata":{"labels":{"fleet":%q}}}`, cluster))
}

// TestUpgrade006_RollbackCollects: helm rollback brings the old release back in charge
// without losing collection, and the plain cluster is not disturbed by it either.
func TestUpgrade006_RollbackCollects(t *testing.T) {
	reach(t, "edited", "rolled back")
	before = observe(t)
	if _, err := helm("rollback", release, "1", "--wait", "--timeout", "3m"); err != nil {
		t.Fatal(err)
	}
	if image := operatorImage(t); !strings.HasSuffix(image, ":"+os.Getenv("UPGRADE_FROM")) {
		t.Fatalf("operator runs %s after the rollback", image)
	}
	assertUndisturbed(t)
	waitCollecting(t, plain)

	// back to one certificate per pod
	harness.Wait(t, harness.Long, "per-pod certificates are issued again", func() (bool, string) {
		names := certificates(t)
		return len(names) >= 2 && !slices.Equal(names, []string{harness.TunnelCertName(secured)}), strings.Join(names, ", ")
	})
	waitCollecting(t, secured)

	// deletion works for the old release too
	ctx, cancel := context.WithTimeout(s.Ctx, harness.Medium)
	defer cancel()
	if err := s.K8s.Client.Delete(ctx, s.K8s.Cluster(t, secured)); err != nil {
		t.Fatal(err)
	}
	s.K8s.WaitAbsent(t, secured, &gnmicv1alpha1.Cluster{})
	s.GnmiGen.WaitFleetStreams(t, harness.Medium, 0, devices[secured])
}
