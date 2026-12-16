/*
Copyright 2018 The Kubernetes Authors.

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

package driver

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cloud "sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider"
)

func initTestDriver(t *testing.T) *GCFSDriver {
	c, err := cloud.NewFakeCloud()
	if err != nil {
		t.Fatalf("Failed to init cloud")
	}

	config := &GCFSDriverConfig{
		Name:           "test-driver",
		NodeName:       "test-node",
		Version:        "test-version",
		RunNode:        true,
		Cloud:          c,
		FeatureOptions: &GCFSDriverFeatureOptions{FeatureLockRelease: &FeatureLockRelease{}},
	}
	driver, err := NewGCFSDriver(config)
	if err != nil {
		t.Fatalf("failed to init driver: %v", err)
	}
	if driver == nil {
		t.Fatalf("driver is nil")
	}
	return driver
}

func TestDriverValidateVolumeCapability(t *testing.T) {
	driver := initTestDriver(t)

	cases := []struct {
		name       string
		capability *csi.VolumeCapability
		expectErr  bool
	}{
		{
			name:       "nil caps",
			capability: nil,
			expectErr:  true,
		},
		{
			name: "missing access type",
			capability: &csi.VolumeCapability{
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				},
			},
			expectErr: true,
		},
		{
			name: "missing access mode",
			capability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
			},
			expectErr: true,
		},
		{
			name: "mount, snw ",
			capability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				},
			},
		},
		{
			name: "mount, snr ",
			capability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
				},
			},
		},
		{
			name: "mount, mnr ",
			capability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
				},
			},
		},
		{
			name: "mount, mnsw ",
			capability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER,
				},
			},
		},
		{
			name: "mount, mnmw ",
			capability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
				},
			},
		},
		{
			name: "mount, invalid fstype",
			capability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{FsType: "abc"},
				},
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
				},
			},
			// TODO: uncomment after https://github.com/kubernetes-csi/external-provisioner/issues/328
			// expectErr: true,
		},
		{
			name: "mount, unknown accessmode",
			capability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_UNKNOWN,
				},
			},
			expectErr: true,
		},
		{
			name: "block, mnmw ",
			capability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Block{
					Block: &csi.VolumeCapability_BlockVolume{},
				},
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
				},
			},
			expectErr: true,
		},
	}

	for _, test := range cases {
		err := driver.validateVolumeCapability(test.capability)
		if err != nil && !test.expectErr {
			t.Errorf("test %q failed: %v", test.name, err)
		}
		if err == nil && test.expectErr {
			t.Errorf("test %q failed: got success", test.name)
		}
	}
}

func TestDriverValidateVolumeCapabilities(t *testing.T) {
	driver := initTestDriver(t)

	cases := []struct {
		name         string
		capabilities []*csi.VolumeCapability
		expectErr    bool
	}{
		{
			name:         "nil caps",
			capabilities: nil,
			expectErr:    true,
		},
		{
			name: "multiple good capabilities",
			capabilities: []*csi.VolumeCapability{
				{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
					},
				},
				{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
					},
				},
			},
		},
		{
			name:      "multiple bad capabilities",
			expectErr: true,
			capabilities: []*csi.VolumeCapability{
				{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
					},
				},
				{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_UNKNOWN,
					},
				},
			},
		},
	}

	for _, test := range cases {
		err := driver.validateVolumeCapabilities(test.capabilities)
		if err != nil && !test.expectErr {
			t.Errorf("test %q failed: %v", test.name, err)
		}
		if err == nil && test.expectErr {
			t.Errorf("test %q failed: got success", test.name)
		}
	}
}

func TestModifyVolumeCapability(t *testing.T) {
	c, err := cloud.NewFakeCloud()
	if err != nil {
		t.Fatalf("Failed to init cloud")
	}
	config := &GCFSDriverConfig{
		Name:           "test-driver",
		Version:        "test-version",
		RunController:  true,
		Cloud:          c,
		FeatureOptions: &GCFSDriverFeatureOptions{FeatureLockRelease: &FeatureLockRelease{}},
	}
	driver, err := NewGCFSDriver(config)
	if err != nil {
		t.Fatalf("failed to init driver: %v", err)
	}

	err = driver.ValidateControllerServiceRequest(csi.ControllerServiceCapability_RPC_MODIFY_VOLUME)
	if err != nil {
		t.Errorf("MODIFY_VOLUME capability should be supported, got error: %v", err)
	}
}

type stubControllerServer struct {
	csi.UnimplementedControllerServer
}

type runnableStubControllerServer struct {
	stubControllerServer
	started chan struct{}
	stopped chan struct{}
}

func (r *runnableStubControllerServer) Run(stopCh <-chan struct{}) {
	close(r.started)
	<-stopCh
	close(r.stopped)
}

func mountCaps() []*csi.VolumeCapability {
	return []*csi.VolumeCapability{{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
	}}
}

func mustFakeCloud(t *testing.T, project string) *cloud.Cloud {
	t.Helper()
	c, err := cloud.NewFakeCloud()
	if err != nil {
		t.Fatalf("NewFakeCloud: %v", err)
	}
	if project != "" {
		c.Project = project
	}
	return c
}

func TestDriverControllerServerOverride(t *testing.T) {
	stub := &stubControllerServer{}
	d, err := NewGCFSDriver(&GCFSDriverConfig{
		Name:             "test-driver",
		Version:          "test-version",
		RunController:    true,
		ControllerServer: stub,
	})
	if err != nil {
		t.Fatalf("NewGCFSDriver with ControllerServer override failed: %v", err)
	}
	if d.cs != stub {
		t.Fatalf("driver.cs = %T; want stubControllerServer", d.cs)
	}
}

func TestDriverControllerServerOverrideSkipsVolumePoolPublishCapabilities(t *testing.T) {
	stub := &stubControllerServer{}
	d, err := NewGCFSDriver(&GCFSDriverConfig{
		Name:             "test-driver",
		Version:          "test-version",
		RunController:    true,
		ControllerServer: stub,
		FeatureOptions: &GCFSDriverFeatureOptions{
			FeatureVolumePools: &FeatureVolumePools{Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("NewGCFSDriver with ControllerServer override and FeatureVolumePools failed: %v", err)
	}
	if d.cs != stub {
		t.Fatalf("driver.cs = %T; want stubControllerServer", d.cs)
	}
	for _, unexpected := range []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_READONLY,
	} {
		if err := d.ValidateControllerServiceRequest(unexpected); err == nil {
			t.Errorf("ValidateControllerServiceRequest(%v) = nil; want error when custom ControllerServer overrides default", unexpected)
		}
		for _, cap := range d.cscap {
			if cap.GetRpc().GetType() == unexpected {
				t.Errorf("driver.cscap unexpectedly contains %v", unexpected)
			}
		}
	}
}

func TestDriverRunShutdownHookWiring(t *testing.T) {
	stub := &runnableStubControllerServer{
		started: make(chan struct{}),
		stopped: make(chan struct{}),
	}
	var mu sync.Mutex
	var events []string
	var stopSignalsOnce sync.Once
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}

	d, err := NewGCFSDriver(&GCFSDriverConfig{
		Name:             "test-driver",
		Version:          "test-version",
		RunController:    true,
		ControllerServer: stub,
		ShutdownHook:     func() { record("hook") },
	})
	if err != nil {
		t.Fatalf("NewGCFSDriver: %v", err)
	}

	sigCtx, cancel := context.WithCancel(context.Background())
	sock := "unix://" + filepath.Join(t.TempDir(), "csi.sock")
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		d.run(sock, sigCtx, func() {
			stopSignalsOnce.Do(func() { record("stop-signals") })
		})
	}()

	select {
	case <-stub.started:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("runnable controller did not start")
	}

	cancel()

	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("driver.run did not exit after signal context canceled")
	}
	select {
	case <-stub.stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("runnable controller stopCh was not closed on shutdown signal")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0] != "stop-signals" || events[1] != "hook" {
		t.Fatalf("events = %v; want [stop-signals hook]", events)
	}
}

func TestNewTenantControllerServer(t *testing.T) {
	hostCloud := mustFakeCloud(t, "host-proj")
	hostTagMgr := cloud.NewTagManager(hostCloud)
	baseCfg := &GCFSDriverConfig{
		Name:             "test-driver",
		Version:          "test-version",
		RunController:    true,
		Cloud:            hostCloud,
		EnableMultishare: true,
		TagManager:       hostTagMgr,
		ControllerServer: &stubControllerServer{},
		ShutdownHook:     func() {},
		FeatureOptions: &GCFSDriverFeatureOptions{
			FeatureStateful:     &FeatureStateful{Enabled: false},
			FeatureVolumePools:  &FeatureVolumePools{Enabled: true, QuotaEnabled: true},
			FeatureNFSv4Support: &FeatureNFSv4Support{Enabled: true},
		},
		ExtraVolumeLabels: map[string]string{"env": "prod"},
	}

	t.Run("cross-tenant isolation and feature propagation", func(t *testing.T) {
		csA, err := NewTenantControllerServer(baseCfg, mustFakeCloud(t, "tenant-a-proj"), nil)
		if err != nil {
			t.Fatalf("NewTenantControllerServer A: %v", err)
		}
		csB, err := NewTenantControllerServer(baseCfg, mustFakeCloud(t, "tenant-b-proj"), nil)
		if err != nil {
			t.Fatalf("NewTenantControllerServer B: %v", err)
		}

		implA, implB := csA.(*controllerServer), csB.(*controllerServer)
		if implA.config.enableMultishare || implA.config.multiShareController != nil || implA.config.statefulController != nil {
			t.Fatal("expected multishare to be forced disabled on tenant controller")
		}
		if implA.config.ipAllocator != nil {
			t.Fatal("expected ipAllocator to be nil on tenant controller")
		}
		if implA.config.volumeLocks == nil || implB.config.volumeLocks == nil || implA.config.volumeLocks == implB.config.volumeLocks {
			t.Fatal("expected distinct non-nil VolumeLocks per tenant controller")
		}
		if implA.config.tagManager == nil || implA.config.tagManager == hostTagMgr {
			t.Fatal("expected isolated tenant TagManager, not host TagManager")
		}
		if implA.config.features.FeatureVolumePools.Enabled {
			t.Fatal("expected FeatureVolumePools disabled on tenant controller")
		}
		if implA.config.features.FeatureNFSv4Support == nil || !implA.config.features.FeatureNFSv4Support.Enabled {
			t.Fatal("expected FeatureNFSv4Support to propagate to tenant controller")
		}
		tenantDriverCfg := implA.config.driver.config
		if tenantDriverCfg == baseCfg || tenantDriverCfg.Name != baseCfg.Name {
			t.Fatal("expected tenant baseDriver to use a scrubbed per-tenant config")
		}
		if tenantDriverCfg.Cloud != implA.config.cloud || tenantDriverCfg.Cloud == hostCloud {
			t.Fatal("expected tenant baseDriver config to hold tenant Cloud, not host Cloud")
		}
		if tenantDriverCfg.TagManager != implA.config.tagManager || tenantDriverCfg.TagManager == hostTagMgr {
			t.Fatal("expected tenant baseDriver config to hold tenant TagManager, not host TagManager")
		}
		if tenantDriverCfg.FeatureOptions != implA.config.features || tenantDriverCfg.FeatureOptions.FeatureVolumePools.Enabled {
			t.Fatal("expected tenant baseDriver config to hold scrubbed FeatureOptions")
		}
		if tenantDriverCfg.ShutdownHook != nil || tenantDriverCfg.ControllerServer != nil || tenantDriverCfg.EnableMultishare {
			t.Fatal("expected host ShutdownHook, ControllerServer, and EnableMultishare to be cleared on tenant baseDriver config")
		}
	})

	t.Run("CreateVolume rejects reserved-ipv4-cidr when IP allocator disabled", func(t *testing.T) {
		cs, err := NewTenantControllerServer(baseCfg, mustFakeCloud(t, "tenant-a-proj"), cloud.NewFakeTagManagerForSanityTests())
		if err != nil {
			t.Fatalf("NewTenantControllerServer: %v", err)
		}
		_, err = cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
			Name:               "pvc-reserved-cidr",
			Parameters:         map[string]string{ParamReservedIPV4CIDR: "10.0.0.0/29"},
			VolumeCapabilities: mountCaps(),
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("CreateVolume with reserved-ipv4-cidr err = %v; want InvalidArgument", err)
		}
	})

	t.Run("nil FeatureOptions initializes safe defaults", func(t *testing.T) {
		nilCfg := &GCFSDriverConfig{
			Name:          "test-driver",
			Version:       "test-version",
			RunController: true,
		}
		csNil, err := NewTenantControllerServer(nilCfg, mustFakeCloud(t, "tenant-nil-proj"), cloud.NewFakeTagManagerForSanityTests())
		if err != nil {
			t.Fatalf("NewTenantControllerServer(nil features): %v", err)
		}
		resp, err := csNil.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
			Name:               "pvc-nil-features",
			Parameters:         map[string]string{"protocol": "NFS_V4_1"},
			VolumeCapabilities: mountCaps(),
		})
		if err != nil {
			t.Fatalf("CreateVolume with nil host FeatureOptions failed: %v", err)
		}
		if got := resp.GetVolume().GetVolumeContext()["fileProtocol"]; got != "NFS_V3" {
			t.Fatalf("fileProtocol = %q; want NFS_V3 when FeatureNFSv4Support disabled", got)
		}
	})
}

func TestRunShutdownSequence(t *testing.T) {
	t.Run("runs hook before GracefulStop without ForceStop", func(t *testing.T) {
		var mu sync.Mutex
		var events []string
		record := func(e string) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		}

		runShutdownSequence(
			func() { record("hook") },
			time.Second,
			func() { record("stop") },
			func() { record("force-stop") },
			time.Second,
		)

		if len(events) != 2 || events[0] != "hook" || events[1] != "stop" {
			t.Fatalf("events = %v; want [hook stop]", events)
		}
	})

	t.Run("forces stop when GracefulStop times out", func(t *testing.T) {
		blockStop := make(chan struct{})
		defer close(blockStop)
		var forced bool

		runShutdownSequence(
			func() {},
			time.Second,
			func() { <-blockStop },
			func() { forced = true },
			20*time.Millisecond,
		)

		if !forced {
			t.Fatal("expected ForceStop to be called after GracefulStop timeout")
		}
	})

	t.Run("proceeds to stop when shutdown hook times out", func(t *testing.T) {
		blockHook := make(chan struct{})
		defer close(blockHook)
		var stopped bool

		runShutdownSequence(
			func() { <-blockHook },
			20*time.Millisecond,
			func() { stopped = true },
			func() { t.Error("unexpected ForceStop") },
			time.Second,
		)

		if !stopped {
			t.Fatal("expected Stop to be called after shutdown hook timeout")
		}
	})
}

func TestNonBlockingGRPCServerStartStopWait(t *testing.T) {
	sock := "unix://" + filepath.Join(t.TempDir(), "csi.sock")
	s := NewNonBlockingGRPCServer()
	s.Start(sock, nil, &stubControllerServer{}, nil)
	s.Stop()
	done := make(chan struct{})
	go func() {
		s.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("nonBlockingGRPCServer.Wait hung after Stop")
	}
}
