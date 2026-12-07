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

package driver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cloud "sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/compute"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/common"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/util"
)

func newManualPSCTestHarness(t *testing.T, cfg *cloud.ConfigFile, flagSubnetwork string) (*controllerServer, *file.FakeService, *compute.FakeService) {
	t.Helper()
	fileSvc, err := file.NewFakeService()
	if err != nil {
		t.Fatalf("NewFakeService failed: %v", err)
	}
	fakeCompute := compute.NewFakeService()
	fakeCompute.DefaultPscConnectionStatus = compute.ForwardingRuleStatusAccepted
	if cfg == nil {
		cfg = &cloud.ConfigFile{Global: cloud.ConfigGlobal{ProjectId: testProject, Zone: testZone, NetworkName: "default", SubnetworkName: "default"}}
	}
	cs := newControllerServer(&controllerServerConfig{
		driver:          initTestDriver(t),
		fileService:     fileSvc,
		cloud:           &cloud.Cloud{Config: cfg, File: fileSvc, Compute: fakeCompute, Project: testProject, Zone: testZone, PSCEndpointSubnetwork: flagSubnetwork},
		volumeLocks:     util.NewVolumeLocks(),
		features:        &GCFSDriverFeatureOptions{FeatureLockRelease: &FeatureLockRelease{}, FeatureNFSExportOptionsOnCreate: &FeatureNFSExportOptionsOnCreate{Enabled: true}},
		tagManager:      cloud.NewFakeTagManagerForSanityTests(),
		pscEndpointMode: PSCEndpointModeManual,
	}).(*controllerServer)
	return cs, fileSvc.(*file.FakeService), fakeCompute
}

func defaultManualCaps() []*csi.VolumeCapability {
	return []*csi.VolumeCapability{{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}}
}

func TestPSCManual_CreateHappyPathAndThreeTokenRegion(t *testing.T) {
	t.Run("Shared VPC static IP and deferred exports", func(t *testing.T) {
		cfg := &cloud.ConfigFile{Global: cloud.ConfigGlobal{
			ProjectId: testProject, Zone: testZone, NetworkName: "shared-vpc", SubnetworkName: "shared-subnet", NetworkProjectId: "host-proj",
		}}
		cs, fakeFile, fakeCompute := newManualPSCTestHarness(t, cfg, "")
		resp, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
			Name: "pvc-manual-1", VolumeCapabilities: defaultManualCaps(),
			Parameters: map[string]string{
				paramTier: zonalTier, paramNetwork: "shared-vpc", ParamConnectMode: privateServiceConnect,
				ParamPscRequestedIPAddress: "10.20.30.40",
				ParamNfsExportOptions:      `[{"accessMode":"READ_WRITE","ipRanges":["10.0.0.0/8"]}]`,
			},
		})
		if err != nil || resp.Volume.VolumeContext[attrIP] != "10.20.30.40" {
			t.Fatalf("CreateVolume = (%+v, %v)", resp, err)
		}
		inst := fakeFile.FakeGetInstance("pvc-manual-1")
		if inst == nil || !inst.ManualPSC || inst.Network.Name != "projects/host-proj/global/networks/shared-vpc" || len(inst.NfsExportOptions) != 1 {
			t.Fatalf("unexpected instance: %+v", inst)
		}
		resName := compute.PSCEndpointResourceName(testProject, testZone, "pvc-manual-1")
		addr := fakeCompute.Addresses[testProject+"/"+testRegion+"/"+resName]
		fr := fakeCompute.ForwardingRules[testProject+"/"+testRegion+"/"+resName]
		if addr == nil || addr.Subnetwork != "projects/host-proj/regions/us-central1/subnetworks/shared-subnet" || fr == nil || fr.Description != addr.Description {
			t.Fatalf("unexpected compute state: addr=%+v fr=%+v", addr, fr)
		}
	})

	t.Run("3-token region regional/enterprise tier", func(t *testing.T) {
		const zone3, reg3 = "us-east-west1-a", "us-east-west1"
		cfg := &cloud.ConfigFile{Global: cloud.ConfigGlobal{ProjectId: testProject, Zone: zone3, NetworkName: "default", SubnetworkName: "default"}}
		cs, fakeFile, fakeCompute := newManualPSCTestHarness(t, cfg, "")
		cs.config.cloud.Zone = zone3
		if _, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
			Name: "pvc-3tok", VolumeCapabilities: defaultManualCaps(),
			Parameters: map[string]string{paramTier: enterpriseTier, ParamConnectMode: privateServiceConnect},
		}); err != nil {
			t.Fatalf("CreateVolume failed: %v", err)
		}
		key := testProject + "/" + reg3 + "/" + compute.PSCEndpointResourceName(testProject, reg3, "pvc-3tok")
		inst := fakeFile.FakeGetInstance("pvc-3tok")
		if fakeCompute.Addresses[key] == nil || fakeCompute.ForwardingRules[key] == nil || inst == nil || inst.Location != reg3 {
			t.Fatalf("expected resources in %q, inst=%+v", reg3, inst)
		}
	})
}

