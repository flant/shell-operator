package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/deckhouse/deckhouse/pkg/log"
	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"

	"github.com/flant/shell-operator/pkg"
	bctx "github.com/flant/shell-operator/pkg/hook/binding_context"
	htypes "github.com/flant/shell-operator/pkg/hook/types"
	kubeeventsmanager "github.com/flant/shell-operator/pkg/kube_events_manager"
	kemtypes "github.com/flant/shell-operator/pkg/kube_events_manager/types"
	"github.com/flant/shell-operator/pkg/metrics"
	utils "github.com/flant/shell-operator/pkg/utils/labels"
)

// KubernetesBindingToMonitorLink is a link between a binding config and a Monitor.
type KubernetesBindingToMonitorLink struct {
	MonitorId     string
	BindingConfig htypes.OnKubernetesEventConfig
}

// KubernetesBindingsController handles kubernetes bindings for one hook.
type KubernetesBindingsController interface {
	WithKubernetesBindings([]htypes.OnKubernetesEventConfig)
	WithKubeEventsManager(kubeeventsmanager.KubeEventsSource)
	EnableKubernetesBindings() ([]BindingExecutionInfo, error)
	DisableKubernetesBindings()
	UpdateMonitor(monitorId string, kind, apiVersion string) error
	UnlockEvents()
	UnlockEventsFor(monitorID string)
	CanHandleEvent(kubeEvent kemtypes.KubeEvent) bool
	HandleEvent(ctx context.Context, kubeEvent kemtypes.KubeEvent) BindingExecutionInfo
	BindingNames() []string

	SnapshotsFrom(bindingNames ...string) map[string][]kemtypes.ObjectAndFilterResult
	SnapshotsFor(bindingName string) []kemtypes.ObjectAndFilterResult
	Snapshots() map[string][]kemtypes.ObjectAndFilterResult
	SnapshotsInfo() []string
	SnapshotsDump() map[string]interface{}
}

// kubernetesHooksController is a main implementation of KubernetesHooksController
type kubernetesBindingsController struct {
	// bindings configurations
	KubernetesBindings []htypes.OnKubernetesEventConfig

	// dependencies
	kubeEventsManager kubeeventsmanager.KubeEventsSource
	// optional, only for the binding_monitor_missing_total counter
	metricStorage metricsstorage.Storage

	logger *log.Logger

	l        sync.RWMutex
	deferred map[string]bool
	// All hooks with 'kubernetes' bindings
	BindingMonitorLinks map[string]*KubernetesBindingToMonitorLink
}

// kubernetesHooksController should implement the KubernetesHooksController
var _ KubernetesBindingsController = (*kubernetesBindingsController)(nil)

// NewKubernetesBindingsController returns an implementation of KubernetesBindingsController
var NewKubernetesBindingsController = func(logger *log.Logger) *kubernetesBindingsController {
	return &kubernetesBindingsController{
		BindingMonitorLinks: make(map[string]*KubernetesBindingToMonitorLink),
		logger:              logger,
	}
}

func (c *kubernetesBindingsController) WithKubernetesBindings(bindings []htypes.OnKubernetesEventConfig) {
	c.KubernetesBindings = bindings
}

func (c *kubernetesBindingsController) WithKubeEventsManager(kubeEventsManager kubeeventsmanager.KubeEventsSource) {
	c.kubeEventsManager = kubeEventsManager
}

// WithMetricStorage sets an optional storage for the binding_monitor_missing_total
// counter. Without it the missing-monitor state is still logged, just not counted.
func (c *kubernetesBindingsController) WithMetricStorage(mstor metricsstorage.Storage) {
	c.metricStorage = mstor
}

