package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/collector"
	"github.com/gnmic/operator/internal/gnmic"
)

// The simulation runs the Cluster and TargetState controllers together, the way the
// manager does, against collectors, a StatefulSet controller and an API server that all
// misbehave. Time is virtual, so an hour of it takes a fraction of a second.
//
// CHAOS_SEEDS=100+50 tries 50 histories from number 100 on. CHAOS_SEED=100 runs one and
// prints it; the faults are the same each time, but the order in which goroutines run is
// not, so a failure may take a few attempts to come back.

// simPod is one collector pod. What it was told to collect is lost when it restarts.
type simPod struct {
	image   string
	upAt    time.Time // not serving before that
	up      bool
	leaving bool // scaled away, but still running
	plan    *gnmic.ApplyPlan
	since   map[string]time.Time // target -> when it was started
	stopped map[string]time.Time // target -> when it was taken away
	streams map[*simStream]bool
}

type simStream struct {
	ctx    context.Context
	closed chan struct{}
	data   chan []byte
	rest   []byte
}

func (s *simStream) Read(p []byte) (int, error) {
	if len(s.rest) == 0 {
		select {
		case <-s.ctx.Done():
			return 0, s.ctx.Err()
		case <-s.closed:
			return 0, io.ErrUnexpectedEOF
		case s.rest = <-s.data:
		}
	}
	n := copy(p, s.rest)
	s.rest = s.rest[n:]
	return n, nil
}

func (s *simStream) Close() error { return nil }

type simulation struct {
	t       *testing.T
	verbose bool
	start   time.Time
	api     client.Client // the test's own, which never fails
	faulty  client.Client // the operator's

	mu        sync.Mutex
	rng       *rand.Rand
	pods      map[string]*simPod
	apiFaults int // percent of the operator's calls
	podFaults int
	overlaps  map[string]time.Time // target -> since when two pods collect it
	longest   time.Duration        // the longest it took to end such an overlap
	longestAt string
	// targets taken from a pod and given back to it at once
	interrupted int

	clusterKick, stateKick chan struct{}
	stopOperator           func()
	wg                     sync.WaitGroup
}

func (s *simulation) logf(format string, args ...any) {
	if s.verbose {
		fmt.Printf("%8s  %s\n", time.Since(s.start).Round(time.Millisecond), fmt.Sprintf(format, args...))
	}
}

func (s *simulation) chance(percent int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return percent > 0 && s.rng.Intn(100) < percent
}

func (s *simulation) intn(n int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rng.Intn(n)
}

func kick(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// ---- the API server ----

// apiFault makes a call fail; before tells whether it had no effect yet. A write whose
// answer got lost did happen.
func (s *simulation) apiFault(call func() error, write bool) error {
	s.mu.Lock()
	percent := s.apiFaults
	s.mu.Unlock()
	if !s.chance(percent) {
		return call()
	}
	switch {
	case write && s.chance(30):
		_ = call()
		return apierrors.NewTimeoutError("the answer was lost", 1)
	case write && s.chance(40):
		return apierrors.NewConflict(schema.GroupResource{Resource: "things"}, "x", errors.New("modified"))
	}
	return apierrors.NewServiceUnavailable("the API server is restarting")
}

func (s *simulation) interceptors() interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return s.apiFault(func() error { return c.Get(ctx, key, obj, opts...) }, false)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			return s.apiFault(func() error { return c.List(ctx, list, opts...) }, false)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			obj.SetUID(uuid.NewUUID()) // the fake client does not
			return s.apiFault(func() error { return c.Create(ctx, obj, opts...) }, true)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return s.apiFault(func() error { return c.Update(ctx, obj, opts...) }, true)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			return s.apiFault(func() error { return c.Delete(ctx, obj, opts...) }, true)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			return s.apiFault(func() error { return c.SubResource(sub).Update(ctx, obj, opts...) }, true)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			return s.apiFault(func() error { return c.SubResource(sub).Patch(ctx, obj, patch, opts...) }, true)
		},
	}
}