func TestPSCManual_IdempotentResumeAndTargetMatch(t *testing.T) {
	ctx := context.Background()
	req := &csi.CreateVolumeRequest{
		Name: "pvc-resume", VolumeCapabilities: defaultManualCaps(),
		Parameters: map[string]string{paramTier: zonalTier, ParamConnectMode: privateServiceConnect},
	}

	t.Run("resume CREATING -> READY-no-network -> FR PENDING -> ACCEPTED", func(t *testing.T) {
		cs, fakeFile, fakeCompute := newManualPSCTestHarness(t, nil, "")
		fakeFile.FakeSetInstance(&file.ServiceInstance{
			Project: testProject, Location: testZone, Name: "pvc-resume", Tier: zonalTier,
			Volume: file.Volume{Name: newInstanceVolume, SizeBytes: zonalSmallTierMinSize}, State: "CREATING", ManualPSC: true,
		})
		if _, err := cs.CreateVolume(ctx, req); status.Code(err) != codes.DeadlineExceeded || len(fakeCompute.Addresses) != 1 {
			t.Fatalf("expected DeadlineExceeded & addr kept on CREATING")
		}
		fakeFile.FakeGetInstance("pvc-resume").State = "READY"
		fakeFile.FakeSetPscInfo("pvc-resume", &file.PscInstanceInfo{ServiceAttachmentURI: "projects/123/regions/us-central1/serviceAttachments/sa-1"})
		fakeFile.HasUpdateOp = true
		if _, err := cs.CreateVolume(ctx, req); status.Code(err) != codes.DeadlineExceeded {
			t.Fatalf("expected DeadlineExceeded on pending update op, got %v", err)
		}
		fakeFile.HasUpdateOp = false
		fakeCompute.DefaultPscConnectionStatus = compute.ForwardingRuleStatusPending
		if _, err := cs.CreateVolume(ctx, req); status.Code(err) != codes.DeadlineExceeded {
			t.Fatalf("expected DeadlineExceeded on FR PENDING, got %v", err)
		}
		fakeCompute.ForwardingRules[testProject+"/"+testRegion+"/"+compute.PSCEndpointResourceName(testProject, testZone, "pvc-resume")].PscConnectionStatus = compute.ForwardingRuleStatusAccepted
		if resp, err := cs.CreateVolume(ctx, req); err != nil || resp.Volume.VolumeContext[attrIP] == "" {
			t.Fatalf("resume to ACCEPTED = (%+v, %v)", resp, err)
		}
	})

	t.Run("re-register on connectionId mismatch and missing FR", func(t *testing.T) {
		for _, dropFR := range []bool{false, true} {
			cs, fakeFile, fakeCompute := newManualPSCTestHarness(t, nil, "")
			desc := compute.BuildPSCOwnershipDescription(cs.config.driver.config.Name, testProject, testZone, "pvc-resume")
			resName := compute.PSCEndpointResourceName(testProject, testZone, "pvc-resume")
			key := testProject + "/" + testRegion + "/" + resName
			subnet := "projects/" + testProject + "/regions/" + testRegion + "/subnetworks/default"
			network := "projects/" + testProject + "/global/networks/default"
			fakeCompute.Addresses[key] = &compute.Address{Name: resName, IP: "10.10.0.55", AddressType: "INTERNAL", Purpose: "GCE_ENDPOINT", Subnetwork: subnet, Description: desc}
			if !dropFR {
				fakeCompute.ForwardingRules[key] = &compute.ForwardingRule{
					Name: resName, IPAddress: "10.10.0.55", Target: "projects/123/regions/us-central1/serviceAttachments/sa-1",
					Network: network, Description: desc, PscConnectionID: "222222", PscConnectionStatus: compute.ForwardingRuleStatusAccepted,
				}
			}
			fakeFile.FakeSetInstance(&file.ServiceInstance{
				Project: testProject, Location: testZone, Name: "pvc-resume", Tier: zonalTier,
				Volume: file.Volume{Name: newInstanceVolume, SizeBytes: zonalSmallTierMinSize}, State: "READY", ManualPSC: true,
				Network: file.Network{Name: "default", ConnectMode: privateServiceConnect},
			})
			fakeFile.FakeSetPscInfo("pvc-resume", &file.PscInstanceInfo{
				ServiceAttachmentURI: "projects/123/regions/us-central1/serviceAttachments/sa-1",
				Network:              "default", UserCreatedPscEndpoints: []file.UserCreatedPscEndpoint{{ConnectionID: "111111", IPAddress: "10.10.0.55"}},
			})
			if _, err := cs.CreateVolume(ctx, req); err != nil {
				t.Fatalf("dropFR=%v failed: %v", dropFR, err)
			}
			fr := fakeCompute.ForwardingRules[key]
			info, _ := fakeFile.GetPscServiceAttachment(ctx, &file.ServiceInstance{Name: "pvc-resume"})
			if fr == nil || len(info.UserCreatedPscEndpoints) != 1 || info.UserCreatedPscEndpoints[0].ConnectionID != fr.PscConnectionID {
				t.Fatalf("dropFR=%v expected connID %v, got %+v", dropFR, fr, info.UserCreatedPscEndpoints)
			}
		}
	})

	t.Run("target normalization match vs mismatch and collisions", func(t *testing.T) {
		defaultNetwork := "projects/" + testProject + "/global/networks/default"
		for _, tc := range []struct {
			name, ip, target, network, desc string
			wantCode                        codes.Code
		}{
			{"domain project https matches project number", "10.10.0.55", "https://compute.example.com/compute/v1/projects/example.com:tenant/regions/us-central1/serviceAttachments/sa-safe", defaultNetwork, "OWN", codes.OK},
			{"different IP AlreadyExists", "10.10.0.99", "projects/123/regions/us-central1/serviceAttachments/sa-safe", defaultNetwork, "OWN", codes.AlreadyExists},
			{"different SA name AlreadyExists", "10.10.0.55", "https://compute.example.com/compute/v1/projects/example.com:tenant/regions/us-central1/serviceAttachments/other", defaultNetwork, "OWN", codes.AlreadyExists},
			{"different region AlreadyExists", "10.10.0.55", "https://compute.example.com/compute/v1/projects/example.com:tenant/regions/us-east1/serviceAttachments/sa-safe", defaultNetwork, "OWN", codes.AlreadyExists},
			{"different network AlreadyExists", "10.10.0.55", "projects/123/regions/us-central1/serviceAttachments/sa-safe", "projects/" + testProject + "/global/networks/other-vpc", "OWN", codes.AlreadyExists},
			{"empty network AlreadyExists", "10.10.0.55", "projects/123/regions/us-central1/serviceAttachments/sa-safe", "", "OWN", codes.AlreadyExists},
			{"empty description AlreadyExists", "10.10.0.55", "projects/123/regions/us-central1/serviceAttachments/sa-safe", defaultNetwork, "", codes.AlreadyExists},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cs, fakeFile, fakeCompute := newManualPSCTestHarness(t, nil, "")
				desc := compute.BuildPSCOwnershipDescription(cs.config.driver.config.Name, testProject, testZone, "pvc-resume")
				if tc.desc == "OWN" {
					tc.desc = desc
				}
				resName := compute.PSCEndpointResourceName(testProject, testZone, "pvc-resume")
				key := testProject + "/" + testRegion + "/" + resName
				subnet := "projects/" + testProject + "/regions/" + testRegion + "/subnetworks/default"
				fakeCompute.Addresses[key] = &compute.Address{Name: resName, IP: "10.10.0.55", AddressType: "INTERNAL", Purpose: "GCE_ENDPOINT", Subnetwork: subnet, Description: desc}
				fakeCompute.ForwardingRules[key] = &compute.ForwardingRule{
					Name: resName, IPAddress: tc.ip, Target: tc.target, Network: tc.network, Description: tc.desc,
					PscConnectionID: "333333", PscConnectionStatus: compute.ForwardingRuleStatusAccepted,
				}
				fakeFile.FakeSetInstance(&file.ServiceInstance{
					Project: testProject, Location: testZone, Name: "pvc-resume", Tier: zonalTier,
					Volume: file.Volume{Name: newInstanceVolume, SizeBytes: zonalSmallTierMinSize}, State: "READY", ManualPSC: true,
					Network: file.Network{Name: "default", ConnectMode: privateServiceConnect},
				})
				fakeFile.FakeSetPscInfo("pvc-resume", &file.PscInstanceInfo{
					ServiceAttachmentURI: "projects/123456789012/regions/us-central1/serviceAttachments/sa-safe",
					Network:              "default", PscEndpointCreationMode: file.PscEndpointCreationModeUserCreated,
					UserCreatedPscEndpoints: []file.UserCreatedPscEndpoint{{ConnectionID: "333333", IPAddress: "10.10.0.55"}},
				})
				if _, err := cs.CreateVolume(ctx, req); status.Code(err) != tc.wantCode {
					t.Fatalf("got %v, want %v", err, tc.wantCode)
				}
			})
		}

		// ErrResourceConflict from Compute maps to AlreadyExists.
		cs2, _, fakeCompute2 := newManualPSCTestHarness(t, nil, "")
		resName := compute.PSCEndpointResourceName(testProject, testZone, "pvc-resume")
		fakeCompute2.Addresses[testProject+"/"+testRegion+"/"+resName] = &compute.Address{
			Name: resName, IP: "10.10.0.55", AddressType: "INTERNAL", Purpose: "GCE_ENDPOINT", Subnetwork: "projects/" + testProject + "/regions/" + testRegion + "/subnetworks/other-subnet",
			Description: compute.BuildPSCOwnershipDescription(cs2.config.driver.config.Name, testProject, testZone, "pvc-resume"),
		}
		if _, err := cs2.CreateVolume(ctx, req); status.Code(err) != codes.AlreadyExists {
			t.Fatalf("subnetwork conflict got %v, want AlreadyExists", err)
		}

		// Pre-existing auto-PSC instance rejected with AlreadyExists without deletion.
		cs, fakeFile, _ := newManualPSCTestHarness(t, nil, "")
		fakeFile.FakeSetInstance(&file.ServiceInstance{
			Project: testProject, Location: testZone, Name: "pvc-resume", Tier: zonalTier,
			Volume: file.Volume{Name: newInstanceVolume, SizeBytes: zonalSmallTierMinSize}, State: "READY",
			Network: file.Network{Name: "default", ConnectMode: privateServiceConnect},
		})
		fakeFile.FakeSetPscInfo("pvc-resume", &file.PscInstanceInfo{Network: "default"})
		if _, err := cs.CreateVolume(ctx, req); status.Code(err) != codes.AlreadyExists || fakeFile.FakeGetInstance("pvc-resume") == nil {
			t.Fatalf("expected AlreadyExists and instance preserved")
		}
	})
}

