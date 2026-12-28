//go:build integration

// Package chaos breaks a running cluster in random ways and checks that it recovers by
// itself: collectors, operator and API server are killed, objects the operator owns are
// deleted, devices reboot, and the user keeps changing the spec meanwhile.
//
// It kills the operator and, with CHAOS_NODE, the API server, so it is skipped unless
// RUN_CHAOS=1 and has a cluster of its own: make run-chaos-tests.
//
//	CHAOS_ROUNDS  number of rounds of faults (default 12)
//	CHAOS_SEED    repeats the faults of an earlier run; the default is random and logged
//	CHAOS_NODE    container of the kind node, to restart the API server in it
//
// TestChaosSimulation in internal/controller does the same without a cluster, in seconds.
package chaos

import (
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/test/integration/harness"
)

const cluster = "chaos"

var (
	s       *harness.Suite
	devices []string
)

func TestMain(m *testing.M) {
	if os.Getenv("RUN_CHAOS") != "1" {
		fmt.Fprintln(os.Stderr, "015-chaos: skipped (set RUN_CHAOS=1 to enable)")
		os.Exit(0)
	}
	for i := range 12 {
		devices = append(devices, fmt.Sprintf("dev%d", i+1))
	}
	os.Exit(harness.RunSuite(m, harness.Options{
		Name: "015-chaos", RequireTargets: devices, Baseline: []string{"fixtures/baseline.yaml"},
	}, &s))
}

func startCluster(t *testing.T) {
	t.Helper()
	s.K8s.WaitAbsent(t, cluster, &gnmicv1alpha1.Cluster{}) // of the test before
	s.K8s.ApplyFile(t, "fixtures/cluster.yaml", map[string]any{"Image": harness.GnmicImage()})
	// Runs before the cluster is removed again.
	t.Cleanup(func() {
		if t.Failed() {
			dumpCollectors(t)
		}
	})
}

// dumpCollectors logs what the collectors and the Target statuses say, to tell a wrong
// configuration from a collector that does not act on a right one.
func dumpCollectors(t *testing.T) {
	for _, device := range devices {
		if target, err := s.K8s.TargetQuiet(device); err != nil {
			t.Log(err)
		} else {
			t.Logf("Target %s: %+v", device, target.Status)
		}
	}
	var pods corev1.PodList
	if err := s.K8s.Client.List(s.Ctx, &pods, client.InNamespace(s.Namespace),
		client.MatchingLabels{harness.LabelClusterName: cluster}); err != nil {
		t.Log(err)
	}
	for _, p := range pods.Items {
		t.Logf("%s, created %s, on %s", p.Name, p.CreationTimestamp, p.Status.PodIP)
		if fw, err := s.K8s.ForwardPodPort(p.Name, 7890); err != nil {
			t.Log(err)
		} else {
			if resp, err := http.Get(fw.URL + "/api/v1/targets"); err != nil {
				t.Log(err)
			} else {
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				t.Logf("targets: %s", body)
			}
			fw.Close()
		}
		t.Logf("log:\n%s", s.K8s.Logs(t, p.Name, 10*time.Minute))
	}
}

// unsettled says what is not as the spec asks: pods, conditions, one stream per device,
// and statuses that name a pod that exists.
func unsettled() string {
	var c gnmicv1alpha1.Cluster
	if err := s.K8s.Client.Get(s.Ctx, client.ObjectKey{Namespace: s.Namespace, Name: cluster}, &c); err != nil {
		return err.Error()
	}
	replicas := int(ptr.Deref(c.Spec.Replicas, 1))
	var pods corev1.PodList
	if err := s.K8s.Client.List(s.Ctx, &pods, client.InNamespace(s.Namespace),
		client.MatchingLabels{harness.LabelClusterName: cluster}); err != nil {
		return err.Error()
	}
	names := map[string]bool{}
	for _, p := range pods.Items {
		names[p.Name] = p.DeletionTimestamp == nil
	}
	if len(names) != replicas || int(c.Status.ReadyReplicas) != replicas {
		return fmt.Sprintf("%d pods, status says %d are ready, want %d", len(names), c.Status.ReadyReplicas, replicas)
	}
	want := 1
	if replicas == 0 {
		want = 0
	} else {
		for _, condition := range []string{harness.CondReady, harness.CondConfigApplied} {
			cond := meta.FindStatusCondition(c.Status.Conditions, condition)
			if cond == nil || cond.Status != metav1.ConditionTrue || cond.ObservedGeneration != c.Generation {
				return fmt.Sprintf("%s: %+v, generation %d", condition, cond, c.Generation)
			}
		}
	}
	load := map[string]int{}
	for _, device := range devices {
		if n := streams(device); n != want {
			return fmt.Sprintf("%s has %d streams, want %d", device, n, want)
		}
		target, err := s.K8s.TargetQuiet(device)
		if err != nil {
			return err.Error()
		}
		pod := target.Status.ClusterStates[cluster].Pod
		if replicas > 0 && !names[pod] {
			return fmt.Sprintf("the status of %s names pod %q", device, pod)
		}
		load[pod]++
	}
	for pod, n := range load {
		if replicas > 0 && n > (len(devices)+replicas-1)/replicas {
			return fmt.Sprintf("%s has %d devices of %v", pod, n, load)
		}
	}
	return ""
}

