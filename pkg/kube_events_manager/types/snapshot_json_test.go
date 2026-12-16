package types

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/flant/shell-operator/pkg/filter/jq"
	json "github.com/flant/shell-operator/pkg/utils/json"
)

func TestMarshalJQSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name string
		expr string
		want string
	}{
		{"duplicate key and key order", `{z: 1, a: 2, z: 3}`, `{"a":2,"z":3}`},
		{"multiple results", `3, 1, 3`, `[3,1,3]`},
		{"empty result", `empty`, `null`},
		{"string", `"line\n\"two\""`, `"line\n\"two\""`},
		{"boolean", `false`, `false`},
		{"large integer", `{id: 9007199254740993}`, `{"id":9007199254740993}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compiled, err := jq.Compile(tc.expr)
			require.NoError(t, err)
			result, err := compiled.Apply(map[string]any{})
			require.NoError(t, err)
			require.Equal(t, tc.want, string(result))

			obj := newObj("Pod", "default", "pod", string(result))
			obj.Metadata.JqFilter = tc.expr
			obj.RemoveFullObject()
			data, err := json.Marshal([]ObjectAndFilterResult{*obj})
			require.NoError(t, err)
			require.Equal(t, `[{"filterResult":`+tc.want+`}]`, string(data))
		})
	}
}

func TestMarshalSnapshotFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		filter     string
		value      any
		keepObject bool
	}{
		{"kept object", ".", `{"a":2}`, true},
		{"Go filter", "", map[string]any{"ready": true}, false},
		{"no filter", "", nil, false},
		{"empty string", ".", "", false},
		{"non-string", ".", 42, false},
		{"invalid JSON", ".", `{"bad":`, false},
		{"extra field", ".", `1,"object":{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := newObj("Pod", "default", "pod", "")
			obj.Metadata.JqFilter = tc.filter
			obj.FilterResult = tc.value
			if !tc.keepObject {
				obj.RemoveFullObject()
			}
			want, err := json.Marshal(obj.Map())
			require.NoError(t, err)
			got, err := json.Marshal(obj)
			require.NoError(t, err)
			require.Equal(t, string(want), string(got))
		})
	}
}

func BenchmarkMarshalJQSnapshot(b *testing.B) {
	for _, size := range []int{1, 100, 1000} {
		b.Run(fmt.Sprintf("items=%d", size), func(b *testing.B) {
			items := make([]ObjectAndFilterResult, size)
			for i := range items {
				items[i].Metadata.JqFilter = `{name: .metadata.name, ready: .status.ready}`
				items[i].FilterResult = fmt.Sprintf(`{"name":"pod-%d","ready":true}`, i)
				items[i].RemoveFullObject()
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := json.Marshal(items); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
