/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tenancy

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
	storagev1listers "k8s.io/client-go/listers/storage/v1"
	"k8s.io/client-go/tools/cache"
)

const (
	DriverName             = "filestore.csi.storage.gke.io"
	PVVolumeHandleIndex    = "pv.spec.csi.volumeHandle"
	TenancyLabelPrefix     = "tenancy.gke.io/"
	ProviderConfigLabelKey = "tenancy.gke.io/provider-config"
	AccessLevelLabelKey    = "tenancy.gke.io/access-level"
	AccessLevelSupervisor  = "supervisor"
	AccessLevelTenant      = "tenant"
	TenantLabelKey         = "tenancy.gke.io/tenant"
	ProjectLabelKey        = "tenancy.gke.io/project"
	TenantUIDLabelKey      = "tenancy.gke.io/tenant-uid"
)

var (
	// ErrAmbiguousVolumeHandle indicates multiple PVs share one volumeHandle across
	// conflicting tenancy identities.
	ErrAmbiguousVolumeHandle = errors.New("ambiguous volumeHandle shared across conflicting tenancy identities")
	// ErrInformerNotSynced indicates a cache lookup was attempted before initial
	// informer sync completed or after shutdown.
	ErrInformerNotSynced = errors.New("shared multi-tenant informer cache is not synced")
)

var preservedAnnotationPrefixes = []string{
	TenancyLabelPrefix, "volume.kubernetes.io/", "volume.beta.kubernetes.io/",
	"pv.kubernetes.io/", "storageclass.kubernetes.io/", "storageclass.beta.kubernetes.io/",
	"csi.volume.kubernetes.io/", "csi.storage.k8s.io/", "storage.gke.io/",
	"topology.gke.io/", "beta.kubernetes.io/", "cloud.google.com/",
}

func stripLargeMetadata(obj any) (any, error) {
	if _, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		return obj, nil
	}
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return obj, nil
	}
	accessor.SetManagedFields(nil)
	anns := accessor.GetAnnotations()
	if len(anns) == 0 {
		return obj, nil
	}
	var kept map[string]string
	for k, v := range anns {
		for _, prefix := range preservedAnnotationPrefixes {
			if strings.HasPrefix(k, prefix) {
				if kept == nil {
					kept = make(map[string]string)
				}
				kept[k] = v
				break
			}
		}
	}
	accessor.SetAnnotations(kept)
	return obj, nil
}

func pvVolumeHandleIndexFunc(obj any) ([]string, error) {
	pv, ok := obj.(*corev1.PersistentVolume)
	if !ok {
		return nil, fmt.Errorf("expected *corev1.PersistentVolume, got %T", obj)
	}
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != DriverName || pv.Spec.CSI.VolumeHandle == "" {
		return nil, nil
	}
	return []string{pv.Spec.CSI.VolumeHandle}, nil
}

// SharedInformers holds process-wide read-only Kubernetes informers shared
// across multi-tenant routing and controllers.
type SharedInformers struct {
	kubeClient           kubernetes.Interface
	factory              informers.SharedInformerFactory
	pvcInformer          cache.SharedIndexInformer
	pvcLister            corev1listers.PersistentVolumeClaimLister
	pvInformer           cache.SharedIndexInformer
	storageClassInformer cache.SharedIndexInformer
	storageClassLister   storagev1listers.StorageClassLister
	namespaceInformer    cache.SharedIndexInformer
	namespaceLister      corev1listers.NamespaceLister

	mu           sync.Mutex
	started      bool
	stopped      bool
	stopCh       chan struct{}
	unregister   func() bool
	cancelSync   context.CancelFunc
	shutdownOnce sync.Once
}

// NewSharedInformers constructs Namespace, PVC, StorageClass, and PV informers
// with metadata stripping and a Filestore-filtered PV volumeHandle index.
// Passing resyncPeriod <= 0 disables periodic resync (these informers have no
// event handlers).
func NewSharedInformers(kubeClient kubernetes.Interface, resyncPeriod time.Duration) (*SharedInformers, error) {
	if kubeClient == nil {
		return nil, fmt.Errorf("kubeClient must not be nil")
	}
	if resyncPeriod < 0 {
		resyncPeriod = 0
	}
	factory := informers.NewSharedInformerFactoryWithOptions(kubeClient, resyncPeriod, informers.WithTransform(stripLargeMetadata))
	pvcInf := factory.Core().V1().PersistentVolumeClaims()
	pvInf := factory.Core().V1().PersistentVolumes()
	scInf := factory.Storage().V1().StorageClasses()
	nsInf := factory.Core().V1().Namespaces()
	if err := pvInf.Informer().AddIndexers(cache.Indexers{PVVolumeHandleIndex: pvVolumeHandleIndexFunc}); err != nil {
		return nil, fmt.Errorf("registering %s indexer on PV informer: %w", PVVolumeHandleIndex, err)
	}
	return &SharedInformers{
		kubeClient: kubeClient, factory: factory, pvcInformer: pvcInf.Informer(), pvcLister: pvcInf.Lister(),
		pvInformer:           pvInf.Informer(),
		storageClassInformer: scInf.Informer(), storageClassLister: scInf.Lister(),
		namespaceInformer: nsInf.Informer(), namespaceLister: nsInf.Lister(),
		stopCh: make(chan struct{}),
	}, nil
}