func TestPSCManual_ValidationAndSubnetworkOverride(t *testing.T) {
	ctx := context.Background()

	// Precedence SC > flag > gce.conf and full/domain-scoped forms.
	for _, tc := range []struct {
		name, project, zone, flagSub, wantSubnet string
		cfg                                      *cloud.ConfigFile
		params                                   map[string]string
	}{
		{
			name: "SC overrides flag and conf", project: testProject, zone: testZone, flagSub: "flag-sub",
			cfg:        &cloud.ConfigFile{Global: cloud.ConfigGlobal{ProjectId: testProject, Zone: testZone, NetworkName: "default", SubnetworkName: "conf-sub", NetworkProjectId: "host-proj"}},
			params:     map[string]string{paramTier: zonalTier, ParamConnectMode: privateServiceConnect, "PSC-Endpoint-Subnetwork": "sc-sub"},
			wantSubnet: "projects/host-proj/regions/" + testRegion + "/subnetworks/sc-sub",
		},
		{
			name: "flag overrides conf", project: testProject, zone: testZone, flagSub: "flag-sub",
			cfg:        &cloud.ConfigFile{Global: cloud.ConfigGlobal{ProjectId: testProject, Zone: testZone, NetworkName: "default", SubnetworkName: "conf-sub"}},
			params:     map[string]string{paramTier: zonalTier, ParamConnectMode: privateServiceConnect},
			wantSubnet: "projects/" + testProject + "/regions/" + testRegion + "/subnetworks/flag-sub",
		},
		{
			name: "gce.conf fallback", project: testProject, zone: testZone,
			cfg:        &cloud.ConfigFile{Global: cloud.ConfigGlobal{ProjectId: testProject, Zone: testZone, NetworkName: "default", SubnetworkName: "conf-sub"}},
			params:     map[string]string{paramTier: zonalTier, ParamConnectMode: privateServiceConnect},
			wantSubnet: "projects/" + testProject + "/regions/" + testRegion + "/subnetworks/conf-sub",
		},
		{
			name: "domain-scoped https subnetwork matches SC network", project: "example.com:svc-proj", zone: "us-east-west1-a",
			cfg:        &cloud.ConfigFile{Global: cloud.ConfigGlobal{ProjectId: "example.com:svc-proj", Zone: "us-east-west1-a", NetworkName: "shared-vpc", NetworkProjectId: "example.com:host-proj"}},
			params:     map[string]string{paramTier: zonalTier, paramNetwork: "shared-vpc", ParamConnectMode: privateServiceConnect, ParamPscEndpointSubnetwork: "https://compute.example.com/compute/v1/projects/example.com:host-proj/regions/us-east-west1/subnetworks/sc-sub"},
			wantSubnet: "https://compute.example.com/compute/v1/projects/example.com:host-proj/regions/us-east-west1/subnetworks/sc-sub",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, _, fakeCompute := newManualPSCTestHarness(t, tc.cfg, tc.flagSub)
			cs.config.cloud.Project, cs.config.cloud.Zone = tc.project, tc.zone
			if _, err := cs.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "pvc-sub", VolumeCapabilities: defaultManualCaps(), Parameters: tc.params}); err != nil {
				t.Fatalf("CreateVolume failed: %v", err)
			}
			reg, _ := regionFromLocation(tc.zone)
			resName := compute.PSCEndpointResourceName(tc.project, tc.zone, "pvc-sub")
			if addr := fakeCompute.Addresses[tc.project+"/"+reg+"/"+resName]; addr == nil || addr.Subnetwork != tc.wantSubnet {
				t.Fatalf("address subnetwork = %+v, want %q", addr, tc.wantSubnet)
			}
		})
	}

	// Parameter, region, project mismatch, and auto/non-PSC rejections.
	for _, tc := range []struct {
		name, pscMode, wantErr string
		cfg                    *cloud.ConfigFile
		params                 map[string]string
		wantCode               codes.Code
	}{
		{name: "basic tier", params: map[string]string{paramTier: defaultTier, ParamConnectMode: privateServiceConnect}, wantCode: codes.InvalidArgument},
		{name: "multishare", params: map[string]string{paramMultishare: "true", paramTier: enterpriseTier, ParamConnectMode: privateServiceConnect}, wantCode: codes.InvalidArgument},
		{name: "reserved-ip-range", params: map[string]string{paramTier: zonalTier, ParamConnectMode: privateServiceConnect, ParamReservedIPRange: "r"}, wantCode: codes.InvalidArgument},
		{name: "network mismatch", params: map[string]string{paramTier: zonalTier, paramNetwork: "other-vpc", ParamConnectMode: privateServiceConnect}, wantCode: codes.InvalidArgument},
		{name: "missing subnet", cfg: &cloud.ConfigFile{Global: cloud.ConfigGlobal{ProjectId: testProject, Zone: testZone, NetworkName: "default"}}, params: map[string]string{paramTier: zonalTier, ParamConnectMode: privateServiceConnect}, wantCode: codes.FailedPrecondition},
		{name: "subnet region mismatch", params: map[string]string{paramTier: zonalTier, ParamConnectMode: privateServiceConnect, ParamPscEndpointSubnetwork: "projects/host-proj/regions/us-east1/subnetworks/s"}, wantCode: codes.InvalidArgument},
		{name: "subnet project mismatch", cfg: &cloud.ConfigFile{Global: cloud.ConfigGlobal{ProjectId: testProject, Zone: testZone, NetworkName: "shared-vpc", NetworkProjectId: "host-proj"}}, params: map[string]string{paramTier: zonalTier, paramNetwork: "shared-vpc", ParamConnectMode: privateServiceConnect, ParamPscEndpointSubnetwork: "projects/" + testProject + "/regions/" + testRegion + "/subnetworks/s"}, wantCode: codes.InvalidArgument, wantErr: "does not match network project"},
		{name: "SC network project overrides gce.conf on mismatch", cfg: &cloud.ConfigFile{Global: cloud.ConfigGlobal{ProjectId: testProject, Zone: testZone, NetworkProjectId: "conf-host"}}, params: map[string]string{paramTier: zonalTier, paramNetwork: "projects/sc-host/global/networks/vpc-a", ParamConnectMode: privateServiceConnect, ParamPscEndpointSubnetwork: "projects/conf-host/regions/" + testRegion + "/subnetworks/s"}, wantCode: codes.InvalidArgument, wantErr: `subnetwork project "conf-host" does not match network project "sc-host"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, _, _ := newManualPSCTestHarness(t, tc.cfg, "")
			if tc.pscMode != "" {
				cs.config.pscEndpointMode = tc.pscMode
			}
			_, err := cs.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "pvc-val", VolumeCapabilities: defaultManualCaps(), Parameters: tc.params})
			if status.Code(err) != tc.wantCode {
				t.Fatalf("got %v (%v), want %v", status.Code(err), err, tc.wantCode)
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err %q missing %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestPSCManual_RollbackAndTransientErrors(t *testing.T) {
	ctx := context.Background()
	req := &csi.CreateVolumeRequest{
		Name: "pvc-rb", VolumeCapabilities: defaultManualCaps(),
		Parameters: map[string]string{paramTier: zonalTier, ParamConnectMode: privateServiceConnect},
	}

	t.Run("missing serviceAttachmentUri rolls back address and instance", func(t *testing.T) {
		cs, fakeFile, fakeCompute := newManualPSCTestHarness(t, nil, "")
		fakeFile.FakeSetInstance(&file.ServiceInstance{
			Project: testProject, Location: testZone, Name: "pvc-rb", Tier: zonalTier,
			Volume: file.Volume{Name: newInstanceVolume, SizeBytes: zonalSmallTierMinSize}, State: "READY", ManualPSC: true,
		})
		fakeFile.FakeSetPscInfo("pvc-rb", &file.PscInstanceInfo{})
		if _, err := cs.CreateVolume(ctx, req); status.Code(err) != codes.FailedPrecondition || len(fakeCompute.Addresses) != 0 || fakeFile.FakeGetInstance("pvc-rb") != nil {
			t.Fatalf("expected FailedPrecondition + full rollback")
		}
	})

	t.Run("FR PermissionDenied rolls back address and instance; FR REJECTED rolls back FR too", func(t *testing.T) {
		cs, fakeFile, fakeCompute := newManualPSCTestHarness(t, nil, "")
		fakeCompute.GetOrCreatePSCForwardingRuleErr = &googleapi.Error{Code: http.StatusForbidden, Errors: []googleapi.ErrorItem{{Reason: "forbidden"}}}
		if _, err := cs.CreateVolume(ctx, req); status.Code(err) != codes.PermissionDenied || len(fakeCompute.Addresses) != 0 || fakeFile.FakeGetInstance("pvc-rb") != nil {
			t.Fatalf("expected PermissionDenied + rollback")
		}
		cs2, fakeFile2, fakeCompute2 := newManualPSCTestHarness(t, nil, "")
		fakeCompute2.DefaultPscConnectionStatus = compute.ForwardingRuleStatusRejected
		if _, err := cs2.CreateVolume(ctx, req); status.Code(err) != codes.FailedPrecondition || len(fakeCompute2.ForwardingRules) != 0 || len(fakeCompute2.Addresses) != 0 || fakeFile2.FakeGetInstance("pvc-rb") != nil {
			t.Fatalf("expected FailedPrecondition + FR/address/instance rollback on REJECTED")
		}
	})

	t.Run("transient 429 on RegisterPscEndpoint preserves instance/FR/address", func(t *testing.T) {
		cs, fakeFile, fakeCompute := newManualPSCTestHarness(t, nil, "")
		fakeFile.RegisterPscEndpointErr = common.NewTemporaryError(codes.Unavailable, &googleapi.Error{Code: http.StatusTooManyRequests, Message: "rate limit"})
		if _, err := cs.CreateVolume(ctx, req); status.Code(err) != codes.Unavailable || fakeFile.FakeGetInstance("pvc-rb") == nil || len(fakeCompute.Addresses) != 1 || len(fakeCompute.ForwardingRules) != 1 {
			t.Fatalf("transient 429 must return Unavailable and preserve READY instance/FR/address")
		}
	})

	t.Run("CreateInstance LRO terminal vs transient rollback", func(t *testing.T) {
		for _, tc := range []struct {
			name, pscMode string
			createErr     error
			wantCode      codes.Code
			wantRollback  bool
		}{
			{"terminal InvalidArgument LRO rolls back", PSCEndpointModeManual, common.NewTemporaryError(codes.Unavailable, &file.OperationError{Code: codes.InvalidArgument, Message: "bad perf"}), codes.InvalidArgument, true},
			{"transient ResourceExhausted LRO preserves", PSCEndpointModeManual, common.NewTemporaryError(codes.Unavailable, &file.OperationError{Code: codes.ResourceExhausted, Message: "quota"}), codes.ResourceExhausted, false},
			{"non-LRO Unavailable preserves", PSCEndpointModeManual, common.NewTemporaryError(codes.Unavailable, fmt.Errorf("transient 503")), codes.Unavailable, false},
			{"auto mode preserves Unavailable on LRO error", PSCEndpointModeAuto, common.NewTemporaryError(codes.Unavailable, &file.OperationError{Code: codes.InvalidArgument, Message: "bad"}), codes.Unavailable, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cs, fakeFile, fakeCompute := newManualPSCTestHarness(t, nil, "")
				cs.config.pscEndpointMode = tc.pscMode
				fakeFile.CreateInstanceErr = tc.createErr
				if _, err := cs.CreateVolume(ctx, req); status.Code(err) != tc.wantCode {
					t.Fatalf("got %v, want %v", status.Code(err), tc.wantCode)
				}
				if tc.pscMode == PSCEndpointModeAuto {
					return
				}
				if (len(fakeCompute.Addresses) == 0) != tc.wantRollback || (len(fakeFile.DeleteInstanceLog) == 1) != tc.wantRollback {
					t.Fatalf("rollback=%v mismatch: addrs=%d delLog=%v", tc.wantRollback, len(fakeCompute.Addresses), fakeFile.DeleteInstanceLog)
				}
				if tc.wantRollback {
					fakeFile.CreateInstanceErr = nil
					if _, err := cs.CreateVolume(ctx, req); err != nil {
						t.Fatalf("retry after rollback failed: %v", err)
					}
				}
			})
		}
	})
}

func TestPSCManual_DeleteVolume(t *testing.T) {
	ctx := context.Background()

	t.Run("delete order instance -> FR -> address, idempotent NotFound, ownership guard", func(t *testing.T) {
		cs, fakeFile, fakeCompute := newManualPSCTestHarness(t, nil, "")
		if _, err := cs.CreateVolume(ctx, &csi.CreateVolumeRequest{
			Name: "pvc-del", VolumeCapabilities: defaultManualCaps(),
			Parameters: map[string]string{paramTier: zonalTier, ParamConnectMode: privateServiceConnect},
		}); err != nil {
			t.Fatalf("CreateVolume failed: %v", err)
		}
		volID := fmt.Sprintf("%s/%s/%s/%s", modeInstance, testZone, "pvc-del", newInstanceVolume)
		if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: volID}); err != nil {
			t.Fatalf("DeleteVolume failed: %v", err)
		}
		delResName := compute.PSCEndpointResourceName(testProject, testZone, "pvc-del")
		if len(fakeFile.DeleteInstanceLog) != 1 || len(fakeCompute.DeleteLog) != 2 ||
			fakeCompute.DeleteLog[0] != "fr:"+delResName || fakeCompute.DeleteLog[1] != "addr:"+delResName {
			t.Fatalf("unexpected delete order: file=%v compute=%v", fakeFile.DeleteInstanceLog, fakeCompute.DeleteLog)
		}
		if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: volID}); err != nil {
			t.Fatalf("repeat DeleteVolume NotFound failed: %v", err)
		}

		foreignName := compute.PSCEndpointResourceName(testProject, testZone, "pvc-foreign")
		foreignKey := testProject + "/" + testRegion + "/" + foreignName
		fakeCompute.Addresses[foreignKey] = &compute.Address{Name: foreignName, IP: "10.10.0.60", AddressType: "INTERNAL", Purpose: "GCE_ENDPOINT", Description: "user-owned"}
		fakeCompute.ForwardingRules[foreignKey] = &compute.ForwardingRule{Name: foreignName, IPAddress: "10.10.0.60", Description: "user-owned"}
		if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: fmt.Sprintf("%s/%s/%s/%s", modeInstance, testZone, "pvc-foreign", newInstanceVolume)}); err != nil {
			t.Fatalf("DeleteVolume foreign failed: %v", err)
		}
		if fakeCompute.Addresses[foreignKey] == nil || fakeCompute.ForwardingRules[foreignKey] == nil {
			t.Errorf("foreign resources must NOT be deleted")
		}

		// ErrOwnerMismatch on FR warns and continues to delete the owned address.
		mixedName := compute.PSCEndpointResourceName(testProject, testZone, "pvc-mixed")
		mixedKey := testProject + "/" + testRegion + "/" + mixedName
		mixedDesc := compute.BuildPSCOwnershipDescription(cs.config.driver.config.Name, testProject, testZone, "pvc-mixed")
		fakeCompute.ForwardingRules[mixedKey] = &compute.ForwardingRule{Name: mixedName, IPAddress: "10.10.0.61", Description: "user-owned"}
		fakeCompute.Addresses[mixedKey] = &compute.Address{Name: mixedName, IP: "10.10.0.62", AddressType: "INTERNAL", Purpose: "GCE_ENDPOINT", Description: mixedDesc}
		if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: fmt.Sprintf("%s/%s/%s/%s", modeInstance, testZone, "pvc-mixed", newInstanceVolume)}); err != nil {
			t.Fatalf("DeleteVolume mixed ownership failed: %v", err)
		}
		if fakeCompute.ForwardingRules[mixedKey] == nil || fakeCompute.Addresses[mixedKey] != nil {
			t.Errorf("expected foreign FR kept and owned address deleted: fr=%v addr=%v", fakeCompute.ForwardingRules[mixedKey], fakeCompute.Addresses[mixedKey])
		}
	})

	t.Run("skip non-manual and auto-PSC; clean orphaned compute resources", func(t *testing.T) {
		for _, connectMode := range []string{directPeering, privateServiceConnect} {
			cs, fakeFile, fakeCompute := newManualPSCTestHarness(t, nil, "")
			fakeFile.FakeSetInstance(&file.ServiceInstance{
				Project: testProject, Location: testZone, Name: "pvc-skip", Tier: zonalTier,
				Volume: file.Volume{Name: newInstanceVolume, SizeBytes: zonalSmallTierMinSize}, State: "READY",
				Network: file.Network{Name: "default", ConnectMode: connectMode, Ip: "10.0.0.2"},
			})
			if connectMode == privateServiceConnect {
				fakeFile.FakeSetPscInfo("pvc-skip", &file.PscInstanceInfo{Network: "default"})
			}
			if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: fmt.Sprintf("%s/%s/%s/%s", modeInstance, testZone, "pvc-skip", newInstanceVolume)}); err != nil {
				t.Fatalf("DeleteVolume(%s) failed: %v", connectMode, err)
			}
			if fakeFile.FakeGetInstance("pvc-skip") != nil || fakeCompute.DeleteForwardingRuleCalls != 0 || fakeCompute.DeleteAddressCalls != 0 {
				t.Fatalf("mode=%s expected instance deleted and 0 compute delete calls", connectMode)
			}
		}

		cs, _, fakeCompute := newManualPSCTestHarness(t, nil, "")
		desc := compute.BuildPSCOwnershipDescription(cs.config.driver.config.Name, testProject, testZone, "pvc-orphan")
		orphanName := compute.PSCEndpointResourceName(testProject, testZone, "pvc-orphan")
		key := testProject + "/" + testRegion + "/" + orphanName
		fakeCompute.Addresses[key] = &compute.Address{Name: orphanName, IP: "10.10.0.63", AddressType: "INTERNAL", Purpose: "GCE_ENDPOINT", Description: desc}
		fakeCompute.ForwardingRules[key] = &compute.ForwardingRule{Name: orphanName, IPAddress: "10.10.0.63", Description: desc}
		if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: fmt.Sprintf("%s/%s/%s/%s", modeInstance, testZone, "pvc-orphan", newInstanceVolume)}); err != nil {
			t.Fatalf("DeleteVolume orphan failed: %v", err)
		}
		if len(fakeCompute.Addresses) != 0 || len(fakeCompute.ForwardingRules) != 0 {
			t.Errorf("expected orphaned compute resources cleaned up")
		}
	})
}