// EnableKubernetesBindings adds a monitor for each 'kubernetes' binding. This method
// returns an array of BindingExecutionInfo to help construct initial tasks to run hooks.
// Informers in each monitor are started immediately to keep up the "fresh" state of object caches.
//
// The method is idempotent and self-healing: per-binding monitor creation is guarded so a
// second call does not create duplicate monitors, and a binding whose link exists but whose
// monitor is missing (e.g. a monitor stopped out of band by DisableKubernetesBindings racing
// with this call) is repaired by re-adding and re-starting the monitor. A Synchronization
// BindingExecutionInfo is always returned for every binding, so a repeat call after a partial
// failure never silently drops the Synchronization run that populates hook snapshots.
func (c *kubernetesBindingsController) EnableKubernetesBindings() ([]BindingExecutionInfo, error) {
	res := make([]BindingExecutionInfo, 0)

	for _, config := range c.KubernetesBindings {
		synchronizationInfo, err := c.enableBinding(context.Background(), config)
		if err != nil {
			return nil, err
		}
		res = append(res, synchronizationInfo)
	}

	return res, nil
}

func (c *kubernetesBindingsController) enableBinding(ctx context.Context, config htypes.OnKubernetesEventConfig) (BindingExecutionInfo, error) {
	monitorID := config.Monitor.Metadata.MonitorId

	_, linked := c.getBindingMonitorLinksById(monitorID)
	// Add the monitor when there is no link yet, or when the link exists but the
	// monitor is gone — the latter is the state a Disable/Enable race leaves behind
	// and, without repair here, every later snapshot read for this binding returns
	// empty while the hook still "succeeds".
	if !linked || !c.kubeEventsManager.HasMonitor(monitorID) {
		if err := c.kubeEventsManager.AddMonitor(config.Monitor); err != nil {
			return BindingExecutionInfo{}, fmt.Errorf("run monitor: %w", err)
		}
		c.setBindingMonitorLinks(monitorID, &KubernetesBindingToMonitorLink{
			MonitorId:     monitorID,
			BindingConfig: config,
		})
		// Start monitor's informers to fill the cache.
		c.kubeEventsManager.StartMonitor(monitorID)
	}

	return c.HandleEvent(ctx, kemtypes.KubeEvent{
		MonitorId: monitorID,
		Type:      kemtypes.TypeSynchronization,
	}), nil
}

// EnableKubernetesBinding starts one configured monitor and returns only its synchronization.
// A missing kind keeps its named snapshot empty until the caller retries this binding.
// The owner serializes enables and teardown, as for EnableKubernetesBindings.
func (hc *HookController) EnableKubernetesBinding(ctx context.Context, monitorID string) (BindingExecutionInfo, error) {
	c, ok := hc.KubernetesController.(*kubernetesBindingsController)
	if !ok {
		return BindingExecutionInfo{}, fmt.Errorf("no standard Kubernetes controller for monitor %q", monitorID)
	}
	for _, config := range c.KubernetesBindings {
		if config.Monitor.Metadata.MonitorId != monitorID {
			continue
		}
		var info BindingExecutionInfo
		var err error
		m := config.Monitor
		if m.Kind != "" && m.NamespaceSelector != nil && m.NamespaceSelector.LabelSelector != nil {
			if source, ok := c.kubeEventsManager.(interface {
				CheckResource(*kubeeventsmanager.MonitorConfig) error
			}); ok {
				err = source.CheckResource(m)
			}
		}
		if err == nil {
			info, err = c.enableBinding(ctx, config)
		}
		if errors.Is(err, kubeeventsmanager.ErrKindNotFound) {
			c.l.Lock()
			if c.deferred == nil {
				c.deferred = make(map[string]bool)
			}
			c.deferred[monitorID] = true
			c.l.Unlock()
		}
		return info, err
	}
	return BindingExecutionInfo{}, fmt.Errorf("unknown monitor %q", monitorID)
}

// AllKubernetesBindingsDeferred reports whether every configured type is missing.
// Hooks without Kubernetes bindings and monitors with empty caches remain runnable.
func (hc *HookController) AllKubernetesBindingsDeferred() bool {
	c, ok := hc.KubernetesController.(*kubernetesBindingsController)
	if !ok {
		return false
	}
	c.l.RLock()
	defer c.l.RUnlock()
	return len(c.deferred) > 0 && len(c.deferred) == len(c.KubernetesBindings)
}