// ---- the collectors ----

func (s *simulation) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-time.After(time.Duration(1+s.intn(200)) * time.Millisecond):
	}
	name, _, _ := strings.Cut(req.URL.Host, ".")
	s.mu.Lock()
	percent := s.podFaults
	s.mu.Unlock()
	fault := s.chance(percent)
	if fault && s.chance(50) {
		return nil, errors.New("connection reset by peer")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	pod := s.pods[name]
	if pod == nil || !pod.up {
		return nil, errors.New("connection refused")
	}
	answer := func(status int, body []byte) (*http.Response, error) {
		if fault {
			return nil, errors.New("EOF") // it was done, but nobody hears about it
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
	}
	switch {
	case strings.HasPrefix(req.URL.Path, "/api/v1/sse"):
		stream := &simStream{ctx: req.Context(), closed: make(chan struct{}), data: make(chan []byte, 10000)}
		pod.streams[stream] = true
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: stream, Request: req}, nil
	case req.URL.Path == collector.TargetsPath:
		var entries []gnmic.PollTargetEntry
		for target, since := range pod.since {
			entries = append(entries, gnmic.PollTargetEntry{Name: target, State: targetState(since)})
		}
		body, _ := json.Marshal(entries)
		return answer(http.StatusOK, body)
	}
	var plan gnmic.ApplyPlan
	if err := json.NewDecoder(req.Body).Decode(&plan); err != nil {
		return answer(http.StatusBadRequest, nil)
	}
	if len(plan.Targets) > 0 && len(plan.Subscriptions) == 0 {
		return answer(http.StatusBadRequest, nil) // as gNMIc does
	}
	if n := pod.apply(&plan); n > 0 {
		s.interrupted += n
		s.logf("%s: %d targets were interrupted for nothing", name, n)
	}
	s.logf("%s collects %v", name, slices.Sorted(maps.Keys(plan.Targets)))
	s.noteOverlaps()
	return answer(http.StatusOK, []byte("{}"))
}

func targetState(since time.Time) *gnmic.TargetStateObject {
	return &gnmic.TargetStateObject{State: "running", ConnectionState: "READY", LastUpdated: since, Subscriptions: map[string]string{}}
}

// apply replaces the configuration. It returns how many targets were taken away and given
// back within a single pass of the operator.
func (p *simPod) apply(plan *gnmic.ApplyPlan) (interrupted int) {
	send := func(event, target string, since time.Time) {
		object, _ := json.Marshal(targetState(since))
		data, _ := json.Marshal(gnmic.SSEEventData{Store: gnmic.SSEStoreState, Kind: "targets", Name: target, Object: object})
		for stream := range p.streams {
			stream.data <- fmt.Appendf(nil, "event: %s\ndata: %s\n\n", event, data)
		}
	}
	for target := range p.since {
		if plan.Targets[target] == nil {
			send(gnmic.SSEEventDelete, target, p.since[target])
			delete(p.since, target)
			p.stopped[target] = time.Now()
		}
	}
	for target := range plan.Targets {
		if _, ok := p.since[target]; !ok {
			if at, ok := p.stopped[target]; ok && time.Since(at) < 5*time.Second {
				interrupted++
			}
			p.since[target] = time.Now()
			send(gnmic.SSEEventCreate, target, p.since[target])
		}
	}
	p.plan = plan
	return interrupted
}

// noteOverlaps keeps track of the targets that two pods collect at the same time.
func (s *simulation) noteOverlaps() {
	count := map[string]int{}
	for _, pod := range s.pods {
		if pod.up && !pod.leaving {
			for target := range pod.since {
				count[target]++
			}
		}
	}
	for target, since := range s.overlaps {
		if count[target] < 2 {
			if d := time.Since(since); d > s.longest {
				s.longest, s.longestAt = d, fmt.Sprintf("%s, until %s", target, time.Since(s.start).Round(time.Second))
			}
			delete(s.overlaps, target)
		}
	}
	for target, n := range count {
		if _, known := s.overlaps[target]; n > 1 && !known {
			s.overlaps[target] = time.Now()
			s.logf("TWO PODS COLLECT %s", target)
		}
	}
}

