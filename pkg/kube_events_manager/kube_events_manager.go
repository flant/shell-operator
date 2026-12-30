package kubeeventsmanager

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/trace"
	"sync"

	"github.com/deckhouse/deckhouse/pkg/log"
	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"
	"k8s.io/client-go/tools/cache"

	klient "github.com/flant/kube-client/client"
	"github.com/flant/shell-operator/pkg"
	kemtypes "github.com/flant/shell-operator/pkg/kube_events_manager/types"
)

// MonitorRegistry manages the lifecycle of kubernetes monitors.
type MonitorRegistry interface {
	AddMonitor(monitorConfig *MonitorConfig) error
	HasMonitor(monitorID string) bool
	GetMonitor(monitorID string) Monitor
	StartMonitor(monitorID string)
	StopMonitor(monitorID string) error
}

// KubeEventEmitter emits kubernetes events.
// ManagerEventsHandler only needs this subset of KubeEventsManager.
type KubeEventEmitter interface {
	Ch() chan kemtypes.KubeEvent
}

// KubeEventsSource is the subset of KubeEventsManager consumed by
// KubernetesBindingsController: it provides monitor CRUD and the event channel
// needed to inject synthetic events during UpdateMonitor.
type KubeEventsSource interface {
	MonitorRegistry
	KubeEventEmitter
}

type KubeEventsManager interface {
	KubeEventsSource
	WithMetricStorage(mstor metricsstorage.Storage)
	MetricStorage() metricsstorage.Storage
	Stop()
	Wait()
}

// kubeEventsManager is a main implementation of KubeEventsManager.
type kubeEventsManager struct {
	// channel to emit KubeEvent objects
	KubeEventCh chan kemtypes.KubeEvent

	KubeClient *klient.Client

	ctx           context.Context
	cancel        context.CancelFunc
	metricStorage metricsstorage.Storage

	factoryStore *FactoryStore

	m        sync.RWMutex
	Monitors map[string]Monitor

	logger *log.Logger
}

// kubeEventsManager should implement KubeEventsManager.
var _ KubeEventsManager = (*kubeEventsManager)(nil)

// NewKubeEventsManager returns an implementation of KubeEventsManager.
func NewKubeEventsManager(ctx context.Context, client *klient.Client, logger *log.Logger) *kubeEventsManager {
	cctx, cancel := context.WithCancel(ctx)
	em := &kubeEventsManager{
		ctx:          cctx,
		cancel:       cancel,
		KubeClient:   client,
		factoryStore: NewFactoryStore(cctx),
		m:            sync.RWMutex{},
		Monitors:     make(map[string]Monitor),
		KubeEventCh:  make(chan kemtypes.KubeEvent, 1),
		logger:       logger,
	}
	return em
}

func (mgr *kubeEventsManager) WithMetricStorage(mstor metricsstorage.Storage) {
	mgr.metricStorage = mstor
	mgr.factoryStore.WithMetricStorage(mstor)
}

// WithObjectTransform sets a function applied to every object before the
// informers cache it and the hooks filter it. Call it before adding monitors.
func (mgr *kubeEventsManager) WithObjectTransform(fn cache.TransformFunc) {
	mgr.factoryStore.WithTransform(fn)
}

// CheckResource also covers bindings with a namespace label selector.
// They may have no matching namespaces and thus never start a resource informer.
func (mgr *kubeEventsManager) CheckResource(cfg *MonitorConfig) error {
	_, err := discoverResource(mgr.KubeClient, cfg)
	return err
}

// AddMonitor creates a monitor with informers and return a KubeEvent with existing objects.
// TODO cleanup informers in case of error
// TODO use Context to stop informers
func (mgr *kubeEventsManager) AddMonitor(monitorConfig *MonitorConfig) error {
	mgr.logger.Debug("add kubernetes monitor", slog.String(pkg.LogKeyConfig, fmt.Sprintf("%+v", monitorConfig)))

	// Ensure MonitorConfig.Logger is set: resource_informer and
	// namespace_informer access this field directly for error-path
	// logging.  Propagate here (rather than inside NewMonitor) so that
	// NewMonitor does not silently mutate a caller-owned struct.
	if monitorConfig.Logger == nil {
		monitorConfig.Logger = mgr.logger.Named("monitor")
	}

	mon := NewMonitor(
		mgr.ctx,
		mgr.KubeClient,
		mgr.metricStorage,
		mgr.factoryStore,
		monitorConfig,
		func(ev kemtypes.KubeEvent) {
			defer trace.StartRegion(context.Background(), "EmitKubeEvent").End()
			mgr.KubeEventCh <- ev
		},
		mgr.logger.Named("monitor"),
	)

	if err := mon.CreateInformers(); err != nil {
		return err
	}

	mgr.m.Lock()
	mgr.Monitors[monitorConfig.Metadata.MonitorId] = mon
	mgr.m.Unlock()

	return nil
}

// HasMonitor returns true if there is a monitor with monitorID.
func (mgr *kubeEventsManager) HasMonitor(monitorID string) bool {
	mgr.m.RLock()
	_, has := mgr.Monitors[monitorID]
	mgr.m.RUnlock()
	return has
}

// GetMonitor returns monitor by its ID.
func (mgr *kubeEventsManager) GetMonitor(monitorID string) Monitor {
	mgr.m.RLock()
	defer mgr.m.RUnlock()
	return mgr.Monitors[monitorID]
}

// StartMonitor starts all informers for the monitor.
func (mgr *kubeEventsManager) StartMonitor(monitorID string) {
	mgr.m.RLock()
	monitor := mgr.Monitors[monitorID]
	mgr.m.RUnlock()
	monitor.Start(mgr.ctx)
}

// StopMonitor stops monitor and removes it from the index.
func (mgr *kubeEventsManager) StopMonitor(monitorID string) error {
	mgr.m.RLock()
	monitor, ok := mgr.Monitors[monitorID]
	mgr.m.RUnlock()
	if ok {
		monitor.Stop()
		mgr.m.Lock()
		delete(mgr.Monitors, monitorID)
		mgr.m.Unlock()
	}
	return nil
}

// Ch returns a channel to receive KubeEvent objects.
func (mgr *kubeEventsManager) Ch() chan kemtypes.KubeEvent {
	return mgr.KubeEventCh
}

// Synced reports whether all monitors have handled every watch event emitted so far.
// It lists objects on each call and is meant for the fake cluster in tests,
// so it is not a part of the KubeEventsManager interface.
func (mgr *kubeEventsManager) Synced(ctx context.Context) bool {
	mgr.m.RLock()
	defer mgr.m.RUnlock()
	for _, mon := range mgr.Monitors {
		if m, ok := mon.(*monitor); ok && !m.synced(ctx) {
			return false
		}
	}
	return true
}

// Stop the kube events manager and all the informers inside monitors.
func (mgr *kubeEventsManager) Stop() {
	mgr.cancel()
}

func (mgr *kubeEventsManager) Wait() {
	mgr.m.RLock()
	monitors := make([]Monitor, 0, len(mgr.Monitors))
	for _, mon := range mgr.Monitors {
		monitors = append(monitors, mon)
	}
	mgr.m.RUnlock()
	for _, mon := range monitors {
		mon.Wait()
	}
}

func (mgr *kubeEventsManager) MetricStorage() metricsstorage.Storage {
	return mgr.metricStorage
}
