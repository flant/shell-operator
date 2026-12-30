package kubeeventsmanager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/trace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/deckhouse/deckhouse/pkg/log"
	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"
	"github.com/gofrs/uuid/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/tools/cache"

	klient "github.com/flant/kube-client/client"
	pkg "github.com/flant/shell-operator/pkg"
	kemtypes "github.com/flant/shell-operator/pkg/kube_events_manager/types"
	"github.com/flant/shell-operator/pkg/metrics"
	"github.com/flant/shell-operator/pkg/utils/measure"
)

// ErrKindNotFound is specific to resource discovery. A 404 from a list or watch
// must not be interpreted as a missing type.
var ErrKindNotFound = errors.New("kind absent from discovery")

func discoverResource(client *klient.Client, cfg *MonitorConfig) (schema.GroupVersionResource, error) {
	gvr, err := client.GroupVersionResource(cfg.ApiVersion, cfg.Kind)
	if err == nil || cfg.ApiVersion == "" {
		return gvr, err
	}
	if errors.Is(err, memory.ErrCacheNotFound) {
		// A cache miss alone cannot distinguish absent APIs from failed requests.
		_, freshErr := client.Discovery().ServerResourcesForGroupVersion(cfg.ApiVersion)
		if freshErr == nil {
			client.InvalidateDiscoveryCache()
			gvr, err = client.GroupVersionResource(cfg.ApiVersion, cfg.Kind)
		} else {
			err = freshErr
		}
	}
	if apierrors.IsNotFound(err) {
		return gvr, fmt.Errorf("%w: %w", ErrKindNotFound, err)
	}
	return gvr, err
}

type resourceInformer struct {
	id         string
	KubeClient *klient.Client
	Monitor    *MonitorConfig
	// Filter by namespace
	Namespace string
	// Filter by object name
	Name string

	// Kubernetes informer and its settings.
	FactoryIndex         FactoryIndex
	GroupVersionResource schema.GroupVersionResource
	ListOptions          metav1.ListOptions

	// A cache of objects and filterResults. It is a part of the Monitor's snapshot.
	cachedObjects map[string]*kemtypes.ObjectAndFilterResult
	cacheLock     sync.RWMutex

	// Cached objects operations since start
	cachedObjectsInfo *CachedObjectsInfo
	// Cached objects operations since last access
	cachedObjectsIncrement *CachedObjectsInfo

	// Events buffer for "Synchronization" mode: it stores events between CachedObjects call and enableKubeEventCb call
	// to replay them when "Synchronization" hook is done.
	eventBuf []kemtypes.KubeEvent
	// A callback function that define custom handling of Kubernetes events.
	eventCb        func(kemtypes.KubeEvent)
	eventCbEnabled bool
	eventBufLock   sync.Mutex

	// TODO resourceInformer should be stoppable (think of deleted namespaces and disabled modules in addon-operator)
	ctx    context.Context
	cancel context.CancelFunc

	metricStorage metricsstorage.Storage

	factoryStore *FactoryStore

	// a flag to stop handle events after Stop()
	stopped bool

	// Number of watch events being handled right now, see synced.
	inFlight atomic.Int32

	logger *log.Logger
}

// resourceInformer should implement ResourceInformer
type resourceInformerConfig struct {
	client       *klient.Client
	mstor        metricsstorage.Storage
	factoryStore *FactoryStore
	eventCb      func(kemtypes.KubeEvent)
	monitor      *MonitorConfig

	logger *log.Logger
}

func newResourceInformer(ns, name string, cfg *resourceInformerConfig) *resourceInformer {
	informer := &resourceInformer{
		id:                     uuid.Must(uuid.NewV4()).String(),
		KubeClient:             cfg.client,
		metricStorage:          cfg.mstor,
		factoryStore:           cfg.factoryStore,
		Namespace:              ns,
		Name:                   name,
		eventCb:                cfg.eventCb,
		Monitor:                cfg.monitor,
		cachedObjects:          make(map[string]*kemtypes.ObjectAndFilterResult),
		cacheLock:              sync.RWMutex{},
		eventBufLock:           sync.Mutex{},
		cachedObjectsInfo:      &CachedObjectsInfo{},
		cachedObjectsIncrement: &CachedObjectsInfo{},
		logger:                 cfg.logger,
	}
	return informer
}

func (ei *resourceInformer) withContext(ctx context.Context) {
	ei.ctx, ei.cancel = context.WithCancel(ctx)
}

func (ei *resourceInformer) putEvent(ev kemtypes.KubeEvent) {
	if ei.eventCb != nil {
		ei.eventCb(ev)
	}
}

