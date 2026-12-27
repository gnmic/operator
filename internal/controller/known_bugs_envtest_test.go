package controller

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/collector"
	"github.com/gnmic/operator/internal/testutil"
)

var _ = Describe("Known bugs against the API server", func() {
	ctx := context.Background()

	var (
		r      *ClusterReconciler
		writes map[string]int
	)

	BeforeEach(func() {
		original := http.DefaultTransport
		http.DefaultTransport = &fakeCollectors{next: original, status: http.StatusOK}
		DeferCleanup(func() { http.DefaultTransport = original })

		writes = map[string]int{}
		watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		r = NewClusterReconcilerForTest()
		r.Scheme = k8sClient.Scheme()
		r.clients, r.Applied = collector.NewClientCache(), collector.NewApplyCache()
		r.Client = interceptor.NewClient(watching, interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				writes[strings.TrimPrefix(fmt.Sprintf("%T", obj), "*v1.")]++
				return c.Update(ctx, obj, opts...)
			},
		})
	})

	// passes creates the Cluster and reconciles it n times; it returns the last error.
	passes := func(name string, n int) error {
		GinkgoHelper()
		cluster := &gnmicv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       gnmicv1alpha1.ClusterSpec{Image: "gnmic", Replicas: ptr.To(int32(1))},
		}
		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		request := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}}
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, cluster)
			_, _ = r.Reconcile(ctx, request)
		})
		var err error
		for range n {
			clear(writes)
			_, err = r.Reconcile(ctx, request)
		}
		return err
	}

	// The API server fills in defaults, such as the protocol of a container port, that the
	// comparison takes for a difference.
	It("writes the StatefulSet and Service of an idle cluster on every pass", func() {
		Expect(passes("idle", 4)).To(Succeed())
		testutil.KnownBug(GinkgoTB(), writes, map[string]int{"StatefulSet": 1, "Service": 1}, map[string]int{})
	})

	// A Cluster may have any object name, but its Service needs a DNS label. The webhook
	// lets these through (TestKnownBug_UndeployableClusterNames); they fail on every pass.
	It("cannot deploy a Cluster whose name does not fit a Service", func() {
		Expect(passes("dc1.edge", 3)).To(MatchError(ContainSubstring("DNS-1035")))
		Expect(passes(strings.Repeat("a", 60), 3)).To(MatchError(ContainSubstring("no more than 63 characters")))
	})
})
