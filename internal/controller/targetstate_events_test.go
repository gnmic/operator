package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/gnmic"
)

func stateEvent(t *testing.T, eventType, target, state string) gnmic.SSEEvent {
	t.Helper()
	obj, err := json.Marshal(gnmic.TargetStateObject{State: state, ConnectionState: "READY", LastUpdated: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return gnmic.SSEEvent{EventType: eventType, Data: gnmic.SSEEventData{Name: "default/" + target, Object: obj}}
}

func TestLatestPerTarget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in := make(chan gnmic.SSEEvent) // unbuffered: a send returns once it is taken
	out := latestPerTarget(ctx, in)

	send := func(eventType, target, state string) {
		t.Helper()
		select {
		case in <- stateEvent(t, eventType, target, state):
		case <-time.After(5 * time.Second):
			t.Fatal("the sender had to wait for the consumer")
		}
	}
	for i := range 5000 {
		send(gnmic.SSEEventUpdate, "a", fmt.Sprint(i))
		send(gnmic.SSEEventUpdate, "b", fmt.Sprint(i))
	}
	send(gnmic.SSEEventDelete, "b", "gone")
	send(gnmic.SSEEventCreate, "c", "new")

	want := []string{"update default/a 4999", "delete default/b gone", "create default/c new"}
	for _, w := range want {
		select {
		case ev := <-out:
			obj, err := gnmic.ParseTargetStateObject(ev.Data.Object)
			if err != nil {
				t.Fatal(err)
			}
			if got := ev.EventType + " " + ev.Data.Name + " " + obj.State; got != w {
				t.Fatalf("got %q, want %q", got, w)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no event, want %q", w)
		}
	}
	select {
	case ev := <-out:
		t.Fatalf("unexpected extra event: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}

	// Nothing is left out after a pause.
	send(gnmic.SSEEventUpdate, "a", "again")
	if ev := <-out; ev.Data.Name != "default/a" {
		t.Fatalf("got %+v", ev)
	}
}

// While one status write is slow, a target changes many times. Only its last
// state may be written: the ones in between are already out of date.
func TestProcessEvents_SlowWriterSkipsReplacedStates(t *testing.T) {
	scheme := statusScheme(t)
	firstWrite, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var written []string
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(&gnmicv1alpha1.Target{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", Namespace: "default"}}).
		WithStatusSubresource(&gnmicv1alpha1.Target{}).
		WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(
			ctx context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			once.Do(func() { close(firstWrite); <-release })
			mu.Lock()
			written = append(written, obj.(*gnmicv1alpha1.Target).Status.ClusterStates["c1"].State)
			mu.Unlock()
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		}}).Build()
	r := &TargetStateReconciler{Client: cl, Scheme: scheme}

	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan gnmic.SSEEvent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.processEvents(ctx, http.DefaultClient, events, make(chan error), "c1", "default", "gnmic-c1-0", "", logf.Log)
	}()
	defer func() { cancel(); <-done }()

	events <- stateEvent(t, gnmic.SSEEventCreate, "leaf1", "starting")
	<-firstWrite
	for i := range 100 {
		select {
		case events <- stateEvent(t, gnmic.SSEEventUpdate, "leaf1", fmt.Sprintf("old-%d", i)):
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("events are not taken while a write is in progress")
		}
	}
	events <- stateEvent(t, gnmic.SSEEventUpdate, "leaf1", "running")
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		got := fmt.Sprint(written)
		mu.Unlock()
		if got == "[starting running]" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("wrote %s, want [starting running]", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// gNMIc sends nanoseconds and the API server stores seconds, so a poll that
// finds nothing new must still be recognised as such.
func TestPollAndSync_UnchangedStateIsNotRewritten(t *testing.T) {
	at := time.Unix(1000, 123456789).UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]gnmic.PollTargetEntry{{
			Name:  "default/leaf1",
			State: &gnmic.TargetStateObject{State: "running", ConnectionState: "READY", LastUpdated: at},
		}})
	}))
	defer srv.Close()

	scheme := statusScheme(t)
	var writes atomic.Int64
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(&gnmicv1alpha1.Target{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", Namespace: "default"}}).
		WithStatusSubresource(&gnmicv1alpha1.Target{}).
		WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(
			ctx context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			writes.Add(1)
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		}}).Build()
	r := &TargetStateReconciler{Client: cl, Scheme: scheme}

	for range 3 {
		r.pollAndSync(context.Background(), srv.Client(), srv.URL, "c1", "default", "gnmic-c1-0", logf.Log)
	}
	if n := writes.Load(); n != 1 {
		t.Fatalf("%d status writes for 3 identical polls, want 1", n)
	}
	var got gnmicv1alpha1.Target
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "leaf1", Namespace: "default"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.State != "READY" {
		t.Fatalf("state = %q, want READY", got.Status.State)
	}
}