func (s *SharedInformers) stopLocked() {
	if s.stopped {
		return
	}
	s.stopped = true
	if s.unregister != nil {
		s.unregister()
		s.unregister = nil
	}
	if s.cancelSync != nil {
		s.cancelSync()
		s.cancelSync = nil
	}
	close(s.stopCh)
}

func (s *SharedInformers) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func (s *SharedInformers) unsyncedInformers() []string {
	var unsynced []string
	if !s.pvcInformer.HasSynced() {
		unsynced = append(unsynced, "pvc")
	}
	if !s.pvInformer.HasSynced() {
		unsynced = append(unsynced, "pv")
	}
	if !s.storageClassInformer.HasSynced() {
		unsynced = append(unsynced, "storageclass")
	}
	if !s.namespaceInformer.HasSynced() {
		unsynced = append(unsynced, "namespace")
	}
	return unsynced
}

// Start runs shared informers until runCtx cancels or Shutdown is called, and
// waits for initial cache sync. Start is single-use and rejects concurrent or
// repeated calls.
func (s *SharedInformers) Start(runCtx, syncCtx context.Context) error {
	if runCtx == nil {
		runCtx = context.Background()
	}
	if syncCtx == nil {
		syncCtx = runCtx
	}

	s.mu.Lock()
	if s.started || s.stopped {
		s.mu.Unlock()
		return fmt.Errorf("shared multi-tenant informers already started or stopped")
	}
	if err := runCtx.Err(); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("waiting for shared multi-tenant informer caches to sync: %w", err)
	}
	if err := syncCtx.Err(); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("waiting for shared multi-tenant informer caches to sync: %w", err)
	}
	waitCtx, waitCancel := context.WithCancel(syncCtx)
	s.started = true
	s.cancelSync = waitCancel
	s.unregister = context.AfterFunc(runCtx, func() {
		s.mu.Lock()
		s.stopLocked()
		s.mu.Unlock()
	})
	s.factory.Start(s.stopCh)
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.cancelSync = nil
		s.mu.Unlock()
		waitCancel()
	}()

	if !cache.WaitForCacheSync(waitCtx.Done(), s.pvcInformer.HasSynced, s.pvInformer.HasSynced, s.storageClassInformer.HasSynced, s.namespaceInformer.HasSynced) {
		unsynced := s.unsyncedInformers()
		s.Shutdown()
		cause := waitCtx.Err()
		if runCtx.Err() != nil {
			cause = runCtx.Err()
		}
		if len(unsynced) > 0 {
			return fmt.Errorf("waiting for shared multi-tenant informer caches to sync (unsynced: %s): %w", strings.Join(unsynced, ", "), cause)
		}
		return fmt.Errorf("waiting for shared multi-tenant informer caches to sync: %w", cause)
	}
	if s.isStopped() || runCtx.Err() != nil {
		s.Shutdown()
		cause := runCtx.Err()
		if cause == nil {
			cause = context.Canceled
		}
		return fmt.Errorf("shared multi-tenant informers stopped during startup: %w", cause)
	}
	return nil
}

// Shutdown stops all shared informers and waits for their goroutines to exit.
func (s *SharedInformers) Shutdown() {
	s.mu.Lock()
	s.stopLocked()
	started := s.started
	s.mu.Unlock()
	if started {
		s.shutdownOnce.Do(s.factory.Shutdown)
	}
}

func (s *SharedInformers) HasSynced() bool {
	if s.isStopped() {
		return false
	}
	return s.pvcInformer.HasSynced() && s.pvInformer.HasSynced() && s.storageClassInformer.HasSynced() && s.namespaceInformer.HasSynced()
}

// NamespaceLister returns the cached Namespace lister. Callers must gate reads
// on HasSynced() (listers continue serving stale objects before initial sync
// and after Shutdown), must DeepCopy objects before mutating, and receive
// objects with managedFields and annotations outside preservedAnnotationPrefixes
// stripped.
func (s *SharedInformers) NamespaceLister() corev1listers.NamespaceLister { return s.namespaceLister }