func (s *simulation) stopPod(name string) {
	pod := s.pods[name]
	for stream := range pod.streams {
		close(stream.closed)
	}
	pod.streams, pod.since, pod.stopped = map[*simStream]bool{}, map[string]time.Time{}, map[string]time.Time{}
	pod.plan, pod.up = nil, false
	s.noteOverlaps()
}

// ---- the StatefulSet controller ----

// syncPods does what the StatefulSet controller and the kubelet do in one second.
func (s *simulation) syncPods(ctx context.Context) {
	var sts appsv1.StatefulSet
	err := s.api.Get(ctx, client.ObjectKey{Namespace: "default", Name: "gnmic-c1"}, &sts)
	want, image := 0, ""
	if err == nil {
		want, image = int(ptr.Deref(sts.Spec.Replicas, 1)), sts.Spec.Template.Spec.Containers[0].Image
	}
	s.mu.Lock()
	newPod := func() *simPod {
		return &simPod{image: image, upAt: time.Now().Add(time.Duration(1+s.rng.Intn(20)) * time.Second),
			streams: map[*simStream]bool{}, since: map[string]time.Time{}, stopped: map[string]time.Time{}}
	}
	name := func(i int) string { return "gnmic-c1-" + strconv.Itoa(i) }
	for i := range want {
		if s.pods[name(i)] == nil {
			s.pods[name(i)] = newPod()
		}
	}
	ready := 0
	for n, pod := range s.pods {
		if i, _ := strconv.Atoi(strings.TrimPrefix(n, name(0)[:len(name(0))-1])); i >= want {
			pod.leaving = true
			if s.rng.Intn(10) == 0 { // shutting down takes a while
				s.logf("%s is gone", n)
				s.stopPod(n)
				delete(s.pods, n)
			}
			continue
		}
		if !pod.up && !time.Now().Before(pod.upAt) {
			pod.up = true
			s.logf("%s is up", n)
		}
		if pod.up {
			ready++
		}
	}
	if ready == want { // roll one pod at a time
		for i := want - 1; i >= 0; i-- {
			if s.pods[name(i)].image != image {
				s.logf("rolling %s", name(i))
				s.stopPod(name(i))
				s.pods[name(i)] = newPod()
				ready--
				break
			}
		}
	}
	s.mu.Unlock()
	if err == nil && int(sts.Status.ReadyReplicas) != ready {
		sts.Status.ReadyReplicas = int32(ready)
		if err := s.api.Status().Update(ctx, &sts); err == nil {
			kick(s.clusterKick)
		}
	}
}

// ---- the manager ----

// startOperator runs both controllers until stopOperator, with nothing in memory.
func (s *simulation) startOperator() {
	ctx, cancel := context.WithCancel(log.IntoContext(context.Background(), logr.Discard()))
	applied := collector.NewApplyCache()
	cr := NewClusterReconcilerForTest()
	cr.Client, cr.Scheme, cr.Applied, cr.clients = s.faulty, s.faulty.Scheme(), applied, collector.NewClientCache()
	ts := &TargetStateReconciler{Client: s.faulty, Scheme: s.faulty.Scheme(), Applied: applied, clients: collector.NewClientCache()}

	work := func(reconcile func(context.Context, ctrl.Request) (ctrl.Result, error), kicked chan struct{}, name string) {
		defer s.wg.Done()
		failures := 0
		for ctx.Err() == nil {
			res, err := reconcile(ctx, c1Request)
			var again <-chan time.Time
			switch {
			case err != nil:
				again = time.After(min(5*time.Millisecond<<min(failures, 20), 1000*time.Second))
				failures++
				s.logf("%s: %v", name, err)
			case res.RequeueAfter > 0:
				again, failures = time.After(res.RequeueAfter), 0
			case res.Requeue: //nolint:staticcheck // the controller still uses it
				again = time.After(5 * time.Millisecond)
			default:
				failures = 0
			}
			select {
			case <-ctx.Done():
			case <-again:
			case <-kicked:
			}
		}
	}
	s.wg.Add(2)
	go work(cr.Reconcile, s.clusterKick, "cluster")
	go work(ts.Reconcile, s.stateKick, "targetstate")
	s.stopOperator = func() {
		cancel()
		s.wg.Wait()
		ts.mu.Lock()
		defer ts.mu.Unlock()
		ts.stopStreamsForCluster("default", "c1")
	}
}