// settledFor is how long the cluster has to stay right to count as recovered.
const settledFor = 10 * time.Second

// waitSettled waits until the cluster has been right for settledFor, and returns how long
// it took to get there.
func waitSettled(t *testing.T) time.Duration {
	t.Helper()
	start := time.Now()
	var since time.Time
	harness.Wait(t, harness.Long, "the cluster to recover", func() (bool, string) {
		if problem := unsettled(); problem != "" {
			since = time.Time{}
			return false, problem
		}
		if since.IsZero() {
			since = time.Now()
		}
		return time.Since(since) > settledFor, "right, but only just"
	})
	return since.Sub(start)
}

// watchOverlaps samples the devices until stopped, and returns the longest time one of
// them had two streams.
func watchOverlaps() (stop func() time.Duration) {
	done, result := make(chan struct{}), make(chan time.Duration)
	go func() {
		var longest time.Duration
		since := map[string]time.Time{}
		for {
			select {
			case <-done:
				result <- longest
				return
			case <-time.After(200 * time.Millisecond):
			}
			for _, device := range devices {
				if streams(device) < 2 {
					delete(since, device)
				} else if at, ok := since[device]; !ok {
					since[device] = time.Now()
				} else {
					longest = max(longest, time.Since(at))
				}
			}
		}
	}()
	var once sync.Once
	return func() (longest time.Duration) {
		once.Do(func() { close(done); longest = <-result })
		return longest
	}
}

// TestChaos001_NewClusterKeepsItsStreams starts a cluster and does nothing to it. Streams
// that are opened once stay open.
func TestChaos001_NewClusterKeepsItsStreams(t *testing.T) {
	const runs = 3
	restarted := 0
	for range runs {
		startCluster(t)
		opened := map[string]time.Time{}
		harness.Wait(t, harness.Long, "every device to be collected", func() (bool, string) {
			for _, device := range devices {
				if at := s.GnmiGen.EstablishedAt(device); at.IsZero() {
					return false, device + " is not collected"
				} else if _, known := opened[device]; !known {
					opened[device] = at
				}
			}
			return true, ""
		})
		time.Sleep(45 * time.Second) // the first poll and two backstop passes
		for _, device := range devices {
			if at := s.GnmiGen.EstablishedAt(device); !at.Equal(opened[device]) {
				t.Logf("%s was collected from %s, and again from %s", device, opened[device].Format("15:04:05.000"), at.Format("15:04:05.000"))
				restarted++
			}
		}
		s.K8s.Delete(t, s.K8s.Cluster(t, cluster))
		waitIdle(t)
	}
	t.Logf("%d of %d streams were interrupted for nothing", restarted, runs*len(devices))
}

// TestChaos002_ScaleDownOverlap scales down again and again, without any fault.
func TestChaos002_ScaleDownOverlap(t *testing.T) {
	startCluster(t)
	waitSettled(t)
	for _, replicas := range []int32{1, 3, 2, 4, 1, 4, 1, 3, 1} {
		stop := watchOverlaps()
		s.K8s.Scale(t, cluster, replicas)
		took := waitSettled(t)
		t.Logf("scaled to %d in %s; a device had two streams for up to %s", replicas, took.Round(100*time.Millisecond), stop().Round(100*time.Millisecond))
	}
}

func waitIdle(t *testing.T) {
	t.Helper()
	harness.Wait(t, harness.Medium, "no device to be collected", func() (bool, string) {
		for _, device := range devices {
			if n := streams(device); n != 0 {
				return false, fmt.Sprintf("%s has %d streams", device, n)
			}
		}
		return true, ""
	})
}

// anyPod returns one of the collector pods, or "".
func anyPod(rng *rand.Rand) string {
	var pods corev1.PodList
	if err := s.K8s.Client.List(s.Ctx, &pods, client.InNamespace(s.Namespace),
		client.MatchingLabels{harness.LabelClusterName: cluster}); err != nil || len(pods.Items) == 0 {
		return ""
	}
	return pods.Items[rng.Intn(len(pods.Items))].Name
}