func (ei *resourceInformer) createSharedInformer() error {
	var err error

	// discover GroupVersionResource for informer
	log.Debug("discover GVR for apiVersion...",
		slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName),
		slog.String(pkg.LogKeyAPIVersion, ei.Monitor.ApiVersion),
		slog.String(pkg.LogKeyKind, ei.Monitor.Kind))
	if ei.GroupVersionResource, err = discoverResource(ei.KubeClient, ei.Monitor); err != nil {
		return fmt.Errorf("%s: Cannot get GroupVersionResource info for apiVersion '%s' kind '%s' from api-server. Possibly CRD is not created before informers are started. Error was: %w", ei.Monitor.Metadata.DebugName, ei.Monitor.ApiVersion, ei.Monitor.Kind, err)
	}
	log.Debug("GVR for kind",
		slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName),
		slog.String(pkg.LogKeyKind, ei.Monitor.Kind),
		slog.String(pkg.LogKeyGVR, ei.GroupVersionResource.String()))

	// define tweakListOptions for informer
	fmtLabelSelector, err := FormatLabelSelector(ei.Monitor.LabelSelector)
	if err != nil {
		return fmt.Errorf("format label selector '%s': %w", ei.Monitor.LabelSelector.String(), err)
	}

	fieldSelector := ei.adjustFieldSelector(ei.Monitor.FieldSelector, ei.Name)
	fmtFieldSelector, err := FormatFieldSelector(fieldSelector)
	if err != nil {
		return fmt.Errorf("format field selector '%+v': %w", fieldSelector, err)
	}

	ei.ListOptions = metav1.ListOptions{
		FieldSelector: fmtFieldSelector,
		LabelSelector: fmtLabelSelector,
	}

	ei.FactoryIndex = FactoryIndex{
		GVR:           ei.GroupVersionResource,
		Namespace:     ei.Namespace,
		FieldSelector: ei.ListOptions.FieldSelector,
		LabelSelector: ei.ListOptions.LabelSelector,
	}

	if err = ei.loadExistedObjects(); err != nil {
		return fmt.Errorf("load existing objects: %w", err)
	}

	return nil
}

// Snapshot returns all cached objects for this informer
func (ei *resourceInformer) getCachedObjects() []kemtypes.ObjectAndFilterResult {
	ei.cacheLock.RLock()
	res := make([]kemtypes.ObjectAndFilterResult, 0, len(ei.cachedObjects))
	for _, obj := range ei.cachedObjects {
		res = append(res, *obj)
	}
	ei.cacheLock.RUnlock()

	// Reset eventBuf if needed.
	ei.eventBufLock.Lock()
	if !ei.eventCbEnabled {
		ei.eventBuf = nil
	}
	ei.eventBufLock.Unlock()
	return res
}

func (ei *resourceInformer) enableKubeEventCb() {
	ei.eventBufLock.Lock()
	defer ei.eventBufLock.Unlock()
	if ei.eventCbEnabled {
		return
	}
	ei.eventCbEnabled = true
	for _, kubeEvent := range ei.eventBuf {
		// Handle saved kube events.
		ei.putEvent(kubeEvent)
	}
	ei.eventBuf = nil
}

