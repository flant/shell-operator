package kubeeventsmanager

import (
	"fmt"
	"math/rand/v2"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"

	kemtypes "github.com/flant/shell-operator/pkg/kube_events_manager/types"
)

// Most keys fit on the stack. Longer IDs grow through append.
type resourceIDBuffer [128]byte

// build preserves the namespace/kind/name order used to sort snapshots.
// The result is valid until the buffer is reused.
func (buf *resourceIDBuffer) build(obj *unstructured.Unstructured) []byte {
	dst := buf[:0]
	dst = append(dst, obj.GetNamespace()...)
	dst = append(dst, '/')
	dst = append(dst, obj.GetKind()...)
	dst = append(dst, '/')
	return append(dst, obj.GetName()...)
}

func FormatLabelSelector(selector *metav1.LabelSelector) (string, error) {
	res, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return "", err
	}

	return res.String(), nil
}

func FormatFieldSelector(selector *kemtypes.FieldSelector) (string, error) {
	if selector == nil || selector.MatchExpressions == nil {
		return "", nil
	}

	requirements := make([]fields.Selector, 0)

	for _, req := range selector.MatchExpressions {
		switch req.Operator {
		case "=", "==", "Equals":
			requirements = append(requirements, fields.OneTermEqualSelector(req.Field, req.Value))
		case "!=", "NotEquals":
			requirements = append(requirements, fields.OneTermNotEqualSelector(req.Field, req.Value))
		default:
			return "", fmt.Errorf("%s%s%s: operator '%s' is not recognized", req.Field, req.Operator, req.Value, req.Operator)
		}
	}

	return fields.AndSelectors(requirements...).String(), nil
}

const (
	ResyncPeriodMedian            = time.Duration(3) * time.Hour
	ResyncPeriodSpread            = time.Duration(2) * time.Hour
	ResyncPeriodGranularity       = time.Duration(5) * time.Minute
	ResyncPeriodJitterGranularity = time.Duration(15) * time.Second
)

// randomizedResyncPeriod returns a time.Duration between 2 hours and 4 hours with jitter and granularity
func randomizedResyncPeriod() time.Duration {
	spreadCount := ResyncPeriodSpread.Nanoseconds() / ResyncPeriodGranularity.Nanoseconds()
	rndSpreadDelta := time.Duration(rand.Int64N(spreadCount)) * ResyncPeriodGranularity
	jitterCount := ResyncPeriodGranularity.Nanoseconds() / ResyncPeriodJitterGranularity.Nanoseconds()
	rndJitterDelta := time.Duration(rand.Int64N(jitterCount)) * ResyncPeriodJitterGranularity

	return ResyncPeriodMedian - (ResyncPeriodSpread / 2) + rndSpreadDelta + rndJitterDelta
}

// CachedObjectsInfo stores counters of operations over resources in Monitors and Informers.
type CachedObjectsInfo struct {
	Count    uint64 `json:"count"`
	Added    uint64 `json:"added"`
	Deleted  uint64 `json:"deleted"`
	Modified uint64 `json:"modified"`
	Cleaned  uint64 `json:"cleaned"`
}

func (c *CachedObjectsInfo) add(in CachedObjectsInfo) {
	c.Count += in.Count
	c.Added += in.Added
	c.Deleted += in.Deleted
	c.Modified += in.Modified
	c.Cleaned += in.Cleaned
}
