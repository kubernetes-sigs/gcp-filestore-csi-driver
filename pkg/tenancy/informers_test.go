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
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func makePV(name, driver, handle string, labels map[string]string, phase corev1.PersistentVolumePhase) *corev1.PersistentVolume {
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status:     corev1.PersistentVolumeStatus{Phase: phase},
	}
	if driver != "" || handle != "" {
		pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: driver, VolumeHandle: handle}
	}
	return pv
}

func startTestInformers(t *testing.T, objs ...runtime.Object) *SharedInformers {
	t.Helper()
	si, err := NewSharedInformers(fake.NewSimpleClientset(objs...), 0)
	if err != nil {
		t.Fatalf("NewSharedInformers: %v", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		si.Shutdown()
	})
	syncCtx, syncCancel := context.WithTimeout(runCtx, 5*time.Second)
	defer syncCancel()
	if err := si.Start(runCtx, syncCtx); err != nil {
		t.Fatalf("SharedInformers.Start: %v", err)
	}
	return si
}

func TestSharedInformersTransformAndListers(t *testing.T) {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:          "claim-a",
			Namespace:     "ns-a",
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kube-controller-manager"}},
			Annotations: map[string]string{
				"volume.beta.kubernetes.io/storage-class":   "sc-a",
				"kubectl.kubernetes.io/last-applied-config": "huge-payload",
				"tenancy.gke.io/custom":                     "keep",
			},
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns-a"}}
	sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "sc-a"}, Provisioner: DriverName}

	si := startTestInformers(t, pvc, ns, sc)
	if !si.HasSynced() {
		t.Fatal("expected HasSynced() == true")
	}

	gotPVC, err := si.PVCLister().PersistentVolumeClaims("ns-a").Get("claim-a")
	if err != nil {
		t.Fatalf("PVCLister.Get: %v", err)
	}
	if len(gotPVC.ManagedFields) != 0 {
		t.Fatalf("expected ManagedFields stripped; got %d", len(gotPVC.ManagedFields))
	}
	if gotPVC.Annotations["volume.beta.kubernetes.io/storage-class"] != "sc-a" ||
		gotPVC.Annotations["tenancy.gke.io/custom"] != "keep" ||
		gotPVC.Annotations["kubectl.kubernetes.io/last-applied-config"] != "" {
		t.Fatalf("unexpected annotations after stripLargeMetadata: %v", gotPVC.Annotations)
	}
	if _, err := si.NamespaceLister().Get("ns-a"); err != nil {
		t.Fatalf("NamespaceLister.Get: %v", err)
	}
	if _, err := si.StorageClassLister().Get("sc-a"); err != nil {
		t.Fatalf("StorageClassLister.Get: %v", err)
	}

	ctx := context.Background()
	if got, err := si.GetNamespaceLive(ctx, "ns-a"); err != nil || got.Name != "ns-a" {
		t.Fatalf("GetNamespaceLive = (%v, %v); want ns-a", got, err)
	}
	if got, err := si.GetPVCLive(ctx, "ns-a", "claim-a"); err != nil || got.Name != "claim-a" {
		t.Fatalf("GetPVCLive = (%v, %v); want claim-a", got, err)
	}
	if got, err := si.GetStorageClassLive(ctx, "sc-a"); err != nil || got.Name != "sc-a" {
		t.Fatalf("GetStorageClassLive = (%v, %v); want sc-a", got, err)
	}

	if _, err := si.GetNamespaceLive(ctx, ""); err == nil {
		t.Fatal("GetNamespaceLive empty name succeeded; want error")
	}
	if _, err := si.GetPVCLive(ctx, "", "claim-a"); err == nil {
		t.Fatal("GetPVCLive empty namespace succeeded; want error")
	}
	if _, err := si.GetPVCLive(ctx, "ns-a", ""); err == nil {
		t.Fatal("GetPVCLive empty name succeeded; want error")
	}
	if _, err := si.GetStorageClassLive(ctx, ""); err == nil {
		t.Fatal("GetStorageClassLive empty name succeeded; want error")
	}
}