// ---- the user ----

// change edits the live object, retrying when the operator was faster, and tells the
// controllers that watch it.
func change[T client.Object](s *simulation, name string, obj T, edit func(T)) {
	ctx := context.Background()
	for {
		if err := s.api.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, obj); err != nil {
			return
		}
		edit(obj)
		obj.SetGeneration(obj.GetGeneration() + 1)
		if err := s.api.Update(ctx, obj); err == nil {
			break
		} else if !apierrors.IsConflict(err) {
			s.t.Fatal(err)
		}
	}
	kick(s.clusterKick)
	if _, isCluster := any(obj).(*gnmicv1alpha1.Cluster); isCluster {
		kick(s.stateKick)
	}
}

const simTargets = 12

func simTarget(i int) *gnmicv1alpha1.Target {
	return &gnmicv1alpha1.Target{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("t%d", i), Namespace: "default",
			Labels: map[string]string{"half": strconv.Itoa(i % 2), "third": strconv.Itoa(i % 3)}},
		Spec: gnmicv1alpha1.TargetSpec{Address: fmt.Sprintf("10.0.0.%d:57400", i), Profile: "p"},
	}
}

// misbehave does one random thing to the cluster.
func (s *simulation) misbehave() {
	ctx := context.Background()
	target := fmt.Sprintf("t%d", s.intn(simTargets))
	pipeline := fmt.Sprintf("p%d", s.intn(2))
	switch action := s.intn(13); action {
	case 0, 1:
		n := int32(s.intn(5))
		s.logf("> scale to %d", n)
		change(s, "c1", &gnmicv1alpha1.Cluster{}, func(c *gnmicv1alpha1.Cluster) { c.Spec.Replicas = &n })
	case 2, 3: // a crash; the kubelet may be too slow to notice that the pod was not ready
		s.mu.Lock()
		names := slices.Sorted(maps.Keys(s.pods))
		if len(names) > 0 {
			name := names[s.rng.Intn(len(names))]
			s.logf("> crash %s", name)
			s.stopPod(name)
			s.pods[name].upAt = time.Now().Add(time.Duration(s.rng.Intn(8000)) * time.Millisecond)
		}
		s.mu.Unlock()
	case 4:
		s.logf("> toggle %s", pipeline)
		change(s, pipeline, &gnmicv1alpha1.Pipeline{}, func(p *gnmicv1alpha1.Pipeline) { p.Spec.Enabled = !p.Spec.Enabled })
	case 5:
		s.logf("> relabel %s", target)
		half := strconv.Itoa(s.intn(3))
		change(s, target, &gnmicv1alpha1.Target{}, func(t *gnmicv1alpha1.Target) { t.Labels["half"] = half })
	case 6:
		s.logf("> delete or create %s", target)
		i, _ := strconv.Atoi(target[1:])
		if err := s.api.Delete(ctx, simTarget(i)); err != nil {
			if err := s.api.Create(ctx, simTarget(i)); err != nil {
				s.t.Fatal(err)
			}
		}
		kick(s.clusterKick)
	case 7:
		n := s.intn(6)
		s.logf("> podCapacity %d", n)
		change(s, "c1", &gnmicv1alpha1.Cluster{}, func(c *gnmicv1alpha1.Cluster) {
			c.Spec.TargetDistribution = &gnmicv1alpha1.TargetDistributionConfig{PodCapacity: n}
		})
	case 8:
		s.logf("> new image")
		image := fmt.Sprintf("gnmic:%d", s.intn(1000))
		change(s, "c1", &gnmicv1alpha1.Cluster{}, func(c *gnmicv1alpha1.Cluster) { c.Spec.Image = image })
	case 9:
		s.logf("> restart the operator")
		s.stopOperator()
		time.Sleep(time.Duration(s.intn(30)) * time.Second)
		s.startOperator()
	case 10:
		s.logf("> delete the StatefulSet and a Service")
		_ = s.api.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "gnmic-c1", Namespace: "default"}})
		_ = s.api.DeleteAllOf(ctx, &corev1.Service{}, client.InNamespace("default"))
		kick(s.clusterKick)
	case 11, 12:
		s.mu.Lock()
		s.apiFaults, s.podFaults = s.rng.Intn(3)*20, s.rng.Intn(3)*20
		s.logf("> faults: API server %d%%, collectors %d%%", s.apiFaults, s.podFaults)
		s.mu.Unlock()
	}
}

