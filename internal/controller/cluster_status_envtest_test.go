package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/collector"
	"github.com/gnmic/operator/internal/naming"
)

// fakeCollectors answers the operator's config/apply calls in place of the pods, which
// envtest never starts. Requests to any other host go to the real transport.
type fakeCollectors struct {
	next http.RoundTripper

	mu     sync.Mutex
	status int
	posts  int
}

func (f *fakeCollectors) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.Contains(req.URL.Host, ".svc.") {
		return f.next.RoundTrip(req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts++
	return &http.Response{
		StatusCode: f.status,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("{}")),
		Request:    req,
	}, nil
}

func (f *fakeCollectors) respond(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

func (f *fakeCollectors) postCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.posts
}

// unreadableSecrets is a client for which every Secret read fails, as it does while the
// API server cannot be reached.
type unreadableSecrets struct{ client.Client }

func (c unreadableSecrets) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Secret); ok {
		return errors.New("api server unavailable")
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// The Cluster status has to describe the pass that just ran, wherever it stopped.
// These run against a real API server so that status writes, resource versions and
// generations behave as they do in production.
var _ = Describe("Cluster status against the API server", func() {
	ctx := context.Background()

	var (
		collectors *fakeCollectors
		r          *ClusterReconciler
		created    []client.Object
		serial     int
		name       string
	)

	BeforeEach(func() {
		serial++
		name = fmt.Sprintf("status-%d", serial)
		created = nil

		// Without API TLS the operator reaches the pods over http.DefaultTransport.
		original := http.DefaultTransport
		collectors = &fakeCollectors{next: original, status: http.StatusOK}
		http.DefaultTransport = collectors
		DeferCleanup(func() { http.DefaultTransport = original })

		r = NewClusterReconcilerForTest()
		r.Client, r.Scheme = k8sClient, k8sClient.Scheme()
		r.clients = collector.NewClientCache()
		r.Applied = collector.NewApplyCache()
	})

	create := func(obj client.Object) {
		GinkgoHelper()
		obj.SetNamespace("default")
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		created = append(created, obj)
	}
	request := func() ctrl.Request {
		return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}}
	}
	reconcile := func() ctrl.Result {
		GinkgoHelper()
		res, err := r.Reconcile(ctx, request())
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	cluster := func() *gnmicv1alpha1.Cluster {
		GinkgoHelper()
		var c gnmicv1alpha1.Cluster
		Expect(k8sClient.Get(ctx, request().NamespacedName, &c)).To(Succeed())
		return &c
	}
	expectCondition := func(conditionType string, status metav1.ConditionStatus, reason, message string) {
		GinkgoHelper()
		c := cluster()
		cond := meta.FindStatusCondition(c.Status.Conditions, conditionType)
		Expect(cond).NotTo(BeNil(), "condition %s is missing from %+v", conditionType, c.Status.Conditions)
		Expect(cond.Status).To(Equal(status), "%+v", *cond)
		Expect(cond.Reason).To(Equal(reason), "%+v", *cond)
		Expect(cond.Message).To(ContainSubstring(message))
		Expect(cond.ObservedGeneration).To(Equal(c.Generation), "%+v", *cond)
	}
	setReadyPods := func(ready int32) {
		GinkgoHelper()
		var sts appsv1.StatefulSet
		key := types.NamespacedName{Namespace: "default", Name: naming.StatefulSetName(name)}
		Expect(k8sClient.Get(ctx, key, &sts)).To(Succeed())
		sts.Status.Replicas = ptr.Deref(sts.Spec.Replicas, 0)
		sts.Status.ReadyReplicas = ready
		Expect(k8sClient.Status().Update(ctx, &sts)).To(Succeed())
	}
	// startCluster creates the Cluster and runs the passes that add the finalizer and
	// create the StatefulSet.
	startCluster := func(replicas int32, podCapacity int) {
		GinkgoHelper()
		c := &gnmicv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       gnmicv1alpha1.ClusterSpec{Image: "gnmic:test", Replicas: ptr.To(replicas)},
		}
		if podCapacity > 0 {
			c.Spec.TargetDistribution = &gnmicv1alpha1.TargetDistributionConfig{PodCapacity: podCapacity}
		}
		create(c)
		reconcile()
		reconcile()
	}
	// addPipeline binds targets, one subscription and one output to the cluster.
	addPipeline := func(targets int, credentialsRef string) {
		GinkgoHelper()
		create(&gnmicv1alpha1.TargetProfile{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: gnmicv1alpha1.TargetProfileSpec{
				CredentialsRef: credentialsRef,
				Encoding:       "JSON",
				Timeout:        metav1.Duration{Duration: 5 * time.Second},
				RetryTimer:     metav1.Duration{Duration: 5 * time.Second},
			},
		})
		create(&gnmicv1alpha1.Subscription{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"sub": name}},
			Spec:       gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/interfaces"}, Mode: "STREAM/SAMPLE"},
		})
		create(&gnmicv1alpha1.Output{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       gnmicv1alpha1.OutputSpec{Type: "file", Config: apiextv1.JSON{Raw: []byte(`{"file-type":"stdout"}`)}},
		})
		var refs []string
		for i := range targets {
			target := fmt.Sprintf("%s-t%d", name, i)
			create(&gnmicv1alpha1.Target{
				ObjectMeta: metav1.ObjectMeta{Name: target},
				Spec:       gnmicv1alpha1.TargetSpec{Address: fmt.Sprintf("10.0.0.%d:57400", i+1), Profile: name},
			})
			refs = append(refs, target)
		}
		create(&gnmicv1alpha1.Pipeline{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: gnmicv1alpha1.PipelineSpec{
				ClusterRef:            name,
				Enabled:               true,
				TargetRefs:            refs,
				SubscriptionSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"sub": name}}},
				Outputs:               gnmicv1alpha1.OutputSelector{OutputRefs: []string{name}},
			},
		})
	}

	AfterEach(func() {
		for i := len(created) - 1; i >= 0; i-- {
			_ = k8sClient.Delete(ctx, created[i])
		}
		// lets the finalizer go
		_, _ = r.Reconcile(ctx, request())
	})

	It("reports a new cluster whose pods have not started", func() {
		startCluster(3, 0)

		expectCondition(ConditionTypeReady, metav1.ConditionFalse, "ClusterNotReady", "0 of 3")
		expectCondition(ConditionTypeConfigApplied, metav1.ConditionFalse, ReasonWaitingForPods, "0 of 3")
		Expect(cluster().Status.Selector).To(ContainSubstring(name), "the scale subresource needs the selector")
		Expect(collectors.postCount()).To(BeZero())
	})

	It("drops Ready when pods are lost and restores it when they return", func() {
		startCluster(3, 0)
		addPipeline(2, "")
		setReadyPods(3)
		reconcile()
		expectCondition(ConditionTypeReady, metav1.ConditionTrue, "ClusterReady", "All 3")
		expectCondition(ConditionTypeConfigApplied, metav1.ConditionTrue, "ConfigurationApplied", "3 pods")
		Expect(collectors.postCount()).To(BeNumerically(">=", 3))

		for _, ready := range []int32{1, 0} {
			setReadyPods(ready)
			reconcile()
			Expect(cluster().Status.ReadyReplicas).To(Equal(ready))
			expectCondition(ConditionTypeReady, metav1.ConditionFalse, "ClusterNotReady", fmt.Sprintf("%d of 3", ready))
			expectCondition(ConditionTypeConfigApplied, metav1.ConditionFalse, ReasonWaitingForPods, "")
			Expect(cluster().Status.TargetsCount).To(Equal(int32(2)))
		}

		setReadyPods(3)
		reconcile()
		Expect(cluster().Status.ReadyReplicas).To(Equal(int32(3)))
		expectCondition(ConditionTypeReady, metav1.ConditionTrue, "ClusterReady", "All 3")
	})

	It("keeps reporting unassigned targets while pods are down", func() {
		startCluster(1, 1)
		addPipeline(3, "")
		setReadyPods(1)
		reconcile()
		Expect(cluster().Status.UnassignedTargets).To(Equal(int32(2)))

		setReadyPods(0)
		reconcile()
		Expect(cluster().Status.UnassignedTargets).To(Equal(int32(2)))
		expectCondition(ConditionTypeCapacityExhausted, metav1.ConditionTrue, "InsufficientCapacity", "2 target(s)")
	})

	It("does not rewrite an unchanged status", func() {
		startCluster(2, 0)
		before := cluster().ResourceVersion
		for range 3 {
			reconcile()
		}
		Expect(cluster().ResourceVersion).To(Equal(before))
	})

	It("moves observedGeneration along with the spec", func() {
		startCluster(1, 0)
		setReadyPods(1)
		reconcile()

		c := cluster()
		generation := c.Generation
		c.Spec.Env = []corev1.EnvVar{{Name: "A", Value: "b"}}
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
		Expect(cluster().Generation).To(BeNumerically(">", generation))
		reconcile()
		// expectCondition compares observedGeneration with the live generation
		expectCondition(ConditionTypeReady, metav1.ConditionTrue, "ClusterReady", "")
	})

	It("reports an error that stops the pass, and clears it once fixed", func() {
		startCluster(1, 0)
		setReadyPods(1)
		addPipeline(1, name+"-credentials")
		create(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-credentials"},
			StringData: map[string]string{"username": "admin", "password": "admin"},
		})
		r.Client = unreadableSecrets{k8sClient}

		_, err := r.Reconcile(ctx, request())
		Expect(err).To(HaveOccurred(), "the pass must still fail so that it is retried with backoff")
		expectCondition(ConditionTypeReady, metav1.ConditionFalse, "ClusterNotReady", "unavailable")
		expectCondition(ConditionTypeConfigApplied, metav1.ConditionFalse, ReasonReconcileFailed, "unavailable")
		Expect(cluster().Status.ReadyReplicas).To(Equal(int32(1)), "the pods themselves are fine")

		r.Client = k8sClient
		reconcile()
		expectCondition(ConditionTypeReady, metav1.ConditionTrue, "ClusterReady", "")
	})

	It("keeps the collectors' configuration while the only pipeline misses its credentials", func() {
		startCluster(1, 0)
		setReadyPods(1)
		addPipeline(1, name+"-credentials")
		reconcile()
		expectCondition(ConditionTypeConfigApplied, metav1.ConditionFalse, ReasonUnresolvedReferences, "")
		Expect(collectors.postCount()).To(BeZero())

		create(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-credentials"},
			StringData: map[string]string{"username": "admin", "password": "admin"},
		})
		reconcile()
		expectCondition(ConditionTypeReady, metav1.ConditionTrue, "ClusterReady", "")
	})

	// The fake client does not validate names and labels; the API server does.
	It("creates Prometheus Services for any output name", func() {
		startCluster(1, 0)
		setReadyPods(1)
		addPipeline(1, "")
		outputs := []string{"metrics." + name, strings.Repeat("a", 80) + "." + name}
		for _, output := range outputs {
			create(&gnmicv1alpha1.Output{
				ObjectMeta: metav1.ObjectMeta{Name: output},
				Spec:       gnmicv1alpha1.OutputSpec{Type: "prometheus", Config: apiextv1.JSON{Raw: []byte(`{}`)}},
			})
		}
		var pipeline gnmicv1alpha1.Pipeline
		Expect(k8sClient.Get(ctx, request().NamespacedName, &pipeline)).To(Succeed())
		pipeline.Spec.Outputs.OutputRefs = outputs
		Expect(k8sClient.Update(ctx, &pipeline)).To(Succeed())

		reconcile()
		var services corev1.ServiceList
		Expect(k8sClient.List(ctx, &services, client.InNamespace("default"), client.MatchingLabels{
			naming.LabelClusterName: name, naming.LabelServiceType: naming.LabelValueServiceTypePrometheusOutput,
		})).To(Succeed())
		Expect(services.Items).To(HaveLen(2))
		expectCondition(ConditionTypeReady, metav1.ConditionTrue, "ClusterReady", "")
	})

	It("reports targets that have no subscriptions", func() {
		startCluster(1, 0)
		addPipeline(1, "")
		setReadyPods(1)
		reconcile()
		posts := collectors.postCount()

		Expect(k8sClient.Delete(ctx, &gnmicv1alpha1.Subscription{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/"}},
		})).To(Succeed())
		reconcile()
		expectCondition(ConditionTypeConfigApplied, metav1.ConditionFalse, ReasonNoSubscriptions, "no subscriptions")
		expectCondition(ConditionTypeReady, metav1.ConditionFalse, "ClusterNotReady", "no subscriptions")
		Expect(cluster().Status.SubscriptionsCount).To(BeZero())
		Expect(collectors.postCount()).To(Equal(posts), "nothing may be sent to the pods")
	})

	It("tells a rejected configuration apart from a wait", func() {
		startCluster(1, 0)
		addPipeline(1, "")
		setReadyPods(1)
		collectors.respond(http.StatusBadRequest)

		Expect(reconcile().RequeueAfter).To(Equal(applyFailureRequeue))
		expectCondition(ConditionTypeConfigApplied, metav1.ConditionFalse, "ConfigurationFailed", "400")
		expectCondition(ConditionTypeReady, metav1.ConditionFalse, "ClusterNotReady", "")

		collectors.respond(http.StatusOK)
		reconcile()
		expectCondition(ConditionTypeConfigApplied, metav1.ConditionTrue, "ConfigurationApplied", "")
	})
})