// loadExistedObjects get a list of existed objects in namespace that match selectors and
// fills Checksum map with checksums of existing objects.
func (ei *resourceInformer) loadExistedObjects() error {
	defer trace.StartRegion(context.Background(), "loadExistedObjects").End()

	objList, err := ei.KubeClient.Dynamic().
		Resource(ei.GroupVersionResource).
		Namespace(ei.Namespace).
		List(context.TODO(), ei.ListOptions)
	if err != nil {
		log.Error("initial list resources of kind",
			slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName),
			slog.String(pkg.LogKeyKind, ei.Monitor.Kind),
			log.Err(err))
		return err
	}

	if objList == nil || len(objList.Items) == 0 {
		log.Debug("Got no existing resources",
			slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName),
			slog.String(pkg.LogKeyKind, ei.Monitor.Kind))
		return nil
	}

	// FIXME objList.Items has too much information for log
	// log.Debugf("%s: Got %d existing '%s' resources: %+v", ei.Monitor.Metadata.DebugName, len(objList.Items), ei.Monitor.Kind, objList.Items)
	log.Debug("initial list: Got existing resources",
		slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName),
		slog.String(pkg.LogKeyKind, ei.Monitor.Kind),
		slog.Int(pkg.LogKeyCount, len(objList.Items)))

	filteredObjects := make(map[string]*kemtypes.ObjectAndFilterResult)

	var idBuf resourceIDBuffer
	for _, item := range objList.Items {
		// item is a per-iteration variable, so each pointer in filteredObjects is unique
		obj, err := ei.factoryStore.transformObject(&item)
		if err != nil {
			return fmt.Errorf("transform '%s/%s': %w", ei.Monitor.Metadata.DebugName, item.GetName(), err)
		}

		id := string(idBuf.build(obj))
		var objFilterRes *kemtypes.ObjectAndFilterResult
		func() {
			defer measure.Duration(func(d time.Duration) {
				ei.metricStorage.HistogramObserve(metrics.KubeJqFilterDurationSeconds, d.Seconds(), ei.Monitor.Metadata.MetricLabels, nil)
			})()
			objFilterRes, err = applyFilter(ei.Monitor.CompiledJqFilter, ei.Monitor.JqFilter, ei.Monitor.FilterFunc, obj)
		}()

		if err != nil {
			return fmt.Errorf("apply filter for '%s/%s': %w", ei.Monitor.Metadata.DebugName, obj.GetName(), err)
		}

		if !ei.Monitor.KeepFullObjectsInMemory {
			objFilterRes.RemoveFullObject()
		}

		objFilterRes.Metadata.ResourceId = id
		filteredObjects[id] = objFilterRes

		log.Debug("initial list: cached with checksum",
			slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName),
			slog.String(pkg.LogKeyResourceId, id),
			slog.String(pkg.LogKeyChecksum, objFilterRes.Metadata.Checksum))
	}

	// Save objects to the cache.
	ei.cacheLock.Lock()
	defer ei.cacheLock.Unlock()
	for k, v := range filteredObjects {
		ei.cachedObjects[k] = v
	}

	ei.cachedObjectsInfo.Count = uint64(len(ei.cachedObjects))
	ei.metricStorage.GaugeSet(metrics.KubeSnapshotObjects, float64(len(ei.cachedObjects)), ei.Monitor.Metadata.MetricLabels)

	return nil
}

func (ei *resourceInformer) OnAdd(obj interface{}, _ bool) {
	ei.handleWatchEvent(obj, kemtypes.WatchEventAdded)
}

func (ei *resourceInformer) OnUpdate(_, newObj interface{}) {
	ei.handleWatchEvent(newObj, kemtypes.WatchEventModified)
}

func (ei *resourceInformer) OnDelete(obj interface{}) {
	ei.handleWatchEvent(obj, kemtypes.WatchEventDeleted)
}

// lookupResource reuses the cached ID across updates and snapshots. Only a
// cache miss needs a new string. The caller must hold cacheLock.
func (ei *resourceInformer) lookupResource(id []byte) (string, *kemtypes.ObjectAndFilterResult) {
	if cached := ei.cachedObjects[string(id)]; cached != nil {
		return cached.Metadata.ResourceId, cached
	}
	return string(id), nil
}