// wrong compares what the collectors do and what the statuses say with what was asked
// for. It returns "" when all of it agrees.
func (s *simulation) wrong() string {
	ctx := context.Background()
	var cluster gnmicv1alpha1.Cluster
	var pipelines gnmicv1alpha1.PipelineList
	var targets gnmicv1alpha1.TargetList
	for _, err := range []error{
		s.api.Get(ctx, c1Request.NamespacedName, &cluster), s.api.List(ctx, &pipelines), s.api.List(ctx, &targets),
	} {
		if err != nil {
			return err.Error()
		}
	}
	replicas := int(*cluster.Spec.Replicas)
	wanted := map[string][]string{} // target -> its subscriptions
	enabled := 0
	for _, p := range pipelines.Items {
		if !p.Spec.Enabled {
			continue
		}
		enabled++
		for _, t := range targets.Items {
			for key, value := range p.Spec.TargetSelectors[0].MatchLabels {
				if t.Labels[key] == value {
					wanted["default/"+t.Name] = append(wanted["default/"+t.Name], "default/"+p.Name+"/s")
				}
			}
		}
	}
	room := len(wanted)
	if d := cluster.Spec.TargetDistribution; d != nil && d.PodCapacity > 0 {
		room = min(room, replicas*d.PodCapacity)
	}
	if replicas == 0 {
		room = 0
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pods) != replicas {
		return fmt.Sprintf("%d pods, want %d", len(s.pods), replicas)
	}
	owner := map[string]string{}
	for name, pod := range s.pods {
		if !pod.up || pod.plan == nil {
			return name + " has no configuration"
		}
		if len(pod.plan.Outputs) != enabled {
			return fmt.Sprintf("%s has %d outputs, want %d", name, len(pod.plan.Outputs), enabled)
		}
		for target, config := range pod.plan.Targets {
			if other := owner[target]; other != "" {
				return fmt.Sprintf("%s is on %s and %s", target, name, other)
			}
			owner[target] = name
			subs := wanted[target]
			slices.Sort(subs)
			if !slices.Equal(config.Subscriptions, subs) {
				return fmt.Sprintf("%s has subscriptions %v, want %v", target, config.Subscriptions, subs)
			}
		}
	}
	if len(owner) != room {
		return fmt.Sprintf("%d targets collected, want %d", len(owner), room)
	}
	for _, t := range targets.Items {
		pod, on := t.Status.ClusterStates["c1"].Pod, owner["default/"+t.Name]
		if pod == on {
			continue
		}
		var index int
		if _, err := fmt.Sscanf(pod, "gnmic-c1-%d", &index); err == nil && index >= replicas && on == "" {
			continue // known: see TestKnownBug_FailedCleanupAfterScalingDownIsNotRetried
		}
		return fmt.Sprintf("the status of %s says pod %q, it is on %q, with %d replicas", t.Name, pod, on, replicas)
	}
	st := cluster.Status
	unassigned := len(wanted) - room
	if replicas == 0 {
		unassigned = int(st.UnassignedTargets) // nothing is distributed
	}
	if int(st.ReadyReplicas) != replicas || int(st.TargetsCount) != len(wanted) || int(st.UnassignedTargets) != unassigned || int(st.PipelinesCount) != enabled {
		return fmt.Sprintf("status %d ready, %d pipelines, %d targets, %d unassigned; want %d, %d, %d, %d", st.ReadyReplicas,
			st.PipelinesCount, st.TargetsCount, st.UnassignedTargets, replicas, enabled, len(wanted), unassigned)
	}
	for _, c := range st.Conditions {
		if c.ObservedGeneration != cluster.Generation {
			return fmt.Sprintf("%s is about generation %d, not %d", c.Type, c.ObservedGeneration, cluster.Generation)
		}
	}
	if c := findCondition(st.Conditions, ConditionTypeConfigApplied); c == nil || (replicas > 0 && c.Status != metav1.ConditionTrue) {
		return fmt.Sprintf("ConfigApplied is %+v", c)
	}
	var services corev1.ServiceList
	if err := s.api.List(ctx, &services); err != nil || len(services.Items) != 1+enabled {
		return fmt.Sprintf("%d Services, want %d (%v)", len(services.Items), 1+enabled, err)
	}
	return ""
}

