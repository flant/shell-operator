package kubeeventsmanager

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/flant/kube-client/fake"
	"github.com/flant/shell-operator/pkg/filter/jq"
	kemtypes "github.com/flant/shell-operator/pkg/kube_events_manager/types"
	"github.com/flant/shell-operator/pkg/metric"
	"github.com/flant/shell-operator/pkg/utils/checksum"
	"github.com/flant/shell-operator/pkg/utils/json"
)

func TestApplyFilter(t *testing.T) {
	t.Run("filter func with error", func(t *testing.T) {
		uns := &unstructured.Unstructured{Object: map[string]interface{}{"foo": "bar"}}
		_, err := applyFilter(nil, "", filterFuncWithError, uns)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "filterFn (github.com/flant/shell-operator/pkg/kube_events_manager.filterFuncWithError) contains an error:")
	})

	t.Run("nil compiledFilter computes checksum over full object", func(t *testing.T) {
		uns := &unstructured.Unstructured{Object: map[string]interface{}{"foo": "bar"}}
		res, err := applyFilter(nil, "", nil, uns)
		require.NoError(t, err)
		assert.NotEmpty(t, res.Metadata.Checksum)
		assert.Nil(t, res.FilterResult)
		assert.Equal(t, "", res.Metadata.JqFilter)
	})

	t.Run("compiled filter keeps the JSON result without a checksum", func(t *testing.T) {
		uns := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"replicas": float64(2)}}}
		cf, err := jq.Compile(`.spec`)
		require.NoError(t, err)

		res, err := applyFilter(cf, ".spec", nil, uns)
		require.NoError(t, err)
		assert.Equal(t, ".spec", res.Metadata.JqFilter)
		assert.Empty(t, res.Metadata.Checksum)
		filterStr, ok := res.FilterResult.(string)
		require.True(t, ok)
		assert.Contains(t, filterStr, "replicas")
	})

	t.Run("Go string filter still hashes its JSON result", func(t *testing.T) {
		fn := func(*unstructured.Unstructured) (any, error) { return "ready", nil }
		res, err := applyFilter(nil, "", fn, &unstructured.Unstructured{})
		require.NoError(t, err)
		assert.Equal(t, checksum.CalculateChecksumOfBytes([]byte(`"ready"`)), res.Metadata.Checksum)
	})
}

func TestSameFilterResult(t *testing.T) {
	t.Run("Go filters compare checksums even for non-comparable results", func(t *testing.T) {
		apply := func(value string) *kemtypes.ObjectAndFilterResult {
			t.Helper()
			fn := func(*unstructured.Unstructured) (any, error) { return []string{value}, nil }
			res, err := applyFilter(nil, "", fn, &unstructured.Unstructured{})
			require.NoError(t, err)
			return res
		}
		assert.True(t, sameFilterResult(apply("a"), apply("a")))
		assert.False(t, sameFilterResult(apply("a"), apply("b")))
	})

	cf, err := jq.Compile(".value")
	require.NoError(t, err)
	for _, tc := range []struct {
		name        string
		left, right any
		same        bool
	}{
		{"same object with different key order", map[string]any{"a": 1, "b": 2}, map[string]any{"b": 2, "a": 1}, true},
		{"different array order", []any{"a", "b"}, []any{"b", "a"}, false},
		{"null and null", nil, nil, true},
		{"null and string", nil, "null", false},
		{"same length, different contents", "foo", "bar", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			apply := func(v any) *kemtypes.ObjectAndFilterResult {
				t.Helper()
				res, err := applyFilter(cf, ".value", nil, &unstructured.Unstructured{Object: map[string]any{"value": v}})
				require.NoError(t, err)
				return res
			}
			assert.Equal(t, tc.same, sameFilterResult(apply(tc.left), apply(tc.right)))
		})
	}
}

