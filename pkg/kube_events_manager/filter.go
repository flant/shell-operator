package kubeeventsmanager

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"runtime/trace"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/flant/shell-operator/pkg/filter"
	kemtypes "github.com/flant/shell-operator/pkg/kube_events_manager/types"
	utils_checksum "github.com/flant/shell-operator/pkg/utils/checksum"
	json "github.com/flant/shell-operator/pkg/utils/json"
)

// applyFilter caches the JSON string produced by jq. Go filters and unfiltered
// objects keep a checksum of their JSON representation for change detection.
func applyFilter(compiledFilter filter.CompiledFilter, jqFilterStr string, filterFn func(obj *unstructured.Unstructured) (result interface{}, err error), obj *unstructured.Unstructured) (*kemtypes.ObjectAndFilterResult, error) {
	defer trace.StartRegion(context.Background(), "ApplyJqFilter").End()

	res := &kemtypes.ObjectAndFilterResult{
		Object: obj,
	}
	res.Metadata.JqFilter = jqFilterStr
	res.Metadata.ResourceId = resourceId(obj)

	// If filterFn is passed, run it and return result.
	if filterFn != nil {
		filteredObj, err := filterFn(obj)
		if err != nil {
			return nil, fmt.Errorf("filterFn (%s) contains an error: %v", runtime.FuncForPC(reflect.ValueOf(filterFn).Pointer()).Name(), err)
		}

		filteredBytes, err := json.Marshal(filteredObj)
		if err != nil {
			return nil, err
		}

		res.FilterResult = filteredObj
		res.Metadata.Checksum = utils_checksum.CalculateChecksumOfBytes(filteredBytes)

		return res, nil
	}

	if compiledFilter == nil {
		data, err := json.Marshal(obj)
		if err != nil {
			return nil, err
		}
		res.Metadata.Checksum = utils_checksum.CalculateChecksumOfBytes(data)
	} else {
		filtered, err := compiledFilter.Apply(obj.UnstructuredContent())
		if err != nil {
			return nil, fmt.Errorf("jqFilter: %v", err)
		}

		res.FilterResult = string(filtered)
	}

	return res, nil
}

// Only jq results omit the checksum. Go filters can also return strings,
// so the result type alone cannot distinguish the two paths.
func sameFilterResult(a, b *kemtypes.ObjectAndFilterResult) bool {
	if a.Metadata.Checksum != "" || b.Metadata.Checksum != "" {
		return a.Metadata.Checksum == b.Metadata.Checksum
	}
	left, leftOK := a.FilterResult.(string)
	right, rightOK := b.FilterResult.(string)
	return leftOK && rightOK && left == right
}