// PVCLister returns the cached PersistentVolumeClaim lister. Callers must gate
// reads on HasSynced(), must DeepCopy objects before mutating, and receive
// objects with managedFields and annotations outside preservedAnnotationPrefixes
// stripped.
func (s *SharedInformers) PVCLister() corev1listers.PersistentVolumeClaimLister { return s.pvcLister }

// StorageClassLister returns the cached StorageClass lister. Callers must gate
// reads on HasSynced(), must DeepCopy objects before mutating, and receive
// objects with managedFields and annotations outside preservedAnnotationPrefixes
// stripped.
func (s *SharedInformers) StorageClassLister() storagev1listers.StorageClassLister {
	return s.storageClassLister
}

// GetNamespaceLive fetches a Namespace directly from the API server (unstripped,
// unlike NamespaceLister which strips managed fields and non-essential annotations).
func (s *SharedInformers) GetNamespaceLive(ctx context.Context, name string) (*corev1.Namespace, error) {
	if name == "" {
		return nil, fmt.Errorf("namespace name must not be empty")
	}
	return s.kubeClient.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
}

// GetPVCLive fetches a PVC directly from the API server (unstripped, unlike
// PVCLister which strips managed fields and non-essential annotations).
func (s *SharedInformers) GetPVCLive(ctx context.Context, namespace, name string) (*corev1.PersistentVolumeClaim, error) {
	if namespace == "" || name == "" {
		return nil, fmt.Errorf("PVC namespace and name must not be empty")
	}
	return s.kubeClient.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
}

// GetStorageClassLive fetches a StorageClass directly from the API server
// (unstripped, unlike StorageClassLister which strips managed fields and
// non-essential annotations).
func (s *SharedInformers) GetStorageClassLive(ctx context.Context, name string) (*storagev1.StorageClass, error) {
	if name == "" {
		return nil, fmt.Errorf("storageClass name must not be empty")
	}
	return s.kubeClient.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
}

func equalTenancyLabels(a, b map[string]string) bool {
	countA := 0
	for k, va := range a {
		if !strings.HasPrefix(k, TenancyLabelPrefix) {
			continue
		}
		countA++
		vb, ok := b[k]
		if !ok || vb != va {
			return false
		}
	}
	countB := 0
	for k := range b {
		if strings.HasPrefix(k, TenancyLabelPrefix) {
			countB++
		}
	}
	return countA == countB
}

func (s *SharedInformers) getPVsByVolumeHandle(volumeHandle string) ([]*corev1.PersistentVolume, error) {
	if volumeHandle == "" {
		return nil, fmt.Errorf("volumeHandle must not be empty")
	}
	objs, err := s.pvInformer.GetIndexer().ByIndex(PVVolumeHandleIndex, volumeHandle)
	if err != nil {
		return nil, err
	}
	pvs := make([]*corev1.PersistentVolume, 0, len(objs))
	for _, obj := range objs {
		pv, ok := obj.(*corev1.PersistentVolume)
		if !ok {
			return nil, fmt.Errorf("unexpected object type %T in %s index", obj, PVVolumeHandleIndex)
		}
		pvs = append(pvs, pv)
	}
	sort.Slice(pvs, func(i, j int) bool { return pvs[i].Name < pvs[j].Name })
	return pvs, nil
}

// GetPVByVolumeHandle returns the cached Filestore PersistentVolume matching
// volumeHandle. The returned object comes directly from the shared informer
// cache and must be DeepCopy'd before mutation.
//
// Returns ErrInformerNotSynced if the PV informer is unsynced or shut down,
// apierrors.IsNotFound if no matching Filestore PV exists, or
// ErrAmbiguousVolumeHandle if multiple PVs share the handle with conflicting
// tenancy.gke.io/* labels.
func (s *SharedInformers) GetPVByVolumeHandle(volumeHandle string) (*corev1.PersistentVolume, error) {
	if s.isStopped() || !s.pvInformer.HasSynced() {
		return nil, ErrInformerNotSynced
	}
	pvs, err := s.getPVsByVolumeHandle(volumeHandle)
	if err != nil {
		return nil, err
	}
	if len(pvs) == 0 {
		return nil, apierrors.NewNotFound(corev1.Resource("persistentvolumes"), volumeHandle)
	}
	firstLabels := pvs[0].Labels
	var boundPV *corev1.PersistentVolume
	for _, pv := range pvs {
		if !equalTenancyLabels(pv.Labels, firstLabels) {
			return nil, fmt.Errorf("%w: volumeHandle %q", ErrAmbiguousVolumeHandle, volumeHandle)
		}
		if boundPV == nil && pv.Status.Phase == corev1.VolumeBound {
			boundPV = pv
		}
	}
	if boundPV != nil {
		return boundPV, nil
	}
	return pvs[0], nil
}