func (c *kubernetesBindingsController) UpdateMonitor(monitorId string, kind, apiVersion string) error {
	// Find binding for monitorId
	link, ok := c.getBindingMonitorLinksById(monitorId)
	if !ok {
		return nil
	}

	bindingName := link.BindingConfig.BindingName
	// Stop and remove previous monitor instance.
	err := c.kubeEventsManager.StopMonitor(monitorId)
	if err != nil {
		return fmt.Errorf("stop monitor for binding '%s': %v", bindingName, err)
	}

	// Update monitor config if kind or apiVersion are changed.
	if link.BindingConfig.Monitor.Kind != kind || link.BindingConfig.Monitor.ApiVersion != apiVersion {
		link.BindingConfig.Monitor.Kind = kind
		link.BindingConfig.Monitor.ApiVersion = apiVersion
		link.BindingConfig.Monitor.Metadata.MetricLabels["kind"] = kind
	}

	// Recreate monitor with new kind.
	err = c.kubeEventsManager.AddMonitor(link.BindingConfig.Monitor)
	if err != nil {
		return fmt.Errorf("recreate monitor for binding '%s': %v", bindingName, err)
	}

	utils.EnrichLoggerWithLabels(c.logger, link.BindingConfig.Monitor.Metadata.LogLabels).
		Info("Monitor is recreated",
			slog.String(pkg.LogKeyBindingName, link.BindingConfig.BindingName),
			slog.String(pkg.LogKeyKind, link.BindingConfig.Monitor.Kind),
			slog.String(pkg.LogKeyAPIVersion, link.BindingConfig.Monitor.ApiVersion))

	// Synchronization has no meaning for UpdateMonitor. Just emit Added event to handle objects of
	// a new kind.
	kubeEvent := kemtypes.KubeEvent{
		MonitorId:   monitorId,
		Type:        kemtypes.TypeEvent,
		WatchEvents: []kemtypes.WatchEventType{kemtypes.WatchEventAdded},
		Objects:     nil,
	}
	c.kubeEventsManager.Ch() <- kubeEvent

	// Start monitor and allow emitting kubernetes events immediately.
	c.kubeEventsManager.StartMonitor(monitorId)
	c.UnlockEventsFor(monitorId)

	return nil
}

// UnlockEvents turns on eventCb for all monitors to emit events after Synchronization.
func (c *kubernetesBindingsController) UnlockEvents() {
	c.iterateBindingMonitorLinks(func(monitorID string) bool {
		m := c.kubeEventsManager.GetMonitor(monitorID)
		m.EnableKubeEventCb()
		return false
	})
}

// UnlockEventsFor turns on eventCb for matched monitor to emit events after Synchronization.
func (c *kubernetesBindingsController) UnlockEventsFor(monitorID string) {
	m := c.kubeEventsManager.GetMonitor(monitorID)
	if m == nil {
		log.Warn("monitor was not found", slog.String(pkg.LogKeyMonitorID, monitorID))
		return
	}
	m.EnableKubeEventCb()
}

func (c *kubernetesBindingsController) DisableKubernetesBindings() {
	c.l.Lock()
	ids := make([]string, 0, len(c.BindingMonitorLinks))
	for id := range c.BindingMonitorLinks {
		ids = append(ids, id)
	}
	c.deferred = nil
	c.BindingMonitorLinks = make(map[string]*KubernetesBindingToMonitorLink)
	c.l.Unlock()

	for _, id := range ids {
		_ = c.kubeEventsManager.StopMonitor(id)
	}
}

func (c *kubernetesBindingsController) CanHandleEvent(kubeEvent kemtypes.KubeEvent) bool {
	var canHandleEvent bool

	c.iterateBindingMonitorLinks(func(monitorID string) bool {
		if monitorID == kubeEvent.MonitorId {
			canHandleEvent = true
			return true
		}
		return false
	})

	return canHandleEvent
}