var (
	killedAPI bool
	genMu     sync.RWMutex // guards s.GnmiGen, which is replaced when the API server restarts
)

func streams(device string) int {
	genMu.RLock()
	defer genMu.RUnlock()
	return s.GnmiGen.StreamCount(device)
}

// waitControlPlane waits for the controllers of Kubernetes, which lose their leases with the
// API server and take minutes to come back. Without them no pod is replaced or gets Ready.
func waitControlPlane(t *testing.T) {
	t.Helper()
	harness.Wait(t, harness.Long+harness.Medium, "the control plane to be back", func() (bool, string) {
		var pods corev1.PodList
		if err := s.K8s.Client.List(s.Ctx, &pods, client.InNamespace("kube-system"), client.MatchingLabels{"tier": "control-plane"}); err != nil {
			return false, err.Error()
		}
		for _, p := range pods.Items {
			for _, c := range p.Status.ContainerStatuses {
				if !c.Ready {
					return false, p.Name + " is not ready"
				}
			}
		}
		return len(pods.Items) > 0, "no control plane pods"
	})
}

func signalAPIServer(signal string) error {
	node := os.Getenv("CHAOS_NODE")
	if node == "" {
		return errors.New("needs CHAOS_NODE")
	}
	if out, err := exec.Command("docker", "exec", node, "pkill", signal, "kube-apiserver").CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

func freezeAPIServer(t *testing.T, rng *rand.Rand) error {
	// Beyond 10s everything that holds a lease restarts, also Kubernetes' own controllers.
	pause := time.Duration(2+rng.Intn(6)) * time.Second
	t.Logf("  for %s", pause)
	if err := signalAPIServer("-STOP"); err != nil {
		return err
	}
	time.Sleep(pause)
	return signalAPIServer("-CONT")
}

// faults are what a round chooses from. They must not fail the test: the thing they want
// to break may already be broken.
var faults = []struct {
	name string
	do   func(t *testing.T, rng *rand.Rand) error
}{
	{"collector process exits", func(_ *testing.T, rng *rand.Rand) error {
		if pod := anyPod(rng); pod != "" {
			_, _ = s.K8s.ExecQuiet(pod, "gnmic", "kill", "1") // the connection breaks with it
		}
		return nil
	}},
	{"collector pod is killed", func(_ *testing.T, rng *rand.Rand) error {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: anyPod(rng), Namespace: s.Namespace}}
		if pod.Name == "" {
			return nil
		}
		return s.K8s.Client.Delete(s.Ctx, pod, client.GracePeriodSeconds(0))
	}},
	{"operator is killed", func(*testing.T, *rand.Rand) error {
		return s.K8s.Client.DeleteAllOf(s.Ctx, &corev1.Pod{}, client.InNamespace(harness.OperatorNamespace),
			client.MatchingLabels{"control-plane": "controller-manager"}, client.GracePeriodSeconds(0))
	}},
	{"cluster is scaled", func(t *testing.T, rng *rand.Rand) error {
		// 0 to 4, but not what it is now
		var now gnmicv1alpha1.Cluster
		if err := s.K8s.Client.Get(s.Ctx, client.ObjectKey{Namespace: s.Namespace, Name: cluster}, &now); err != nil {
			return err
		}
		replicas := int32(rng.Intn(4))
		if replicas >= ptr.Deref(now.Spec.Replicas, 1) {
			replicas++
		}
		t.Logf("  to %d", replicas)
		// Through the subresource, which the webhook does not see. It also has to work
		// while the operator is down.
		c := &gnmicv1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: cluster, Namespace: s.Namespace}}
		patch := client.RawPatch("application/merge-patch+json", fmt.Appendf(nil, `{"spec":{"replicas":%d}}`, replicas))
		return s.K8s.Client.SubResource("scale").Patch(s.Ctx, c, patch)
	}},
	{"StatefulSet is deleted", func(*testing.T, *rand.Rand) error {
		return s.K8s.Client.Delete(s.Ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: harness.StatefulSetName(cluster), Namespace: s.Namespace}})
	}},
	{"Service and ConfigMap are deleted", func(*testing.T, *rand.Rand) error {
		err := s.K8s.Client.Delete(s.Ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: harness.HeadlessServiceName(cluster), Namespace: s.Namespace}})
		if err != nil {
			return err
		}
		return s.K8s.Client.Delete(s.Ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: harness.ConfigMapName(cluster), Namespace: s.Namespace}})
	}},
	{"devices reboot", func(_ *testing.T, rng *rand.Rand) error {
		return s.GnmiGen.RebootRandom(devices, time.Second, 10*time.Second, 6)
	}},
	{"API server is killed", func(t *testing.T, rng *rand.Rand) error {
		if killedAPI {
			// The kubelet waits longer after each exit, up to five minutes.
			t.Log("  not again: frozen instead")
			return freezeAPIServer(t, rng)
		}
		killedAPI = true
		if err := signalAPIServer("-KILL"); err != nil {
			return err
		}
		time.Sleep(2 * time.Second)
		harness.Wait(t, harness.Long+harness.Medium, "the API server to be back", func() (bool, string) {
			genMu.Lock()
			defer genMu.Unlock()
			if err := s.ConnectGnmiGen(); err != nil { // its port-forward has ended
				return false, err.Error()
			}
			return true, ""
		})
		return nil
	}},
	{"API server is frozen", freezeAPIServer},
}

