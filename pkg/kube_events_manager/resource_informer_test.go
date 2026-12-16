package kubeeventsmanager

import (
	"fmt"
	"strings"
	"testing"

	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	kemtypes "github.com/flant/shell-operator/pkg/kube_events_manager/types"
)

type informerTestMetrics struct{ metricsstorage.Storage }

func (informerTestMetrics) GaugeSet(string, float64, map[string]string)                    {}
func (informerTestMetrics) HistogramObserve(string, float64, map[string]string, []float64) {}

func newTestResourceInformer() *resourceInformer {
	return newResourceInformer("", "", &resourceInformerConfig{
		mstor: informerTestMetrics{},
		monitor: &MonitorConfig{
			FilterFunc: func(obj *unstructured.Unstructured) (any, error) { return obj.GetName(), nil },
		},
	})
}

func testResource(namespace, kind, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       kind,
		"metadata":   map[string]any{"namespace": namespace, "name": name},
	}}
}

func TestResourceIDLifecycle(t *testing.T) {
	longName := strings.Repeat("x", 160)
	for _, tc := range []struct{ namespace, kind, name, want string }{
		{"", "Node", "worker", "/Node/worker"},
		{"default", "Pod", "worker", "default/Pod/worker"},
		{"default", "ConfigMap", longName, "default/ConfigMap/" + longName},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			informer := newTestResourceInformer()
			informer.Monitor.WithEventTypes(nil)
			informer.enableKubeEventCb()
			var events []kemtypes.KubeEvent
			informer.eventCb = func(event kemtypes.KubeEvent) { events = append(events, event) }

			obj := testResource(tc.namespace, tc.kind, tc.name)
			informer.OnAdd(obj, false)
			snapshot := informer.getCachedObjects()
			updated := obj.DeepCopy()
			updated.SetResourceVersion("2")
			informer.OnUpdate(obj, updated)
			if len(events) != 1 || len(snapshot) != 1 || snapshot[0].Metadata.ResourceId != tc.want {
				t.Fatalf("unexpected events or snapshot after unchanged update: %v, %v", events, snapshot)
			}

			if got := informer.getCachedObjects(); len(got) != 1 || got[0].Metadata.ResourceId != tc.want {
				t.Fatalf("unexpected snapshot after update: %v", got)
			}

			// A failed filter on a tombstone must still evict the original key.
			informer.Monitor.FilterFunc = filterFuncWithError
			informer.OnDelete(cache.DeletedFinalStateUnknown{Obj: updated})
			if len(informer.cachedObjects) != 0 || len(events) != 2 {
				t.Fatalf("after delete got %d cached objects and %d events", len(informer.cachedObjects), len(events))
			}
			for _, event := range events {
				if got := event.Objects[0].Metadata.ResourceId; got != tc.want {
					t.Errorf("event ID = %q, want %q", got, tc.want)
				}
			}
		})
	}
}

func TestResourceIDCacheHit(t *testing.T) {
	informer := newTestResourceInformer()
	obj := testResource("production-applications", "Pod", "api-server-5d788b47cc-12345")
	informer.OnAdd(obj, false)

	informer.cacheLock.RLock()
	defer informer.cacheLock.RUnlock()
	var id string
	allocs := testing.AllocsPerRun(100, func() {
		var buf resourceIDBuffer
		id, _ = informer.lookupResource(buf.build(obj))
	})
	if id != "production-applications/Pod/api-server-5d788b47cc-12345" || allocs != 0 {
		t.Fatalf("cache hit returned %q with %v allocations", id, allocs)
	}
}

func BenchmarkResourceID(b *testing.B) {
	for _, tc := range []struct{ name, namespace, kind, prefix string }{
		{"Node", "", "Node", "worker-"},
		{"Pod", "production-applications", "Pod", "api-server-5d788b47cc-"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			informer := newTestResourceInformer()
			objects := make([]*unstructured.Unstructured, 1000)
			for i := range objects {
				obj := testResource(tc.namespace, tc.kind, fmt.Sprintf("%s%05d", tc.prefix, i))
				objects[i] = obj
				informer.OnAdd(obj, false)
			}
			b.Run("Update", func(b *testing.B) {
				i := 0
				for b.Loop() {
					informer.OnUpdate(nil, objects[i%len(objects)])
					i++
				}
			})
			b.Run("DeleteAdd", func(b *testing.B) {
				i := 0
				for b.Loop() {
					obj := objects[i%len(objects)]
					informer.OnDelete(obj)
					informer.OnAdd(obj, false)
					i++
				}
			})
		})
	}
}