// handleWatchEvent updates the cache even when the filter result has not changed.
func (ei *resourceInformer) handleWatchEvent(object interface{}, eventType kemtypes.WatchEventType) {
	ei.inFlight.Add(1)
	defer ei.inFlight.Add(-1)

	// check if stop
	if ei.stopped {
		log.Debug("received WATCH for stopped informer",
			slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName),
			slog.String(pkg.LogKeyNamespace, ei.Namespace),
			slog.String(pkg.LogKeyName, ei.Name),
			slog.String(pkg.LogKeyEventType, string(eventType)))
		return
	}

	defer measure.Duration(func(d time.Duration) {
		ei.metricStorage.HistogramObserve(metrics.KubeEventDurationSeconds, d.Seconds(), ei.Monitor.Metadata.MetricLabels, nil)
	})()
	defer trace.StartRegion(context.Background(), "handleWatchEvent").End()

	if staleObj, stale := object.(cache.DeletedFinalStateUnknown); stale {
		object = staleObj.Obj
	}
	obj := object.(*unstructured.Unstructured)

	var idBuf resourceIDBuffer
	id := idBuf.build(obj)

	var objFilterRes *kemtypes.ObjectAndFilterResult
	var err error
	func() {
		defer measure.Duration(func(d time.Duration) {
			ei.metricStorage.HistogramObserve(metrics.KubeJqFilterDurationSeconds, d.Seconds(), ei.Monitor.Metadata.MetricLabels, nil)
		})()
		objFilterRes, err = applyFilter(ei.Monitor.CompiledJqFilter, ei.Monitor.JqFilter, ei.Monitor.FilterFunc, obj)
	}()
	if err != nil {
		log.Error("handleWatchEvent: applyFilter error",
			slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName),
			slog.String(pkg.LogKeyEventType, string(eventType)),
			log.Err(err))
		if eventType != kemtypes.WatchEventDeleted {
			return
		}
		// A deleted object must leave the cache even if the filter fails on its last state:
		// reuse the cached filter result.
		ei.cacheLock.RLock()
		cached, ok := ei.cachedObjects[string(id)]
		ei.cacheLock.RUnlock()
		if !ok {
			return
		}
		res := *cached
		res.Object = obj
		objFilterRes = &res
	}

	if !ei.Monitor.KeepFullObjectsInMemory {
		objFilterRes.RemoveFullObject()
	}

	// Do not fire Added or Modified if object is in cache and its checksum is equal to the newChecksum.
	// Delete is always fired.
	switch eventType {
	case kemtypes.WatchEventAdded, kemtypes.WatchEventModified:
		// Update object in cache
		ei.cacheLock.Lock()
		resourceID, cachedObject := ei.lookupResource(id)
		objFilterRes.Metadata.ResourceId = resourceID
		skipEvent := false
		if cachedObject != nil && cachedObject.Metadata.Checksum == objFilterRes.Metadata.Checksum {
			// update object in cache and do not send event
			log.Debug("skip KubeEvent",
				slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName),
				slog.String(pkg.LogKeyEventType, string(eventType)),
				slog.String(pkg.LogKeyResourceId, resourceID),
			)
			skipEvent = true
		}
		ei.cachedObjects[resourceID] = objFilterRes
		// Update cached objects info.
		ei.cachedObjectsInfo.Count = uint64(len(ei.cachedObjects))
		if eventType == kemtypes.WatchEventAdded {
			ei.cachedObjectsInfo.Added++
			ei.cachedObjectsIncrement.Added++
		} else {
			ei.cachedObjectsInfo.Modified++
			ei.cachedObjectsIncrement.Modified++
		}
		// Update metrics.
		ei.metricStorage.GaugeSet(metrics.KubeSnapshotObjects, float64(len(ei.cachedObjects)), ei.Monitor.Metadata.MetricLabels)
		ei.cacheLock.Unlock()
		if skipEvent {
			return
		}

	case kemtypes.WatchEventDeleted:
		ei.cacheLock.Lock()
		objFilterRes.Metadata.ResourceId, _ = ei.lookupResource(id)
		delete(ei.cachedObjects, objFilterRes.Metadata.ResourceId)
		// Update cached objects info.
		ei.cachedObjectsInfo.Count = uint64(len(ei.cachedObjects))
		if ei.cachedObjectsInfo.Count == 0 {
			ei.cachedObjectsInfo.Cleaned++
			ei.cachedObjectsIncrement.Cleaned++
		}
		ei.cachedObjectsInfo.Deleted++
		ei.cachedObjectsIncrement.Deleted++
		// Update metrics.
		ei.metricStorage.GaugeSet(metrics.KubeSnapshotObjects, float64(len(ei.cachedObjects)), ei.Monitor.Metadata.MetricLabels)
		ei.cacheLock.Unlock()
	}

	// Fire KubeEvent only if needed.
	if ei.shouldFireEvent(eventType) {
		log.Debug("send KubeEvent",
			slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName),
			slog.String(pkg.LogKeyEventType, string(eventType)),
			slog.String(pkg.LogKeyResourceId, objFilterRes.Metadata.ResourceId))
		// TODO: should be disabled by default and enabled by a debug feature switch
		// log.Debugf("HandleKubeEvent: obj type is %T, value:\n%#v", obj, obj)

		kubeEvent := kemtypes.KubeEvent{
			Type:        kemtypes.TypeEvent,
			MonitorId:   ei.Monitor.Metadata.MonitorId,
			WatchEvents: []kemtypes.WatchEventType{eventType},
			Objects:     []kemtypes.ObjectAndFilterResult{*objFilterRes},
		}

		// fix race with enableKubeEventCb.
		eventCbEnabled := false
		ei.eventBufLock.Lock()
		eventCbEnabled = ei.eventCbEnabled
		ei.eventBufLock.Unlock()

		if eventCbEnabled {
			// Pass event info to callback.
			ei.putEvent(kubeEvent)
		} else {
			ei.eventBufLock.Lock()
			// Save event in buffer until the callback is enabled.
			if ei.eventBuf == nil {
				ei.eventBuf = make([]kemtypes.KubeEvent, 0)
			}
			ei.eventBuf = append(ei.eventBuf, kubeEvent)
			ei.eventBufLock.Unlock()
		}
	}
}