func TestSharedInformersLifecycleAndValidation(t *testing.T) {
	if _, err := NewSharedInformers(nil, 0); err == nil {
		t.Fatal("NewSharedInformers(nil, 0) succeeded; want error")
	}

	si, err := NewSharedInformers(fake.NewSimpleClientset(), 0)
	if err != nil {
		t.Fatalf("NewSharedInformers: %v", err)
	}
	if _, err := si.GetPVByVolumeHandle("handle-a"); !errors.Is(err, ErrInformerNotSynced) || apierrors.IsNotFound(err) {
		t.Fatalf("GetPVByVolumeHandle before Start err = %v; want ErrInformerNotSynced (not NotFound)", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := si.Start(canceledCtx, context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start with canceled runCtx err = %v; want context.Canceled", err)
	}
	if err := si.Start(context.Background(), canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start with canceled syncCtx err = %v; want context.Canceled", err)
	}
	if si.HasSynced() {
		t.Fatal("expected HasSynced() == false after canceled Start")
	}

	// Fail Namespace list (e.g. missing RBAC) so WaitForCacheSync times out mid-sync and runs Shutdown.
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("simulated namespaces list forbidden")
	})
	timeoutSI, err := NewSharedInformers(client, 0)
	if err != nil {
		t.Fatalf("NewSharedInformers: %v", err)
	}
	syncCtx, syncCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer syncCancel()
	startErr := timeoutSI.Start(context.Background(), syncCtx)
	if !errors.Is(startErr, context.DeadlineExceeded) {
		t.Fatalf("Start mid-sync timeout err = %v; want DeadlineExceeded", startErr)
	}
	if !strings.Contains(startErr.Error(), "namespace") {
		t.Fatalf("Start mid-sync timeout err = %q; want unsynced resource 'namespace'", startErr.Error())
	}
	if err := timeoutSI.Start(context.Background(), context.Background()); err == nil {
		t.Fatal("repeated Start after failed sync succeeded; want error")
	}

	// Verify repeated Start rejection and HasSynced/GetPVByVolumeHandle after stop.
	activeSI, err := NewSharedInformers(fake.NewSimpleClientset(), 0)
	if err != nil {
		t.Fatalf("NewSharedInformers: %v", err)
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	if err := activeSI.Start(runCtx, runCtx); err != nil {
		t.Fatalf("activeSI.Start: %v", err)
	}
	if err := activeSI.Start(runCtx, runCtx); err == nil {
		t.Fatal("repeated Start on running SharedInformers succeeded; want error")
	}
	runCancel()
	activeSI.Shutdown()
	if activeSI.HasSynced() {
		t.Fatal("expected HasSynced() == false after Shutdown")
	}
	if _, err := activeSI.GetPVByVolumeHandle("handle-a"); !errors.Is(err, ErrInformerNotSynced) {
		t.Fatalf("GetPVByVolumeHandle after Shutdown err = %v; want ErrInformerNotSynced", err)
	}
}

func TestGetPVByVolumeHandle(t *testing.T) {
	tenantA := map[string]string{
		AccessLevelLabelKey:    AccessLevelTenant,
		ProviderConfigLabelKey: "pc-a",
		TenantLabelKey:         "tenant-a",
		ProjectLabelKey:        "t1001",
		TenantUIDLabelKey:      "uid-a",
	}
	tenantARecreated := map[string]string{
		AccessLevelLabelKey:    AccessLevelTenant,
		ProviderConfigLabelKey: "pc-a",
		TenantLabelKey:         "tenant-a",
		ProjectLabelKey:        "t1001",
		TenantUIDLabelKey:      "uid-a-v2",
	}
	tenantB := map[string]string{
		AccessLevelLabelKey:    AccessLevelTenant,
		ProviderConfigLabelKey: "pc-b",
		TenantLabelKey:         "tenant-b",
		ProjectLabelKey:        "t2002",
		TenantUIDLabelKey:      "uid-b",
	}

	si := startTestInformers(t,
		makePV("pv-other-driver", "pd.csi.storage.gke.io", "modeInstance/us-central1-a/inst/share", tenantA, corev1.VolumeBound),
		// Name Released before Bound lexicographically so Bound preference is exercised.
		makePV("pv-a-released", DriverName, "handle-dup-same", tenantA, corev1.VolumeReleased),
		makePV("pv-z-bound", DriverName, "handle-dup-same", tenantA, corev1.VolumeBound),
		makePV("pv-conflict-a", DriverName, "handle-conflict", tenantA, corev1.VolumeBound),
		makePV("pv-conflict-b", DriverName, "handle-conflict", tenantB, corev1.VolumeReleased),
		makePV("pv-uid-old", DriverName, "handle-uid-conflict", tenantA, corev1.VolumeReleased),
		makePV("pv-uid-new", DriverName, "handle-uid-conflict", tenantARecreated, corev1.VolumeBound),
		makePV("pv-labeled", DriverName, "handle-unlabeled-conflict", tenantA, corev1.VolumeBound),
		makePV("pv-unlabeled", DriverName, "handle-unlabeled-conflict", nil, corev1.VolumeReleased),
	)

	cases := []struct {
		name         string
		handle       string
		wantPV       string
		wantErr      error
		wantAnyErr   bool
		wantNotFd    bool
		forbidSubstr []string
	}{
		{name: "empty handle returns error", handle: "", wantAnyErr: true},
		{name: "other driver excluded from index", handle: "modeInstance/us-central1-a/inst/share", wantNotFd: true},
		{name: "missing handle returns NotFound", handle: "handle-missing", wantNotFd: true},
		{name: "same-tenant duplicates prefer Bound PV over earlier-sorted Released PV", handle: "handle-dup-same", wantPV: "pv-z-bound"},
		{
			name:         "cross-tenant handle collision fails closed without leaking tenant labels",
			handle:       "handle-conflict",
			wantErr:      ErrAmbiguousVolumeHandle,
			forbidSubstr: []string{"pc-a", "pc-b", "tenant-a", "tenant-b", "t1001", "t2002"},
		},
		{name: "differing tenant-uid collision fails closed", handle: "handle-uid-conflict", wantErr: ErrAmbiguousVolumeHandle},
		{name: "labeled vs unlabeled handle collision fails closed", handle: "handle-unlabeled-conflict", wantErr: ErrAmbiguousVolumeHandle},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pv, err := si.GetPVByVolumeHandle(tc.handle)
			switch {
			case tc.wantNotFd:
				if !apierrors.IsNotFound(err) {
					t.Fatalf("err = %v; want NotFound", err)
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v; want %v", err, tc.wantErr)
				}
				for _, bad := range tc.forbidSubstr {
					if strings.Contains(err.Error(), bad) {
						t.Fatalf("collision error %q leaked tenant label %q", err.Error(), bad)
					}
				}
			case tc.wantAnyErr:
				if err == nil {
					t.Fatalf("got (%v, nil); want error", pv)
				}
			default:
				if err != nil || pv.Name != tc.wantPV {
					t.Fatalf("got (%v, %v); want %q", pv, err, tc.wantPV)
				}
			}
		})
	}
}