func (c *kubernetesBindingsController) iterateBindingMonitorLinks(doFn func(monitorID string) bool) {
	c.l.RLock()
	for monitorID := range c.BindingMonitorLinks {
		if exit := doFn(monitorID); exit {
			break
		}
	}
	c.l.RUnlock()
}

func (c *kubernetesBindingsController) getBindingMonitorLinksById(monitorId string) (*KubernetesBindingToMonitorLink, bool) {
	c.l.RLock()
	link, found := c.BindingMonitorLinks[monitorId]
	c.l.RUnlock()
	return link, found
}

func (c *kubernetesBindingsController) setBindingMonitorLinks(monitorId string, link *KubernetesBindingToMonitorLink) {
	c.l.Lock()
	delete(c.deferred, monitorId)
	c.BindingMonitorLinks[monitorId] = link
	c.l.Unlock()
}

// HandleEvent receives event from KubeEventManager and returns a BindingExecutionInfo
// to help create a new task to run a hook.
func (c *kubernetesBindingsController) HandleEvent(_ context.Context, kubeEvent kemtypes.KubeEvent) BindingExecutionInfo {
	link, hasKey := c.getBindingMonitorLinksById(kubeEvent.MonitorId)
	if !hasKey {
		log.Error("Possible bug!!! Unknown kube event: no such monitor id registered", slog.String(pkg.LogKeyMonitorID, kubeEvent.MonitorId))
		return BindingExecutionInfo{
			BindingContext: []bctx.BindingContext{},
			AllowFailure:   false,
		}
	}

	bindingContext := ConvertKubeEventToBindingContext(kubeEvent, link)

	bInfo := BindingExecutionInfo{
		BindingContext:    bindingContext,
		IncludeSnapshots:  link.BindingConfig.IncludeSnapshotsFrom,
		AllowFailure:      link.BindingConfig.AllowFailure,
		QueueName:         link.BindingConfig.Queue,
		Binding:           link.BindingConfig.BindingName,
		Group:             link.BindingConfig.Group,
		KubernetesBinding: link.BindingConfig,
	}
	return bInfo
}

func (c *kubernetesBindingsController) BindingNames() []string {
	names := make([]string, 0, len(c.KubernetesBindings))
	for _, binding := range c.KubernetesBindings {
		names = append(names, binding.BindingName)
	}
	return names
}

// SnapshotsFor returns snapshot for single onKubernetes binding.
// It finds a monitorId for a binding name and returns an array of objects.
func (c *kubernetesBindingsController) SnapshotsFor(bindingName string) []kemtypes.ObjectAndFilterResult {
	for _, binding := range c.KubernetesBindings {
		if bindingName == binding.BindingName {
			monitorID := binding.Monitor.Metadata.MonitorId
			c.l.RLock()
			waiting := c.deferred[monitorID]
			c.l.RUnlock()
			if waiting {
				return []kemtypes.ObjectAndFilterResult{}
			}
			if c.kubeEventsManager.HasMonitor(monitorID) {
				return c.kubeEventsManager.GetMonitor(monitorID).Snapshot()
			}

			// A configured binding without a live monitor yields an empty snapshot while the
			// hook still runs successfully — this is exactly how a lost/never-started monitor
			// silently feeds empty values into a hook. Make it observable instead of silent;
			// EnableKubernetesBindings repairs the state on the next module run.
			c.logger.Error("no monitor for configured kubernetes binding, snapshot is empty",
				slog.String(pkg.LogKeyBinding, bindingName),
				slog.String(pkg.LogKeyMonitorID, monitorID))
			if c.metricStorage != nil {
				c.metricStorage.CounterAdd(metrics.BindingMonitorMissingTotal, 1.0,
					map[string]string{pkg.MetricKeyBinding: bindingName})
			}
			return nil
		}
	}

	return nil
}