func (ei *resourceInformer) adjustFieldSelector(selector *kemtypes.FieldSelector, objName string) *kemtypes.FieldSelector {
	var selectorCopy *kemtypes.FieldSelector

	if selector != nil {
		selectorCopy = &kemtypes.FieldSelector{
			MatchExpressions: selector.MatchExpressions,
		}
	}

	if objName != "" {
		objNameReq := kemtypes.FieldSelectorRequirement{
			Field:    "metadata.name",
			Operator: "=",
			Value:    objName,
		}
		if selectorCopy == nil {
			selectorCopy = &kemtypes.FieldSelector{
				MatchExpressions: []kemtypes.FieldSelectorRequirement{
					objNameReq,
				},
			}
		} else {
			selectorCopy.MatchExpressions = append(selectorCopy.MatchExpressions, objNameReq)
		}
	}

	return selectorCopy
}

func (ei *resourceInformer) shouldFireEvent(checkEvent kemtypes.WatchEventType) bool {
	for _, event := range ei.Monitor.EventTypes {
		if event == checkEvent {
			return true
		}
	}
	return false
}

func (ei *resourceInformer) start() {
	log.Debug("RUN resource informer", slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName))

	go func() {
		if ei.ctx != nil {
			<-ei.ctx.Done()
			ei.factoryStore.Stop(ei.id, ei.FactoryIndex)
		}
	}()

	// TODO: separate handler and informer
	errorHandler := newWatchErrorHandler(ei.Monitor.Metadata.DebugName, ei.Monitor.Kind, ei.Monitor.Metadata.LogLabels, ei.metricStorage, ei.logger.Named("watch-error-handler"))
	err := ei.factoryStore.Start(ei.ctx, ei.id, ei.KubeClient.Dynamic(), ei.FactoryIndex, ei, errorHandler)
	if err != nil {
		ei.logger.Error("cache is not synced for informer", slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName))
		return
	}

	log.Debug("informer is ready", slog.String(pkg.LogKeyDebugName, ei.Monitor.Metadata.DebugName))
}

// synced reports whether the informer has handled every watch event emitted so far:
// the cache matches the objects in the cluster and no event is being handled.
// It lists objects on each call and is meant for the fake cluster in tests.
// The fake cluster ignores selectors in watches, so objects are listed without them.
func (ei *resourceInformer) synced(ctx context.Context) bool {
	if ei.ctx == nil || ei.ctx.Err() != nil {
		// Not started or stopped: no events to wait for.
		return true
	}
	if ei.inFlight.Load() > 0 {
		return false
	}
	selector, err := labels.Parse(ei.ListOptions.LabelSelector)
	if err != nil {
		return true
	}
	list, err := ei.KubeClient.Dynamic().Resource(ei.GroupVersionResource).Namespace(ei.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return true
	}

	ei.cacheLock.RLock()
	defer ei.cacheLock.RUnlock()
	found := 0
	var idBuf resourceIDBuffer
	for i := range list.Items {
		obj := &list.Items[i]
		id := idBuf.build(obj)
		cached, ok := ei.cachedObjects[string(id)]
		if !ok && !selector.Matches(labels.Set(obj.GetLabels())) {
			// Objects outside the label selector are cached only after their first watch event.
			continue
		}
		if ok {
			found++
		}
		res, err := applyFilter(ei.Monitor.CompiledJqFilter, ei.Monitor.JqFilter, ei.Monitor.FilterFunc, obj)
		if err != nil {
			// handleWatchEvent drops objects the filter fails on: never cached, or cached in an old state.
			continue
		}
		if !ok || res.Metadata.Checksum != cached.Metadata.Checksum {
			// Pending Added or Modified event.
			return false
		}
	}

	// A cached object missing from the cluster is a pending Deleted event.
	// Check inFlight after the cache: the cache is updated before the event is sent.
	return found == len(ei.cachedObjects) && ei.inFlight.Load() == 0
}

// wait blocks until the underlying shared informer for this FactoryIndex is stopped
func (ei *resourceInformer) wait() {
	ei.factoryStore.WaitStopped(ei.FactoryIndex)
}

// CachedObjectsInfo returns info accumulated from start.
func (ei *resourceInformer) getCachedObjectsInfo() CachedObjectsInfo {
	ei.cacheLock.RLock()
	defer ei.cacheLock.RUnlock()
	return *ei.cachedObjectsInfo
}

// getCachedObjectsInfoIncrement returns info accumulated from last call and clean it.
func (ei *resourceInformer) getCachedObjectsInfoIncrement() CachedObjectsInfo {
	ei.cacheLock.Lock()
	defer ei.cacheLock.Unlock()
	info := *ei.cachedObjectsIncrement
	ei.cachedObjectsIncrement = &CachedObjectsInfo{}
	return info
}