// simulate runs one history and returns how long the cluster took to settle after the
// last fault, and the longest time a target was collected twice.
func simulate(t *testing.T, seed int64, verbose bool) (settled time.Duration, overlap time.Duration, interrupted int) {
	s := &simulation{
		t: t, verbose: verbose, start: time.Now(), rng: rand.New(rand.NewSource(seed)),
		pods: map[string]*simPod{}, overlaps: map[string]time.Time{},
		clusterKick: make(chan struct{}, 1), stateKick: make(chan struct{}, 1),
	}
	ctx := context.Background()
	scheme := passReconciler(t, interceptor.Funcs{}).Scheme
	cluster := readyCluster()
	cluster.UID, cluster.Generation = "cluster-uid", 1
	cluster.Spec.Replicas = ptr.To(int32(1 + s.intn(3)))
	objects := []client.Object{cluster, &gnmicv1alpha1.TargetProfile{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}},
		&gnmicv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default"}, Spec: gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/"}}},
		&gnmicv1alpha1.Output{ObjectMeta: metav1.ObjectMeta{Name: "o", Namespace: "default"}, Spec: gnmicv1alpha1.OutputSpec{
			Type: "prometheus", Config: apiextensionsv1.JSON{Raw: []byte(`{}`)}}}}
	for i, labels := range []map[string]string{{"half": "0"}, {"third": "0"}} {
		objects = append(objects, &gnmicv1alpha1.Pipeline{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("p%d", i), Namespace: "default"},
			Spec: gnmicv1alpha1.PipelineSpec{ClusterRef: "c1", Enabled: true, TargetSelectors: []metav1.LabelSelector{{MatchLabels: labels}},
				SubscriptionRefs: []string{"s"}, Outputs: gnmicv1alpha1.OutputSelector{OutputRefs: []string{"o"}}}})
	}
	for i := range simTargets {
		objects = append(objects, simTarget(i))
	}
	inner := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&gnmicv1alpha1.Pipeline{}, &gnmicv1alpha1.Cluster{}, &gnmicv1alpha1.Target{}, &appsv1.StatefulSet{}).Build()
	s.api, s.faulty = inner, interceptor.NewClient(inner, s.interceptors())

	original := http.DefaultTransport
	http.DefaultTransport = s
	defer func() { http.DefaultTransport = original }()

	kubeCtx, stopKube := context.WithCancel(ctx)
	kubeDone := make(chan struct{})
	go func() {
		defer close(kubeDone)
		for kubeCtx.Err() == nil {
			s.syncPods(kubeCtx)
			time.Sleep(time.Second)
		}
	}()
	s.startOperator()
	defer func() {
		s.stopOperator()
		stopKube()
		<-kubeDone
		s.mu.Lock()
		defer s.mu.Unlock()
		for name := range s.pods {
			s.stopPod(name)
		}
		// Whatever the operator started has ended with it. synctest reports what has not.
	}()

	for range 5 + s.intn(30) {
		s.misbehave()
		if s.intn(2) == 0 {
			time.Sleep(time.Duration(s.intn(3000)) * time.Millisecond)
		} else {
			time.Sleep(time.Duration(s.intn(90)) * time.Second)
		}
	}
	s.logf("> no more faults")
	s.mu.Lock()
	s.apiFaults, s.podFaults = 0, 0
	s.mu.Unlock()
	end, problem, good := time.Now(), "", 0
	for good < 40 { // it has to stay right, past another poll and backstop pass
		if problem = s.wrong(); problem == "" {
			good++
		} else {
			good = 0
			// after a long outage the work queue waits up to 1000s before it tries again
			if time.Since(end) > 20*time.Minute {
				t.Errorf("seed %d: still wrong 20 minutes after the last fault: %s", seed, problem)
				return time.Since(end), 0, 0
			}
		}
		time.Sleep(time.Second)
	}
	settled = time.Since(end) - 40*time.Second
	s.mu.Lock()
	s.noteOverlaps()
	overlap, interrupted = s.longest, s.interrupted
	s.logf("settled after %s, longest overlap %s (%s)", settled, overlap, s.longestAt)
	s.mu.Unlock()

	// and it can still be deleted
	if err := s.api.Delete(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	kick(s.clusterKick)
	kick(s.stateKick)
	time.Sleep(time.Minute)
	if err := s.api.Get(ctx, c1Request.NamespacedName, cluster); !apierrors.IsNotFound(err) {
		t.Errorf("seed %d: the Cluster is not deleted: %v", seed, err)
	}
	var services corev1.ServiceList
	var sets appsv1.StatefulSetList
	_, _ = s.api.List(ctx, &services), s.api.List(ctx, &sets)
	if len(services.Items)+len(sets.Items) > 0 {
		t.Errorf("seed %d: %d Services and %d StatefulSets are left", seed, len(services.Items), len(sets.Items))
	}
	return settled, overlap, interrupted
}

// However a cluster is treated, once the faults stop every target is collected by exactly
// one pod with the right subscriptions, the statuses say so, nothing the operator started
// is left behind, and the Cluster can be deleted.
//
// Overlaps and interruptions on the way there are only logged: see
// TestKnownBug_PodsAreNotAskedWhatTheyCollect.
func TestChaosSimulation(t *testing.T) {
	seeds := make([]int64, 0, 200)
	first, count := int64(0), int64(6)
	_, _ = fmt.Sscanf(os.Getenv("CHAOS_SEEDS"), "%d+%d", &first, &count)
	for seed := range count {
		seeds = append(seeds, first+seed)
	}
	one, err := strconv.ParseInt(os.Getenv("CHAOS_SEED"), 10, 64)
	if err == nil {
		seeds = []int64{one}
	}
	for _, seed := range seeds {
		synctest.Test(t, func(t *testing.T) {
			settled, overlap, interrupted := simulate(t, seed, err == nil)
			t.Logf("seed %d: settled after %s, longest overlap %s, %d interruptions", seed, settled, overlap, interrupted)
		})
	}
}