// SnapshotsFrom returns snapshot for several binding names.
// It finds a monitorId for each binding name and get its Snapshot,
// then returns a map of object arrays for each binding name.
func (c *kubernetesBindingsController) SnapshotsFrom(bindingNames ...string) map[string][]kemtypes.ObjectAndFilterResult {
	res := map[string][]kemtypes.ObjectAndFilterResult{}

	for _, bindingName := range bindingNames {
		// Initialize all keys with empty arrays.
		res[bindingName] = make([]kemtypes.ObjectAndFilterResult, 0)

		snapshot := c.SnapshotsFor(bindingName)
		if snapshot != nil {
			res[bindingName] = snapshot
		}
	}

	return res
}

func (c *kubernetesBindingsController) Snapshots() map[string][]kemtypes.ObjectAndFilterResult {
	return c.SnapshotsFrom(c.BindingNames()...)
}

func (c *kubernetesBindingsController) SnapshotsInfo() []string {
	infos := make([]string, 0)
	for _, binding := range c.KubernetesBindings {
		monitorID := binding.Monitor.Metadata.MonitorId
		if c.kubeEventsManager.HasMonitor(monitorID) {
			total, last := c.kubeEventsManager.GetMonitor(monitorID).SnapshotOperations()

			info := fmt.Sprintf("%s: size=%d, operations since last execution: add=%d, mod=%d, del=%d, clear=%d, operations since start: add=%d, mod=%d, del=%d",
				binding.BindingName,
				total.Count,
				last.Added,
				last.Modified,
				last.Deleted,
				last.Cleaned,
				total.Added,
				total.Modified,
				total.Deleted,
			)
			infos = append(infos, info)
		}
	}

	return infos
}

func (c *kubernetesBindingsController) SnapshotsDump() map[string]interface{} {
	dumps := make(map[string]interface{})
	for _, binding := range c.KubernetesBindings {
		monitorID := binding.Monitor.Metadata.MonitorId
		if c.kubeEventsManager.HasMonitor(monitorID) {
			total, last := c.kubeEventsManager.GetMonitor(monitorID).SnapshotOperations()
			dumps[binding.BindingName] = map[string]interface{}{
				"snapshot": c.kubeEventsManager.GetMonitor(monitorID).Snapshot(),
				"operations": map[string]interface{}{
					"sinceStart":         total,
					"sinceLastExecution": last,
				},
			}
		}
	}

	return dumps
}

func ConvertKubeEventToBindingContext(kubeEvent kemtypes.KubeEvent, link *KubernetesBindingToMonitorLink) []bctx.BindingContext {
	bindingContexts := make([]bctx.BindingContext, 0)

	switch kubeEvent.Type {
	case kemtypes.TypeSynchronization:
		bc := bctx.BindingContext{
			Binding: link.BindingConfig.BindingName,
			Type:    kubeEvent.Type,
			Objects: kubeEvent.Objects,
		}
		bc.Metadata.JqFilter = link.BindingConfig.Monitor.JqFilter
		bc.Metadata.BindingType = htypes.OnKubernetesEvent
		bc.Metadata.IncludeSnapshots = link.BindingConfig.IncludeSnapshotsFrom
		bc.Metadata.Group = link.BindingConfig.Group

		bindingContexts = append(bindingContexts, bc)

	case kemtypes.TypeEvent:
		for _, kEvent := range kubeEvent.WatchEvents {
			bc := bctx.BindingContext{
				Binding:    link.BindingConfig.BindingName,
				Type:       kubeEvent.Type,
				WatchEvent: kEvent,
				Objects:    kubeEvent.Objects,
			}
			bc.Metadata.JqFilter = link.BindingConfig.Monitor.JqFilter
			bc.Metadata.BindingType = htypes.OnKubernetesEvent
			bc.Metadata.IncludeSnapshots = link.BindingConfig.IncludeSnapshotsFrom
			bc.Metadata.Group = link.BindingConfig.Group

			bindingContexts = append(bindingContexts, bc)
		}
	}

	return bindingContexts
}