func TestJQInformerChangeDetection(t *testing.T) {
	fc := fake.NewFakeCluster(fake.ClusterVersionV121)
	createNsWithLabels(fc, "default", map[string]string{})
	createCM(fc, "default", testCM("settings"))
	storage := metric.NewStorageMock(t)
	storage.HistogramObserveMock.Set(func(string, float64, map[string]string, []float64) {})
	storage.GaugeSetMock.Set(func(string, float64, map[string]string) {})
	cfg := new(MonitorConfig).WithEventTypes(nil)
	cfg.KeepFullObjectsInMemory = true
	require.NoError(t, cfg.WithJqFilter(".data.foo"))
	var events []kemtypes.WatchEventType
	ri := newResourceInformer("default", "", &resourceInformerConfig{
		client:       fc.Client,
		monitor:      cfg,
		mstor:        storage,
		factoryStore: NewFactoryStore(t.Context()),
		eventCb:      func(ev kemtypes.KubeEvent) { events = append(events, ev.WatchEvents...) },
	})
	ri.GroupVersionResource = configMapsGVR
	ri.withContext(t.Context())
	defer ri.cancel()
	require.NoError(t, ri.loadExistedObjects())
	ri.enableKubeEventCb()
	snapshot := ri.getCachedObjects()
	require.Len(t, snapshot, 1)
	require.Empty(t, snapshot[0].Metadata.Checksum)
	original := snapshot[0].Object
	ri.OnAdd(original, true)

	// The cache must advance even when only metadata changes.
	updated := original.DeepCopy()
	updated.SetResourceVersion("42")
	ri.OnUpdate(original, updated)
	require.Empty(t, events)
	require.Equal(t, "42", ri.getCachedObjects()[0].Object.GetResourceVersion())
	require.True(t, ri.synced(t.Context()))

	changed := updated.DeepCopy()
	require.NoError(t, unstructured.SetNestedField(changed.Object, "baz", "data", "foo"))
	ri.OnUpdate(updated, changed)
	require.Equal(t, []kemtypes.WatchEventType{kemtypes.WatchEventModified}, events)
	require.Equal(t, `"baz"`, ri.getCachedObjects()[0].FilterResult)
	// The fake cluster still holds the original value.
	require.False(t, ri.synced(t.Context()))
	ri.OnDelete(changed)
	require.Empty(t, ri.getCachedObjects())
	require.Equal(t, []kemtypes.WatchEventType{kemtypes.WatchEventModified, kemtypes.WatchEventDeleted}, events)
}

// TestMonitorConfig_WithJqFilter validates compilation at MonitorConfig construction time.
func TestMonitorConfig_WithJqFilter(t *testing.T) {
	t.Run("valid expression compiles and sets both fields", func(t *testing.T) {
		mc := &MonitorConfig{}
		require.NoError(t, mc.WithJqFilter(`.metadata.labels`))
		assert.Equal(t, `.metadata.labels`, mc.JqFilter)
		assert.NotNil(t, mc.CompiledJqFilter)
	})

	t.Run("empty expression clears compiled filter", func(t *testing.T) {
		mc := &MonitorConfig{}
		require.NoError(t, mc.WithJqFilter(``))
		assert.Equal(t, ``, mc.JqFilter)
		assert.Nil(t, mc.CompiledJqFilter)
	})

	t.Run("invalid expression returns error and leaves config unchanged", func(t *testing.T) {
		mc := &MonitorConfig{}
		err := mc.WithJqFilter(`not valid jq!!!`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "compile jqFilter")
	})

	t.Run("compiled filter produces same result as raw ApplyFilter", func(t *testing.T) {
		mc := &MonitorConfig{}
		require.NoError(t, mc.WithJqFilter(`.spec`))

		uns := &unstructured.Unstructured{Object: map[string]interface{}{
			"spec": map[string]interface{}{"replicas": float64(3)},
		}}

		resCompiled, err := applyFilter(mc.CompiledJqFilter, mc.JqFilter, nil, uns)
		require.NoError(t, err)

		interpreted := jq.NewFilter()
		rawInterpreted, err := interpreted.ApplyFilter(`.spec`, uns.UnstructuredContent())
		require.NoError(t, err)
		assert.Equal(t, string(rawInterpreted), resCompiled.FilterResult)
	})
}

func filterFuncWithError(_ *unstructured.Unstructured) (interface{}, error) {
	var s []string
	err := json.Unmarshal([]byte("asdasd"), &s)

	return s, err
}