// fingerprint changes when anything the faults touch was replaced or restarted.
func fingerprint(t *testing.T) string {
	t.Helper()
	var pods, system corev1.PodList
	var services corev1.ServiceList
	for list, namespace := range map[client.ObjectList]string{&pods: s.Namespace, &services: s.Namespace, &system: ""} {
		if err := s.K8s.Client.List(s.Ctx, list, client.InNamespace(namespace)); err != nil {
			t.Fatal(err)
		}
	}
	var parts []string
	for _, p := range append(pods.Items, system.Items...) {
		restarts := int32(0)
		for _, c := range p.Status.ContainerStatuses {
			restarts += c.RestartCount
		}
		parts = append(parts, fmt.Sprintf("%s %s %d", p.Name, p.UID, restarts))
	}
	for _, svc := range services.Items {
		parts = append(parts, string(svc.UID))
	}
	for _, device := range devices {
		parts = append(parts, s.GnmiGen.EstablishedAt(device).String())
	}
	slices.Sort(parts)
	return strings.Join(parts, "\n")
}

// TestChaos003_RandomFaults breaks one to three things at once, and lets the cluster
// recover before the next round.
func TestChaos003_RandomFaults(t *testing.T) {
	rounds, seed := 12, time.Now().UnixNano()
	if n, err := strconv.Atoi(os.Getenv("CHAOS_ROUNDS")); err == nil {
		rounds = n
	}
	if n, err := strconv.ParseInt(os.Getenv("CHAOS_SEED"), 10, 64); err == nil {
		seed = n
	}
	t.Logf("CHAOS_SEED=%d", seed)
	rng := rand.New(rand.NewSource(seed))

	startCluster(t)
	waitSettled(t)
	order := rng.Perm(len(faults)) // each fault at least once
	for round := range rounds {
		// Breaking a stopped cluster proves little: start every round with collectors.
		if replicas := ptr.Deref(s.K8s.Cluster(t, cluster).Spec.Replicas, 1); replicas < 2 {
			s.K8s.Scale(t, cluster, 3)
			waitSettled(t)
		}
		before, outage := fingerprint(t), false
		stop := watchOverlaps()
		for i := range 1 + rng.Intn(3) {
			fault := faults[rng.Intn(len(faults))]
			if i == 0 {
				fault = faults[order[round%len(order)]]
			}
			t.Logf("round %d: %s", round, fault.name)
			outage = outage || strings.HasPrefix(fault.name, "API server")
			if err := fault.do(t, rng); err != nil && !apierrors.IsNotFound(err) {
				t.Logf("  %v", err)
			}
			time.Sleep(time.Duration(rng.Intn(4000)) * time.Millisecond)
		}
		if outage {
			time.Sleep(5 * time.Second) // until the kubelet has reported what went down
			waitControlPlane(t)
		}
		start := time.Now()
		waitSettled(t)
		overlap := stop()
		if !outage && fingerprint(t) == before { // a freeze may leave no trace
			t.Errorf("round %d: the faults had no effect", round)
		}
		t.Logf("round %d: recovered in %s; a device had two streams for up to %s", round,
			(time.Since(start) - settledFor).Round(100*time.Millisecond), overlap.Round(100*time.Millisecond))
	}
	harness.AssertNoPanics(t, s.K8s.OperatorLogs(t, 30*time.Minute))

	s.K8s.Delete(t, s.K8s.Cluster(t, cluster))
	waitIdle(t)
	s.K8s.WaitAbsent(t, harness.StatefulSetName(cluster), &appsv1.StatefulSet{})
	s.K8s.WaitAbsent(t, harness.HeadlessServiceName(cluster), &corev1.Service{})
}
