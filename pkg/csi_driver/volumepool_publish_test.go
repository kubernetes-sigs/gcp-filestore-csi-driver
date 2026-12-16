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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilcache "k8s.io/apimachinery/pkg/util/cache"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	cloud "sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/metrics"
)

func TestNewGCFSDriver_VolumePoolNodes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		runController bool
		runNode       bool
		feature       *FeatureVolumePools
		wantErr       bool
		wantNodes     bool
	}{
		{name: "controller with feature off", runController: true, feature: &FeatureVolumePools{Enabled: false, KubeClient: fake.NewSimpleClientset()}},
		{name: "controller with feature on without a client", runController: true, feature: &FeatureVolumePools{Enabled: true}, wantErr: true},
		{name: "controller with feature on with a client", runController: true, feature: &FeatureVolumePools{Enabled: true, KubeClient: fake.NewSimpleClientset()}, wantNodes: true},
		{name: "node-only with feature on without a client", runNode: true, feature: &FeatureVolumePools{Enabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := cloud.NewFakeCloud()
			if err != nil {
				t.Fatalf("failed to init cloud: %v", err)
			}
			driver, err := NewGCFSDriver(&GCFSDriverConfig{
				Name:          "test-driver",
				Version:       "test-version",
				NodeName:      "test-node",
				RunController: tc.runController,
				RunNode:       tc.runNode,
				Cloud:         c,
				FeatureOptions: &GCFSDriverFeatureOptions{
					FeatureLockRelease: &FeatureLockRelease{},
					FeatureVolumePools: tc.feature,
				},
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NewGCFSDriver() = %v, nil; want error", driver)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewGCFSDriver() unexpected error = %v", err)
			}
			if tc.runController {
				if got := driver.cs.(*controllerServer).config.volumePoolNodes != nil; got != tc.wantNodes {
					t.Errorf("controller has a node lookup = %v, want %v", got, tc.wantNodes)
				}
			}
		})
	}
}

// initTestControllerDriver returns a controller driver with the given Volume
// Pools feature options.
func initTestControllerDriver(t *testing.T, volumePools *FeatureVolumePools) *GCFSDriver {
	t.Helper()
	c, err := cloud.NewFakeCloud()
	if err != nil {
		t.Fatalf("failed to init cloud: %v", err)
	}
	driver, err := NewGCFSDriver(&GCFSDriverConfig{
		Name:          "test-driver",
		Version:       "test-version",
		RunController: true,
		Cloud:         c,
		FeatureOptions: &GCFSDriverFeatureOptions{
			FeatureLockRelease: &FeatureLockRelease{},
			FeatureVolumePools: volumePools,
		},
	})
	if err != nil {
		t.Fatalf("failed to init driver: %v", err)
	}
	return driver
}

// fakeNodeIPs maps node names to IP addresses. A node mapped to "" has no
// internal IPv4 address.
type fakeNodeIPs map[string]string

func (f fakeNodeIPs) NodeIP(_ context.Context, nodeName string) (string, error) {
	ip, ok := f[nodeName]
	if !ok {
		return "", status.Errorf(codes.NotFound, "node %q not found", nodeName)
	}
	if ip == "" {
		return "", status.Errorf(codes.FailedPrecondition, "node %q has no internal IPv4 address", nodeName)
	}
	return ip, nil
}

func (fakeNodeIPs) DeletedNodeIP(string) (string, bool)      { return "", false }
func (fakeNodeIPs) PreviousNodeWithIP(string) (string, bool) { return "", false }

func (f fakeNodeIPs) LiveNodesWithIPs(_ context.Context, ips []string) (map[string]string, error) {
	owners := make(map[string]string)
	for _, ip := range ips {
		addr := singleIPRangeAddress(ip)
		for name, nodeIP := range f {
			if nodeIP == addr {
				owners[addr] = name
				break
			}
		}
	}
	return owners, nil
}

// unsyncedNodeIPs is fakeNodeIPs before the node cache syncs (with no live
// List available): nodes can be looked up by name, but not by IP address.
type unsyncedNodeIPs struct {
	fakeNodeIPs
}

func (unsyncedNodeIPs) LiveNodesWithIPs(context.Context, []string) (map[string]string, error) {
	return nil, status.Error(codes.Unavailable, "the node cache is not synced yet")
}

// fakeNodeIPsWithDeleted adds nodes deleted recently, mapped to the IP
// addresses they had, to fakeNodeIPs.
type fakeNodeIPsWithDeleted struct {
	fakeNodeIPs
	deleted map[string]string
}

func (f fakeNodeIPsWithDeleted) DeletedNodeIP(nodeName string) (string, bool) {
	ip, ok := f.deleted[nodeName]
	return ip, ok
}

func (f fakeNodeIPsWithDeleted) PreviousNodeWithIP(ip string) (string, bool) {
	addr := singleIPRangeAddress(ip)
	for name, deletedIP := range f.deleted {
		if deletedIP == addr {
			return name, true
		}
	}
	return "", false
}

// unavailableNodeIPs fails every lookup, as the node lookup does when neither
// the node cache nor the API server can answer.
type unavailableNodeIPs struct{}

func (unavailableNodeIPs) NodeIP(context.Context, string) (string, error) {
	return "", status.Error(codes.Unavailable, "failed to get node: the API server can't be reached")
}

func (unavailableNodeIPs) DeletedNodeIP(string) (string, bool)      { return "", false }
func (unavailableNodeIPs) PreviousNodeWithIP(string) (string, bool) { return "", false }

func (unavailableNodeIPs) LiveNodesWithIPs(context.Context, []string) (map[string]string, error) {
	return nil, status.Error(codes.Unavailable, "failed to list nodes: the API server can't be reached")
}

// publishTestService wraps volumePoolTestService to count, and optionally
// override, IP ACL updates, state changes and unfreezes.
type publishTestService struct {
	*volumePoolTestService
	updateIpAcls func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error)
	updateState  func(ctx context.Context, name, state string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error)
	unfreeze     func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error)
}

func (s *publishTestService) UpdateVolumePoolVolumeIpAcls(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
	s.count("UpdateVolumePoolVolumeIpAcls")
	if s.updateIpAcls != nil {
		return s.updateIpAcls(ctx, name, acls)
	}
	return s.volumePoolTestService.UpdateVolumePoolVolumeIpAcls(ctx, name, acls)
}

func (s *publishTestService) UpdateVolumePoolVolumeState(ctx context.Context, name, state string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
	s.count("UpdateVolumePoolVolumeState")
	if s.updateState != nil {
		return s.updateState(ctx, name, state, acls)
	}
	return s.volumePoolTestService.UpdateVolumePoolVolumeState(ctx, name, state, acls)
}

func (s *publishTestService) UnfreezeVolumePoolVolume(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
	s.count("UnfreezeVolumePoolVolume")
	if s.unfreeze != nil {
		return s.unfreeze(ctx, name, acls)
	}
	return s.volumePoolTestService.UnfreezeVolumePoolVolume(ctx, name, acls)
}

// callCount returns how often the file service was called with call, under
// the lock, for tests in which other goroutines call it.
func (s *volumePoolTestService) callCount(call string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[call]
}

// newWarmTestController returns newPublishTestController's controller, with
// --feature-volume-pool-warm.
func newWarmTestController(t *testing.T) (*controllerServer, *publishTestService) {
	t.Helper()
	cs, fs := newPublishTestController(t)
	cs.config.features.FeatureVolumePools.WarmEnabled = true
	return cs, fs
}

// setTestVolumeState puts testPublishVolumeName in state in the fake: COLD and
// WARM clear its mount point and IP ACLs.
func setTestVolumeState(t *testing.T, fs *publishTestService, state string) {
	t.Helper()
	if _, err := fs.Service.UpdateVolumePoolVolumeState(context.Background(), testPublishVolumeName, state, nil); err != nil {
		t.Fatalf("failed to make the test volume %s: %v", state, err)
	}
}

// testVolumeMountPoint returns the mount point of testPublishVolumeName in the
// fake, as a publish context.
func testVolumeMountPoint(t *testing.T, fs *publishTestService) map[string]string {
	t.Helper()
	vol, err := fs.Service.GetVolumePoolVolume(context.Background(), testPublishVolumeName)
	if err != nil {
		t.Fatalf("failed to get volume: %v", err)
	}
	return map[string]string{attrIP: vol.IpAddress, attrVolume: vol.MountName}
}

// volumeWithIpAcls returns a getVolume override that reports every volume in
// state, with IP ACLs acls.
func volumeWithIpAcls(state string, acls ...file.VolumePoolNfsExportOptions) func(context.Context, string) (*file.PoolVolume, error) {
	inState := volumeInState(state)
	return func(ctx context.Context, name string) (*file.PoolVolume, error) {
		vol, err := inState(ctx, name)
		if err != nil {
			return nil, err
		}
		vol.IpAcls = acls
		return vol, nil
	}
}

// ipAclUpdatesDisabled is an updateIpAcls override that fails like the API
// does for a project that isn't allowed to update volume IP ACLs.
func ipAclUpdatesDisabled(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
	return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume Freeze and Thaw APIs are not enabled")
}

const (
	// testPublishPool is the volume pool of testPublishVolumeName, the HOT
	// volume that newPublishTestController creates.
	testPublishPool       = "projects/test-project/locations/us-central1/volumePools/my-pool"
	testPublishVolumeName = testPublishPool + "/volumes/src-vol"
	testPublishVolumeID   = "volumepool://test-project/us-central1/my-pool/volumes/src-vol?ip=10.1.1.1"
)

// volumeInState returns a getVolume override that reports every volume in
// state. Only HOT volumes have a mount point.
func volumeInState(state string) func(context.Context, string) (*file.PoolVolume, error) {
	return func(_ context.Context, name string) (*file.PoolVolume, error) {
		vol := &file.PoolVolume{Name: name, State: state}
		if state == file.VolumePoolVolumeStateHot {
			vol.IpAddress = "10.1.1.9"
			vol.MountName = "vol_existing"
		}
		return vol, nil
	}
}

// expectCode fails the test unless err has code want.
func expectCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("got error %v (code %v), want code %v", err, got, want)
	}
}

const (
	ipA = "10.128.0.11"
	ipB = "10.128.0.12"
	ipC = "10.128.0.13"
	ipD = "10.128.0.14"
)

// newPublishTestController returns a controller whose volume pool has the HOT
// volume testPublishVolumeName, and that knows nodes node-a, node-b and node-c,
// with IP addresses ipA, ipB and ipC, and node-ipv6, which has no IPv4 address.
func newPublishTestController(t *testing.T) (*controllerServer, *publishTestService) {
	t.Helper()
	cs, fs := newVolumePoolTestController(t)
	if _, err := fs.Service.CreateVolumePoolVolume(context.Background(), testPublishPool, "src-vol", 0); err != nil {
		t.Fatalf("failed to create the test volume: %v", err)
	}
	ps := &publishTestService{volumePoolTestService: fs}
	cs.config.fileService = ps
	cs.config.volumePoolNodes = &volumePoolNodes{ips: fakeNodeIPs{
		"node-a":    ipA,
		"node-b":    ipB,
		"node-c":    ipC,
		"node-ipv6": "",
	}}
	return cs, ps
}

func publishRequest(nodeID string, mode csi.VolumeCapability_AccessMode_Mode) *csi.ControllerPublishVolumeRequest {
	return &csi.ControllerPublishVolumeRequest{
		VolumeId: testPublishVolumeID,
		NodeId:   nodeID,
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: mode},
		},
	}
}

// acl returns the IP ACL entry that publishing gives the nodes with IP
// addresses ipRanges.
func acl(accessMode string, ipRanges ...string) file.VolumePoolNfsExportOptions {
	return file.VolumePoolNfsExportOptions{
		IpRanges:        ipRanges,
		AccessMode:      accessMode,
		SquashMode:      file.VolumePoolSquashModeNoRoot,
		SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys},
	}
}

func rw(ipRanges ...string) file.VolumePoolNfsExportOptions {
	return acl(file.VolumePoolAccessModeReadWrite, ipRanges...)
}

func ro(ipRanges ...string) file.VolumePoolNfsExportOptions {
	return acl(file.VolumePoolAccessModeReadOnly, ipRanges...)
}

// newVolumeIpAcls returns the IP ACLs that the API, and the fake, give a new
// volume: read-write access for all private IPv4 ranges.
func newVolumeIpAcls() []file.VolumePoolNfsExportOptions {
	return []file.VolumePoolNfsExportOptions{{
		IpRanges:        []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"},
		AccessMode:      file.VolumePoolAccessModeReadWrite,
		SquashMode:      file.VolumePoolSquashModeNoRoot,
		SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys},
	}}
}

// setTestVolumeIpAcls sets the IP ACLs of testPublishVolumeName in the fake.
func setTestVolumeIpAcls(t *testing.T, fs *publishTestService, acls []file.VolumePoolNfsExportOptions) {
	t.Helper()
	if _, err := fs.Service.UpdateVolumePoolVolumeIpAcls(context.Background(), testPublishVolumeName, acls); err != nil {
		t.Fatalf("failed to set IP ACLs: %v", err)
	}
}

// testVolumeIpAcls returns the IP ACLs of testPublishVolumeName in the fake.
func testVolumeIpAcls(t *testing.T, fs *publishTestService) []file.VolumePoolNfsExportOptions {
	t.Helper()
	vol, err := fs.Service.GetVolumePoolVolume(context.Background(), testPublishVolumeName)
	if err != nil {
		t.Fatalf("failed to get volume: %v", err)
	}
	return vol.IpAcls
}

func TestControllerPublishVolume_VolumePool(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER

	var sixtyFourIPs []string
	for i := 1; i <= file.MaxVolumePoolIpAclRanges; i++ {
		sixtyFourIPs = append(sixtyFourIPs, fmt.Sprintf("10.0.0.%d", i))
	}
	manyRanges := []file.VolumePoolNfsExportOptions{rw(sixtyFourIPs...)}
	recoveredIPs := append(slices.Clone(sixtyFourIPs[:file.MaxVolumePoolIpAclRanges-1]), ipA)
	recoveredManyRanges := []file.VolumePoolNfsExportOptions{rw(recoveredIPs...)}

	tests := []struct {
		name string
		// initialAcls replaces the IP ACLs of the new volume, which allow all
		// private IPv4 ranges, if it is set.
		initialAcls []file.VolumePoolNfsExportOptions
		// state, if set, is the state that the volume is put in, after its
		// IP ACLs.
		state       string
		warmEnabled bool
		setup       func(cs *controllerServer, fs *publishTestService)
		req         *csi.ControllerPublishVolumeRequest
		wantCode    codes.Code
		// For requests that reach the volume: its IP ACLs afterwards, and how
		// many times they were updated, the volume's state changed, and the
		// volume was unfrozen.
		wantAcls         []file.VolumePoolNfsExportOptions
		wantUpdates      int
		wantStateChanges int
		wantUnfreezes    int
	}{
		{
			name:        "exports a new volume to the node only",
			req:         publishRequest("node-a", snw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUpdates: 1,
		},
		{
			name:        "publishing again changes nothing",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			req:         publishRequest("node-a", snw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
		},
		{
			name: "read-only publish",
			req: func() *csi.ControllerPublishVolumeRequest {
				req := publishRequest("node-a", snw)
				req.Readonly = true
				return req
			}(),
			wantAcls:    []file.VolumePoolNfsExportOptions{ro(ipA)},
			wantUpdates: 1,
		},
		{
			name:        "reader-only access mode",
			req:         publishRequest("node-a", csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY),
			wantAcls:    []file.VolumePoolNfsExportOptions{ro(ipA)},
			wantUpdates: 1,
		},
		{
			// node-b exists, so the volume is published to it: the CSI spec
			// asks for FAILED_PRECONDITION.
			name:        "single-node publish refuses a volume published to another node",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipB)},
			req:         publishRequest("node-a", snw),
			wantCode:    codes.FailedPrecondition,
		},
		{
			name:        "single-node publish refuses a volume published to another node, with wider ranges",
			initialAcls: append(newVolumeIpAcls(), rw(ipB+"/32")),
			req:         publishRequest("node-a", snw),
			wantCode:    codes.FailedPrecondition,
		},
		{
			// No node has ipD: a node that is gone left the entry.
			name:        "single-node publish replaces the entry of a node that is gone",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipD)},
			req:         publishRequest("node-a", snw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUpdates: 1,
		},
		{
			// Until the node cache syncs, it can't tell whether a node has
			// the other entry's address.
			name:        "single-node publish over another entry before the node cache syncs",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipD)},
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.volumePoolNodes = &volumePoolNodes{ips: unsyncedNodeIPs{fakeNodeIPs{"node-a": ipA}}}
			},
			req:      publishRequest("node-a", snw),
			wantCode: codes.Unavailable,
		},
		{
			name:        "single-node publish refuses a volume that looks shared",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipB), rw(ipC)},
			req:         publishRequest("node-a", snw),
			wantCode:    codes.FailedPrecondition,
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipB), rw(ipC)},
		},
		{
			name:        "single-node publish refuses a volume that looks shared, with wider ranges",
			initialAcls: append(newVolumeIpAcls(), rw(ipB, ipC)),
			req:         publishRequest("node-a", snw),
			wantCode:    codes.FailedPrecondition,
			wantAcls:    append(newVolumeIpAcls(), rw(ipB, ipC)),
		},
		{
			name:        "single-node publish refuses a volume that the node shares with another",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
			req:         publishRequest("node-a", snw),
			wantCode:    codes.FailedPrecondition,
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
		},
		{
			name:        "single-node publish refuses a volume that the node shares with another, in one entry",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA, ipB+"/32")},
			req:         publishRequest("node-a", snw),
			wantCode:    codes.FailedPrecondition,
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA, ipB+"/32")},
		},
		{
			name:        "single-node publish evicts a sole stale entry alongside the requester's own entry",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipD)},
			req:         publishRequest("node-a", snw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUpdates: 1,
		},
		{
			name:        "single-node publish treats equivalent unset-mode /32 entry as already published",
			initialAcls: []file.VolumePoolNfsExportOptions{{IpRanges: []string{ipA + "/32"}, SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys}}},
			req:         publishRequest("node-a", snw),
			wantAcls:    []file.VolumePoolNfsExportOptions{{IpRanges: []string{ipA + "/32"}, SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys}}},
		},
		{
			name: "single-node publish treats unspecified access and squash modes as already published",
			initialAcls: []file.VolumePoolNfsExportOptions{{
				IpRanges:        []string{ipA},
				AccessMode:      file.VolumePoolAccessModeUnspecified,
				SquashMode:      file.VolumePoolSquashModeUnspecified,
				SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys},
			}},
			req: publishRequest("node-a", snw),
			wantAcls: []file.VolumePoolNfsExportOptions{{
				IpRanges:        []string{ipA},
				AccessMode:      file.VolumePoolAccessModeUnspecified,
				SquashMode:      file.VolumePoolSquashModeUnspecified,
				SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys},
			}},
		},
		{
			name:        "single-node publish treats the node's /32 entry as already published",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA + "/32")},
			req:         publishRequest("node-a", snw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA + "/32")},
		},
		{
			name:        "single-node publish narrows a non-canonical /24 CIDR sharing the node's IP",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA + "/24")},
			req:         publishRequest("node-a", snw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUpdates: 1,
		},
		{
			name:        "single-node publish narrows a canonical /24 CIDR whose network address equals the node's IP",
			initialAcls: []file.VolumePoolNfsExportOptions{rw("10.128.1.0/24")},
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.volumePoolNodes = &volumePoolNodes{ips: fakeNodeIPs{"node-net": "10.128.1.0"}}
			},
			req:         publishRequest("node-net", snw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw("10.128.1.0")},
			wantUpdates: 1,
		},
		{
			name:        "republishing read-only to a node published read-write fails",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			req: func() *csi.ControllerPublishVolumeRequest {
				req := publishRequest("node-a", snw)
				req.Readonly = true
				return req
			}(),
			wantCode: codes.AlreadyExists,
			wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
		},
		{
			name:        "republishing read-write to a node published read-only fails",
			initialAcls: []file.VolumePoolNfsExportOptions{ro(ipA)},
			req:         publishRequest("node-a", snw),
			wantCode:    codes.AlreadyExists,
			wantAcls:    []file.VolumePoolNfsExportOptions{ro(ipA)},
		},
		{
			name:        "republishing with another access mode to the node's /32 entry fails",
			initialAcls: []file.VolumePoolNfsExportOptions{ro(ipA + "/32")},
			req:         publishRequest("node-a", snw),
			wantCode:    codes.AlreadyExists,
			wantAcls:    []file.VolumePoolNfsExportOptions{ro(ipA + "/32")},
		},
		{
			name:        "multi-node republishing with a reader-only mode fails",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
			req:         publishRequest("node-a", csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY),
			wantCode:    codes.AlreadyExists,
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
		},
		{
			name:        "an entry without an access mode is read-write",
			initialAcls: []file.VolumePoolNfsExportOptions{{IpRanges: []string{ipA}, SquashMode: file.VolumePoolSquashModeNoRoot}},
			req:         publishRequest("node-a", snw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUpdates: 1,
		},
		{
			name: "an entry for the node without a security flavor gets AUTH_SYS",
			initialAcls: []file.VolumePoolNfsExportOptions{{
				IpRanges:   []string{ipA},
				AccessMode: file.VolumePoolAccessModeReadWrite,
				SquashMode: file.VolumePoolSquashModeNoRoot,
			}},
			req:         publishRequest("node-a", snw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUpdates: 1,
		},
		{
			name:        "multi-node publish exports a new volume to the node only",
			req:         publishRequest("node-a", mnmw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUpdates: 1,
		},
		{
			name:        "multi-node publish groups matching options into one entry",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipB)},
			req:         publishRequest("node-a", mnmw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipB, ipA)},
			wantUpdates: 1,
		},
		{
			name:        "multi-node publish keeps the other nodes but not wider ranges",
			initialAcls: append(newVolumeIpAcls(), rw(ipB)),
			req:         publishRequest("node-a", mnmw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipB, ipA)},
			wantUpdates: 1,
		},
		{
			name:        "multi-node publish treats /32 entry as already published",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA + "/32"), rw(ipB)},
			req:         publishRequest("node-a", mnmw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA + "/32"), rw(ipB)},
		},
		{
			name:        "multi-node publish again changes nothing",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipB, ipA)},
			req:         publishRequest("node-a", mnmw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipB, ipA)},
		},
		{
			name:        "multi-node retry preserves non-first matching entry without PATCH",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
			req:         publishRequest("node-b", mnmw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
		},
		{
			name: "multi-node publish migrates node from entry without security flavor into matching entry",
			initialAcls: []file.VolumePoolNfsExportOptions{
				{IpRanges: []string{ipA}, AccessMode: file.VolumePoolAccessModeReadWrite, SquashMode: file.VolumePoolSquashModeNoRoot},
				rw(ipB),
			},
			req:         publishRequest("node-a", mnmw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipB, ipA)},
			wantUpdates: 1,
		},
		{
			// Grouping compares options as the no-change check does: unset
			// modes are the API's defaults, and a repeated flavor counts once.
			name: "multi-node publish groups the node with an entry whose options are the same once defaults are filled in",
			initialAcls: []file.VolumePoolNfsExportOptions{
				{IpRanges: []string{ipB}, SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys, file.VolumePoolSecurityFlavorAuthSys}},
			},
			req: publishRequest("node-a", mnmw),
			wantAcls: []file.VolumePoolNfsExportOptions{
				{IpRanges: []string{ipB, ipA}, SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys, file.VolumePoolSecurityFlavorAuthSys}},
			},
			wantUpdates: 1,
		},
		{
			name:        "multi-node publish sweeps confirmed-dead /32 entries while preserving live /32 entries",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipB), rw(ipD)},
			req:         publishRequest("node-a", mnmw),
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipB, ipA)},
			wantUpdates: 1,
		},
		{
			name:        "multi-node publish over the IP range limit when all 64 ranges are live",
			initialAcls: manyRanges,
			setup: func(cs *controllerServer, _ *publishTestService) {
				live := fakeNodeIPs{"node-a": ipA}
				for i := 1; i <= file.MaxVolumePoolIpAclRanges; i++ {
					live[fmt.Sprintf("live-%d", i)] = fmt.Sprintf("10.0.0.%d", i)
				}
				cs.config.volumePoolNodes = &volumePoolNodes{ips: live}
			},
			req:      publishRequest("node-a", mnmw),
			wantCode: codes.ResourceExhausted,
			wantAcls: manyRanges,
		},
		{
			name:        "multi-node publish recovers from 64-range cap by sweeping confirmed-dead /32",
			initialAcls: manyRanges,
			setup: func(cs *controllerServer, _ *publishTestService) {
				live := fakeNodeIPs{"node-a": ipA}
				// Register 63 of the 64 IPs as live; 10.0.0.64 is confirmed dead.
				for i := 1; i < file.MaxVolumePoolIpAclRanges; i++ {
					live[fmt.Sprintf("live-%d", i)] = fmt.Sprintf("10.0.0.%d", i)
				}
				cs.config.volumePoolNodes = &volumePoolNodes{ips: live}
			},
			req:         publishRequest("node-a", mnmw),
			wantAcls:    recoveredManyRanges,
			wantUpdates: 1,
		},
		{
			name:     "node not found",
			req:      publishRequest("node-missing", snw),
			wantCode: codes.NotFound,
		},
		{
			name:     "node without an IPv4 address",
			req:      publishRequest("node-ipv6", snw),
			wantCode: codes.FailedPrecondition,
		},
		{
			name: "no node lookup",
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.volumePoolNodes = nil
			},
			req:      publishRequest("node-a", snw),
			wantCode: codes.Internal,
		},
		{
			name: "node lookup unavailable",
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.volumePoolNodes = &volumePoolNodes{ips: unavailableNodeIPs{}}
			},
			req:      publishRequest("node-a", snw),
			wantCode: codes.Unavailable,
		},
		{
			name: "volume not found",
			req: func() *csi.ControllerPublishVolumeRequest {
				req := publishRequest("node-a", snw)
				req.VolumeId = "volumepool://test-project/us-central1/my-pool/volumes/missing?ip=10.1.1.1"
				return req
			}(),
			wantCode: codes.NotFound,
		},
		{
			name:     "COLD volume fails with FailedPrecondition when warm flag is off",
			state:    file.VolumePoolVolumeStateCold,
			req:      publishRequest("node-a", snw),
			wantCode: codes.FailedPrecondition,
		},
		{
			name:          "unfreezes a COLD volume for the node only",
			state:         file.VolumePoolVolumeStateCold,
			warmEnabled:   true,
			req:           publishRequest("node-a", snw),
			wantAcls:      []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUnfreezes: 1,
		},
		{
			name:        "unfreezes a COLD volume read-only",
			state:       file.VolumePoolVolumeStateCold,
			warmEnabled: true,
			req: func() *csi.ControllerPublishVolumeRequest {
				req := publishRequest("node-a", snw)
				req.Readonly = true
				return req
			}(),
			wantAcls:      []file.VolumePoolNfsExportOptions{ro(ipA)},
			wantUnfreezes: 1,
		},
		{
			// For example, the API still backs up the volume after the
			// freeze that reported it COLD.
			name:        "COLD volume held by another operation",
			state:       file.VolumePoolVolumeStateCold,
			warmEnabled: true,
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.unfreeze = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", `volume "src-vol" has an ongoing operation`)
				}
			},
			req:           publishRequest("node-a", snw),
			wantCode:      codes.Aborted,
			wantUnfreezes: 1,
		},
		{
			// Retrying doesn't help until the project is allowed to use the
			// freeze and thaw calls.
			name:        "unfreezing not enabled for the project",
			state:       file.VolumePoolVolumeStateCold,
			warmEnabled: true,
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.unfreeze = ipAclUpdatesDisabled
			},
			req:           publishRequest("node-a", snw),
			wantCode:      codes.FailedPrecondition,
			wantUnfreezes: 1,
		},
		{
			name: "volume still being created",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeInState(file.VolumePoolVolumeStateCreating)
			},
			req:      publishRequest("node-a", snw),
			wantCode: codes.Aborted,
		},
		{
			name:     "WARM volume fails with FailedPrecondition when warm flag is off",
			state:    file.VolumePoolVolumeStateWarm,
			req:      publishRequest("node-a", snw),
			wantCode: codes.FailedPrecondition,
		},
		{
			name:             "makes a WARM volume HOT for the node only",
			state:            file.VolumePoolVolumeStateWarm,
			warmEnabled:      true,
			req:              publishRequest("node-a", snw),
			wantAcls:         []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantStateChanges: 1,
		},
		{
			name:        "WARM volume held by another operation",
			state:       file.VolumePoolVolumeStateWarm,
			warmEnabled: true,
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", `volume "src-vol" cannot be updated: another operation is in progress on it`)
				}
			},
			req:              publishRequest("node-a", snw),
			wantCode:         codes.Aborted,
			wantStateChanges: 1,
		},
		{
			name:        "making a WARM volume HOT not enabled for the project",
			state:       file.VolumePoolVolumeStateWarm,
			warmEnabled: true,
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = func(ctx context.Context, name, _ string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return ipAclUpdatesDisabled(ctx, name, acls)
				}
			},
			req:              publishRequest("node-a", snw),
			wantCode:         codes.FailedPrecondition,
			wantStateChanges: 1,
		},
		{
			// The node's entry is the plan for a WARM volume too, so a
			// read-only publish makes it HOT read-only.
			name:        "makes a WARM volume HOT read-only",
			state:       file.VolumePoolVolumeStateWarm,
			warmEnabled: true,
			req: func() *csi.ControllerPublishVolumeRequest {
				req := publishRequest("node-a", mnmw)
				req.Readonly = true
				return req
			}(),
			wantAcls:         []file.VolumePoolNfsExportOptions{ro(ipA)},
			wantStateChanges: 1,
		},
		{
			name: "HOT volume without a mount point",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) {
					return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateHot}, nil
				}
			},
			req:      publishRequest("node-a", snw),
			wantCode: codes.Aborted,
		},
		{
			// For example, the volume's instance is being recovered.
			name: "unspecified-state volume without a mount point",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeInState(file.VolumePoolVolumeStateUnspecified)
			},
			req:      publishRequest("node-a", snw),
			wantCode: codes.Aborted,
		},
		{
			name: "volume busy with another operation",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "another operation is in progress")
				}
			},
			req:         publishRequest("node-a", snw),
			wantCode:    codes.Aborted,
			wantUpdates: 1,
		},
		{
			// Retrying doesn't help until the project is allowed to update
			// volume IP ACLs.
			name: "IP ACL updates not enabled for the project",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateIpAcls = ipAclUpdatesDisabled
			},
			req:         publishRequest("node-a", snw),
			wantCode:    codes.FailedPrecondition,
			wantUpdates: 1,
		},
		{
			name: "volume deleted before its IP ACLs are updated",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found")
				}
			},
			req:         publishRequest("node-a", snw),
			wantCode:    codes.NotFound,
			wantUpdates: 1,
		},
		{
			name: "another operation holding the volume lock blocks publishing",
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.volumeLocks.TryAcquire(testPublishVolumeName)
			},
			req:      publishRequest("node-a", snw),
			wantCode: codes.Aborted,
		},
		{
			name: "Volume Pools feature disabled",
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.features.FeatureVolumePools.Enabled = false
			},
			req:      publishRequest("node-a", snw),
			wantCode: codes.Unimplemented,
		},
		{
			name: "malformed volume pool volume ID",
			req: func() *csi.ControllerPublishVolumeRequest {
				req := publishRequest("node-a", snw)
				req.VolumeId = "volumepool://test-project/us-central1/my-pool/volumes/src-vol/extra?ip=10.1.1.1"
				return req
			}(),
			wantCode: codes.InvalidArgument,
		},
		{
			name: "missing volume ID",
			req: func() *csi.ControllerPublishVolumeRequest {
				req := publishRequest("node-a", snw)
				req.VolumeId = ""
				return req
			}(),
			wantCode: codes.InvalidArgument,
		},
		{
			name:     "missing node ID",
			req:      publishRequest("", snw),
			wantCode: codes.InvalidArgument,
		},
		{
			name: "missing volume capability",
			req: func() *csi.ControllerPublishVolumeRequest {
				req := publishRequest("node-a", snw)
				req.VolumeCapability = nil
				return req
			}(),
			wantCode: codes.InvalidArgument,
		},
		{
			name: "block access type",
			req: func() *csi.ControllerPublishVolumeRequest {
				req := publishRequest("node-a", snw)
				req.VolumeCapability.AccessType = &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}
				return req
			}(),
			wantCode: codes.InvalidArgument,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			cs.config.features.FeatureVolumePools.WarmEnabled = tc.warmEnabled
			if tc.initialAcls != nil {
				setTestVolumeIpAcls(t, fs, tc.initialAcls)
			}
			if tc.state != "" {
				setTestVolumeState(t, fs, tc.state)
			}
			if tc.setup != nil {
				tc.setup(cs, fs)
			}
			before := testVolumeIpAcls(t, fs)

			resp, err := cs.ControllerPublishVolume(ctx, tc.req)
			expectCode(t, err, tc.wantCode)
			// Every publish returns the volume's current mount point, which
			// changes when the volume is unfrozen or made HOT.
			if err == nil {
				if diff := cmp.Diff(testVolumeMountPoint(t, fs), resp.GetPublishContext()); diff != "" {
					t.Errorf("PublishContext mismatch (-want +got):\n%s", diff)
				}
			}
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != tc.wantUpdates {
				t.Errorf("IP ACLs updated %d times, want %d", got, tc.wantUpdates)
			}
			if got := fs.calls["UpdateVolumePoolVolumeState"]; got != tc.wantStateChanges {
				t.Errorf("state changed %d times, want %d", got, tc.wantStateChanges)
			}
			if got := fs.calls["UnfreezeVolumePoolVolume"]; got != tc.wantUnfreezes {
				t.Errorf("volume unfrozen %d times, want %d", got, tc.wantUnfreezes)
			}
			after := testVolumeIpAcls(t, fs)
			if err != nil {
				// A failed publish leaves the IP ACLs as they were.
				if diff := cmp.Diff(before, after); diff != "" {
					t.Errorf("IP ACLs changed although the publish failed (-before +after):\n%s", diff)
				}
			}
			if tc.wantAcls != nil {
				if diff := cmp.Diff(tc.wantAcls, after); diff != "" {
					t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
				}
			}
		})
	}
}

// Without the Volume Pools feature, the controller doesn't advertise
// PUBLISH_UNPUBLISH_VOLUME: both calls return Unimplemented, whatever the
// request, as they did before they were implemented.
func TestControllerPublishUnpublish_FeatureOff(t *testing.T) {
	ctx := context.Background()
	featureOff := func(cs *controllerServer) { cs.config.features.FeatureVolumePools.Enabled = false }
	for _, tc := range []struct {
		name     string
		setup    func(cs *controllerServer)
		volumeID string
	}{
		{name: "volume pool volume", setup: featureOff, volumeID: testPublishVolumeID},
		{name: "instance volume", setup: featureOff, volumeID: "modeInstance/us-central1-c/myinstance/myshare"},
		{name: "no volume ID", setup: featureOff, volumeID: ""},
		{name: "no feature options", setup: func(cs *controllerServer) { cs.config.features = nil }, volumeID: testPublishVolumeID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			tc.setup(cs)

			pubReq := publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
			pubReq.VolumeId = tc.volumeID
			_, err := cs.ControllerPublishVolume(ctx, pubReq)
			expectCode(t, err, codes.Unimplemented)

			_, err = cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: tc.volumeID, NodeId: "node-a"})
			expectCode(t, err, codes.Unimplemented)

			if len(fs.calls) != 0 {
				t.Errorf("file service called %v, want no calls", fs.calls)
			}
		})
	}
}

func TestControllerUnpublishVolume_VolumePool(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name        string
		initialAcls []file.VolumePoolNfsExportOptions
		setup       func(cs *controllerServer, fs *publishTestService)
		volumeID    string
		nodeID      string
		wantCode    codes.Code
		wantAcls    []file.VolumePoolNfsExportOptions
		wantUpdates int
	}{
		{
			name:        "removes the node",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			nodeID:      "node-a",
			wantAcls:    nil,
			wantUpdates: 1,
		},
		{
			name:        "already empty HOT volume stays HOT with warm flag off",
			initialAcls: []file.VolumePoolNfsExportOptions{},
			nodeID:      "node-a",
			wantAcls:    []file.VolumePoolNfsExportOptions{},
			wantUpdates: 0,
		},
		{
			name:        "keeps the other nodes",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
			nodeID:      "node-a",
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipB)},
			wantUpdates: 1,
		},
		{
			name:        "removes the node from an entry with several ranges",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA, ipB)},
			nodeID:      "node-a",
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipB)},
			wantUpdates: 1,
		},
		{
			name:        "removes the node's /32 entry",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA + "/32")},
			nodeID:      "node-a",
			wantUpdates: 1,
		},
		{
			name:        "node not published",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipB)},
			nodeID:      "node-a",
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipB)},
		},
		{
			name:        "node not published leaves a new volume's IP ACLs",
			initialAcls: newVolumeIpAcls(),
			nodeID:      "node-a",
			wantAcls:    newVolumeIpAcls(),
		},
		{
			name:        "empty node ID removes every node",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
			nodeID:      "",
			wantAcls:    nil,
			wantUpdates: 1,
		},
		{
			name:        "empty node ID removes wider ranges too",
			initialAcls: append(newVolumeIpAcls(), rw(ipA)),
			nodeID:      "",
			wantAcls:    nil,
			wantUpdates: 1,
		},
		{
			name:        "node not found leaves the IP ACLs",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			nodeID:      "node-missing",
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
		},
		{
			// node-gone is gone, but the controller saw it deleted.
			name:        "removes the address of a deleted node",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipD)},
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.volumePoolNodes = &volumePoolNodes{ips: fakeNodeIPsWithDeleted{
					fakeNodeIPs: fakeNodeIPs{"node-a": ipA},
					deleted:     map[string]string{"node-gone": ipD},
				}}
			},
			nodeID:      "node-gone",
			wantAcls:    nil,
			wantUpdates: 1,
		},
		{
			// GKE deleted node-a and created it again with address ipA; it
			// had address ipD before.
			name:        "removes the old and new addresses of a node created again",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipD), rw(ipA), rw(ipB)},
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.volumePoolNodes = &volumePoolNodes{ips: fakeNodeIPsWithDeleted{
					fakeNodeIPs: fakeNodeIPs{"node-a": ipA, "node-b": ipB},
					deleted:     map[string]string{"node-a": ipD},
				}}
			},
			nodeID:      "node-a",
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipB)},
			wantUpdates: 1,
		},
		{
			name:        "node without an IPv4 address leaves the IP ACLs",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			nodeID:      "node-ipv6",
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
		},
		{
			name:        "no node lookup",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.volumePoolNodes = nil
			},
			nodeID:   "node-a",
			wantCode: codes.Internal,
		},
		{
			// Unlike a node that is gone, a lookup that fails doesn't tell
			// whether the node can still mount the volume.
			name:        "node lookup unavailable",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.volumePoolNodes = &volumePoolNodes{ips: unavailableNodeIPs{}}
			},
			nodeID:   "node-a",
			wantCode: codes.Unavailable,
		},
		{
			name:     "volume not found",
			volumeID: "volumepool://test-project/us-central1/my-pool/volumes/missing?ip=10.1.1.1",
			nodeID:   "node-a",
		},
		{
			// A COLD volume has no IP ACLs: the API requires them to be
			// empty to freeze it. If they listed the node anyway,
			// unpublishing wouldn't update them.
			name: "COLD volume",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls(file.VolumePoolVolumeStateCold, rw(ipA))
			},
			nodeID: "node-a",
		},
		{
			// Likewise, the API requires the IP ACLs to be empty to make a
			// volume WARM.
			name: "WARM volume",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls(file.VolumePoolVolumeStateWarm, rw(ipA))
			},
			nodeID: "node-a",
		},
		{
			// A volume being created can't have been published yet, so
			// there is nothing to remove.
			name: "volume still being created",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeInState(file.VolumePoolVolumeStateCreating)
			},
			nodeID: "node-a",
		},
		{
			name:        "volume busy with another operation",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "another operation is in progress")
				}
			},
			nodeID:      "node-a",
			wantCode:    codes.Aborted,
			wantUpdates: 1,
		},
		{
			name:        "IP ACL updates not enabled for the project",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateIpAcls = ipAclUpdatesDisabled
			},
			nodeID:      "node-a",
			wantCode:    codes.FailedPrecondition,
			wantUpdates: 1,
		},
		{
			// The fake still has the volume: the PATCH simulates its
			// deletion after the GET.
			name:        "volume deleted before its IP ACLs are updated",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found")
				}
			},
			nodeID:      "node-a",
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUpdates: 1,
		},
		{
			name: "another operation holding the volume lock blocks unpublishing",
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.volumeLocks.TryAcquire(testPublishVolumeName)
			},
			nodeID:   "node-a",
			wantCode: codes.Aborted,
		},
		{
			name: "Volume Pools feature disabled",
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.features.FeatureVolumePools.Enabled = false
			},
			nodeID:   "node-a",
			wantCode: codes.Unimplemented,
		},
		{
			name:     "malformed volume pool volume ID",
			volumeID: "volumepool://test-project/us-central1/my-pool/volumes/?ip=10.1.1.1",
			nodeID:   "node-a",
			wantCode: codes.InvalidArgument,
		},
		{
			name:     "not a volume pool volume",
			volumeID: "modeInstance/us-central1-c/myinstance/myshare",
			nodeID:   "node-a",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			if tc.initialAcls != nil {
				setTestVolumeIpAcls(t, fs, tc.initialAcls)
			}
			if tc.setup != nil {
				tc.setup(cs, fs)
			}
			volumeID := tc.volumeID
			if volumeID == "" {
				volumeID = testPublishVolumeID
			}
			before := testVolumeIpAcls(t, fs)

			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: volumeID, NodeId: tc.nodeID})
			expectCode(t, err, tc.wantCode)
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != tc.wantUpdates {
				t.Errorf("IP ACLs updated %d times, want %d", got, tc.wantUpdates)
			}
			if got := fs.calls["UpdateVolumePoolVolumeState"]; got != 0 {
				t.Errorf("state changed %d times with warm flag off, want 0", got)
			}
			after := testVolumeIpAcls(t, fs)
			switch {
			case err != nil:
				// A failed unpublish leaves the IP ACLs as they were.
				if diff := cmp.Diff(before, after); diff != "" {
					t.Errorf("IP ACLs changed although the unpublish failed (-before +after):\n%s", diff)
				}
			case tc.initialAcls != nil:
				if diff := cmp.Diff(tc.wantAcls, after); diff != "" {
					t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
				}
			}
		})
	}

	t.Run("missing volume ID", func(t *testing.T) {
		cs, _ := newPublishTestController(t)
		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{NodeId: "node-a"})
		expectCode(t, err, codes.InvalidArgument)
	})
}

// An actor's life in Substrate: resumes and suspends on different nodes, and a
// crash, after which Substrate reverts the actor, which unpublishes its volume
// from the node it ran on, before resuming it elsewhere. The volume starts
// with the IP ACLs that the API gives a new volume.
func TestControllerPublishUnpublish_ActorLifecycle(t *testing.T) {
	ctx := context.Background()
	cs, fs := newPublishTestController(t)
	if diff := cmp.Diff(newVolumeIpAcls(), testVolumeIpAcls(t, fs)); diff != "" {
		t.Fatalf("IP ACLs of the new volume mismatch (-want +got):\n%s", diff)
	}
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	publish := func(nodeID string) func() error {
		return func() error { _, err := cs.ControllerPublishVolume(ctx, publishRequest(nodeID, snw)); return err }
	}
	unpublish := func(nodeID string) func() error {
		return func() error {
			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: nodeID})
			return err
		}
	}

	steps := []struct {
		name        string
		call        func() error
		wantCode    codes.Code
		wantAcls    []file.VolumePoolNfsExportOptions
		wantUpdates int // total so far
	}{
		{name: "resume on node A", call: publish("node-a"), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantUpdates: 1},
		{name: "resume workflow re-entered", call: publish("node-a"), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantUpdates: 1},
		{name: "suspend on node A", call: unpublish("node-a"), wantAcls: nil, wantUpdates: 2},
		{name: "resume on node B", call: publish("node-b"), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipB)}, wantUpdates: 3},
		{name: "crash on B, resume on node C before reverting", call: publish("node-c"), wantCode: codes.FailedPrecondition, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipB)}, wantUpdates: 3},
		{name: "revert unpublishes from node B", call: unpublish("node-b"), wantAcls: nil, wantUpdates: 4},
		{name: "resume on node C", call: publish("node-c"), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipC)}, wantUpdates: 5},
		{name: "late unpublish from node B", call: unpublish("node-b"), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipC)}, wantUpdates: 5},
		{name: "delete on node C", call: unpublish("node-c"), wantAcls: nil, wantUpdates: 6},
	}
	for _, step := range steps {
		if code := status.Code(step.call()); code != step.wantCode {
			t.Fatalf("%s: got code %v, want %v", step.name, code, step.wantCode)
		}
		if diff := cmp.Diff(step.wantAcls, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("%s: IP ACLs mismatch (-want +got):\n%s", step.name, diff)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != step.wantUpdates {
			t.Errorf("%s: IP ACLs updated %d times in total, want %d", step.name, got, step.wantUpdates)
		}
	}
}

// With Volume Pools on, the controller advertises PUBLISH_UNPUBLISH_VOLUME, and
// csi-provisioner then watches VolumeAttachments, so that it doesn't delete a
// volume that is still attached. The base ClusterRole omits volumeattachments
// (only feature-on deployments need them), while the volumepool and substrate
// overlay RBAC patches append exact get/list/watch permissions on
// storage.k8s.io/volumeattachments to gcp-filestore-csi-provisioner-role.
func TestProvisionerRoleAllowsVolumeAttachments(t *testing.T) {
	const manifest = "../../deploy/kubernetes/base/controller/setup_cluster.yaml"
	const roleName = "gcp-filestore-csi-provisioner-role"
	const bindingName = "gcp-filestore-csi-provisioner-binding"
	const controllerSA = "gcp-filestore-csi-controller-sa"

	driver := initTestControllerDriver(t, &FeatureVolumePools{Enabled: true, KubeClient: fake.NewSimpleClientset()})
	if err := driver.ValidateControllerServiceRequest(csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME); err != nil {
		t.Fatalf("PUBLISH_UNPUBLISH_VOLUME is not advertised with Volume Pools on: %v", err)
	}

	f, err := os.Open(manifest)
	if err != nil {
		t.Fatalf("failed to open %s: %v", manifest, err)
	}
	defer f.Close()

	var role *rbacv1.ClusterRole
	var binding *rbacv1.ClusterRoleBinding
	decoder := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("failed to decode YAML document from %s: %v", manifest, err)
		}
		var meta metav1.TypeMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			t.Fatalf("failed to decode TypeMeta from %s: %v", manifest, err)
		}
		switch meta.Kind {
		case "ClusterRole":
			var cr rbacv1.ClusterRole
			if err := json.Unmarshal(raw, &cr); err != nil {
				t.Fatalf("failed to decode ClusterRole from %s: %v", manifest, err)
			}
			if cr.Name == roleName {
				role = &cr
			}
		case "ClusterRoleBinding":
			var crb rbacv1.ClusterRoleBinding
			if err := json.Unmarshal(raw, &crb); err != nil {
				t.Fatalf("failed to decode ClusterRoleBinding from %s: %v", manifest, err)
			}
			if crb.Name == bindingName {
				binding = &crb
			}
		}
	}

	if role == nil {
		t.Fatalf("ClusterRole %s not found in %s", roleName, manifest)
	}
	for _, rule := range role.Rules {
		if slices.Contains(rule.APIGroups, "*") || slices.Contains(rule.Resources, "*") || slices.Contains(rule.Verbs, "*") {
			t.Errorf("ClusterRole %s has wildcard rule %+v", roleName, rule)
		}
		if slices.Contains(rule.Resources, "volumeattachments") {
			t.Errorf("base ClusterRole %s in %s must not grant volumeattachments (overlay-only)", roleName, manifest)
		}
	}
	// Verify exact read-only get/list/watch allowlist on core/nodes in base.
	wantVerbs := []string{"get", "list", "watch"}
	foundNodes := false
	for _, rule := range role.Rules {
		if !slices.Contains(rule.APIGroups, "") {
			continue
		}
		for _, res := range rule.Resources {
			if strings.HasPrefix(res, "nodes/") {
				t.Errorf("ClusterRole %s grants unexpected subresource rule /%s: %+v", roleName, res, rule)
			}
		}
		if !slices.Contains(rule.Resources, "nodes") {
			continue
		}
		foundNodes = true
		gotVerbs := slices.Clone(rule.Verbs)
		slices.Sort(gotVerbs)
		if diff := cmp.Diff(wantVerbs, gotVerbs); diff != "" {
			t.Errorf("ClusterRole %s verbs for /nodes mismatch (-want +got):\n%s", roleName, diff)
		}
	}
	if !foundNodes {
		t.Errorf("ClusterRole %s in %s has no rule for /nodes", roleName, manifest)
	}

	// Verify both VolumePool overlays append exact get/list/watch on
	// storage.k8s.io/volumeattachments via JSON6902 patch.
	for _, overlay := range []string{"volumepool", "substrate"} {
		patchPath := fmt.Sprintf("../../deploy/kubernetes/overlays/%s/rbac_patch.yaml", overlay)
		patchData, err := os.ReadFile(patchPath)
		if err != nil {
			t.Fatalf("failed to read %s: %v", patchPath, err)
		}
		var ops []struct {
			Op    string            `json:"op"`
			Path  string            `json:"path"`
			Value rbacv1.PolicyRule `json:"value"`
		}
		if err := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(string(patchData)), 4096).Decode(&ops); err != nil {
			t.Fatalf("failed to decode %s: %v", patchPath, err)
		}
		foundVA := false
		for _, op := range ops {
			if op.Op != "add" || op.Path != "/rules/-" {
				continue
			}
			if !slices.Contains(op.Value.Resources, "volumeattachments") {
				continue
			}
			foundVA = true
			if diff := cmp.Diff([]string{"storage.k8s.io"}, op.Value.APIGroups); diff != "" {
				t.Errorf("%s apiGroups mismatch (-want +got):\n%s", patchPath, diff)
			}
			if diff := cmp.Diff([]string{"volumeattachments"}, op.Value.Resources); diff != "" {
				t.Errorf("%s resources mismatch (-want +got):\n%s", patchPath, diff)
			}
			gotVerbs := slices.Clone(op.Value.Verbs)
			slices.Sort(gotVerbs)
			if diff := cmp.Diff(wantVerbs, gotVerbs); diff != "" {
				t.Errorf("%s verbs mismatch (-want +got):\n%s", patchPath, diff)
			}
		}
		if !foundVA {
			t.Errorf("%s does not append storage.k8s.io/volumeattachments rule", patchPath)
		}
	}

	if binding == nil {
		t.Fatalf("ClusterRoleBinding %s not found in %s", bindingName, manifest)
	}
	if binding.RoleRef.APIGroup != "rbac.authorization.k8s.io" || binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != roleName {
		t.Errorf("ClusterRoleBinding %s roleRef = %+v, want rbac.authorization.k8s.io/ClusterRole/%s", bindingName, binding.RoleRef, roleName)
	}
	boundSA := false
	for _, subj := range binding.Subjects {
		if subj.Kind == "ServiceAccount" && subj.Name == controllerSA && subj.Namespace == "gcp-filestore-csi-driver" {
			boundSA = true
		}
	}
	if !boundSA {
		t.Errorf("ClusterRoleBinding %s subjects = %+v, want ServiceAccount gcp-filestore-csi-driver/%s", bindingName, binding.Subjects, controllerSA)
	}
}

func counterValue(t *testing.T, mm *metrics.MetricsManager, metricName string) float64 {
	t.Helper()
	families, err := mm.GetRegistry().Gather()
	if err != nil {
		t.Fatalf("failed to gather metrics: %v", err)
	}
	for _, f := range families {
		if f.GetName() == metricName && len(f.GetMetric()) == 1 {
			return f.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatalf("metrics missing %s: %v", metricName, families)
	return 0
}

// Only removing a stale node's entry counts as an eviction, which is logged as
// a warning and counted in a metric: removing wider ranges, such as those of a
// new volume, is expected.
func TestPlanVolumePoolPublish_Evicted(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	mnro := csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY
	mnsw := csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER
	for _, tc := range []struct {
		name        string
		current     []file.VolumePoolNfsExportOptions
		mode        csi.VolumeCapability_AccessMode_Mode
		rule        file.VolumePoolNfsExportOptions
		wantAcls    []file.VolumePoolNfsExportOptions
		wantEvicted []string
	}{
		{name: "new volume", current: newVolumeIpAcls(), mode: snw, rule: rw(ipA), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}},
		{name: "published to the node", current: []file.VolumePoolNfsExportOptions{rw(ipA)}, mode: snw, rule: rw(ipA), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}},
		{name: "published to a gone node", current: []file.VolumePoolNfsExportOptions{rw(ipD)}, mode: snw, rule: rw(ipA), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantEvicted: []string{ipD}},
		{name: "published to a gone node, with wider ranges", current: append(newVolumeIpAcls(), rw(ipD+"/32")), mode: snw, rule: rw(ipA), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantEvicted: []string{ipD + "/32"}},
		{name: "single-node requester plus sole gone node evicts gone node", current: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipD)}, mode: snw, rule: rw(ipA), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantEvicted: []string{ipD}},
		{name: "single-node duplicate requester /32 deduplicates without eviction", current: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipA + "/32")}, mode: snw, rule: rw(ipA), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}},
		{name: "single-node duplicate gone /32 evicts both", current: []file.VolumePoolNfsExportOptions{rw(ipD), rw(ipD + "/32")}, mode: snw, rule: rw(ipA), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantEvicted: []string{ipD, ipD + "/32"}},
		{name: "multi-node preserves live node", current: append(newVolumeIpAcls(), rw(ipB)), mode: mnmw, rule: rw(ipA), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipB, ipA)}},
		{name: "multi-node RWX sweeps dead /32 and preserves live node", current: []file.VolumePoolNfsExportOptions{rw(ipB), rw(ipD)}, mode: mnmw, rule: rw(ipA), wantAcls: []file.VolumePoolNfsExportOptions{rw(ipB, ipA)}, wantEvicted: []string{ipD}},
		{name: "multi-node ROX sweeps dead /32 and preserves live reader", current: []file.VolumePoolNfsExportOptions{ro(ipB), ro(ipD + "/32")}, mode: mnro, rule: ro(ipA), wantAcls: []file.VolumePoolNfsExportOptions{ro(ipB, ipA)}, wantEvicted: []string{ipD + "/32"}},
		{name: "MULTI_NODE_SINGLE_WRITER evicts dead writer while preserving live RO reader", current: []file.VolumePoolNfsExportOptions{rw(ipD), ro(ipB)}, mode: mnsw, rule: rw(ipA), wantAcls: []file.VolumePoolNfsExportOptions{ro(ipB), rw(ipA)}, wantEvicted: []string{ipD}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, _ := newPublishTestController(t)
			gotAcls, evicted, err := cs.planVolumePoolPublish(ctx, testPublishVolumeName, "node-a", tc.mode, tc.current, tc.rule)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.wantAcls, gotAcls); diff != "" {
				t.Errorf("planned IP ACLs mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantEvicted, evicted); diff != "" {
				t.Errorf("evicted IP ranges mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSameIP(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{ipA, ipA, true},
		{ipA + "/32", ipA, true},
		{ipA, ipA + "/32", true},
		{ipA + "/32", ipA + "/32", true},
		{ipA, ipB, false},
		{ipA + "/24", ipA, false},
		{"10.128.1.0/24", "10.128.1.0", false},
		{"fd00::1", "fd00::1", false},
		{"::ffff:" + ipA, ipA, false},
		{"::ffff:" + ipA, "::ffff:" + ipA, false},
		{"::ffff:" + ipA + "/128", ipA, false},
		{"::ffff:" + ipA + "/128", "::ffff:" + ipA + "/128", false},
		{"not-an-ip", "not-an-ip", false},
	} {
		if got := sameIP(tc.a, tc.b); got != tc.want {
			t.Errorf("sameIP(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}

	// Verify IPv4-mapped IPv6 addresses are rejected consistently across every
	// IP range helper.
	for _, mapped := range []string{"::ffff:" + ipA, "::ffff:" + ipA + "/128"} {
		if isSingleIPRange(mapped) {
			t.Errorf("isSingleIPRange(%q) = true, want false", mapped)
		}
		if got := singleIPRangeAddress(mapped); got != mapped {
			t.Errorf("singleIPRangeAddress(%q) = %q, want unchanged %q", mapped, got, mapped)
		}
		if got := canonicalIpRange(mapped); got != mapped {
			t.Errorf("canonicalIpRange(%q) = %q, want unchanged %q", mapped, got, mapped)
		}
	}
}

func TestVolumePoolPublishedTracker(t *testing.T) {
	t.Run("lru_eviction_and_read_hit_promotion", func(t *testing.T) {
		tr := &volumePoolPublishedTracker{maxSize: 2}
		tr.record("vol-1", "node-a", ipA, false, nil, nil)
		tr.record("vol-2", "node-b", ipB, false, nil, nil)
		// Touch vol-1 via read hit so vol-2 becomes the LRU victim.
		if ip, ok := tr.nodeIP("vol-1", "node-a"); !ok || ip != ipA {
			t.Fatalf("nodeIP(vol-1, node-a) = %q, %v; want %q, true", ip, ok, ipA)
		}
		tr.record("vol-3", "node-c", ipC, false, nil, nil)
		if _, ok := tr.nodeIP("vol-2", "node-b"); ok {
			t.Errorf("expected vol-2 to be evicted after vol-1 read promotion")
		}
		if !tr.isPublishedToNode("vol-1", "node-a", ipA) {
			t.Errorf("expected vol-1 to survive eviction after nodeIP read hit")
		}
		// Promote vol-3 via otherPublishedNodesWithIP hit, then evict vol-1.
		if others := tr.otherPublishedNodesWithIP("vol-3", "node-x", ipC); !slices.Equal(others, []string{"node-c"}) {
			t.Fatalf("otherPublishedNodesWithIP(vol-3) = %v; want [node-c]", others)
		}
		tr.record("vol-4", "node-d", ipD, false, nil, nil)
		if tr.isPublishedToNode("vol-1", "node-a", ipA) {
			t.Errorf("expected vol-1 to be evicted after vol-3 read promotion")
		}
		if !tr.isPublishedToNode("vol-3", "node-c", ipC) {
			t.Errorf("expected vol-3 to survive eviction")
		}
	})

	t.Run("forget_and_pruned_nodes", func(t *testing.T) {
		tr := &volumePoolPublishedTracker{maxSize: 10}
		tr.record("vol-1", "node-a", ipA, false, nil, nil)
		tr.record("vol-1", "node-b", ipB, false, nil, nil)
		tr.forgetNode("vol-1", "node-a")
		if len(tr.entries) != 1 || tr.order.Len() != 1 {
			t.Fatalf("after forgetting one of two nodes: entries=%d order=%d, want 1, 1", len(tr.entries), tr.order.Len())
		}
		tr.forgetNode("vol-1", "node-b")
		if len(tr.entries) != 0 || tr.order.Len() != 0 {
			t.Fatalf("after forgetting last node: entries=%d order=%d, want 0, 0", len(tr.entries), tr.order.Len())
		}

		tr.record("vol-2", "node-a", ipA, false, nil, nil)
		tr.record("vol-2", "node-z", ipA, false, nil, []string{"node-a"})
		if tr.isPublishedToNode("vol-2", "node-a", ipA) {
			t.Errorf("expected pruned node-a to be removed on record")
		}
		if !tr.isPublishedToNode("vol-2", "node-z", ipA) {
			t.Errorf("expected node-z to be recorded")
		}
		tr.forgetNodeAndIPs("vol-2", "node-z", ipA)
		if len(tr.entries) != 0 || tr.order.Len() != 0 {
			t.Fatalf("after forgetNodeAndIPs clearing all nodes: entries=%d order=%d, want 0, 0", len(tr.entries), tr.order.Len())
		}
	})

	t.Run("otherPublishedNodesWithIP_lexicographic_ordering", func(t *testing.T) {
		tr := &volumePoolPublishedTracker{}
		tr.record("vol-1", "node-z", ipA, false, nil, nil)
		tr.record("vol-1", "node-b", ipA, false, nil, nil)
		tr.record("vol-1", "node-m", ipA, false, nil, nil)
		got := tr.otherPublishedNodesWithIP("vol-1", "node-a", ipA)
		if diff := cmp.Diff([]string{"node-b", "node-m", "node-z"}, got); diff != "" {
			t.Errorf("otherPublishedNodesWithIP(exclude node-a) mismatch (-want +got):\n%s", diff)
		}
		all := tr.otherPublishedNodesWithIP("vol-1", "node-b", ipA)
		if diff := cmp.Diff([]string{"node-m", "node-z"}, all); diff != "" {
			t.Errorf("otherPublishedNodesWithIP(exclude node-b) mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("concurrent_access", func(t *testing.T) {
		tr := &volumePoolPublishedTracker{maxSize: 8}
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			vol := fmt.Sprintf("vol-%d", i%12)
			node := fmt.Sprintf("node-%d", i)
			ip := fmt.Sprintf("10.128.5.%d", i+1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 25; j++ {
					tr.record(vol, node, ip, j%3 == 0, nil, nil)
					_, _ = tr.nodeIP(vol, node)
					_ = tr.isPublishedToNode(vol, node, ip)
					_ = tr.otherPublishedNodesWithIP(vol, "other", ip)
					if j%5 == 0 {
						tr.forgetNode(vol, node)
					}
					if j%7 == 0 {
						tr.forgetNodeAndIPs(vol, node, ip)
					}
				}
			}()
		}
		wg.Wait()
	})
}

// A publish that removes stale node entries counts an eviction in
// filestorecsi_volume_pool_publish_eviction_total. Publishing again, or
// refusing a volume published to another node, doesn't.
func TestControllerPublishVolume_CountsEvictions(t *testing.T) {
	ctx := context.Background()
	mm := metrics.NewMetricsManager()
	mm.RegisterVolumePoolPublishEvictionCountMetric()
	cs, fs := newPublishTestController(t)
	cs.config.metricsManager = mm
	logs := captureKlog(t)
	// The counter is global, so other tests may have counted evictions too.
	evictions := func() float64 {
		return counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total")
	}
	start := evictions()

	// The volume has the entry of a node that is gone.
	setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipD)})
	for _, step := range []struct {
		node     string
		wantCode codes.Code
		// want is the number of evictions counted since the start.
		want float64
	}{
		{node: "node-a", want: 1},                                     // replaces the stale entry
		{node: "node-a", want: 1},                                     // publishes again
		{node: "node-b", wantCode: codes.FailedPrecondition, want: 1}, // published to node-a
	} {
		_, err := cs.ControllerPublishVolume(ctx, publishRequest(step.node, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
		if code := status.Code(err); code != step.wantCode {
			t.Fatalf("ControllerPublishVolume(%s) error = %v, want code %v", step.node, err, step.wantCode)
		}
		if got := evictions() - start; got != step.want {
			t.Errorf("after publishing to %s: %v evictions counted, want %v", step.node, got, step.want)
		}
	}
	if got := logs(); !strings.Contains(got, "event=volumepool_publish_stale_acl_evicted") {
		t.Errorf("expected eviction log event key, got:\n%s", got)
	}
}

func TestIsSingleIPRange(t *testing.T) {
	for r, want := range map[string]bool{
		"10.0.0.1":       true,
		"10.0.0.1/32":    true,
		"10.0.0.0/31":    false,
		"10.0.0.0/8":     false,
		"0.0.0.0/0":      false,
		"fd00::1":        false,
		"fd00::1/128":    false,
		"not-an-address": false,
	} {
		if got := isSingleIPRange(r); got != want {
			t.Errorf("isSingleIPRange(%q) = %v, want %v", r, got, want)
		}
	}
}

func TestVolumePoolIpAclsString(t *testing.T) {
	for _, tc := range []struct {
		name string
		acls []file.VolumePoolNfsExportOptions
		want string
	}{
		{name: "no entries", want: "[]"},
		{
			name: "a published node",
			acls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			want: "[10.128.0.11 access=READ_WRITE squash=NO_ROOT_SQUASH flavors=AUTH_SYS]",
		},
		{
			name: "a new volume's rule and a read-only node",
			acls: append(newVolumeIpAcls(), ro(ipB)),
			want: "[10.0.0.0/8,172.16.0.0/12,192.168.0.0/16 access=READ_WRITE squash=NO_ROOT_SQUASH flavors=AUTH_SYS; 10.128.0.12 access=READ_ONLY squash=NO_ROOT_SQUASH flavors=AUTH_SYS]",
		},
		{
			name: "unset settings",
			acls: []file.VolumePoolNfsExportOptions{{IpRanges: []string{ipA}}},
			want: "[10.128.0.11 access=unset squash=unset flavors=unset]",
		},
		{
			name: "anon IDs and network",
			acls: []file.VolumePoolNfsExportOptions{{
				IpRanges:        []string{"10.0.0.0/24"},
				AccessMode:      file.VolumePoolAccessModeReadWrite,
				SquashMode:      "ROOT_SQUASH",
				AnonUid:         1000,
				AnonGid:         1001,
				SecurityFlavors: []string{"AUTH_SYS", "KRB5"},
				Network:         "default",
			}},
			want: "[10.0.0.0/24 access=READ_WRITE squash=ROOT_SQUASH flavors=AUTH_SYS,KRB5 anonUid=1000 anonGid=1001 network=default]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := volumePoolIpAclsString(tc.acls); got != tc.want {
				t.Errorf("volumePoolIpAclsString() = %q, want %q", got, tc.want)
			}
		})
	}
}

// The logs of a publish or unpublish that changes the IP ACLs show every
// setting of the entries, so that they show a change to a setting other than
// the IP ranges, such as the security flavor here.
func TestControllerPublishUnpublish_LogsIpAcls(t *testing.T) {
	ctx := context.Background()
	logs := captureKlog(t)
	cs, fs := newPublishTestController(t)
	setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{{
		IpRanges:   []string{ipA},
		AccessMode: file.VolumePoolAccessModeReadWrite,
		SquashMode: file.VolumePoolSquashModeNoRoot,
	}})
	const (
		withoutFlavor = "10.128.0.11 access=READ_WRITE squash=NO_ROOT_SQUASH flavors=unset"
		nodeA         = "10.128.0.11 access=READ_WRITE squash=NO_ROOT_SQUASH flavors=AUTH_SYS"
		nodeB         = "10.128.0.12 access=READ_WRITE squash=NO_ROOT_SQUASH flavors=AUTH_SYS"
	)

	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)); err != nil {
		t.Fatalf("ControllerPublishVolume() error = %v", err)
	}
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
		t.Fatalf("ControllerUnpublishVolume() error = %v", err)
	}
	setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)})
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID}); err != nil {
		t.Fatalf("ControllerUnpublishVolume() for every node error = %v", err)
	}

	got := logs()
	for _, want := range []string{
		fmt.Sprintf("[%s]", withoutFlavor),
		fmt.Sprintf("[%s]", nodeA),
		fmt.Sprintf("[%s; %s]", nodeA, nodeB),
		"to []",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("logs don't contain %q:\n%s", want, got)
		}
	}
}

// TestIsVolumePoolVolumeBusy checks the busy classifier against the messages
// that the Volume Pool API returns for a volume that another operation holds,
// and against answers that must not count as busy.
func TestIsVolumePoolVolumeBusy(t *testing.T) {
	failedPrecondition := func(msg string) error {
		return file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", msg)
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "update during another operation", err: failedPrecondition("another operation is in progress"), want: true},
		{name: "delete during another operation", err: failedPrecondition("Volume cannot be deleted: another operation is in progress on it"), want: true},
		{name: "unfreeze of a volume with an ongoing operation", err: failedPrecondition("Volume has an ongoing operation"), want: true},
		{name: "volume in use by another operation", err: failedPrecondition("Volume is in use by another operation"), want: true},
		{name: "volume with a conflicting operation", err: failedPrecondition("volume has a conflicting operation"), want: true},
		{name: "share with an active conflicting operation", err: failedPrecondition("Volume has an active conflicting operation"), want: true},
		{name: "IP ACL updates not enabled", err: failedPrecondition("Volume Freeze and Thaw APIs are not enabled")},
		{name: "other FAILED_PRECONDITION", err: failedPrecondition("Volume is not HOT")},
		{name: "busy wording with another status", err: file.FakeVolumePoolError(http.StatusConflict, "ABORTED", "another operation is in progress")},
		{name: "busy wording in a gRPC status", err: status.Error(codes.FailedPrecondition, "another operation is in progress")},
		{name: "no error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isVolumePoolVolumeBusy(tc.err); got != tc.want {
				t.Errorf("isVolumePoolVolumeBusy(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestIsVolumePoolFreezeThawDisabled checks that only the API's answer for a
// project that may not use the freeze and thaw calls, which IP ACL updates
// also need, gets the allowlisting hint.
func TestIsVolumePoolFreezeThawDisabled(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "IP ACL updates not enabled", err: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume Freeze and Thaw APIs are not enabled"), want: true},
		{name: "Volume Pools not enabled in the location", err: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume Pools are not enabled in location us-central1")},
		{name: "quota updates not enabled", err: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume Quota Update API is not enabled")},
		{name: "the phrase with another status", err: file.FakeVolumePoolError(http.StatusBadRequest, "INVALID_ARGUMENT", "Volume Freeze and Thaw APIs are not enabled")},
		{name: "busy volume", err: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "another operation is in progress")},
		{name: "no error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isVolumePoolFreezeThawDisabled(tc.err); got != tc.want {
				t.Errorf("isVolumePoolFreezeThawDisabled(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestVolumePoolVolumeNameFromID_RejectsNonVolumePoolID checks that a
// non-VolumePool volume ID is rejected by volumePoolVolumeNameFromID. VolumePool
// ID parity with DeleteVolume is covered by TestVolumePoolVolumeNameFromID_MatchesDeleteVolume.
func TestVolumePoolVolumeNameFromID_RejectsNonVolumePoolID(t *testing.T) {
	if _, err := volumePoolVolumeNameFromID("modeInstance/us-central1/test-instance/vol1"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("volumePoolVolumeNameFromID(modeInstance) error = %v, want InvalidArgument", err)
	}
}

// TestControllerPublishUnpublish_InvalidVolumeID checks that a volume ID that
// DeleteVolume would refuse never reaches the API from Publish or Unpublish.
func TestControllerPublishUnpublish_InvalidVolumeID(t *testing.T) {
	ctx := context.Background()
	const badID = "volumepool://test-project/us-central1/my-pool/volumes/..?ip=10.1.1.1"
	cs, fs := newPublishTestController(t)

	req := publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
	req.VolumeId = badID
	_, err := cs.ControllerPublishVolume(ctx, req)
	expectCode(t, err, codes.InvalidArgument)
	_, err = cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: badID, NodeId: "node-a"})
	expectCode(t, err, codes.InvalidArgument)
	if n := fs.calls["GetVolumePoolVolume"] + fs.calls["UpdateVolumePoolVolumeIpAcls"]; n != 0 {
		t.Errorf("made %d Volume Pool API calls for an invalid volume ID, want none", n)
	}
}

// TestControllerUnpublishVolume_CountsUnknownNodes checks that an unpublish
// that can't find the node's address leaves the IP ACLs unchanged, and is
// counted.
func TestControllerUnpublishVolume_CountsUnknownNodes(t *testing.T) {
	ctx := context.Background()
	mm := metrics.NewMetricsManager()
	mm.RegisterVolumePoolUnpublishUnknownNodeCountMetric()
	cs, fs := newPublishTestController(t)
	cs.config.metricsManager = mm
	logs := captureKlog(t)
	// The counter is global, so other tests may have counted too.
	unknownNodes := func() float64 {
		return counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total")
	}
	start := unknownNodes()

	setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
	// No node is called node-gone, and the controller didn't see it deleted.
	_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-gone"})
	expectCode(t, err, codes.OK)
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("IP ACLs changed by an unpublish from an unknown node (-want +got):\n%s", diff)
	}
	if got := unknownNodes() - start; got != 1 {
		t.Errorf("after unpublishing from an unknown node: %v counted, want 1", got)
	}
	if got := logs(); !strings.Contains(got, "event=volumepool_unpublish_acl_not_revoked reason=unknown_node") {
		t.Errorf("expected unpublish unknown-node event log key, got:\n%s", got)
	}

	_, err = cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
	expectCode(t, err, codes.OK)
	if acls := testVolumeIpAcls(t, fs); len(acls) != 0 {
		t.Errorf("IP ACLs after unpublishing from node-a = %v, want none", acls)
	}
	if got := unknownNodes() - start; got != 1 {
		t.Errorf("after unpublishing from a known node: %v counted, want 1", got)
	}

	// When the volume's IP ACLs are already empty, unpublishing an unknown node
	// cannot leave any entry behind and must not increment the counter.
	_, err = cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-gone"})
	expectCode(t, err, codes.OK)
	if got := unknownNodes() - start; got != 1 {
		t.Errorf("after unpublishing an unknown node from an empty-ACL volume: %v counted, want 1", got)
	}
}

// TestControllerPublishVolume_MultiNodeSingleWriter checks that
// MULTI_NODE_SINGLE_WRITER allows at most one live writable node at a time
// while permitting additional read-only nodes, idempotent retries by the
// writer, and safe eviction of confirmed-dead writable entries while keeping
// live read-only readers.
func TestControllerPublishVolume_MultiNodeSingleWriter(t *testing.T) {
	ctx := context.Background()
	mnsw := csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER
	mm := metrics.NewMetricsManager()
	mm.RegisterVolumePoolPublishEvictionCountMetric()
	cs, fs := newPublishTestController(t)
	cs.config.metricsManager = mm
	evictions := func() float64 {
		return counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total")
	}

	// First writer succeeds.
	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", mnsw)); err != nil {
		t.Fatalf("first writer publish error = %v", err)
	}
	// Idempotent retry by the same writer succeeds with no extra PATCH.
	updatesBefore := fs.calls["UpdateVolumePoolVolumeIpAcls"]
	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", mnsw)); err != nil {
		t.Fatalf("writer retry error = %v", err)
	}
	if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != updatesBefore {
		t.Errorf("writer retry PATCH count = %d, want %d", got, updatesBefore)
	}
	// Second writable node fails with FailedPrecondition naming live writer node-a.
	_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-b", mnsw))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `published as writable to node "node-a"`) {
		t.Fatalf("second writer publish error = %v, want FailedPrecondition naming node-a", err)
	}
	// Subsequent read-only publish on node-b succeeds alongside writer node-a.
	roReq := publishRequest("node-b", mnsw)
	roReq.Readonly = true
	if _, err := cs.ControllerPublishVolume(ctx, roReq); err != nil {
		t.Fatalf("reader publish error = %v", err)
	}
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA), ro(ipB)}, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
	}

	// Dead writable entry (ipD) is evicted while live RO reader (ipB) is preserved.
	startEvictions := evictions()
	setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipD), ro(ipB)})
	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-c", mnsw)); err != nil {
		t.Fatalf("writer publish over dead writable IP error = %v", err)
	}
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{ro(ipB), rw(ipC)}, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("IP ACLs after evicting dead writer mismatch (-want +got):\n%s", diff)
	}
	if got := evictions() - startEvictions; got != 1 {
		t.Errorf("evictions counted = %v, want 1", got)
	}

	// If live node lookup fails, refuse eviction and return Unavailable.
	setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipD), ro(ipB)})
	cs.config.volumePoolNodes = &volumePoolNodes{ips: unsyncedNodeIPs{fakeNodeIPs{"node-c": ipC}}}
	_, err = cs.ControllerPublishVolume(ctx, publishRequest("node-c", mnsw))
	expectCode(t, err, codes.Unavailable)
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipD), ro(ipB)}, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("IP ACLs changed despite Unavailable live lookup (-want +got):\n%s", diff)
	}

	// Single-writer conflict against a live writer is checked before the 64-range cap.
	liveNodes := fakeNodeIPs{"node-a": ipA, "node-c": ipC}
	full := make([]string, 0, file.MaxVolumePoolIpAclRanges-1)
	for i := 1; i < file.MaxVolumePoolIpAclRanges; i++ {
		addr := fmt.Sprintf("10.128.2.%d", i)
		full = append(full, addr)
		liveNodes[fmt.Sprintf("reader-%d", i)] = addr
	}
	cs.config.volumePoolNodes = &volumePoolNodes{ips: liveNodes}
	setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA), ro(full...)})
	_, err = cs.ControllerPublishVolume(ctx, publishRequest("node-c", mnsw))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `published as writable to node "node-a"`) {
		t.Fatalf("writer publish at 64 ranges error = %v, want FailedPrecondition naming node-a (before ResourceExhausted)", err)
	}
}

// TestControllerPublishVolume_MultiNodeGroupsEntries checks that multi-node
// publishes group nodes with identical export options into one entry, keeping
// driver-managed entries to at most 2 (RW + RO) even past 10 nodes, and that
// idempotent retries issue zero PATCHes.
func TestControllerPublishVolume_MultiNodeGroupsEntries(t *testing.T) {
	ctx := context.Background()
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	roPublish := func(nodeID string) *csi.ControllerPublishVolumeRequest {
		req := publishRequest(nodeID, mnmw)
		req.Readonly = true
		return req
	}
	cs, fs := newPublishTestController(t)
	nodes := fakeNodeIPs{}
	for i := 1; i <= 17; i++ {
		nodes[fmt.Sprintf("node-%d", i)] = fmt.Sprintf("10.128.1.%d", i)
	}
	cs.config.volumePoolNodes = &volumePoolNodes{ips: nodes}

	for i := 1; i <= 15; i++ {
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest(fmt.Sprintf("node-%d", i), mnmw)); err != nil {
			t.Fatalf("publish RW node-%d error = %v", i, err)
		}
	}
	if got := len(testVolumeIpAcls(t, fs)); got != 1 {
		t.Fatalf("after 15 RW publishes: %d export entries, want 1", got)
	}
	for i := 16; i <= 17; i++ {
		if _, err := cs.ControllerPublishVolume(ctx, roPublish(fmt.Sprintf("node-%d", i))); err != nil {
			t.Fatalf("publish RO node-%d error = %v", i, err)
		}
	}
	acls := testVolumeIpAcls(t, fs)
	if len(acls) != 2 {
		t.Fatalf("after 15 RW + 2 RO publishes: %d export entries, want 2", len(acls))
	}
	if len(acls[0].IpRanges) != 15 || len(acls[1].IpRanges) != 2 {
		t.Errorf("grouped entry sizes = (%d, %d), want (15, 2)", len(acls[0].IpRanges), len(acls[1].IpRanges))
	}
	// Retrying the first and last RW nodes and an RO node makes zero PATCH calls.
	updatesBefore := fs.calls["UpdateVolumePoolVolumeIpAcls"]
	for _, tc := range []struct {
		name string
		req  *csi.ControllerPublishVolumeRequest
	}{
		{"node-1", publishRequest("node-1", mnmw)},
		{"node-15", publishRequest("node-15", mnmw)},
		{"node-16", roPublish("node-16")},
	} {
		if _, err := cs.ControllerPublishVolume(ctx, tc.req); err != nil {
			t.Fatalf("retry %s error = %v", tc.name, err)
		}
	}
	if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != updatesBefore {
		t.Errorf("retries issued %d PATCHes, want 0", got-updatesBefore)
	}
}

// TestControllerPublishVolume_VerifyPatchResponse checks that
// updateVolumePoolIpAcls fails closed if UpdateVolume returns nil, an async
// Operation payload, a different volume name, or IP ACLs that do not match what
// was requested, while accepting canonical /32 formatting and project numbers.
func TestControllerPublishVolume_VerifyPatchResponse(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	for _, tc := range []struct {
		name     string
		resp     *file.PoolVolume
		wantCode codes.Code
	}{
		{name: "nil response", resp: nil, wantCode: codes.Internal},
		{name: "empty volume name", resp: &file.PoolVolume{IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}}, wantCode: codes.Internal},
		{name: "async operation payload", resp: &file.PoolVolume{Name: "projects/test-project/locations/us-central1/operations/op-1"}, wantCode: codes.Internal},
		{name: "wrong volume name", resp: &file.PoolVolume{Name: testPublishPool + "/volumes/other-vol", IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}}, wantCode: codes.Internal},
		{name: "mismatched project ID rejected", resp: &file.PoolVolume{Name: "projects/other-project/locations/us-central1/volumePools/my-pool/volumes/src-vol", IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}}, wantCode: codes.Internal},
		{name: "server ignored update and returned open defaults", resp: &file.PoolVolume{Name: testPublishVolumeName, IpAcls: newVolumeIpAcls()}, wantCode: codes.Internal},
		{name: "server returned widened /24 CIDR for node IP", resp: &file.PoolVolume{Name: testPublishVolumeName, IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA + "/24")}}, wantCode: codes.Internal},
		{name: "server returned empty ACLs on publish", resp: &file.PoolVolume{Name: testPublishVolumeName}, wantCode: codes.Internal},
		{name: "project number and /32 accepted", resp: &file.PoolVolume{Name: "projects/123456789/locations/us-central1/volumePools/my-pool/volumes/src-vol", IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA + "/32")}}, wantCode: codes.OK},
		{name: "volume name with an extra segment rejected", resp: &file.PoolVolume{Name: testPublishVolumeName + "/extra", IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}}, wantCode: codes.Internal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				return tc.resp, nil
			}
			_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
			expectCode(t, err, tc.wantCode)
		})
	}
}

// TestSameVolumePoolVolumeName checks which volume names in the answer to an
// update count as the name of the volume that was updated.
func TestSameVolumePoolVolumeName(t *testing.T) {
	const (
		num1 = "projects/111111/locations/us-central1/volumePools/my-pool/volumes/src-vol"
		num2 = "projects/222222/locations/us-central1/volumePools/my-pool/volumes/src-vol"
	)
	for _, tc := range []struct {
		name               string
		gotName, wantName  string
		wantSameVolumeName bool
	}{
		{name: "same name", gotName: testPublishVolumeName, wantName: testPublishVolumeName, wantSameVolumeName: true},
		{name: "project number for project ID", gotName: num1, wantName: testPublishVolumeName, wantSameVolumeName: true},
		{name: "project ID for project number", gotName: testPublishVolumeName, wantName: num1, wantSameVolumeName: true},
		{name: "another project number", gotName: num2, wantName: num1},
		{name: "another project ID", gotName: "projects/other-project/locations/us-central1/volumePools/my-pool/volumes/src-vol", wantName: testPublishVolumeName},
		{name: "empty name", gotName: "", wantName: testPublishVolumeName},
		{name: "operation", gotName: "projects/test-project/locations/us-central1/operations/op-1", wantName: testPublishVolumeName},
		{name: "an extra segment", gotName: num1 + "/extra", wantName: testPublishVolumeName},
		{name: "many extra segments", gotName: num1 + strings.Repeat("/x", 100), wantName: testPublishVolumeName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameVolumePoolVolumeName(tc.gotName, tc.wantName); got != tc.wantSameVolumeName {
				t.Errorf("sameVolumePoolVolumeName(%q, %q) = %v, want %v", tc.gotName, tc.wantName, got, tc.wantSameVolumeName)
			}
		})
	}
}

func TestSingleIPRangeAddress(t *testing.T) {
	for r, want := range map[string]string{
		ipB + "/32":      ipB,
		ipC:              ipC,
		"10.128.1.0/24":  "10.128.1.0/24",
		"not-an-address": "not-an-address",
	} {
		if got := singleIPRangeAddress(r); got != want {
			t.Errorf("singleIPRangeAddress(%q) = %q, want %q", r, got, want)
		}
	}
}

// TestControllerPublishVolume_FailedPatchDoesNotCountEviction checks that a
// failed PATCH does not log an eviction or increment the eviction counter.
func TestControllerPublishVolume_FailedPatchDoesNotCountEviction(t *testing.T) {
	ctx := context.Background()
	mm := metrics.NewMetricsManager()
	mm.RegisterVolumePoolPublishEvictionCountMetric()
	cs, fs := newPublishTestController(t)
	cs.config.metricsManager = mm

	gather := func() float64 {
		return counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total")
	}
	start := gather()
	setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipD)})
	fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
		return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "another operation is in progress")
	}

	_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
	expectCode(t, err, codes.Aborted)
	if got := gather() - start; got != 0 {
		t.Errorf("failed PATCH incremented eviction counter by %v, want 0", got)
	}
}

// TestControllerPublishVolume_AccessModeUnspecified checks that an existing
// entry with ACCESS_MODE_UNSPECIFIED is treated as READ_WRITE, matching the
// API's default: a read-only publish conflicts with it, and a read-write
// publish finds the node already published, so it doesn't update the IP ACLs.
func TestControllerPublishVolume_AccessModeUnspecified(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	cs, fs := newPublishTestController(t)
	unspecified := []file.VolumePoolNfsExportOptions{{
		IpRanges:        []string{ipA},
		AccessMode:      file.VolumePoolAccessModeUnspecified,
		SquashMode:      file.VolumePoolSquashModeNoRoot,
		SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys},
	}}
	setTestVolumeIpAcls(t, fs, unspecified)

	// Requesting read-only conflicts with default READ_WRITE -> AlreadyExists.
	roReq := publishRequest("node-a", snw)
	roReq.Readonly = true
	_, err := cs.ControllerPublishVolume(ctx, roReq)
	expectCode(t, err, codes.AlreadyExists)

	// Requesting read-write succeeds without an update.
	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw)); err != nil {
		t.Fatalf("ControllerPublishVolume(RW) error = %v", err)
	}
	if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
		t.Errorf("IP ACLs updated %d times, want 0", got)
	}
	if diff := cmp.Diff(unspecified, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
	}
}

// TestEqualVolumePoolIpAcls checks that IP ACLs compare equal exactly when the
// API applies them the same way, whatever the order of their entries, of the
// IP ranges of an entry, or of its security flavors.
func TestEqualVolumePoolIpAcls(t *testing.T) {
	authSys := file.VolumePoolSecurityFlavorAuthSys
	withFlavors := func(acl file.VolumePoolNfsExportOptions, flavors []string) file.VolumePoolNfsExportOptions {
		acl.SecurityFlavors = flavors
		return acl
	}
	rootSquash := func(acl file.VolumePoolNfsExportOptions, anonUid, anonGid int64) file.VolumePoolNfsExportOptions {
		acl.SquashMode = file.VolumePoolSquashModeRoot
		acl.AnonUid, acl.AnonGid = anonUid, anonGid
		return acl
	}
	withNetwork := func(acl file.VolumePoolNfsExportOptions, network string) file.VolumePoolNfsExportOptions {
		acl.Network = network
		return acl
	}
	for _, tc := range []struct {
		name string
		a, b []file.VolumePoolNfsExportOptions
		want bool
	}{
		{name: "same entries", a: []file.VolumePoolNfsExportOptions{rw(ipA), ro(ipB)}, b: []file.VolumePoolNfsExportOptions{rw(ipA), ro(ipB)}, want: true},
		{name: "entries in another order", a: []file.VolumePoolNfsExportOptions{rw(ipA), ro(ipB)}, b: []file.VolumePoolNfsExportOptions{ro(ipB), rw(ipA)}, want: true},
		{name: "IP ranges in another order", a: []file.VolumePoolNfsExportOptions{rw(ipA, ipB)}, b: []file.VolumePoolNfsExportOptions{rw(ipB, ipA)}, want: true},
		{
			name: "security flavors in another order",
			a:    []file.VolumePoolNfsExportOptions{withFlavors(ro(ipC), []string{"KRB5", authSys})},
			b:    []file.VolumePoolNfsExportOptions{withFlavors(ro(ipC), []string{authSys, "KRB5"})},
			want: true,
		},
		{name: "duplicate security flavors", a: []file.VolumePoolNfsExportOptions{withFlavors(rw(ipA), []string{authSys, authSys})}, b: []file.VolumePoolNfsExportOptions{rw(ipA)}, want: true},
		{name: "nil and empty security flavors", a: []file.VolumePoolNfsExportOptions{withFlavors(rw(ipA), nil)}, b: []file.VolumePoolNfsExportOptions{withFlavors(rw(ipA), []string{})}, want: true},
		{name: "no security flavor is not AUTH_SYS", a: []file.VolumePoolNfsExportOptions{withFlavors(rw(ipA), nil)}, b: []file.VolumePoolNfsExportOptions{rw(ipA)}, want: false},
		{name: "an address and its /32 range", a: []file.VolumePoolNfsExportOptions{rw(ipA)}, b: []file.VolumePoolNfsExportOptions{rw(ipA + "/32")}, want: true},
		{name: "/24 and /32 ranges", a: []file.VolumePoolNfsExportOptions{rw(ipA + "/24")}, b: []file.VolumePoolNfsExportOptions{rw(ipA + "/32")}, want: false},
		{name: "/8 and /16 ranges", a: []file.VolumePoolNfsExportOptions{rw("10.128.0.0/8")}, b: []file.VolumePoolNfsExportOptions{rw("10.128.0.0/16")}, want: false},
		{name: "a range and its network form", a: []file.VolumePoolNfsExportOptions{rw(ipA + "/24")}, b: []file.VolumePoolNfsExportOptions{rw("10.128.0.0/24")}, want: true},
		{
			name: "unset and default modes",
			a:    []file.VolumePoolNfsExportOptions{{IpRanges: []string{ipA}, SecurityFlavors: []string{authSys}}},
			b:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			want: true,
		},
		{
			name: "unspecified and default modes",
			a: []file.VolumePoolNfsExportOptions{{
				IpRanges:        []string{ipA},
				AccessMode:      file.VolumePoolAccessModeUnspecified,
				SquashMode:      file.VolumePoolSquashModeUnspecified,
				SecurityFlavors: []string{authSys},
			}},
			b:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			want: true,
		},
		{name: "access modes differ", a: []file.VolumePoolNfsExportOptions{rw(ipA)}, b: []file.VolumePoolNfsExportOptions{ro(ipA)}, want: false},
		{name: "squash modes differ", a: []file.VolumePoolNfsExportOptions{rootSquash(rw(ipA), 0, 0)}, b: []file.VolumePoolNfsExportOptions{rw(ipA)}, want: false},
		{name: "anon UIDs differ", a: []file.VolumePoolNfsExportOptions{rootSquash(rw(ipA), 1000, 2000)}, b: []file.VolumePoolNfsExportOptions{rootSquash(rw(ipA), 1001, 2000)}, want: false},
		{name: "anon GIDs differ", a: []file.VolumePoolNfsExportOptions{rootSquash(rw(ipA), 1000, 2000)}, b: []file.VolumePoolNfsExportOptions{rootSquash(rw(ipA), 1000, 2001)}, want: false},
		{name: "networks differ", a: []file.VolumePoolNfsExportOptions{withNetwork(rw(ipA), "vpc-blue")}, b: []file.VolumePoolNfsExportOptions{withNetwork(rw(ipA), "vpc-green")}, want: false},
		{name: "duplicate entries counted", a: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipA), ro(ipB)}, b: []file.VolumePoolNfsExportOptions{rw(ipA), ro(ipB), ro(ipB)}, want: false},
		{name: "duplicate entries in another order", a: []file.VolumePoolNfsExportOptions{rw(ipA), ro(ipB), rw(ipA)}, b: []file.VolumePoolNfsExportOptions{ro(ipB), rw(ipA), rw(ipA)}, want: true},
		{name: "an extra entry", a: []file.VolumePoolNfsExportOptions{rw(ipA)}, b: []file.VolumePoolNfsExportOptions{rw(ipA), ro(ipB)}, want: false},
		{name: "nil and empty IP ACLs", a: nil, b: []file.VolumePoolNfsExportOptions{}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := equalVolumePoolIpAcls(tc.a, tc.b); got != tc.want {
				t.Errorf("equalVolumePoolIpAcls(%s, %s) = %v, want %v", volumePoolIpAclsString(tc.a), volumePoolIpAclsString(tc.b), got, tc.want)
			}
			if got := equalVolumePoolIpAcls(tc.b, tc.a); got != tc.want {
				t.Errorf("equalVolumePoolIpAcls(%s, %s) = %v, want %v", volumePoolIpAclsString(tc.b), volumePoolIpAclsString(tc.a), got, tc.want)
			}
		})
	}
}

// TestVolumePoolNfsExportOptionsFields fails when VolumePoolNfsExportOptions
// gains or loses a field: canonicalVolumePoolIpAcl and compareVolumePoolIpAcls
// name every field, and decide whether IP ACLs changed.
func TestVolumePoolNfsExportOptionsFields(t *testing.T) {
	want := []string{"IpRanges", "AccessMode", "SquashMode", "AnonUid", "AnonGid", "SecurityFlavors", "Network"}
	typ := reflect.TypeOf(file.VolumePoolNfsExportOptions{})
	var got []string
	for i := range typ.NumField() {
		got = append(got, typ.Field(i).Name)
	}
	slices.Sort(want)
	slices.Sort(got)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("fields of file.VolumePoolNfsExportOptions changed (-want +got):\n%s\nUpdate canonicalVolumePoolIpAcl and compareVolumePoolIpAcls so that they compare every field, then this list.", diff)
	}
}

// TestControllerUnpublishVolume_WarnsAboutWideRanges checks that an unpublish
// from a node that leaves IP ranges wider than one address in a volume's IP
// ACLs keeps them, and logs a warning that names the volume, the node and the
// ranges, whether it updates the IP ACLs, finds nothing to change, or can't
// find the node's address.
func TestControllerUnpublishVolume_WarnsAboutWideRanges(t *testing.T) {
	ctx := context.Background()
	// warning is in the warning about wide ranges, and in no other log.
	const warning = "can still mount it"
	for _, tc := range []struct {
		name        string
		initial     []file.VolumePoolNfsExportOptions
		nodeID      string
		wantAcls    []file.VolumePoolNfsExportOptions
		wantUpdates int
		// wantRanges is the list of wide ranges that the warning names, or
		// "" if there must be no warning.
		wantRanges string
	}{
		{
			name:       "never published",
			initial:    newVolumeIpAcls(),
			nodeID:     "node-a",
			wantAcls:   newVolumeIpAcls(),
			wantRanges: "10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16",
		},
		{
			name:       "never published, unknown node",
			initial:    newVolumeIpAcls(),
			nodeID:     "node-missing",
			wantAcls:   newVolumeIpAcls(),
			wantRanges: "10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16",
		},
		{
			name:        "published to the node, with a wider rule",
			initial:     []file.VolumePoolNfsExportOptions{rw(ipA + "/32"), ro("192.168.10.0/24")},
			nodeID:      "node-a",
			wantAcls:    []file.VolumePoolNfsExportOptions{ro("192.168.10.0/24")},
			wantUpdates: 1,
			wantRanges:  "192.168.10.0/24",
		},
		{
			name:        "published to nodes only",
			initial:     []file.VolumePoolNfsExportOptions{rw(ipA), ro(ipB)},
			nodeID:      "node-a",
			wantAcls:    []file.VolumePoolNfsExportOptions{ro(ipB)},
			wantUpdates: 1,
		},
		{
			name:        "every node",
			initial:     newVolumeIpAcls(),
			nodeID:      "",
			wantUpdates: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureKlog(t)
			cs, fs := newPublishTestController(t)
			setTestVolumeIpAcls(t, fs, tc.initial)

			if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: tc.nodeID}); err != nil {
				t.Fatalf("ControllerUnpublishVolume(node %q) error = %v", tc.nodeID, err)
			}
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != tc.wantUpdates {
				t.Errorf("IP ACLs updated %d times, want %d", got, tc.wantUpdates)
			}
			if diff := cmp.Diff(tc.wantAcls, testVolumeIpAcls(t, fs)); diff != "" {
				t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
			}
			var warnings []string
			for _, line := range strings.Split(logs(), "\n") {
				if strings.Contains(line, warning) {
					warnings = append(warnings, line)
				}
			}
			// klog writes a warning to its INFO output too, so the same line
			// can appear twice.
			slices.Sort(warnings)
			warnings = slices.Compact(warnings)
			if tc.wantRanges == "" {
				if len(warnings) != 0 {
					t.Errorf("logs warn about wide ranges, want no warning: %q", warnings)
				}
				return
			}
			if len(warnings) != 1 {
				t.Fatalf("logs warn %d times about wide ranges, want once: %q", len(warnings), warnings)
			}
			for _, token := range []string{fmt.Sprintf("%q", testPublishVolumeName), fmt.Sprintf("%q", tc.nodeID), tc.wantRanges} {
				if !strings.Contains(warnings[0], token) {
					t.Errorf("warning about wide ranges %q doesn't contain %q", warnings[0], token)
				}
			}
		})
	}
}

// TestControllerPublishVolume_PublishContext checks that a publish of a volume
// pool volume returns, as its publish context, exactly the keys ip and volume,
// with the volume's current mount point: on the HOT path with and without an
// IP ACL update, after a WARM volume is made HOT, and after a COLD volume is
// unfrozen onto another share.
func TestControllerPublishVolume_PublishContext(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	// created is the mount point that CreateVolume returned for the volume.
	created := map[string]string{attrIP: "10.1.1.1", attrVolume: "vol_src-vol"}
	moved := map[string]string{attrIP: "10.1.1.7", attrVolume: "vol_moved"}
	for _, tc := range []struct {
		name        string
		initialAcls []file.VolumePoolNfsExportOptions
		state       string
		setup       func(fs *publishTestService)
		// want is the publish context; nil: the volume's mount point in the
		// fake after the publish, which differs from created.
		want             map[string]string
		wantUpdates      int
		wantStateChanges int
		wantUnfreezes    int
	}{
		{name: "HOT volume already published to the node", initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, want: created},
		{name: "HOT volume whose IP ACLs are updated", want: created, wantUpdates: 1},
		{
			// The mount point comes from the volume's current state, the
			// update's response, never from the request.
			name: "HOT volume whose update returns another mount point",
			setup: func(fs *publishTestService) {
				fs.updateIpAcls = func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					vol, err := fs.volumePoolTestService.UpdateVolumePoolVolumeIpAcls(ctx, name, acls)
					if err != nil {
						return nil, err
					}
					vol.IpAddress, vol.MountName = moved[attrIP], moved[attrVolume]
					return vol, nil
				}
			},
			want:        moved,
			wantUpdates: 1,
		},
		{
			// An IP ACL update doesn't move the volume, so the GET's mount
			// point still applies.
			name: "HOT volume whose update returns no mount point",
			setup: func(fs *publishTestService) {
				fs.updateIpAcls = func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					vol, err := fs.volumePoolTestService.UpdateVolumePoolVolumeIpAcls(ctx, name, acls)
					if err != nil {
						return nil, err
					}
					vol.IpAddress, vol.MountName = "", ""
					return vol, nil
				}
			},
			want:        created,
			wantUpdates: 1,
		},
		{name: "WARM volume made HOT", state: file.VolumePoolVolumeStateWarm, wantStateChanges: 1},
		{name: "COLD volume unfrozen", state: file.VolumePoolVolumeStateCold, wantUnfreezes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			if tc.state != "" {
				cs.config.features.FeatureVolumePools.WarmEnabled = true
			}
			if tc.initialAcls != nil {
				setTestVolumeIpAcls(t, fs, tc.initialAcls)
			}
			if tc.state != "" {
				setTestVolumeState(t, fs, tc.state)
			}
			if tc.setup != nil {
				tc.setup(fs)
			}

			resp, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
			if err != nil {
				t.Fatalf("ControllerPublishVolume() error = %v", err)
			}
			want := tc.want
			if want == nil {
				want = testVolumeMountPoint(t, fs)
				if maps.Equal(want, created) {
					t.Errorf("the volume's mount point is still %v, want a new one", want)
				}
			}
			if diff := cmp.Diff(want, resp.GetPublishContext()); diff != "" {
				t.Errorf("PublishContext mismatch (-want +got):\n%s", diff)
			}
			for call, want := range map[string]int{
				"UpdateVolumePoolVolumeIpAcls": tc.wantUpdates,
				"UpdateVolumePoolVolumeState":  tc.wantStateChanges,
				"UnfreezeVolumePoolVolume":     tc.wantUnfreezes,
			} {
				if got := fs.calls[call]; got != want {
					t.Errorf("%s called %d times, want %d", call, got, want)
				}
			}
		})
	}

	// A publish after an unfreeze, as when the CO retries, returns the new
	// mount point without another call that changes the volume.
	t.Run("publishing again after an unfreeze", func(t *testing.T) {
		cs, fs := newWarmTestController(t)
		setTestVolumeState(t, fs, file.VolumePoolVolumeStateCold)
		first, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
		if err != nil {
			t.Fatalf("ControllerPublishVolume() error = %v", err)
		}
		second, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
		if err != nil {
			t.Fatalf("repeated ControllerPublishVolume() error = %v", err)
		}
		if diff := cmp.Diff(first.GetPublishContext(), second.GetPublishContext()); diff != "" {
			t.Errorf("repeated publish's PublishContext mismatch (-first +repeated):\n%s", diff)
		}
		if n := fs.calls["UnfreezeVolumePoolVolume"] + fs.calls["UpdateVolumePoolVolumeState"] + fs.calls["UpdateVolumePoolVolumeIpAcls"]; n != 1 {
			t.Errorf("the publishes changed the volume %d times, want 1", n)
		}
	})
}

// TestControllerPublishVolume_StateChangeResponse checks that a publish that
// makes a WARM volume HOT, or unfreezes a COLD one, fails with Internal unless
// the API's response is the volume, HOT, with the requested IP ACLs: the node
// must not get a mount point that the API didn't confirm. Such a response
// without a mount point gives Aborted, so that the CO retries, and the retry
// reads the mount point.
func TestControllerPublishVolume_StateChangeResponse(t *testing.T) {
	ctx := context.Background()
	hot := func(name string) *file.PoolVolume {
		return &file.PoolVolume{Name: name, IpAddress: "10.1.2.9", MountName: "share_9", State: file.VolumePoolVolumeStateHot, IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}}
	}
	for _, tc := range []struct {
		name     string
		response func(name string) *file.PoolVolume
		wantCode codes.Code
	}{
		{name: "HOT with the node's entry and a mount point", response: hot, wantCode: codes.OK},
		{name: "project number in the name", response: func(string) *file.PoolVolume {
			return hot("projects/123456789/locations/us-central1/volumePools/my-pool/volumes/src-vol")
		}, wantCode: codes.OK},
		{name: "no volume", response: func(string) *file.PoolVolume { return nil }, wantCode: codes.Internal},
		{name: "another volume", response: func(string) *file.PoolVolume { return hot(testPublishPool + "/volumes/other-vol") }, wantCode: codes.Internal},
		{name: "no mount point", response: func(name string) *file.PoolVolume {
			vol := hot(name)
			vol.IpAddress, vol.MountName = "", ""
			return vol
		}, wantCode: codes.Aborted},
		{name: "an IP address without a mount name", response: func(name string) *file.PoolVolume {
			vol := hot(name)
			vol.MountName = ""
			return vol
		}, wantCode: codes.Aborted},
		{name: "a mount name without an IP address", response: func(name string) *file.PoolVolume {
			vol := hot(name)
			vol.IpAddress = ""
			return vol
		}, wantCode: codes.Aborted},
		{name: "no mount point and the default IP ACLs", response: func(name string) *file.PoolVolume {
			vol := hot(name)
			vol.IpAddress, vol.MountName, vol.IpAcls = "", "", newVolumeIpAcls()
			return vol
		}, wantCode: codes.Internal},
		{name: "no mount point and still WARM", response: func(name string) *file.PoolVolume {
			vol := hot(name)
			vol.IpAddress, vol.MountName, vol.State = "", "", file.VolumePoolVolumeStateWarm
			return vol
		}, wantCode: codes.Internal},
		{name: "still WARM", response: func(name string) *file.PoolVolume {
			vol := hot(name)
			vol.State = file.VolumePoolVolumeStateWarm
			return vol
		}, wantCode: codes.Internal},
		{name: "unspecified state", response: func(name string) *file.PoolVolume {
			vol := hot(name)
			vol.State = file.VolumePoolVolumeStateUnspecified
			return vol
		}, wantCode: codes.Internal},
		{name: "the default IP ACLs instead of the node's entry", response: func(name string) *file.PoolVolume {
			vol := hot(name)
			vol.IpAcls = newVolumeIpAcls()
			return vol
		}, wantCode: codes.Internal},
	} {
		for _, from := range []string{file.VolumePoolVolumeStateWarm, file.VolumePoolVolumeStateCold} {
			t.Run(from+"/"+tc.name, func(t *testing.T) {
				cs, fs := newWarmTestController(t)
				setTestVolumeState(t, fs, from)
				fs.updateState = func(_ context.Context, name, _ string, _ []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return tc.response(name), nil
				}
				fs.unfreeze = func(_ context.Context, name string, _ []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return tc.response(name), nil
				}
				resp, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
				expectCode(t, err, tc.wantCode)
				if err == nil {
					if diff := cmp.Diff(map[string]string{attrIP: "10.1.2.9", attrVolume: "share_9"}, resp.GetPublishContext()); diff != "" {
						t.Errorf("PublishContext mismatch (-want +got):\n%s", diff)
					}
				}
			})
		}
	}
}

// TestControllerPublishVolume_IpAclUpdateResponseState checks the states that
// the response of the IP ACL update of a HOT volume may report: HOT,
// unspecified or no state publish the volume, with its mount point, while a
// state without a mount point, such as WARM or COLD, gives Internal, since the
// node must not get a mount point that the API doesn't serve.
func TestControllerPublishVolume_IpAclUpdateResponseState(t *testing.T) {
	for _, tc := range []struct {
		state    string
		wantCode codes.Code
	}{
		{state: file.VolumePoolVolumeStateHot, wantCode: codes.OK},
		{state: file.VolumePoolVolumeStateUnspecified, wantCode: codes.OK},
		{state: "", wantCode: codes.OK},
		{state: file.VolumePoolVolumeStateWarm, wantCode: codes.Internal},
		{state: file.VolumePoolVolumeStateCold, wantCode: codes.Internal},
		{state: file.VolumePoolVolumeStateCreating, wantCode: codes.Internal},
	} {
		t.Run(fmt.Sprintf("response state %q", tc.state), func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			fs.updateIpAcls = func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				vol, err := fs.volumePoolTestService.UpdateVolumePoolVolumeIpAcls(ctx, name, acls)
				if err != nil {
					return nil, err
				}
				vol.State = tc.state
				return vol, nil
			}
			resp, err := cs.ControllerPublishVolume(context.Background(), publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
			expectCode(t, err, tc.wantCode)
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 1 {
				t.Errorf("IP ACLs updated %d times, want 1", got)
			}
			if err == nil {
				if diff := cmp.Diff(testVolumeMountPoint(t, fs), resp.GetPublishContext()); diff != "" {
					t.Errorf("PublishContext mismatch (-want +got):\n%s", diff)
				}
			}
		})
	}

	// If an eviction update returns a non-serving state, return Internal
	// without recording an eviction metric.
	t.Run("non-serving response state does not increment eviction metric", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		mm := metrics.NewMetricsManager()
		mm.RegisterVolumePoolPublishEvictionCountMetric()
		cs.config.metricsManager = mm
		startEvictions := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total")
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipD)})
		fs.updateIpAcls = func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			vol, err := fs.volumePoolTestService.UpdateVolumePoolVolumeIpAcls(ctx, name, acls)
			if err != nil {
				return nil, err
			}
			vol.State = file.VolumePoolVolumeStateWarm
			return vol, nil
		}
		_, err := cs.ControllerPublishVolume(context.Background(), publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
		expectCode(t, err, codes.Internal)
		if got := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total") - startEvictions; got != 0 {
			t.Errorf("eviction metric incremented by %v on Internal response, want 0", got)
		}
	})
}

// TestControllerPublishVolume_WarmColdUnexpectedIpAcls verifies that WARM and
// COLD volumes bypass planVolumePoolPublish even if the API unexpectedly
// returns non-empty ipAcls on them: publishing replaces those entries with the
// requesting node's rule alone instead of deadlocking on FailedPrecondition /
// AlreadyExists or leaking stale IPs into a multi-node publish.
func TestControllerPublishVolume_WarmColdUnexpectedIpAcls(t *testing.T) {
	ctx := context.Background()
	for _, state := range []string{file.VolumePoolVolumeStateWarm, file.VolumePoolVolumeStateCold} {
		for _, tc := range []struct {
			name       string
			mode       csi.VolumeCapability_AccessMode_Mode
			unexpected []file.VolumePoolNfsExportOptions
			wantAcls   []file.VolumePoolNfsExportOptions
		}{
			{
				name:       "SINGLE_NODE_WRITER with live other node ACL",
				mode:       csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				unexpected: []file.VolumePoolNfsExportOptions{rw(ipB)},
				wantAcls:   []file.VolumePoolNfsExportOptions{rw(ipA)},
			},
			{
				name:       "SINGLE_NODE_WRITER with same node RO ACL",
				mode:       csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				unexpected: []file.VolumePoolNfsExportOptions{ro(ipA)},
				wantAcls:   []file.VolumePoolNfsExportOptions{rw(ipA)},
			},
			{
				name:       "MULTI_NODE_MULTI_WRITER with live other node ACL",
				mode:       csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
				unexpected: []file.VolumePoolNfsExportOptions{rw(ipB)},
				wantAcls:   []file.VolumePoolNfsExportOptions{rw(ipA)},
			},
		} {
			t.Run(state+"/"+tc.name, func(t *testing.T) {
				cs, fs := newWarmTestController(t)
				setTestVolumeState(t, fs, state)
				fs.getVolume = volumeWithIpAcls(state, tc.unexpected...)
				var sentAcls []file.VolumePoolNfsExportOptions
				fs.updateState = func(ctx context.Context, name, targetState string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					sentAcls = acls
					return fs.volumePoolTestService.UpdateVolumePoolVolumeState(ctx, name, targetState, acls)
				}
				fs.unfreeze = func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					sentAcls = acls
					return fs.volumePoolTestService.UnfreezeVolumePoolVolume(ctx, name, acls)
				}

				resp, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", tc.mode))
				expectCode(t, err, codes.OK)
				if diff := cmp.Diff(tc.wantAcls, sentAcls); diff != "" {
					t.Errorf("requested IP ACLs mismatch (-want +got):\n%s", diff)
				}
				if diff := cmp.Diff(testVolumeMountPoint(t, fs), resp.GetPublishContext()); diff != "" {
					t.Errorf("PublishContext mismatch (-want +got):\n%s", diff)
				}
				if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
					t.Errorf("UpdateVolumePoolVolumeIpAcls called %d times, want 0", got)
				}
			})
		}
	}
}

// TestVolumePoolFreezeThawAllowlistHint checks that the API's answer for a
// project that may not use the freeze and thaw calls gives FailedPrecondition
// with the same allowlisting hint, whichever call gets it: the IP ACL update
// of a publish or an unpublish, making a WARM volume HOT, moving a volume to
// WARM on unpublish, and an unfreeze, whether the API refuses the request or
// the operation fails so.
func TestVolumePoolFreezeThawAllowlistHint(t *testing.T) {
	const (
		answer   = "Volume Freeze and Thaw APIs are not enabled"
		wantHint = "the project must be allowlisted for the Volume Freeze and Thaw APIs"
	)
	refused := file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", answer)
	publish := func(cs *controllerServer) error {
		_, err := cs.ControllerPublishVolume(context.Background(), publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
		return err
	}
	for _, tc := range []struct {
		name        string
		state       string // the volume's state, if not HOT
		initialAcls []file.VolumePoolNfsExportOptions
		setup       func(fs *publishTestService)
		call        func(cs *controllerServer) error
	}{
		{
			name: "the IP ACL update of a publish",
			setup: func(fs *publishTestService) {
				fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, refused
				}
			},
			call: publish,
		},
		{
			name:        "the IP ACL update of an unpublish",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
			setup: func(fs *publishTestService) {
				fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, refused
				}
			},
			call: func(cs *controllerServer) error {
				_, err := cs.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
				return err
			},
		},
		{
			name:  "making a WARM volume HOT",
			state: file.VolumePoolVolumeStateWarm,
			setup: func(fs *publishTestService) {
				fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, refused
				}
			},
			call: publish,
		},
		{
			name:        "moving a volume to WARM on unpublish",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(fs *publishTestService) {
				fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, refused
				}
			},
			call: func(cs *controllerServer) error {
				_, err := cs.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
				return err
			},
		},
		{
			name:  "an unfreeze that the API refuses",
			state: file.VolumePoolVolumeStateCold,
			setup: func(fs *publishTestService) {
				fs.unfreeze = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, refused
				}
			},
			call: publish,
		},
		{
			name:  "an unfreeze operation that fails so",
			state: file.VolumePoolVolumeStateCold,
			setup: func(fs *publishTestService) {
				fs.unfreeze = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, status.Error(codes.FailedPrecondition, "operation op-1 failed: "+answer)
				}
			},
			call: publish,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newWarmTestController(t)
			if tc.initialAcls != nil {
				setTestVolumeIpAcls(t, fs, tc.initialAcls)
			}
			if tc.state != "" {
				setTestVolumeState(t, fs, tc.state)
			}
			tc.setup(fs)
			err := tc.call(cs)
			expectCode(t, err, codes.FailedPrecondition)
			if msg := status.Convert(err).Message(); !strings.Contains(msg, wantHint) || !strings.Contains(msg, answer) {
				t.Errorf("error message = %q, want the API's answer and the hint %q", msg, wantHint)
			}
			if strings.Count(err.Error(), "rpc error:") != 1 {
				t.Errorf("error = %q, want one rpc error prefix", err)
			}
		})
	}
}

// TestControllerPublishUnpublish_MixedCaseVolumePoolID checks that a volume ID
// whose volumepool:// prefix isn't all lowercase is refused with
// InvalidArgument by Publish and Unpublish, without any API call, rather than
// returning OK as a volume that needs no publishing, which would leave the
// volume exported to every private address. Other RPCs (such as DeleteVolume)
// keep their pre-existing behavior for such IDs.
func TestControllerPublishUnpublish_MixedCaseVolumePoolID(t *testing.T) {
	ctx := context.Background()
	for _, id := range []string{
		"VolumePool://test-project/us-central1/my-pool/volumes/src-vol?ip=10.1.1.1",
		"VOLUMEPOOL://test-project/us-central1/my-pool/volumes/src-vol?ip=10.1.1.1",
	} {
		t.Run(id, func(t *testing.T) {
			if isVolumePoolVolumeID(id) {
				t.Errorf("isVolumePoolVolumeID(%q) = true, want false", id)
			}
			if !hasVolumePoolURLScheme(id) {
				t.Errorf("hasVolumePoolURLScheme(%q) = false, want true", id)
			}
			if parent, volID, _, err := parseVolumePoolVolumeID(id); err == nil {
				t.Errorf("parseVolumePoolVolumeID(%q) = %q, %q, nil; want an error", id, parent, volID)
			}
			cs, fs := newPublishTestController(t)

			req := publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
			req.VolumeId = id
			_, err := cs.ControllerPublishVolume(ctx, req)
			expectCode(t, err, codes.InvalidArgument)
			_, err = cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: id, NodeId: "node-a"})
			expectCode(t, err, codes.InvalidArgument)
			// DeleteVolume keeps its pre-existing behavior: it does not match
			// isVolumePoolVolumeID, and the instance path treats an unparseable
			// ID as not found and returns OK with no file-service call.
			if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id}); err != nil {
				t.Errorf("DeleteVolume(%q) error = %v, want nil (unchanged pre-existing behavior)", id, err)
			}
			if len(fs.calls) != 0 {
				t.Errorf("file service called %v, want no calls", fs.calls)
			}
			if diff := cmp.Diff(newVolumeIpAcls(), testVolumeIpAcls(t, fs)); diff != "" {
				t.Errorf("IP ACLs changed (-want +got):\n%s", diff)
			}
		})
	}
}

// TestControllerPublishUnpublish_ReusedIP verifies the three deleted-node IP
// reuse scenarios using an indexer-backed resolver with zero sleep polling:
//
//	(a) node-a deleted -> node-z reuses ipA (never published to vol) ->
//	    Unpublish(node-a) removes ipA cleanly.
//	(b) Same setup without Unpublish(node-a) -> single-node Publish(node-b)
//	    evicts stale ipA safely.
//	(c) node-a deleted -> node-z reuses ipA -> Publish(vol, node-z) (RWX,
//	    idempotent no-PATCH early return) -> Unpublish(node-a) preserves ipA
//	    for node-z, and single-node Publish(node-b) refuses naming node-z.
func TestControllerPublishUnpublish_ReusedIP(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER

	setupReusedIP := func(t *testing.T) (*controllerServer, *publishTestService, *metrics.MetricsManager) {
		t.Helper()
		nodeA := testNode("node-a", internalIPs(ipA)...)
		nodeB := testNode("node-b", internalIPs(ipB)...)
		nodeZ := testNode("node-z", internalIPs(ipA)...)
		r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeA, nodeB}, nodeA, nodeB)
		cs, fs := newPublishTestController(t)
		cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
		mm := metrics.NewMetricsManager()
		mm.RegisterVolumePoolPublishEvictionCountMetric()
		mm.RegisterVolumePoolUnpublishUnknownNodeCountMetric()
		cs.config.metricsManager = mm

		// Publish vol to node-a.
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw)); err != nil {
			t.Fatalf("ControllerPublishVolume(node-a) error = %v", err)
		}
		// Delete node-a and create node-z reusing ipA in both API server and cache.
		if err := client.CoreV1().Nodes().Delete(ctx, "node-a", metav1.DeleteOptions{}); err != nil {
			t.Fatalf("delete node-a: %v", err)
		}
		if _, err := client.CoreV1().Nodes().Create(ctx, nodeZ, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create node-z: %v", err)
		}
		// Replace lister cache with node-b + node-z and fire nodeDeleted(node-a).
		r2, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeB, nodeZ}, nodeB, nodeZ)
		r.lister = r2.lister
		r.nodeDeleted(nodeA)
		return cs, fs, mm
	}

	t.Run("a_unpublish_removes_reused_ip_when_new_node_never_published", func(t *testing.T) {
		cs, fs, mm := setupReusedIP(t)
		startUnknown := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total")

		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("ControllerUnpublishVolume(node-a) error = %v", err)
		}
		if acls := testVolumeIpAcls(t, fs); len(acls) != 0 {
			t.Errorf("IP ACLs after unpublishing deleted node-a = %v, want empty", acls)
		}
		if got := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total") - startUnknown; got != 0 {
			t.Errorf("unknown node counter incremented by %v, want 0", got)
		}
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-b", snw)); err != nil {
			t.Fatalf("ControllerPublishVolume(node-b) after unpublish error = %v", err)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipB)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("IP ACLs after publishing to node-b mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("b_single_node_publish_evicts_reused_ip_when_unpublish_skipped", func(t *testing.T) {
		cs, fs, mm := setupReusedIP(t)
		startEvictions := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total")

		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-b", snw)); err != nil {
			t.Fatalf("ControllerPublishVolume(node-b) error = %v", err)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipB)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("IP ACLs after evicting stale reused IP mismatch (-want +got):\n%s", diff)
		}
		if got := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total") - startEvictions; got != 1 {
			t.Errorf("eviction counter incremented by %v, want 1", got)
		}
	})

	t.Run("c_rwx_publish_to_new_node_preserves_ip_on_unpublish_and_blocks_single_node", func(t *testing.T) {
		cs, fs, mm := setupReusedIP(t)
		startUnknown := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total")
		updatesBefore := fs.calls["UpdateVolumePoolVolumeIpAcls"]

		// RWX publish to node-z takes the idempotent no-PATCH path (ipA is
		// already in ACLs) and MUST still record node-z's ownership.
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-z", mnmw)); err != nil {
			t.Fatalf("ControllerPublishVolume(node-z, RWX) error = %v", err)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != updatesBefore {
			t.Errorf("idempotent RWX publish to node-z issued %d PATCHes, want 0", got-updatesBefore)
		}

		// Unpublishing deleted node-a MUST preserve node-z's IP without
		// counting an unknown node.
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("ControllerUnpublishVolume(node-a) error = %v", err)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("Unpublish(node-a) stripped node-z's legitimately published IP (-want +got):\n%s", diff)
		}
		if got := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total") - startUnknown; got != 0 {
			t.Errorf("unknown node counter incremented by %v, want 0", got)
		}

		// Single-node publish to node-b MUST still refuse naming live node-z.
		_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-b", snw))
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `published to node "node-z"`) {
			t.Fatalf("ControllerPublishVolume(node-b) error = %v, want FailedPrecondition naming node-z", err)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("node-z's IP ACL changed after refused publish (-want +got):\n%s", diff)
		}
	})

	t.Run("d_reused_ip_different_access_mode_replaces_stale_entry", func(t *testing.T) {
		cs, fs, mm := setupReusedIP(t)
		snro := csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
		startEvictions := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total")
		logs := captureKlog(t)

		// node-a held rw(ipA) and was deleted; node-z reused ipA and was never
		// published to this volume, so publishing RO to node-z replaces node-a's
		// stale RW entry rather than failing with AlreadyExists, prunes dead
		// node-a from s.published, and does not count or emit the
		// stale-other-node eviction warning/metric for the requester's own IP.
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-z", snro)); err != nil {
			t.Fatalf("ControllerPublishVolume(node-z, RO) error = %v", err)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{ro(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("IP ACLs after replacing stale reused IP mode mismatch (-want +got):\n%s", diff)
		}
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("dead node-a was not pruned from publish tracker")
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-z", ipA) {
			t.Errorf("expected node-z to be recorded in publish tracker")
		}
		if got := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total") - startEvictions; got != 0 {
			t.Errorf("eviction counter incremented by %v, want 0 (requester's own IP replaced)", got)
		}
		if got := logs(); strings.Contains(got, "event=volumepool_publish_stale_acl_evicted") {
			t.Errorf("unexpected eviction event warning for requester's own IP, got:\n%s", got)
		}

		// Once node-z owns the RO publish, a conflicting RW publish on node-z
		// MUST return AlreadyExists.
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-z", snw)); status.Code(err) != codes.AlreadyExists {
			t.Fatalf("ControllerPublishVolume(node-z, RW) after RO publish error = %v, want AlreadyExists", err)
		}
	})

	t.Run("e_post_restart_or_lru_eviction_publish_fails_closed", func(t *testing.T) {
		cs, fs, mm := setupReusedIP(t)
		// Simulate controller restart or LRU eviction wiping in-memory publish
		// ownership for this volume while node-z holds reused ipA.
		cs.published.forgetVolume(testPublishVolumeName)
		startEvictions := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total")
		updatesBefore := fs.calls["UpdateVolumePoolVolumeIpAcls"]

		_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-b", snw))
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `published to node "node-z"`) {
			t.Fatalf("ControllerPublishVolume(node-b) without positive publish record error = %v, want FailedPrecondition naming node-z", err)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != updatesBefore {
			t.Errorf("refused publish issued %d PATCHes, want 0", got-updatesBefore)
		}
		if got := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total") - startEvictions; got != 0 {
			t.Errorf("eviction counter incremented by %v, want 0", got)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("live node-z IP ACL changed after fail-closed publish (-want +got):\n%s", diff)
		}
	})

	t.Run("f_post_restart_or_lru_eviction_unpublish_fails_closed", func(t *testing.T) {
		cs, fs, mm := setupReusedIP(t)
		// Simulate controller restart / LRU eviction wiping s.published while
		// DeletedNodeIP(node-a)==ipA and live node-z holds ipA.
		cs.published.forgetVolume(testPublishVolumeName)
		startUnknown := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total")
		updatesBefore := fs.calls["UpdateVolumePoolVolumeIpAcls"]
		logs := captureKlog(t)

		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("ControllerUnpublishVolume(node-a) error = %v, want nil (fail-closed preserve)", err)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != updatesBefore {
			t.Errorf("fail-closed unpublish issued %d PATCHes, want 0", got-updatesBefore)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("live node-z IP ACL revoked without positive ownership (-want +got):\n%s", diff)
		}
		if got := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total") - startUnknown; got != 1 {
			t.Errorf("unknown node counter incremented by %v, want 1", got)
		}
		if got := logs(); !strings.Contains(got, "event=volumepool_unpublish_acl_not_revoked reason=reused_previous_ip") || !strings.Contains(got, `held by live node "node-z"`) {
			t.Errorf("expected event=volumepool_unpublish_acl_not_revoked warning naming live node-z, got:\n%s", got)
		}

		// If live-node verification errors while checking an unowned deletedIP,
		// unpublish MUST fail closed and return that error without mutating ACLs.
		cs.config.volumePoolNodes = &volumePoolNodes{ips: unsyncedWithDeletedNodeIPs{
			deleted: map[string]string{"node-a": ipA},
		}}
		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
		expectCode(t, err, codes.Unavailable)
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("IP ACL changed despite Unavailable live lookup (-want +got):\n%s", diff)
		}
	})

	t.Run("g_informer_lag_rwx_unpublish_preserves_new_node", func(t *testing.T) {
		nodeA := testNode("node-a", internalIPs(ipA)...)
		nodeZ := testNode("node-z", internalIPs(ipA)...)
		// Cache still holds deleted node-a (lagging delete in informer) along
		// with node-z at ipA, while the API server has only live node-z.
		r, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeA, nodeZ}, nodeZ)
		cs, fs := newPublishTestController(t)
		cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
		mm := metrics.NewMetricsManager()
		mm.RegisterVolumePoolUnpublishUnknownNodeCountMetric()
		cs.config.metricsManager = mm
		startUnknown := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total")

		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", mnmw)); err != nil {
			t.Fatalf("ControllerPublishVolume(node-a, RWX) error = %v", err)
		}
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-z", mnmw)); err != nil {
			t.Fatalf("ControllerPublishVolume(node-z, RWX) error = %v", err)
		}
		updatesBefore := fs.calls["UpdateVolumePoolVolumeIpAcls"]

		// Even though NodeIP("node-a") still returns ipA due to informer lag,
		// Unpublish(node-a) MUST preserve ipA because node-z is published at ipA.
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("ControllerUnpublishVolume(node-a) error = %v", err)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != updatesBefore {
			t.Errorf("Unpublish(node-a) under informer lag issued %d PATCHes, want 0", got-updatesBefore)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("Unpublish(node-a) under informer lag stripped node-z's IP (-want +got):\n%s", diff)
		}
		if got := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total") - startUnknown; got != 0 {
			t.Errorf("unknown node counter incremented by %v, want 0", got)
		}
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("expected node-a to be forgotten from publish tracker")
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-z", ipA) {
			t.Errorf("expected node-z to remain recorded in publish tracker")
		}
	})

	t.Run("h_rwx_same_mode_publish_on_reused_ip_prunes_dead_node_for_later_unpublish", func(t *testing.T) {
		cs, fs, _ := setupReusedIP(t)

		// node-a was published RW and deleted without Unpublish(node-a).
		// node-z reuses ipA and publishes with MNMW/RW (idempotent early return).
		// Dead node-a must be pruned from s.published so Unpublish(node-z)
		// removes ipA cleanly rather than treating dead node-a as a co-owner.
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-z", mnmw)); err != nil {
			t.Fatalf("ControllerPublishVolume(node-z, MNMW) error = %v", err)
		}
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("expected dead node-a to be pruned when node-z published on reused ipA")
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-z", ipA) {
			t.Errorf("expected node-z to be recorded in publish tracker")
		}

		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-z"}); err != nil {
			t.Fatalf("ControllerUnpublishVolume(node-z) error = %v", err)
		}
		if acls := testVolumeIpAcls(t, fs); len(acls) != 0 {
			t.Errorf("IP ACLs after Unpublish(node-z) = %v, want empty []", acls)
		}
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) || cs.published.isPublishedToNode(testPublishVolumeName, "node-z", ipA) {
			t.Errorf("expected publish tracker to hold neither node-a nor node-z after Unpublish(node-z)")
		}
	})
}

type unsyncedWithDeletedNodeIPs struct {
	deleted map[string]string
}

func (u unsyncedWithDeletedNodeIPs) NodeIP(_ context.Context, nodeName string) (string, error) {
	return "", status.Errorf(codes.NotFound, "node %q not found", nodeName)
}

func (u unsyncedWithDeletedNodeIPs) LiveNodesWithIPs(context.Context, []string) (map[string]string, error) {
	return nil, status.Error(codes.Unavailable, "the node cache is not synced yet")
}

func (u unsyncedWithDeletedNodeIPs) DeletedNodeIP(nodeName string) (string, bool) {
	ip, ok := u.deleted[nodeName]
	return ip, ok
}

func (u unsyncedWithDeletedNodeIPs) PreviousNodeWithIP(ip string) (string, bool) {
	for node, deletedIP := range u.deleted {
		if deletedIP == ip {
			return node, true
		}
	}
	return "", false
}

// TestControllerCapabilities_Golden checks every controller capability that the
// CO sees: without the Volume Pools feature, exactly the ones that the driver
// advertised before publishing was added, and with it, those and the publish
// capabilities.
func TestControllerCapabilities_Golden(t *testing.T) {
	base := []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_MODIFY_VOLUME,
	}
	for _, tc := range []struct {
		name    string
		feature *FeatureVolumePools
		want    []csi.ControllerServiceCapability_RPC_Type
	}{
		{name: "no Volume Pools options", feature: nil, want: base},
		{name: "Volume Pools off", feature: &FeatureVolumePools{KubeClient: fake.NewSimpleClientset()}, want: base},
		{name: "Volume Pools on", feature: &FeatureVolumePools{Enabled: true, KubeClient: fake.NewSimpleClientset()}, want: append(append([]csi.ControllerServiceCapability_RPC_Type(nil), base...),
			csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
			csi.ControllerServiceCapability_RPC_PUBLISH_READONLY)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver := initTestControllerDriver(t, tc.feature)
			resp, err := driver.cs.ControllerGetCapabilities(context.Background(), &csi.ControllerGetCapabilitiesRequest{})
			if err != nil {
				t.Fatalf("ControllerGetCapabilities() error = %v", err)
			}
			var got []csi.ControllerServiceCapability_RPC_Type
			for _, c := range resp.GetCapabilities() {
				got = append(got, c.GetRpc().GetType())
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("controller capabilities mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestControllerPublishUnpublish_OtherVolumesWithFeature checks that, with the
// Volume Pools feature, volumes other than volume pool volumes are published
// and unpublished without any call, and without a Kubernetes client.
func TestControllerPublishUnpublish_OtherVolumesWithFeature(t *testing.T) {
	ctx := context.Background()
	for _, volumeID := range []string{
		"modeInstance/us-central1-c/myinstance/myshare",
		"modeMultishare/test-prefix/test-project/us-central1/test-instance/test-share",
	} {
		t.Run(volumeID, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			cs.config.volumePoolNodes = nil

			for _, mode := range []csi.VolumeCapability_AccessMode_Mode{
				csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
			} {
				req := publishRequest("node-a", mode)
				req.VolumeId = volumeID
				req.Readonly = true
				resp, err := cs.ControllerPublishVolume(ctx, req)
				if err != nil {
					t.Fatalf("ControllerPublishVolume(%v) error = %v", mode, err)
				}
				if len(resp.GetPublishContext()) != 0 {
					t.Errorf("PublishContext = %v, want none", resp.GetPublishContext())
				}
			}
			for _, nodeID := range []string{"node-a", ""} {
				if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: volumeID, NodeId: nodeID}); err != nil {
					t.Fatalf("ControllerUnpublishVolume(node %q) error = %v", nodeID, err)
				}
			}
			if len(fs.calls) != 0 {
				t.Errorf("file service called %v, want no calls", fs.calls)
			}
		})
	}
}

// TestControllerPublishVolume_SubstrateRequests replays an actor volume's life
// with the requests that Substrate sends: CreateVolume, then publishes with a
// SINGLE_NODE_WRITER mount capability, Readonly false and the volume context
// that CreateVolume returned, and unpublishes, then DeleteVolume. Every call
// acts on the volume that CreateVolume created, under the same lock key.
func TestControllerPublishVolume_SubstrateRequests(t *testing.T) {
	ctx := context.Background()
	cs, fs := newPublishTestController(t)
	var mu sync.Mutex
	var updated, deleted []string
	fs.updateIpAcls = func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
		mu.Lock()
		updated = append(updated, name)
		mu.Unlock()
		return fs.volumePoolTestService.UpdateVolumePoolVolumeIpAcls(ctx, name, acls)
	}
	fs.deleteVolume = func(ctx context.Context, name string) error {
		mu.Lock()
		deleted = append(deleted, name)
		mu.Unlock()
		return fs.Service.DeleteVolumePoolVolume(ctx, name)
	}

	created, err := cs.CreateVolume(ctx, newVolumePoolCreateRequest("actor-vol-1", testPublishPool))
	if err != nil {
		t.Fatalf("CreateVolume() error = %v", err)
	}
	volumeID := created.GetVolume().GetVolumeId()
	wantName := volumePoolVolumeName(testPublishPool, "actor-vol-1")
	substratePublish := func(nodeID string) *csi.ControllerPublishVolumeRequest {
		return &csi.ControllerPublishVolumeRequest{
			VolumeId: volumeID,
			NodeId:   nodeID,
			VolumeCapability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
			},
			Readonly:      false,
			VolumeContext: created.GetVolume().GetVolumeContext(),
		}
	}
	volumeIpAcls := func() []file.VolumePoolNfsExportOptions {
		t.Helper()
		vol, err := fs.Service.GetVolumePoolVolume(ctx, wantName)
		if err != nil {
			t.Fatalf("GetVolumePoolVolume() error = %v", err)
		}
		return vol.IpAcls
	}

	for _, step := range []struct {
		name string
		call func() (*csi.ControllerPublishVolumeResponse, error)
		// publish is whether the step publishes the volume, which returns its
		// mount point as the publish context.
		publish     bool
		wantCode    codes.Code
		wantMsg     string
		wantAcls    []file.VolumePoolNfsExportOptions
		wantUpdates int // in total so far
	}{
		{name: "resume on node A", publish: true, call: func() (*csi.ControllerPublishVolumeResponse, error) {
			return cs.ControllerPublishVolume(ctx, substratePublish("node-a"))
		}, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantUpdates: 1},
		{name: "resume on node A again", publish: true, call: func() (*csi.ControllerPublishVolumeResponse, error) {
			return cs.ControllerPublishVolume(ctx, substratePublish("node-a"))
		}, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantUpdates: 1},
		{name: "resume on node B while published to node A", publish: true, call: func() (*csi.ControllerPublishVolumeResponse, error) {
			return cs.ControllerPublishVolume(ctx, substratePublish("node-b"))
		}, wantCode: codes.FailedPrecondition, wantMsg: `published to node "node-a"`, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantUpdates: 1},
		{name: "suspend on node A", call: func() (*csi.ControllerPublishVolumeResponse, error) {
			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: volumeID, NodeId: "node-a"})
			return &csi.ControllerPublishVolumeResponse{}, err
		}, wantAcls: []file.VolumePoolNfsExportOptions{}, wantUpdates: 2},
		{name: "resume on node B", publish: true, call: func() (*csi.ControllerPublishVolumeResponse, error) {
			return cs.ControllerPublishVolume(ctx, substratePublish("node-b"))
		}, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipB)}, wantUpdates: 3},
	} {
		resp, err := step.call()
		if code := status.Code(err); code != step.wantCode {
			t.Fatalf("%s: got error %v (code %v), want code %v", step.name, err, code, step.wantCode)
		}
		// A publish returns the mount point that CreateVolume returned, which
		// a HOT volume keeps; an unpublish returns no publish context.
		wantContext := map[string]string{}
		if step.publish {
			wantContext = map[string]string{attrIP: created.GetVolume().GetVolumeContext()[attrIP], attrVolume: created.GetVolume().GetVolumeContext()[attrVolume]}
		}
		if err == nil {
			if diff := cmp.Diff(wantContext, resp.GetPublishContext(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("%s: PublishContext mismatch (-want +got):\n%s", step.name, diff)
			}
		}
		if msg := status.Convert(err).Message(); !strings.Contains(msg, step.wantMsg) {
			t.Errorf("%s: error message = %q, want it to contain %q", step.name, msg, step.wantMsg)
		}
		if diff := cmp.Diff(step.wantAcls, volumeIpAcls(), cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("%s: IP ACLs mismatch (-want +got):\n%s", step.name, diff)
		}
		if got := len(updated); got != step.wantUpdates {
			t.Errorf("%s: IP ACLs updated %d times in total, want %d", step.name, got, step.wantUpdates)
		}
	}

	// CreateVolume, DeleteVolume, ControllerPublishVolume and
	// ControllerUnpublishVolume all serialize on the same canonical volume
	// lock key, so none can race on the same volume.
	name, err := volumePoolVolumeNameFromID(volumeID)
	if err != nil || name != wantName {
		t.Fatalf("volumePoolVolumeNameFromID(%q) = %q, %v; want %q, nil", volumeID, name, err, wantName)
	}
	if !cs.config.volumeLocks.TryAcquire(name) {
		t.Fatalf("the volume's lock is held")
	}
	if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: volumeID}); status.Code(err) != codes.Aborted {
		t.Errorf("DeleteVolume() while the volume's lock is held: error = %v, want code %v", err, codes.Aborted)
	}
	if _, err := cs.ControllerPublishVolume(ctx, substratePublish("node-b")); status.Code(err) != codes.Aborted {
		t.Errorf("ControllerPublishVolume() while the volume's lock is held: error = %v, want code %v", err, codes.Aborted)
	}
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: volumeID, NodeId: "node-b"}); status.Code(err) != codes.Aborted {
		t.Errorf("ControllerUnpublishVolume() while the volume's lock is held: error = %v, want code %v", err, codes.Aborted)
	}
	cs.config.volumeLocks.Release(name)
	if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: volumeID}); err != nil {
		t.Errorf("DeleteVolume() after releasing lock: error = %v, want nil", err)
	}
	if cs.published.isPublishedToNode(wantName, "node-b", ipB) {
		t.Errorf("DeleteVolume did not prune tracked publish ownership for %q", wantName)
	}

	if diff := cmp.Diff([]string{wantName, wantName, wantName}, updated); diff != "" {
		t.Errorf("names of the volumes whose IP ACLs were updated mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{wantName}, deleted); diff != "" {
		t.Errorf("names of the deleted volumes mismatch (-want +got):\n%s", diff)
	}
	// Substrate unpublishes a deleted actor's volume: that succeeds.
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: volumeID, NodeId: "node-b"}); err != nil {
		t.Errorf("ControllerUnpublishVolume() of the deleted volume: error = %v, want nil", err)
	}
}

// TestVolumePoolVolumeNameFromID_MatchesDeleteVolume checks that Publish and
// Unpublish accept exactly the volume IDs that DeleteVolume accepts, and act on
// the volume that DeleteVolume deletes, so that a change to one parser can't
// leave the other behind.
func TestVolumePoolVolumeNameFromID_MatchesDeleteVolume(t *testing.T) {
	ctx := context.Background()
	longest := "v" + strings.Repeat("0", 62)
	for _, id := range []string{
		buildVolumePoolVolumeID(testPublishPool, "pvc-1", "10.1.1.1"),
		buildVolumePoolVolumeID(testPublishPool, "pvc-1", ""),
		buildVolumePoolVolumeID(testPublishPool, longest, "10.1.1.1"),
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-1?ip=10.1.1.1&extra=1",
		"volumepool://test%2Dproject/us-central1/my-pool/volumes/pvc-1?ip=10.1.1.1",
		buildVolumePoolVolumeID(testPublishPool, longest+"0", "10.1.1.1"),
		"volumepool://test-project/us-central1/my-pool/volumes/..?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/.?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/1pvc?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/PVC-1?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc_1?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc%2F1?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-1/?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-1#x",
		"volumepool://user@test-project/us-central1/my-pool/volumes/pvc-1",
		"volumepool://test-project:8080/us-central1/my-pool/volumes/pvc-1",
		"volumepool://Test-Project/us-central1/my-pool/volumes/pvc-1",
		"volumepool://test-project/US-CENTRAL1/my-pool/volumes/pvc-1",
		"volumepool://test-project/us-central1/My_Pool/volumes/pvc-1",
		"volumepool://test-project//my-pool/volumes/pvc-1",
		"volumepool:///us-central1/my-pool/volumes/pvc-1",
		"volumepool://test-project/us-central1/my-pool/vols/pvc-1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-1/extra",
	} {
		t.Run(id, func(t *testing.T) {
			name, nameErr := volumePoolVolumeNameFromID(id)

			cs, fs := newVolumePoolTestController(t)
			var deleted string
			fs.deleteVolume = func(_ context.Context, name string) error {
				deleted = name
				return nil
			}
			_, deleteErr := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id})

			if (nameErr == nil) != (deleteErr == nil) {
				t.Fatalf("volumePoolVolumeNameFromID() error = %v, but DeleteVolume() error = %v", nameErr, deleteErr)
			}
			if nameErr != nil {
				if status.Code(nameErr) != codes.InvalidArgument || status.Code(deleteErr) != codes.InvalidArgument {
					t.Errorf("errors = %v and %v, want code %v for both", nameErr, deleteErr, codes.InvalidArgument)
				}
				if len(fs.calls) != 0 {
					t.Errorf("DeleteVolume() of an invalid ID called the file service: %v", fs.calls)
				}
				return
			}
			if name != deleted {
				t.Errorf("volumePoolVolumeNameFromID() = %q, but DeleteVolume() deleted %q", name, deleted)
			}
		})
	}
}

// TestControllerPublishUnpublish_OneChangePerVolume checks that a publish or an
// unpublish of a volume that starts while another publish or unpublish of it
// is between its GET and its PATCH is refused with Aborted, without any API
// call, so that no change to the volume's IP ACLs is lost in the controller.
func TestControllerPublishUnpublish_OneChangePerVolume(t *testing.T) {
	ctx := context.Background()
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	publish := func(cs *controllerServer, nodeID string) error {
		_, err := cs.ControllerPublishVolume(ctx, publishRequest(nodeID, mnmw))
		return err
	}
	unpublish := func(cs *controllerServer, nodeID string) error {
		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: nodeID})
		return err
	}
	for _, tc := range []struct {
		name     string
		initial  []file.VolumePoolNfsExportOptions
		outer    func(cs *controllerServer) error
		wantAcls []file.VolumePoolNfsExportOptions
	}{
		{
			name:     "during a publish",
			initial:  []file.VolumePoolNfsExportOptions{rw(ipC)},
			outer:    func(cs *controllerServer) error { return publish(cs, "node-a") },
			wantAcls: []file.VolumePoolNfsExportOptions{rw(ipC, ipA)},
		},
		{
			name:     "during an unpublish",
			initial:  []file.VolumePoolNfsExportOptions{rw(ipC), rw(ipA)},
			outer:    func(cs *controllerServer) error { return unpublish(cs, "node-a") },
			wantAcls: []file.VolumePoolNfsExportOptions{rw(ipC)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			setTestVolumeIpAcls(t, fs, tc.initial)
			var nestedPublish, nestedUnpublish error
			nested := false
			fs.getVolume = func(ctx context.Context, name string) (*file.PoolVolume, error) {
				if !nested {
					nested = true
					nestedPublish = publish(cs, "node-b")
					nestedUnpublish = unpublish(cs, "node-c")
				}
				return fs.Service.GetVolumePoolVolume(ctx, name)
			}

			if err := tc.outer(cs); err != nil {
				t.Fatalf("outer call error = %v", err)
			}
			if status.Code(nestedPublish) != codes.Aborted {
				t.Errorf("concurrent ControllerPublishVolume(node-b) error = %v, want code %v", nestedPublish, codes.Aborted)
			}
			if status.Code(nestedUnpublish) != codes.Aborted {
				t.Errorf("concurrent ControllerUnpublishVolume(node-c) error = %v, want code %v", nestedUnpublish, codes.Aborted)
			}
			if got := fs.calls["GetVolumePoolVolume"]; got != 1 {
				t.Errorf("volume read %d times, want 1", got)
			}
			if diff := cmp.Diff(tc.wantAcls, testVolumeIpAcls(t, fs)); diff != "" {
				t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestControllerPublishVolume_ConcurrentWithDeleteVolume uses deterministic
// in-flight barriers to verify per-volume locking between Publish and
// DeleteVolume as well as concurrent distinct-volume execution under -race.
func TestControllerPublishVolume_ConcurrentWithDeleteVolume(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER

	t.Run("publish holds lock against concurrent delete", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		inGet, releaseGet := make(chan struct{}), make(chan struct{})
		fs.getVolume = func(ctx context.Context, name string) (*file.PoolVolume, error) {
			close(inGet)
			<-releaseGet
			return fs.Service.GetVolumePoolVolume(ctx, name)
		}
		pubDone := make(chan error, 1)
		go func() {
			_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
			pubDone <- err
		}()
		<-inGet
		_, delErr := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: testPublishVolumeID})
		close(releaseGet)
		if err := <-pubDone; err != nil {
			t.Fatalf("ControllerPublishVolume() error = %v", err)
		}
		if status.Code(delErr) != codes.Aborted {
			t.Fatalf("concurrent DeleteVolume() error = %v, want Aborted", delErr)
		}
		fs.mu.Lock()
		delCalls := fs.calls["DeleteVolumePoolVolume"]
		fs.mu.Unlock()
		if delCalls != 0 {
			t.Errorf("aborted DeleteVolume made %d backend calls, want 0", delCalls)
		}
	})

	t.Run("delete holds lock against concurrent publish", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		inDel, releaseDel := make(chan struct{}), make(chan struct{})
		fs.deleteVolume = func(ctx context.Context, name string) error {
			close(inDel)
			<-releaseDel
			return fs.Service.DeleteVolumePoolVolume(ctx, name)
		}
		delDone := make(chan error, 1)
		go func() {
			_, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: testPublishVolumeID})
			delDone <- err
		}()
		<-inDel
		_, pubErr := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
		close(releaseDel)
		if err := <-delDone; err != nil {
			t.Fatalf("DeleteVolume() error = %v", err)
		}
		if status.Code(pubErr) != codes.Aborted {
			t.Fatalf("concurrent ControllerPublishVolume() error = %v, want Aborted", pubErr)
		}
		fs.mu.Lock()
		pubCalls := fs.calls["GetVolumePoolVolume"] + fs.calls["UpdateVolumePoolVolumeIpAcls"]
		fs.mu.Unlock()
		if pubCalls != 0 {
			t.Errorf("aborted ControllerPublishVolume made %d backend calls, want 0", pubCalls)
		}
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Errorf("ControllerUnpublishVolume() of deleted volume error = %v, want nil", err)
		}
	})

	t.Run("distinct volumes run concurrently", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		if _, err := fs.Service.CreateVolumePoolVolume(ctx, testPublishPool, "other-vol", 0); err != nil {
			t.Fatalf("CreateVolumePoolVolume(other-vol) error = %v", err)
		}
		otherID := buildVolumePoolVolumeID(testPublishPool, "other-vol", "10.1.1.9")

		pubIn, delIn := make(chan struct{}), make(chan struct{})
		fs.getVolume = func(ctx context.Context, name string) (*file.PoolVolume, error) {
			close(pubIn)
			<-delIn
			return fs.Service.GetVolumePoolVolume(ctx, name)
		}
		fs.deleteVolume = func(ctx context.Context, name string) error {
			close(delIn)
			<-pubIn
			return fs.Service.DeleteVolumePoolVolume(ctx, name)
		}

		var wg sync.WaitGroup
		var pubErr, delOtherErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, pubErr = cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
		}()
		go func() {
			defer wg.Done()
			_, delOtherErr = cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: otherID})
		}()
		wg.Wait()
		if pubErr != nil {
			t.Fatalf("distinct-volume Publish error = %v", pubErr)
		}
		if delOtherErr != nil {
			t.Fatalf("distinct-volume DeleteVolume error = %v", delOtherErr)
		}
	})
}

// TestControllerPublishVolume_SingleNodeRefusesSharedVolume checks how
// single-node publish handles volumes with two or more distinct other node
// addresses: live co-owners cause FailedPrecondition naming all live nodes
// without mutating ACLs, a mix of live and dead owners refuses naming the live
// owner without mutating ACLs, and all-dead entries are swept cleanly.
func TestControllerPublishVolume_SingleNodeRefusesSharedVolume(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	const ipE = "10.128.0.15"

	t.Run("two_live_nodes_refused_naming_both_without_mutation", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			initial []file.VolumePoolNfsExportOptions
		}{
			{name: "separate entries", initial: []file.VolumePoolNfsExportOptions{rw(ipB), rw(ipC)}},
			{name: "combined entry with /32", initial: []file.VolumePoolNfsExportOptions{rw(ipB, ipC+"/32")}},
			{name: "requester plus two live nodes", initial: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB), rw(ipC)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cs, fs := newPublishTestController(t)
				setTestVolumeIpAcls(t, fs, tc.initial)

				_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
				expectCode(t, err, codes.FailedPrecondition)
				for _, want := range []string{"2 live nodes", `"node-b" (` + ipB + `)`, `"node-c" (` + ipC + `)`} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error = %q, want substring %q", err.Error(), want)
					}
				}
				if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
					t.Errorf("IP ACLs updated %d times, want 0", got)
				}
				if diff := cmp.Diff(tc.initial, testVolumeIpAcls(t, fs)); diff != "" {
					t.Errorf("IP ACLs changed (-before +after):\n%s", diff)
				}
			})
		}
	})

	t.Run("two_dead_ips_swept_and_eviction_counted", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			initial []file.VolumePoolNfsExportOptions
		}{
			{name: "two dead entries", initial: []file.VolumePoolNfsExportOptions{rw(ipD), rw(ipE)}},
			{name: "two dead addresses in one entry", initial: []file.VolumePoolNfsExportOptions{rw(ipD, ipE+"/32")}},
			{name: "requester plus two dead entries", initial: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipD), rw(ipE)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mm := metrics.NewMetricsManager()
				mm.RegisterVolumePoolPublishEvictionCountMetric()
				cs, fs := newPublishTestController(t)
				cs.config.metricsManager = mm
				setTestVolumeIpAcls(t, fs, tc.initial)
				startEvictions := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total")
				logs := captureKlog(t)

				if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw)); err != nil {
					t.Fatalf("ControllerPublishVolume() error = %v, want nil", err)
				}
				if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 1 {
					t.Errorf("IP ACLs updated %d times, want 1", got)
				}
				if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
					t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
				}
				if got := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_total") - startEvictions; got != 1 {
					t.Errorf("eviction counter incremented by %v, want 1", got)
				}
				if got := logs(); !strings.Contains(got, "event=volumepool_publish_stale_acl_evicted") {
					t.Errorf("expected eviction event log, got:\n%s", got)
				}
			})
		}
	})

	t.Run("one_live_and_one_dead_refused_naming_live_node_without_mutation", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			initial []file.VolumePoolNfsExportOptions
		}{
			{name: "live then dead", initial: []file.VolumePoolNfsExportOptions{rw(ipB), rw(ipD)}},
			{name: "dead then live", initial: []file.VolumePoolNfsExportOptions{rw(ipD), rw(ipB)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cs, fs := newPublishTestController(t)
				setTestVolumeIpAcls(t, fs, tc.initial)

				_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
				expectCode(t, err, codes.FailedPrecondition)
				if !strings.Contains(err.Error(), `published to node "node-b" (`+ipB+`)`) {
					t.Errorf("error = %q, want it to name live node-b (%s)", err.Error(), ipB)
				}
				if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
					t.Errorf("IP ACLs updated %d times, want 0", got)
				}
				if diff := cmp.Diff(tc.initial, testVolumeIpAcls(t, fs)); diff != "" {
					t.Errorf("IP ACLs changed (-before +after):\n%s", diff)
				}
			})
		}
	})
}

// TestControllerPublishVolume_WatchStallTrackedOwnerGuard checks that when the
// Node informer is synced (HasSynced is a one-way latch) but missed a newly
// joined node (and recentByIP expired), confirmLiveVolumePoolOwners verifies
// tracked s.published owners via single-node Nodes().Get (with zero cluster-wide
// Nodes().List calls): live owners are never evicted (across RWO, RWX, MNSW,
// and MNRO), transient API errors fail closed, and deleted nodes are pruned and
// evicted cleanly.
func TestControllerPublishVolume_WatchStallTrackedOwnerGuard(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	mnsw := csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER
	mnro := csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY

	setupWatchStall := func(t *testing.T, apiNodes ...runtime.Object) (*controllerServer, *publishTestService, *fake.Clientset, *int, *int) {
		t.Helper()
		nodeA := testNode("node-a", internalIPs(ipA)...)
		clock := &fakeClock{now: time.Now()}
		r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, apiNodes...)
		r.deleted = utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock)
		r.deletedByIP = utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock)
		r.recentByIP = utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock)

		lists := 0
		getsNodeB := 0
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			lists++
			return false, nil, nil
		})
		client.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if ga, ok := action.(k8stesting.GetAction); ok && ga.GetName() == "node-b" {
				getsNodeB++
			}
			return false, nil, nil
		})

		cs, fs := newPublishTestController(t)
		cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
		// Simulate node-b previously published while informer watch was stalled,
		// then recentByIP TTL expired while r.synced() remained true.
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipB)})
		cs.published.record(testPublishVolumeName, "node-b", ipB, false, nil, nil)
		clock.now = clock.now.Add(recentVolumePoolNodeTTL + time.Second)
		return cs, fs, client, &lists, &getsNodeB
	}

	t.Run("live_tracked_owner_protected_across_access_modes", func(t *testing.T) {
		nodeA := testNode("node-a", internalIPs(ipA)...)
		nodeB := testNode("node-b", internalIPs(ipB)...)
		for _, tc := range []struct {
			name        string
			mode        csi.VolumeCapability_AccessMode_Mode
			wantCode    codes.Code
			wantAcls    []file.VolumePoolNfsExportOptions
			wantUpdates int
		}{
			{name: "RWO refuses eviction", mode: snw, wantCode: codes.FailedPrecondition, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipB)}},
			{name: "RWX preserves live tracked owner", mode: mnmw, wantCode: codes.OK, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipB, ipA)}, wantUpdates: 1},
			{name: "MNSW refuses live tracked writer", mode: mnsw, wantCode: codes.FailedPrecondition, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipB)}},
			{name: "MNRO refuses live tracked writer", mode: mnro, wantCode: codes.FailedPrecondition, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipB)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cs, fs, _, lists, getsNodeB := setupWatchStall(t, nodeA, nodeB)
				_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", tc.mode))
				expectCode(t, err, tc.wantCode)
				if tc.wantCode == codes.FailedPrecondition && !strings.Contains(err.Error(), `"node-b"`) {
					t.Errorf("error = %q, want it to name node-b", err.Error())
				}
				if *lists != 0 {
					t.Errorf("API Nodes().List called %d times, want 0", *lists)
				}
				if *getsNodeB != 1 {
					t.Errorf("API Nodes().Get(node-b) called %d times, want 1", *getsNodeB)
				}
				if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != tc.wantUpdates {
					t.Errorf("IP ACLs updated %d times, want %d", got, tc.wantUpdates)
				}
				if diff := cmp.Diff(tc.wantAcls, testVolumeIpAcls(t, fs)); diff != "" {
					t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
				}
			})
		}
	})

	t.Run("transient_get_error_fails_closed_without_evicting", func(t *testing.T) {
		nodeA := testNode("node-a", internalIPs(ipA)...)
		for _, mode := range []csi.VolumeCapability_AccessMode_Mode{snw, mnmw} {
			t.Run(mode.String(), func(t *testing.T) {
				cs, fs, client, lists, _ := setupWatchStall(t, nodeA)
				client.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if ga, ok := action.(k8stesting.GetAction); ok && ga.GetName() == "node-b" {
						return true, nil, errors.New("apiserver temporarily unavailable")
					}
					return false, nil, nil
				})
				_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", mode))
				expectCode(t, err, codes.Unavailable)
				if *lists != 0 {
					t.Errorf("API Nodes().List called %d times, want 0", *lists)
				}
				if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
					t.Errorf("IP ACLs updated %d times, want 0", got)
				}
				if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipB)}, testVolumeIpAcls(t, fs)); diff != "" {
					t.Errorf("IP ACLs changed on transient error (-want +got):\n%s", diff)
				}
			})
		}
	})

	t.Run("not_found_prunes_tracked_owner_and_evicts", func(t *testing.T) {
		nodeA := testNode("node-a", internalIPs(ipA)...)
		for _, mode := range []csi.VolumeCapability_AccessMode_Mode{snw, mnmw} {
			t.Run(mode.String(), func(t *testing.T) {
				cs, fs, _, lists, getsNodeB := setupWatchStall(t, nodeA)
				if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", mode)); err != nil {
					t.Fatalf("ControllerPublishVolume() error = %v, want nil", err)
				}
				if *lists != 0 {
					t.Errorf("API Nodes().List called %d times, want 0", *lists)
				}
				if *getsNodeB != 1 {
					t.Errorf("API Nodes().Get(node-b) called %d times, want 1", *getsNodeB)
				}
				if cs.published.isPublishedToNode(testPublishVolumeName, "node-b", ipB) {
					t.Errorf("dead node-b was not pruned from publish tracker")
				}
				if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
					t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
				}
			})
		}
	})
}

// TestControllerPublishVolume_WarmResponseWithoutMountPoint checks that a
// publish whose WARM to HOT update returns no mount point fails with Aborted,
// and that the retry finds the volume HOT and returns its mount point without
// changing its state again.
func TestControllerPublishVolume_WarmResponseWithoutMountPoint(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	cs, fs := newWarmTestController(t)
	setTestVolumeState(t, fs, file.VolumePoolVolumeStateWarm)
	fs.updateState = func(ctx context.Context, name, state string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
		vol, err := fs.volumePoolTestService.UpdateVolumePoolVolumeState(ctx, name, state, acls)
		if err != nil {
			return nil, err
		}
		vol.IpAddress, vol.MountName = "", ""
		return vol, nil
	}

	_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
	expectCode(t, err, codes.Aborted)
	resp, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
	expectCode(t, err, codes.OK)
	if diff := cmp.Diff(testVolumeMountPoint(t, fs), resp.GetPublishContext()); diff != "" {
		t.Errorf("PublishContext mismatch (-want +got):\n%s", diff)
	}
	if got := fs.calls["UpdateVolumePoolVolumeState"]; got != 1 {
		t.Errorf("state changed %d times, want 1: the retry takes the HOT path", got)
	}
	if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
		t.Errorf("IP ACLs updated %d times, want 0", got)
	}
}

// TestControllerPublishVolume_UnfreezeErrors checks the code that a publish of
// a COLD volume returns for each error of the unfreeze, in the shapes that the
// file service returns: googleapi errors for the API's answers to requests,
// including the polls of the operation, and gRPC status errors for a failed
// operation or a wait that timed out. A failed unfreeze leaves the volume COLD.
func TestControllerPublishVolume_UnfreezeErrors(t *testing.T) {
	ctx := context.Background()
	failedPrecondition := func(msg string) error {
		return file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", msg)
	}
	noFreeShareDetails := `[{"@type":"type.googleapis.com/google.rpc.PreconditionFailure","violations":[{"type":"insufficient_pool_capacity","subject":"volume-pool","description":"no free share"}]}]`
	for _, tc := range []struct {
		name     string
		err      error
		wantCode codes.Code
		// wantHint is whether the message asks for the project to be
		// allowlisted.
		wantHint bool
	}{
		{name: "the API refuses: has an ongoing operation", err: failedPrecondition(`volume "src-vol" has an ongoing operation`), wantCode: codes.Aborted},
		{name: "the API refuses: in use by another operation", err: failedPrecondition("Volume is in use by another operation"), wantCode: codes.Aborted},
		{name: "the API refuses: freeze and thaw not enabled", err: failedPrecondition("Volume Freeze and Thaw APIs are not enabled"), wantCode: codes.FailedPrecondition, wantHint: true},
		{name: "the API refuses: volume pools not enabled in the location", err: failedPrecondition("Volume Pools are not enabled in location us-central1"), wantCode: codes.FailedPrecondition},
		{name: "the API refuses: not COLD", err: failedPrecondition(`volume "src-vol" is not in COLD state (current state: HOT)`), wantCode: codes.FailedPrecondition},
		{name: "the API refuses: volume not found", err: file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found"), wantCode: codes.NotFound},
		{name: "the API refuses: invalid IP ACLs", err: file.FakeVolumePoolError(http.StatusBadRequest, "INVALID_ARGUMENT", "IP range 10.128.0.11/32 was used multiple times"), wantCode: codes.InvalidArgument},
		{
			// Unfreeze operation errors keep their canonical API status code.
			name:     "the operation fails with PreconditionFailure details",
			err:      status.Error(codes.FailedPrecondition, "operation op-1 failed: the volume pool has no available capacity; details: "+noFreeShareDetails),
			wantCode: codes.FailedPrecondition,
		},
		{name: "the operation fails: freeze and thaw not enabled", err: status.Error(codes.FailedPrecondition, "operation op-1 failed: Volume Freeze and Thaw APIs are not enabled"), wantCode: codes.FailedPrecondition, wantHint: true},
		{name: "the operation fails: conflicting operation", err: status.Error(codes.FailedPrecondition, "operation op-1 failed: volume has a conflicting operation"), wantCode: codes.Aborted},
		{name: "the operation fails with another precondition", err: status.Error(codes.FailedPrecondition, "operation op-1 failed: the volume's backup is missing"), wantCode: codes.FailedPrecondition},
		{name: "the operation fails with another code", err: status.Error(codes.Internal, "operation op-1 failed: backend error"), wantCode: codes.Internal},
		// The file service polls the operation again after such answers to
		// a poll, so these come from the API's answer to the unfreeze.
		{name: "the API answers 409 ABORTED", err: file.FakeVolumePoolError(http.StatusConflict, "ABORTED", "concurrency contention, please retry"), wantCode: codes.Aborted},
		// Upstream's error model maps 5xx other than 504 to Internal.
		{name: "the API answers 503", err: file.FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "The service is currently unavailable"), wantCode: codes.Internal},
		{name: "the wait for the operation times out", err: status.Error(codes.DeadlineExceeded, "timed out after 5m0s waiting for operation op-1: context deadline exceeded"), wantCode: codes.DeadlineExceeded},
		{name: "the unfreeze request deadline passes", err: fmt.Errorf("get volume: %w", context.DeadlineExceeded), wantCode: codes.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newWarmTestController(t)
			setTestVolumeState(t, fs, file.VolumePoolVolumeStateCold)
			fs.unfreeze = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				return nil, tc.err
			}
			_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
			expectCode(t, err, tc.wantCode)
			if hint := strings.Contains(status.Convert(err).Message(), "allowlisted"); hint != tc.wantHint {
				t.Errorf("error = %v; allowlisting hint present = %v, want %v", err, hint, tc.wantHint)
			}
			if strings.Count(err.Error(), "rpc error:") != 1 {
				t.Errorf("error = %q, want one rpc error prefix", err)
			}
			if vol, getErr := fs.Service.GetVolumePoolVolume(ctx, testPublishVolumeName); getErr != nil || vol.State != file.VolumePoolVolumeStateCold {
				t.Errorf("volume after the failed unfreeze = %+v, %v; want it COLD", vol, getErr)
			}
			// The unfreeze released the volume's lock.
			if !cs.config.volumeLocks.TryAcquire(testPublishVolumeName) {
				t.Errorf("the volume's lock is still held")
			}
		})
	}
}

// TestControllerPublishVolume_VolumeIDWithoutIP checks that a volume ID with an
// empty ip, as CreateVolume returns for Volume Pool volumes, publishes the
// volume.
func TestControllerPublishVolume_VolumeIDWithoutIP(t *testing.T) {
	cs, fs := newWarmTestController(t)
	setTestVolumeState(t, fs, file.VolumePoolVolumeStateWarm)
	req := publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
	req.VolumeId = buildVolumePoolVolumeID(testPublishPool, "src-vol", "")
	if !strings.HasSuffix(req.VolumeId, "?ip=") {
		t.Fatalf("volume ID = %q, want an empty ip", req.VolumeId)
	}
	resp, err := cs.ControllerPublishVolume(context.Background(), req)
	expectCode(t, err, codes.OK)
	if diff := cmp.Diff(testVolumeMountPoint(t, fs), resp.GetPublishContext()); diff != "" {
		t.Errorf("PublishContext mismatch (-want +got):\n%s", diff)
	}
}

// TestControllerUnpublishVolume_WarmEnabled checks ControllerUnpublishVolume
// with --feature-volume-pool-warm enabled (and compares with it disabled):
// emptying the IP ACLs of a serving-state volume (or finding one whose IP ACLs
// are already empty) moves the volume to WARM via UpdateVolumePoolVolumeState;
// non-empty results stay HOT via UpdateVolumePoolVolumeIpAcls; already-WARM,
// already-COLD, and non-serving empty volumes are no-ops; and errors and
// malformed responses are mapped and validated.
func TestControllerUnpublishVolume_WarmEnabled(t *testing.T) {
	ctx := context.Background()
	failedPrecondition := func(msg string) func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
		return func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", msg)
		}
	}
	for _, tc := range []struct {
		name             string
		warmDisabled     bool
		initialAcls      []file.VolumePoolNfsExportOptions
		state            string
		setup            func(cs *controllerServer, fs *publishTestService)
		nodeID           string
		wantCode         codes.Code
		wantMsg          string
		wantState        string
		wantAcls         []file.VolumePoolNfsExportOptions
		wantIpAclUpdates int
		wantStateChanges int
		wantUnknownNode  float64
		wantLog          string
	}{
		{
			name:             "last node removed moves HOT volume to WARM",
			initialAcls:      []file.VolumePoolNfsExportOptions{rw(ipA)},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
			wantLog:          "and moved it to WARM",
		},
		{
			name:        "deleted node last address removed moves HOT volume to WARM",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipD)},
			setup: func(cs *controllerServer, _ *publishTestService) {
				cs.config.volumePoolNodes = &volumePoolNodes{ips: fakeNodeIPsWithDeleted{
					fakeNodeIPs: fakeNodeIPs{"node-a": ipA},
					deleted:     map[string]string{"node-gone": ipD},
				}}
			},
			nodeID:           "node-gone",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
			wantLog:          "and moved it to WARM",
		},
		{
			name:             "empty node ID moves HOT volume with nodes to WARM",
			initialAcls:      []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
			nodeID:           "",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
			wantLog:          "from every node and moved it to WARM",
		},
		{
			name:             "empty node ID moves HOT volume with wide ranges to WARM",
			initialAcls:      newVolumeIpAcls(),
			nodeID:           "",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
			wantLog:          "from every node and moved it to WARM",
		},
		{
			name:        "already-empty HOT volume moves to WARM without node lookup",
			initialAcls: []file.VolumePoolNfsExportOptions{},
			setup: func(cs *controllerServer, _ *publishTestService) {
				// Node lookup fails if called, proving empty-ACL HOT volumes
				// move to WARM without touching node lookup.
				cs.config.volumePoolNodes = &volumePoolNodes{ips: unavailableNodeIPs{}}
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
			wantLog:          "its IP ACLs were already empty",
		},
		{
			name:             "already-empty HOT volume with unknown node moves to WARM without unknown-node metric",
			initialAcls:      []file.VolumePoolNfsExportOptions{},
			nodeID:           "node-missing",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
			wantUnknownNode:  0,
		},
		{
			name:             "already-empty HOT volume with invalid node ID moves to WARM without unknown-node metric",
			initialAcls:      []file.VolumePoolNfsExportOptions{},
			nodeID:           "INVALID..NODE",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
			wantUnknownNode:  0,
		},
		{
			name:             "already-empty HOT volume with empty node ID moves to WARM",
			initialAcls:      []file.VolumePoolNfsExportOptions{},
			nodeID:           "",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
		},
		{
			name: "already-empty STATE_UNSPECIFIED volume with mount point moves to WARM",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) {
					return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateUnspecified, IpAddress: "10.1.1.9", MountName: "vol_existing"}, nil
				}
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
		},
		{
			name: "already-empty volume with no reported state and mount point moves to WARM",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) {
					return &file.PoolVolume{Name: name, State: "", IpAddress: "10.1.1.9", MountName: "vol_existing"}, nil
				}
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
		},
		{
			name: "already-empty STATE_UNSPECIFIED volume without mount point skips WARM",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls(file.VolumePoolVolumeStateUnspecified)
			},
			nodeID:    "node-a",
			wantState: file.VolumePoolVolumeStateHot, // fake unchanged
		},
		{
			name: "emptying non-empty IP ACLs on STATE_UNSPECIFIED with mount point moves to WARM",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) {
					return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateUnspecified, IpAddress: "10.1.1.9", MountName: "vol_existing", IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}}, nil
				}
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
		},
		{
			name: "emptying non-empty IP ACLs on unset state with mount point moves to WARM",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) {
					return &file.PoolVolume{Name: name, State: "", IpAddress: "10.1.1.9", MountName: "vol_existing", IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}}, nil
				}
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
		},
		{
			name: "emptying non-empty IP ACLs on STATE_UNSPECIFIED without mount point clears IP ACLs only",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls(file.VolumePoolVolumeStateUnspecified, rw(ipA))
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateHot,
			wantIpAclUpdates: 1,
		},
		{
			name: "CREATING volume with non-empty IP ACLs aborts with zero PATCHes",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls(file.VolumePoolVolumeStateCreating, rw(ipA))
			},
			nodeID:    "node-a",
			wantCode:  codes.Aborted,
			wantState: file.VolumePoolVolumeStateHot,
		},
		{
			name: "unknown-state volume with non-empty IP ACLs aborts with zero PATCHes",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls("DELETING", rw(ipA))
			},
			nodeID:    "node-a",
			wantCode:  codes.Aborted,
			wantState: file.VolumePoolVolumeStateHot,
		},
		{
			name: "already-empty CREATING volume is a no-op",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeInState(file.VolumePoolVolumeStateCreating)
			},
			nodeID:    "node-a",
			wantState: file.VolumePoolVolumeStateHot, // fake unchanged
		},
		{
			name: "already-empty unknown-state volume is a no-op",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeInState("DELETING")
			},
			nodeID:    "node-a",
			wantState: file.VolumePoolVolumeStateHot, // fake unchanged
		},
		{
			name:             "multi-node unpublish leaving another node stays HOT",
			initialAcls:      []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{rw(ipB)},
			wantIpAclUpdates: 1,
		},
		{
			name:             "unpublish leaving wide CIDR stays HOT",
			initialAcls:      []file.VolumePoolNfsExportOptions{rw(ipA), ro("192.168.10.0/24")},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{ro("192.168.10.0/24")},
			wantIpAclUpdates: 1,
		},
		{
			name:        "node not in ACLs is a no-op and stays HOT",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipB)},
			nodeID:      "node-a",
			wantState:   file.VolumePoolVolumeStateHot,
			wantAcls:    []file.VolumePoolNfsExportOptions{rw(ipB)},
		},
		{
			name:            "unknown node with non-empty ACLs leaves ACLs unchanged and increments metric",
			initialAcls:     []file.VolumePoolNfsExportOptions{rw(ipA)},
			nodeID:          "node-missing",
			wantState:       file.VolumePoolVolumeStateHot,
			wantAcls:        []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUnknownNode: 1,
		},
		{
			name:      "already WARM volume is a no-op with zero PATCHes",
			state:     file.VolumePoolVolumeStateWarm,
			nodeID:    "node-a",
			wantState: file.VolumePoolVolumeStateWarm,
		},
		{
			name:      "already COLD volume is a no-op with zero PATCHes",
			state:     file.VolumePoolVolumeStateCold,
			nodeID:    "node-a",
			wantState: file.VolumePoolVolumeStateCold,
		},
		{
			name:        "NotFound during HOT to WARM after emptying ACLs returns OK",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found")
				}
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantStateChanges: 1,
		},
		{
			name:        "NotFound during HOT to WARM for already-empty volume returns OK",
			initialAcls: []file.VolumePoolNfsExportOptions{},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found")
				}
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{},
			wantStateChanges: 1,
		},
		{
			name:        "busy FAILED_PRECONDITION during HOT to WARM returns Aborted",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = failedPrecondition("another operation is in progress")
			},
			nodeID:           "node-a",
			wantCode:         codes.Aborted,
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantStateChanges: 1,
		},
		{
			name:        "allowlist FAILED_PRECONDITION during HOT to WARM returns FailedPrecondition with hint",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = failedPrecondition("Volume Freeze and Thaw APIs are not enabled")
			},
			nodeID:           "node-a",
			wantCode:         codes.FailedPrecondition,
			wantMsg:          volumePoolFreezeThawAllowlistHint,
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantStateChanges: 1,
		},
		{
			name:        "non-allowlist FAILED_PRECONDITION during HOT to WARM falls back to clearing IP ACLs",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = failedPrecondition("volume cannot transition right now")
			},
			nodeID:           "node-a",
			wantCode:         codes.OK,
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         nil,
			wantStateChanges: 1,
			wantIpAclUpdates: 1,
			wantLog:          "falling back to clearing its IP ACLs only",
		},
		{
			name:        "INVALID_ARGUMENT during HOT to WARM falls back to clearing IP ACLs",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusBadRequest, "INVALID_ARGUMENT", "unsupported target state WARM")
				}
			},
			nodeID:           "node-a",
			wantCode:         codes.OK,
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         nil,
			wantStateChanges: 1,
			wantIpAclUpdates: 1,
			wantLog:          "falling back to clearing its IP ACLs only",
		},
		{
			name:        "non-allowlist FAILED_PRECONDITION for already-empty STATE_UNSPECIFIED volume warns and returns OK",
			initialAcls: []file.VolumePoolNfsExportOptions{},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) {
					return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateUnspecified, IpAddress: "10.1.1.9", MountName: "vol_existing"}, nil
				}
				fs.updateState = failedPrecondition("cannot transition STATE_UNSPECIFIED to WARM")
			},
			nodeID:           "node-a",
			wantCode:         codes.OK,
			wantState:        file.VolumePoolVolumeStateHot, // fake unchanged
			wantAcls:         []file.VolumePoolNfsExportOptions{},
			wantStateChanges: 1,
			wantIpAclUpdates: 0,
			wantLog:          "leaving it as is",
		},
		{
			name:        "non-allowlist FAILED_PRECONDITION for already-empty HOT volume warns and returns OK",
			initialAcls: []file.VolumePoolNfsExportOptions{},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = failedPrecondition("volume cannot transition to WARM right now")
			},
			nodeID:           "node-a",
			wantCode:         codes.OK,
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{},
			wantStateChanges: 1,
			wantIpAclUpdates: 0,
			wantLog:          "leaving it as is",
		},
		{
			name:        "INVALID_ARGUMENT for already-empty volume warns and returns OK",
			initialAcls: []file.VolumePoolNfsExportOptions{},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusBadRequest, "INVALID_ARGUMENT", "unsupported target state WARM")
				}
			},
			nodeID:           "node-a",
			wantCode:         codes.OK,
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{},
			wantStateChanges: 1,
			wantIpAclUpdates: 0,
			wantLog:          "leaving it as is",
		},
		{
			name:        "allowlist FAILED_PRECONDITION for already-empty volume still propagates",
			initialAcls: []file.VolumePoolNfsExportOptions{},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = failedPrecondition("Volume Freeze and Thaw APIs are not enabled")
			},
			nodeID:           "node-a",
			wantCode:         codes.FailedPrecondition,
			wantMsg:          volumePoolFreezeThawAllowlistHint,
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{},
			wantStateChanges: 1,
		},
		{
			name:        "busy FAILED_PRECONDITION for already-empty volume still returns Aborted",
			initialAcls: []file.VolumePoolNfsExportOptions{},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = failedPrecondition("another operation is in progress")
			},
			nodeID:           "node-a",
			wantCode:         codes.Aborted,
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{},
			wantStateChanges: 1,
		},
		{
			name:        "fallback IP ACL update error propagates",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = failedPrecondition("cannot transition STATE_UNSPECIFIED to WARM")
				fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusInternalServerError, "INTERNAL", "backend unavailable")
				}
			},
			nodeID:           "node-a",
			wantCode:         codes.Internal,
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantStateChanges: 1,
			wantIpAclUpdates: 1,
		},
		{
			name:        "fallback IP ACL update NotFound returns OK",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.updateState = failedPrecondition("cannot transition STATE_UNSPECIFIED to WARM")
				fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found")
				}
			},
			nodeID:           "node-a",
			wantCode:         codes.OK,
			wantState:        file.VolumePoolVolumeStateHot,
			wantAcls:         []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantStateChanges: 1,
			wantIpAclUpdates: 1,
		},
		{
			name:             "WarmEnabled false: last node removed stays HOT via IP ACL update",
			warmDisabled:     true,
			initialAcls:      []file.VolumePoolNfsExportOptions{rw(ipA)},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateHot,
			wantIpAclUpdates: 1,
		},
		{
			name:             "WarmEnabled false: empty node ID stays HOT via IP ACL update",
			warmDisabled:     true,
			initialAcls:      []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
			nodeID:           "",
			wantState:        file.VolumePoolVolumeStateHot,
			wantIpAclUpdates: 1,
		},
		{
			name:         "WarmEnabled false: already-empty HOT volume is a no-op",
			warmDisabled: true,
			initialAcls:  []file.VolumePoolNfsExportOptions{},
			nodeID:       "node-a",
			wantState:    file.VolumePoolVolumeStateHot,
			wantAcls:     []file.VolumePoolNfsExportOptions{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureKlog(t)
			cs, fs := newWarmTestController(t)
			if tc.warmDisabled {
				cs.config.features.FeatureVolumePools.WarmEnabled = false
			}
			mm := metrics.NewMetricsManager()
			mm.RegisterVolumePoolUnpublishUnknownNodeCountMetric()
			cs.config.metricsManager = mm
			startUnknown := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total")

			if tc.initialAcls != nil {
				setTestVolumeIpAcls(t, fs, tc.initialAcls)
			}
			if tc.state != "" {
				setTestVolumeState(t, fs, tc.state)
			}
			var gotState string
			var gotAcls []file.VolumePoolNfsExportOptions
			if tc.setup != nil {
				tc.setup(cs, fs)
			}
			origUpdateState := fs.updateState
			fs.updateState = func(ctx context.Context, name, state string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				gotState = state
				gotAcls = acls
				if origUpdateState != nil {
					return origUpdateState(ctx, name, state, acls)
				}
				return fs.volumePoolTestService.UpdateVolumePoolVolumeState(ctx, name, state, acls)
			}

			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: tc.nodeID})
			expectCode(t, err, tc.wantCode)
			if tc.wantMsg != "" && !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
				t.Errorf("error message = %q, want it to contain %q", status.Convert(err).Message(), tc.wantMsg)
			}
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != tc.wantIpAclUpdates {
				t.Errorf("UpdateVolumePoolVolumeIpAcls called %d times, want %d", got, tc.wantIpAclUpdates)
			}
			if got := fs.calls["UpdateVolumePoolVolumeState"]; got != tc.wantStateChanges {
				t.Errorf("UpdateVolumePoolVolumeState called %d times, want %d", got, tc.wantStateChanges)
			}
			if tc.wantStateChanges > 0 && (gotState != file.VolumePoolVolumeStateWarm || len(gotAcls) != 0) {
				t.Errorf("UpdateVolumePoolVolumeState(%q, %v), want (%q, nil)", gotState, gotAcls, file.VolumePoolVolumeStateWarm)
			}
			if got := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total") - startUnknown; got != tc.wantUnknownNode {
				t.Errorf("unknown-node metric delta = %v, want %v", got, tc.wantUnknownNode)
			}
			if tc.wantUnknownNode == 0 && strings.Contains(logs(), "is unknown") {
				t.Errorf("unexpected unknown-node warning in logs:\n%s", logs())
			}
			if tc.wantLog != "" && !strings.Contains(logs(), tc.wantLog) {
				t.Errorf("logs do not contain %q:\n%s", tc.wantLog, logs())
			}
			vol, getErr := fs.Service.GetVolumePoolVolume(ctx, testPublishVolumeName)
			if getErr != nil {
				t.Fatalf("GetVolumePoolVolume() error = %v", getErr)
			}
			if tc.wantState != "" && vol.State != tc.wantState {
				t.Errorf("volume state = %q, want %q", vol.State, tc.wantState)
			}
			if tc.initialAcls != nil {
				if diff := cmp.Diff(tc.wantAcls, vol.IpAcls); diff != "" {
					t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
				}
			}
		})
	}
}

// TestControllerUnpublishVolume_WarmResponseValidation checks that moving a
// volume to WARM during ControllerUnpublishVolume fails with Internal unless
// the API confirms the same volume, WARM, with empty IP ACLs.
func TestControllerUnpublishVolume_WarmResponseValidation(t *testing.T) {
	ctx := context.Background()
	warm := func(name string) *file.PoolVolume {
		return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateWarm}
	}
	for _, tc := range []struct {
		name     string
		response func(name string) *file.PoolVolume
		wantCode codes.Code
	}{
		{name: "WARM with empty IP ACLs", response: warm, wantCode: codes.OK},
		{
			name: "project number in the name",
			response: func(string) *file.PoolVolume {
				return warm("projects/123456789/locations/us-central1/volumePools/my-pool/volumes/src-vol")
			},
			wantCode: codes.OK,
		},
		{name: "nil volume", response: func(string) *file.PoolVolume { return nil }, wantCode: codes.Internal},
		{
			name: "another volume",
			response: func(string) *file.PoolVolume {
				return warm(testPublishPool + "/volumes/other-vol")
			},
			wantCode: codes.Internal,
		},
		{
			name: "state still HOT",
			response: func(name string) *file.PoolVolume {
				return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateHot}
			},
			wantCode: codes.Internal,
		},
		{
			name: "state COLD",
			response: func(name string) *file.PoolVolume {
				return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateCold}
			},
			wantCode: codes.Internal,
		},
		{
			name: "empty state",
			response: func(name string) *file.PoolVolume {
				return &file.PoolVolume{Name: name, State: ""}
			},
			wantCode: codes.Internal,
		},
		{
			name: "unspecified state",
			response: func(name string) *file.PoolVolume {
				return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateUnspecified}
			},
			wantCode: codes.Internal,
		},
		{
			name: "non-empty IP ACLs",
			response: func(name string) *file.PoolVolume {
				return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateWarm, IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}}
			},
			wantCode: codes.Internal,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newWarmTestController(t)
			setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
			fs.updateState = func(_ context.Context, name, _ string, _ []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				return tc.response(name), nil
			}
			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
			expectCode(t, err, tc.wantCode)
			if got := fs.calls["UpdateVolumePoolVolumeState"]; got != 1 {
				t.Errorf("UpdateVolumePoolVolumeState called %d times, want 1", got)
			}
		})
	}
}

// TestControllerModifyVolume_VolumePoolUnsupported checks that
// ControllerModifyVolume unconditionally rejects VolumePool volumes with
// InvalidArgument without any API call, even when --feature-volume-pool-warm
// is enabled, while non-VolumePool volumes behave as before.
func TestControllerModifyVolume_VolumePoolUnsupported(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		features *FeatureVolumePools
	}{
		{name: "no Volume Pools options"},
		{name: "Volume Pools on, warm flag off", features: &FeatureVolumePools{Enabled: true}},
		{name: "Volume Pools on, warm flag on", features: &FeatureVolumePools{Enabled: true, WarmEnabled: true}},
		{name: "Volume Pools off, warm flag on", features: &FeatureVolumePools{WarmEnabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			cs.config.features.FeatureVolumePools = tc.features
			for _, params := range []map[string]string{{"state": file.VolumePoolVolumeStateCold}, nil} {
				_, err := cs.ControllerModifyVolume(ctx, &csi.ControllerModifyVolumeRequest{VolumeId: testPublishVolumeID, MutableParameters: params})
				if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "ControllerModifyVolume is not supported for volumepool volumes") {
					t.Errorf("ControllerModifyVolume(%v) error = %v, want InvalidArgument: not supported for volumepool volumes", params, err)
				}
			}
			if len(fs.calls) != 0 {
				t.Errorf("file service called %v, want no calls", fs.calls)
			}
		})
	}

	t.Run("instance volume with warm flag on", func(t *testing.T) {
		cs, _ := newWarmTestController(t)
		if _, err := cs.ControllerModifyVolume(ctx, &csi.ControllerModifyVolumeRequest{VolumeId: "modeInstance/us-central1-c/myinstance/myshare"}); err != nil {
			t.Errorf("ControllerModifyVolume() of an instance volume error = %v, want nil", err)
		}
	})
}

// TestVolumePool_WarmAndAutoFreezeLifecycle replays the full life of a volume
// in a VolumePool with deny-all shares and --feature-volume-pool-warm enabled:
// CreateVolume returns it WARM -> Publish(node-a) makes it HOT and returns
// PublishContext -> NodeStageVolume mounts it -> Unpublish(node-a) moves it
// back to WARM -> Publish(node-b) makes it HOT -> Unpublish(node-b) moves it
// to WARM -> simulated auto-freeze after auto_freeze_delay moves it to COLD (with busy
// DeleteVolume returning Aborted) -> Publish(node-a) unfreezes it onto a new
// share -> stale staging mount on node-a fails NodeStageVolume with
// AlreadyExists while a fresh staging path mounts the new share ->
// Unpublish(node-a) moves it to WARM -> DeleteVolume removes it.
func TestVolumePool_WarmAndAutoFreezeLifecycle(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	cs, fs := newWarmTestController(t)
	const volName = "actor-vol"
	volumePath := testPublishPool + "/volumes/" + volName

	// The pool's shares allow no clients, so a new volume is WARM.
	fs.createVolume = func(ctx context.Context, parent, id string, quotaMib int64) (*file.PoolVolume, error) {
		if _, err := fs.Service.CreateVolumePoolVolume(ctx, parent, id, quotaMib); err != nil {
			return nil, err
		}
		return fs.Service.UpdateVolumePoolVolumeState(ctx, parent+"/volumes/"+id, file.VolumePoolVolumeStateWarm, nil)
	}
	created, err := cs.CreateVolume(ctx, newVolumePoolCreateRequest(volName, testPublishPool))
	expectCode(t, err, codes.OK)
	volumeID := created.GetVolume().GetVolumeId()
	if want := buildVolumePoolVolumeID(testPublishPool, volName, ""); volumeID != want {
		t.Fatalf("volume ID = %q, want %q", volumeID, want)
	}
	if _, ok := created.GetVolume().GetVolumeContext()[attrIP]; ok {
		t.Errorf("WARM volume context unexpectedly has %q", attrIP)
	}

	publish := func(nodeID string) map[string]string {
		t.Helper()
		resp, err := cs.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{
			VolumeId:         volumeID,
			NodeId:           nodeID,
			VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}, AccessMode: &csi.VolumeCapability_AccessMode{Mode: snw}},
			VolumeContext:    created.GetVolume().GetVolumeContext(),
		})
		expectCode(t, err, codes.OK)
		return resp.GetPublishContext()
	}
	stageReq := func(stagingPath string, publishContext map[string]string) *csi.NodeStageVolumeRequest {
		return &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			StagingTargetPath: stagingPath,
			VolumeCapability:  &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}, AccessMode: &csi.VolumeCapability_AccessMode{Mode: snw}},
			VolumeContext:     created.GetVolume().GetVolumeContext(),
			PublishContext:    publishContext,
		}
	}
	unpublish := func(nodeID string) {
		t.Helper()
		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: volumeID, NodeId: nodeID})
		expectCode(t, err, codes.OK)
	}
	volume := func() *file.PoolVolume {
		t.Helper()
		vol, err := fs.Service.GetVolumePoolVolume(ctx, volumePath)
		if err != nil {
			t.Fatalf("GetVolumePoolVolume() error = %v", err)
		}
		return vol
	}
	newNodeEnv := func() *nodeServerTestEnv {
		env := initTestNodeServer(t)
		env.ns.(*nodeServer).features.FeatureNFSv4Support = &FeatureNFSv4Support{Enabled: false}
		return env
	}

	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}

	// 1. Publish(node-a): WARM -> HOT, stage on node-a.
	first := publish("node-a")
	if !cs.published.isPublishedToNode(volumePath, "node-a", ipA) {
		t.Fatalf("published tracker missing (node-a, %s) after WARM -> HOT publish", ipA)
	}
	nodeA := newNodeEnv()
	stagingA := filepath.Join(baseDir, "staging-a")
	_, err = nodeA.ns.NodeStageVolume(ctx, stageReq(stagingA, first))
	expectCode(t, err, codes.OK)
	if len(nodeA.fm.MountPoints) != 1 || nodeA.fm.MountPoints[0].Device != first[attrIP]+":/"+first[attrVolume] {
		t.Fatalf("node-a mounts = %+v, want [%s:/%s]", nodeA.fm.MountPoints, first[attrIP], first[attrVolume])
	}
	if vol := volume(); vol.State != file.VolumePoolVolumeStateHot || !cmp.Equal([]file.VolumePoolNfsExportOptions{rw(ipA)}, vol.IpAcls) {
		t.Fatalf("volume after publish(node-a) = %+v, want HOT with node-a ACL", vol)
	}

	// 2. Unpublish(node-a): HOT -> WARM.
	unpublish("node-a")
	if cs.published.isPublishedToNode(volumePath, "node-a", ipA) {
		t.Fatalf("published tracker still holds (node-a, %s) after HOT -> WARM unpublish", ipA)
	}
	if vol := volume(); vol.State != file.VolumePoolVolumeStateWarm || len(vol.IpAcls) != 0 {
		t.Fatalf("volume after unpublish(node-a) = %+v, want WARM with empty ACLs", vol)
	}

	// 3. Publish(node-b): WARM -> HOT, stage on node-b, then Unpublish(node-b) -> WARM.
	second := publish("node-b")
	if !cs.published.isPublishedToNode(volumePath, "node-b", ipB) || cs.published.isPublishedToNode(volumePath, "node-a", ipA) {
		t.Fatalf("published tracker after publish(node-b) should hold only (node-b, %s)", ipB)
	}
	nodeB := newNodeEnv()
	stagingB := filepath.Join(baseDir, "staging-b")
	_, err = nodeB.ns.NodeStageVolume(ctx, stageReq(stagingB, second))
	expectCode(t, err, codes.OK)
	if len(nodeB.fm.MountPoints) != 1 || nodeB.fm.MountPoints[0].Device != second[attrIP]+":/"+second[attrVolume] {
		t.Fatalf("node-b mounts = %+v, want [%s:/%s]", nodeB.fm.MountPoints, second[attrIP], second[attrVolume])
	}
	if vol := volume(); vol.State != file.VolumePoolVolumeStateHot || !cmp.Equal([]file.VolumePoolNfsExportOptions{rw(ipB)}, vol.IpAcls) {
		t.Fatalf("volume after publish(node-b) = %+v, want HOT with node-b ACL", vol)
	}
	unpublish("node-b")
	if cs.published.isPublishedToNode(volumePath, "node-b", ipB) {
		t.Fatalf("published tracker still holds (node-b, %s) after HOT -> WARM unpublish", ipB)
	}
	if vol := volume(); vol.State != file.VolumePoolVolumeStateWarm || len(vol.IpAcls) != 0 {
		t.Fatalf("volume after unpublish(node-b) = %+v, want WARM with empty ACLs", vol)
	}

	// 4. Simulate the idle WARM volume being automatically frozen to COLD after auto_freeze_delay.
	if _, err := fs.Service.UpdateVolumePoolVolumeState(ctx, volumePath, file.VolumePoolVolumeStateCold, nil); err != nil {
		t.Fatalf("simulated auto-freeze error = %v", err)
	}
	if got := volume().State; got != file.VolumePoolVolumeStateCold {
		t.Fatalf("volume state after auto-freeze = %s, want COLD", got)
	}
	// While the API backs up the frozen volume, DeleteVolume returns Aborted.
	if err := file.FakeSetVolumePoolVolumeBusy(fs.Service, volumePath, true); err != nil {
		t.Fatalf("FakeSetVolumePoolVolumeBusy(true) error = %v", err)
	}
	_, err = cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: volumeID})
	expectCode(t, err, codes.Aborted)
	if err := file.FakeSetVolumePoolVolumeBusy(fs.Service, volumePath, false); err != nil {
		t.Fatalf("FakeSetVolumePoolVolumeBusy(false) error = %v", err)
	}

	// 5. Publish(node-a): unfreezes COLD -> HOT onto a new share.
	third := publish("node-a")
	if !cs.published.isPublishedToNode(volumePath, "node-a", ipA) {
		t.Fatalf("published tracker missing (node-a, %s) after COLD -> HOT unfreeze", ipA)
	}
	if cmp.Equal(first, third) || cmp.Equal(second, third) {
		t.Errorf("PublishContext after unfreeze = %v, want a new share distinct from %v and %v", third, first, second)
	}
	if vol := volume(); vol.State != file.VolumePoolVolumeStateHot || !cmp.Equal([]file.VolumePoolNfsExportOptions{rw(ipA)}, vol.IpAcls) {
		t.Fatalf("volume after unfreeze = %+v, want HOT with node-a ACL", vol)
	}

	// 6. Stale staging mount from before auto-freeze on node-a fails with AlreadyExists;
	// a fresh staging path mounts the new share cleanly.
	_, err = nodeA.ns.NodeStageVolume(ctx, stageReq(stagingA, third))
	expectCode(t, err, codes.AlreadyExists)
	stagingAFresh := filepath.Join(baseDir, "staging-a-fresh")
	_, err = nodeA.ns.NodeStageVolume(ctx, stageReq(stagingAFresh, third))
	expectCode(t, err, codes.OK)
	wantNewDevice := third[attrIP] + ":/" + third[attrVolume]
	if got := nodeA.fm.MountPoints[len(nodeA.fm.MountPoints)-1].Device; got != wantNewDevice {
		t.Errorf("fresh staging mounted %q, want %q", got, wantNewDevice)
	}

	// 7. Unpublish(node-a) -> WARM, then DeleteVolume -> OK.
	unpublish("node-a")
	if cs.published.isPublishedToNode(volumePath, "node-a", ipA) {
		t.Fatalf("published tracker still holds (node-a, %s) after final HOT -> WARM unpublish", ipA)
	}
	if vol := volume(); vol.State != file.VolumePoolVolumeStateWarm || len(vol.IpAcls) != 0 {
		t.Fatalf("volume after final unpublish = %+v, want WARM with empty ACLs", vol)
	}
	_, err = cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: volumeID})
	expectCode(t, err, codes.OK)
	if got := fs.calls["DeleteVolumePoolVolume"]; got != 2 {
		t.Errorf("DeleteVolumePoolVolume called %d times, want 2: the busy one and the final one", got)
	}
}

// TestControllerPublishUnpublish_WarmColdPublishedTracking verifies that
// s.published ownership tracking stays consistent across WARM->HOT, sync
// COLD->HOT, deleted-node IP reuse after WARM/COLD publish, and HOT->WARM
// transitions (success, fallback IP ACL clear, NotFound, and retryable error).
func TestControllerPublishUnpublish_WarmColdPublishedTracking(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER

	for _, startState := range []string{file.VolumePoolVolumeStateWarm, file.VolumePoolVolumeStateCold} {
		t.Run(startState+"_to_HOT_tracks_ownership_for_reused_IP_unpublish", func(t *testing.T) {
			nodeA := testNode("node-a", internalIPs(ipA)...)
			nodeZ := testNode("node-z", internalIPs(ipA)...)
			r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA)
			cs, fs := newWarmTestController(t)
			cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
			setTestVolumeState(t, fs, startState)

			if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw)); err != nil {
				t.Fatalf("ControllerPublishVolume(%s -> HOT) error = %v", startState, err)
			}
			if !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
				t.Fatalf("published tracker missing (node-a, %s) after %s -> HOT", ipA, startState)
			}

			// Delete node-a and let live node-z reuse ipA without publishing node-z.
			if err := client.CoreV1().Nodes().Delete(ctx, "node-a", metav1.DeleteOptions{}); err != nil {
				t.Fatalf("delete node-a: %v", err)
			}
			if _, err := client.CoreV1().Nodes().Create(ctx, nodeZ, metav1.CreateOptions{}); err != nil {
				t.Fatalf("create node-z: %v", err)
			}
			r2, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeZ}, nodeZ)
			r.lister = r2.lister
			r.nodeDeleted(nodeA)

			// Positive ownership recorded on WARM/COLD -> HOT lets Unpublish(node-a)
			// remove ipA and move the volume back to WARM even though live node-z now holds ipA.
			if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
				t.Fatalf("ControllerUnpublishVolume(node-a) error = %v", err)
			}
			vol, err := fs.Service.GetVolumePoolVolume(ctx, testPublishVolumeName)
			if err != nil {
				t.Fatalf("GetVolumePoolVolume() error = %v", err)
			}
			if vol.State != file.VolumePoolVolumeStateWarm || len(vol.IpAcls) != 0 {
				t.Errorf("volume after unpublish = %+v, want WARM with empty IP ACLs", vol)
			}
			if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
				t.Errorf("published tracker still holds node-a after HOT -> WARM")
			}
		})
	}

	t.Run("HOT_to_WARM_fallback_ip_acl_clear_forgets_volume", func(t *testing.T) {
		cs, fs := newWarmTestController(t)
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw)); err != nil {
			t.Fatalf("ControllerPublishVolume() error = %v", err)
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Fatalf("published tracker missing node-a before unpublish")
		}
		fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "cannot transition unspecified volume to WARM")
		}
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("ControllerUnpublishVolume() fallback error = %v", err)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 2 {
			t.Errorf("UpdateVolumePoolVolumeIpAcls called %d times, want 2 (publish + fallback clear)", got)
		}
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("published tracker still holds node-a after fallback IP ACL clear")
		}
	})

	t.Run("HOT_to_WARM_not_found_forgets_volume", func(t *testing.T) {
		cs, fs := newWarmTestController(t)
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw)); err != nil {
			t.Fatalf("ControllerPublishVolume() error = %v", err)
		}
		fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume deleted")
		}
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("ControllerUnpublishVolume() NotFound error = %v", err)
		}
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("published tracker still holds node-a after NotFound on HOT -> WARM")
		}
	})

	t.Run("HOT_to_WARM_retryable_failure_preserves_published_record", func(t *testing.T) {
		cs, fs := newWarmTestController(t)
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw)); err != nil {
			t.Fatalf("ControllerPublishVolume() error = %v", err)
		}
		fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "another operation is in progress")
		}
		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
		expectCode(t, err, codes.Aborted)
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("published tracker dropped node-a after retryable Aborted failure on HOT -> WARM")
		}
	})
}

// TestControllerPublishVolume_WarmConcurrentStateChange verifies that when
// making a WARM volume HOT fails with a non-busy, non-allowlist
// FAILED_PRECONDITION, the controller re-reads the volume: if it moved out of
// WARM concurrently (for example, auto-frozen to COLD), it returns Aborted so
// the CO retries; if it is still WARM or the error is an allowlist error, it
// keeps FailedPrecondition.
func TestControllerPublishVolume_WarmConcurrentStateChange(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER

	for _, tc := range []struct {
		name      string
		patchErr  error
		rereadVol *file.PoolVolume
		rereadErr error
		wantCode  codes.Code
		wantMsg   string
		wantGets  int
	}{
		{
			name:      "WARM concurrently auto-frozen to COLD returns Aborted",
			patchErr:  file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume is COLD; use UnfreezeVolume"),
			rereadVol: &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateCold},
			wantCode:  codes.Aborted,
			wantMsg:   "changed state from WARM to COLD",
			wantGets:  2,
		},
		{
			name:      "WARM still WARM on re-read returns FailedPrecondition",
			patchErr:  file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "some other precondition failed"),
			rereadVol: &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateWarm},
			wantCode:  codes.FailedPrecondition,
			wantGets:  2,
		},
		{
			name:      "re-read transient 503 error propagates Internal",
			patchErr:  file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume is COLD"),
			rereadErr: file.FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "temporary error"),
			wantCode:  codes.Internal,
			wantGets:  2,
		},
		{
			name:      "re-read 504 error propagates DeadlineExceeded",
			patchErr:  file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume is COLD"),
			rereadErr: file.FakeVolumePoolError(http.StatusGatewayTimeout, "DEADLINE_EXCEEDED", "timed out"),
			wantCode:  codes.DeadlineExceeded,
			wantGets:  2,
		},
		{
			name:      "re-read 404 error propagates NotFound",
			patchErr:  file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume deleted"),
			rereadErr: file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "not found"),
			wantCode:  codes.NotFound,
			wantGets:  2,
		},
		{
			name:      "re-read nil volume returns Internal",
			patchErr:  file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume is COLD"),
			rereadVol: nil,
			wantCode:  codes.Internal,
			wantGets:  2,
		},
		{
			name:     "allowlist FAILED_PRECONDITION skips re-read and keeps hint",
			patchErr: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume Freeze and Thaw APIs are not enabled"),
			wantCode: codes.FailedPrecondition,
			wantMsg:  volumePoolFreezeThawAllowlistHint,
			wantGets: 1,
		},
		{
			name:     "busy FAILED_PRECONDITION skips re-read and returns Aborted",
			patchErr: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "another operation is in progress"),
			wantCode: codes.Aborted,
			wantGets: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newWarmTestController(t)
			setTestVolumeState(t, fs, file.VolumePoolVolumeStateWarm)
			getCount := 0
			fs.getVolume = func(ctx context.Context, name string) (*file.PoolVolume, error) {
				getCount++
				if getCount == 1 {
					return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateWarm}, nil
				}
				return tc.rereadVol, tc.rereadErr
			}
			fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				return nil, tc.patchErr
			}

			_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
			expectCode(t, err, tc.wantCode)
			if tc.wantMsg != "" && !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
				t.Errorf("error message = %q, want it to contain %q", status.Convert(err).Message(), tc.wantMsg)
			}
			if got := fs.calls["GetVolumePoolVolume"]; got != tc.wantGets {
				t.Errorf("GetVolumePoolVolume called %d times, want %d", got, tc.wantGets)
			}
		})
	}
}

// TestControllerPublishUnpublish_DefensiveNilAndWarmColdIpAcls checks that a
// nil volume returned by GetVolumePoolVolume fails with Internal, and that
// unpublishing a WARM or COLD volume with unexpected IP ACLs logs a warning
// and returns OK without patching.
func TestControllerPublishUnpublish_DefensiveNilAndWarmColdIpAcls(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER

	t.Run("publish nil volume returns Internal", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		fs.getVolume = func(context.Context, string) (*file.PoolVolume, error) { return nil, nil }
		_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
		expectCode(t, err, codes.Internal)
	})

	t.Run("unpublish nil volume returns Internal", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		fs.getVolume = func(context.Context, string) (*file.PoolVolume, error) { return nil, nil }
		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
		expectCode(t, err, codes.Internal)
	})

	for _, state := range []string{file.VolumePoolVolumeStateWarm, file.VolumePoolVolumeStateCold} {
		t.Run("unpublish "+state+" with unexpected IP ACLs warns and does not patch", func(t *testing.T) {
			logs := captureKlog(t)
			cs, fs := newWarmTestController(t)
			fs.getVolume = volumeWithIpAcls(state, rw(ipA))
			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
			expectCode(t, err, codes.OK)
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"] + fs.calls["UpdateVolumePoolVolumeState"]; got != 0 {
				t.Errorf("PATCH called %d times, want 0", got)
			}
			if !strings.Contains(logs(), "unexpectedly has IP ACLs") {
				t.Errorf("expected warning about unexpected IP ACLs in logs:\n%s", logs())
			}
		})
	}
}

// TestControllerPublishVolume_EntryLimit checks that planVolumePoolPublish
// enforces Filestore's 10-entry NfsExportOptions cap (returning
// ResourceExhausted when 10 distinct non-matching live entries already exist,
// and recovering when a dead entry is swept first).
func TestControllerPublishVolume_EntryLimit(t *testing.T) {
	ctx := context.Background()
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	customEntry := func(i int) file.VolumePoolNfsExportOptions {
		return file.VolumePoolNfsExportOptions{
			IpRanges:        []string{fmt.Sprintf("10.0.2.%d", i)},
			AccessMode:      file.VolumePoolAccessModeReadWrite,
			SquashMode:      file.VolumePoolSquashModeRoot,
			AnonUid:         int64(1000 + i),
			SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys},
		}
	}
	var tenCustom []file.VolumePoolNfsExportOptions
	for i := 1; i <= file.MaxVolumePoolIpAclEntries; i++ {
		tenCustom = append(tenCustom, customEntry(i))
	}

	t.Run("rejects_11th_entry_when_all_10_live", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		setTestVolumeIpAcls(t, fs, tenCustom)
		live := fakeNodeIPs{"node-a": ipA}
		for i := 1; i <= file.MaxVolumePoolIpAclEntries; i++ {
			live[fmt.Sprintf("live-%d", i)] = fmt.Sprintf("10.0.2.%d", i)
		}
		cs.config.volumePoolNodes = &volumePoolNodes{ips: live}

		_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", mnmw))
		expectCode(t, err, codes.ResourceExhausted)
		if !strings.Contains(err.Error(), "11 IP ACL entries") {
			t.Errorf("error = %q, want 11 IP ACL entries message", err.Error())
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
			t.Errorf("IP ACLs updated %d times, want 0", got)
		}
	})

	t.Run("recovers_when_one_of_10_entries_is_dead", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		setTestVolumeIpAcls(t, fs, tenCustom)
		live := fakeNodeIPs{"node-a": ipA}
		for i := 1; i < file.MaxVolumePoolIpAclEntries; i++ {
			live[fmt.Sprintf("live-%d", i)] = fmt.Sprintf("10.0.2.%d", i)
		}
		cs.config.volumePoolNodes = &volumePoolNodes{ips: live}

		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", mnmw)); err != nil {
			t.Fatalf("ControllerPublishVolume() error = %v, want nil", err)
		}
		want := append(slices.Clone(tenCustom[:file.MaxVolumePoolIpAclEntries-1]), rw(ipA))
		if diff := cmp.Diff(want, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
		}
	})
}

// TestControllerPublishVolume_MultiNodeReaderOnlyRejectsWriter checks that
// MULTI_NODE_READER_ONLY fails with FailedPrecondition if another live node
// holds a writable entry (explicit READ_WRITE or default unspecified), while
// still sweeping dead writers and allowing co-readers.
func TestControllerPublishVolume_MultiNodeReaderOnlyRejectsWriter(t *testing.T) {
	ctx := context.Background()
	mnro := csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY

	for _, tc := range []struct {
		name        string
		initial     []file.VolumePoolNfsExportOptions
		wantCode    codes.Code
		wantMsg     string
		wantAcls    []file.VolumePoolNfsExportOptions
		wantUpdates int
	}{
		{
			name:     "refuses live READ_WRITE writer",
			initial:  []file.VolumePoolNfsExportOptions{rw(ipB)},
			wantCode: codes.FailedPrecondition,
			wantMsg:  `published as writable to node "node-b"`,
			wantAcls: []file.VolumePoolNfsExportOptions{rw(ipB)},
		},
		{
			name:     "refuses live default-mode (unspecified) writer",
			initial:  []file.VolumePoolNfsExportOptions{{IpRanges: []string{ipB}, SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys}}},
			wantCode: codes.FailedPrecondition,
			wantMsg:  `published as writable to node "node-b"`,
			wantAcls: []file.VolumePoolNfsExportOptions{{IpRanges: []string{ipB}, SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys}}},
		},
		{
			name:        "sweeps dead writer and publishes RO",
			initial:     []file.VolumePoolNfsExportOptions{rw(ipD)},
			wantAcls:    []file.VolumePoolNfsExportOptions{ro(ipA)},
			wantUpdates: 1,
		},
		{
			name:        "allows alongside live RO reader",
			initial:     []file.VolumePoolNfsExportOptions{ro(ipB)},
			wantAcls:    []file.VolumePoolNfsExportOptions{ro(ipB, ipA)},
			wantUpdates: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			setTestVolumeIpAcls(t, fs, tc.initial)

			_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", mnro))
			expectCode(t, err, tc.wantCode)
			if tc.wantMsg != "" && !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantMsg)
			}
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != tc.wantUpdates {
				t.Errorf("IP ACLs updated %d times, want %d", got, tc.wantUpdates)
			}
			if diff := cmp.Diff(tc.wantAcls, testVolumeIpAcls(t, fs)); diff != "" {
				t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestControllerUnpublishVolume_StaleCoOwnerPruning verifies that a dead or
// moved co-owner retained in s.published under informer lag or after the 24h
// deleted-node TTL expires never blocks ControllerUnpublishVolume from revoking
// a reused IP, while transient NodeIP errors fail closed.
func TestControllerUnpublishVolume_StaleCoOwnerPruning(t *testing.T) {
	ctx := context.Background()
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER

	setupInformerLagCoOwner := func(t *testing.T) (*controllerServer, *publishTestService, *informerNodeIPResolver, *fake.Clientset, *fakeClock, *v1.Node, *v1.Node) {
		t.Helper()
		nodeA := testNode("node-a", internalIPs(ipA)...)
		nodeZ := testNode("node-z", internalIPs(ipA)...)
		clock := &fakeClock{now: time.Now()}
		r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA)
		r.deleted = utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock)
		r.deletedByIP = utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock)
		r.recentByIP = utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock)

		cs, fs := newPublishTestController(t)
		cs.config.volumePoolNodes = &volumePoolNodes{ips: r}

		// Step 1: Publish RWX to node-a (ipA).
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", mnmw)); err != nil {
			t.Fatalf("Publish(node-a) error = %v", err)
		}
		// Step 2: node-a dies in API server and node-z reuses ipA while the
		// informer still lags (nodeDeleted(node-a) has not arrived yet).
		if err := client.CoreV1().Nodes().Delete(ctx, "node-a", metav1.DeleteOptions{}); err != nil {
			t.Fatalf("delete node-a: %v", err)
		}
		if _, err := client.CoreV1().Nodes().Create(ctx, nodeZ, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create node-z: %v", err)
		}
		// Step 3: Publish RWX to node-z (ipA) while informer lags: s.published
		// now holds BOTH node-a and node-z at ipA.
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-z", mnmw)); err != nil {
			t.Fatalf("Publish(node-z) error = %v", err)
		}
		if other := cs.published.otherPublishedNodesWithIP(testPublishVolumeName, "node-z", ipA); !slices.Equal(other, []string{"node-a"}) {
			t.Fatalf("expected pinned co-owner [node-a], got %v", other)
		}
		return cs, fs, r, client, clock, nodeA, nodeZ
	}

	t.Run("informer_lag_reuse_prunes_stale_co_owner_and_revokes_ip", func(t *testing.T) {
		cs, fs, r, _, _, nodeA, nodeZ := setupInformerLagCoOwner(t)
		// Informer catches up: lister has node-z, and nodeDeleted(node-a) fires.
		r2, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeZ}, nodeZ)
		r.lister = r2.lister
		r.nodeDeleted(nodeA)

		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-z"}); err != nil {
			t.Fatalf("Unpublish(node-z) error = %v", err)
		}
		if acls := testVolumeIpAcls(t, fs); len(acls) != 0 {
			t.Errorf("IP ACLs after Unpublish(node-z) = %v, want empty", acls)
		}
	})

	t.Run("ttl_expiry_reuse_verifies_via_NodeIP_and_revokes_ip", func(t *testing.T) {
		cs, fs, r, _, clock, nodeA, nodeZ := setupInformerLagCoOwner(t)
		r2, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeZ}, nodeZ)
		r.lister = r2.lister
		r.nodeDeleted(nodeA)
		// Advance clock past 24h TTL so staleReusedNodes returns empty.
		clock.now = clock.now.Add(deletedVolumePoolNodeTTL + time.Second)
		if stale := cs.staleReusedNodes(testPublishVolumeName, ipA, "node-z"); len(stale) != 0 {
			t.Fatalf("expected staleReusedNodes empty after TTL expiry, got %v", stale)
		}

		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-z"}); err != nil {
			t.Fatalf("Unpublish(node-z) after TTL expiry error = %v", err)
		}
		if acls := testVolumeIpAcls(t, fs); len(acls) != 0 {
			t.Errorf("IP ACLs after Unpublish(node-z) post-TTL = %v, want empty", acls)
		}
	})

	t.Run("co_owner_moved_to_different_ip_is_pruned", func(t *testing.T) {
		cs, fs, r, client, clock, nodeA, nodeZ := setupInformerLagCoOwner(t)
		nodeAMoved := testNode("node-a", internalIPs(ipB)...)
		if _, err := client.CoreV1().Nodes().Create(ctx, nodeAMoved, metav1.CreateOptions{}); err != nil {
			t.Fatalf("recreate node-a at ipB: %v", err)
		}
		r2, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeAMoved, nodeZ}, nodeAMoved, nodeZ)
		r.lister = r2.lister
		_ = nodeA
		_ = clock

		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-z"}); err != nil {
			t.Fatalf("Unpublish(node-z) error = %v", err)
		}
		if acls := testVolumeIpAcls(t, fs); len(acls) != 0 {
			t.Errorf("IP ACLs after co-owner moved IP = %v, want empty", acls)
		}
	})

	t.Run("lag_at_unpublish_bypasses_stale_lister_and_revokes_ip", func(t *testing.T) {
		// Lister STILL has deleted node-a at ipA (nodeDeleted has not arrived
		// yet), while the API server has deleted node-a and created node-z at
		// ipA. Unpublish(node-z) must bypass the lagging lister via NodeIPFresh,
		// prune dead node-a, and revoke ipA.
		cs, fs, _, _, _, _, _ := setupInformerLagCoOwner(t)

		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-z"}); err != nil {
			t.Fatalf("Unpublish(node-z) under lister lag error = %v", err)
		}
		if acls := testVolumeIpAcls(t, fs); len(acls) != 0 {
			t.Errorf("IP ACLs after Unpublish(node-z) under lister lag = %v, want empty", acls)
		}
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) || cs.published.isPublishedToNode(testPublishVolumeName, "node-z", ipA) {
			t.Errorf("published tracker still retains entries after revoking ipA")
		}
	})

	t.Run("lag_at_unpublish_of_deleted_node_preserves_live_co_owner", func(t *testing.T) {
		// Lister STILL has deleted node-a at ipA, while the API server has
		// deleted node-a and created live node-z at ipA. Unpublish(node-a)
		// confirms node-z is live and node-a is gone on the API server, so it
		// preserves ipA for node-z and forgets node-a.
		cs, fs, _, _, _, _, _ := setupInformerLagCoOwner(t)

		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("Unpublish(node-a) under lister lag error = %v", err)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("Unpublish(node-a) unexpectedly modified live node-z IP ACLs (-want +got):\n%s", diff)
		}
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("expected dead node-a to be forgotten")
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-z", ipA) {
			t.Errorf("expected live node-z to remain in published tracker")
		}
	})

	t.Run("both_nodes_reporting_same_ip_on_api_server_returns_Aborted", func(t *testing.T) {
		// Both node-a and node-z exist on the API server reporting ipA
		// simultaneously: Unpublish(node-z) must return Aborted instead of
		// dropping node-z and leaving ipA exported indefinitely.
		cs, fs, _, client, _, nodeA, _ := setupInformerLagCoOwner(t)
		if _, err := client.CoreV1().Nodes().Create(ctx, nodeA.DeepCopy(), metav1.CreateOptions{}); err != nil {
			t.Fatalf("recreate node-a at ipA on API server: %v", err)
		}

		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-z"})
		expectCode(t, err, codes.Aborted)
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("IP ACLs changed on Aborted conflict (-want +got):\n%s", diff)
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-z", ipA) {
			t.Errorf("node-z should remain tracked after Aborted unpublish so retry succeeds")
		}
	})

	t.Run("transient_NodeIP_error_on_co_owner_fails_closed", func(t *testing.T) {
		cs, fs, r, client, clock, nodeA, nodeZ := setupInformerLagCoOwner(t)
		r2, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeZ}, nodeZ)
		r.lister = r2.lister
		r.nodeDeleted(nodeA)
		clock.now = clock.now.Add(deletedVolumePoolNodeTTL + time.Second)

		client.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
			ga := action.(k8stesting.GetAction)
			if ga.GetName() == "node-a" {
				return true, nil, errors.New("apiserver temporarily unavailable")
			}
			return false, nil, nil
		})

		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-z"})
		expectCode(t, err, codes.Unavailable)
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("IP ACLs changed on transient NodeIP error (-want +got):\n%s", diff)
		}
	})

	t.Run("rwx_live_co_owner_preserved_after_ip_flap", func(t *testing.T) {
		nodeA := testNode("node-a", internalIPs(ipA)...)
		nodeB := testNode("node-b", internalIPs(ipA)...)
		// node-a was deleted from the API server and node-b took ipA; both are
		// recorded in s.published at ipA.
		r, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeB}, nodeB)
		cs, fs := newPublishTestController(t)
		cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
		cs.published.record(testPublishVolumeName, "node-a", ipA, false, nil, nil)
		cs.published.record(testPublishVolumeName, "node-b", ipA, false, nil, nil)
		r.nodeDeleted(nodeA)

		// node-b flaps ipA -> "" -> ipA.
		r.nodeUpdated(nodeB, testNode("node-b"))
		r.nodeUpdated(testNode("node-b"), nodeB)

		updatesBefore := fs.calls["UpdateVolumePoolVolumeIpAcls"]
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("Unpublish(node-a) after node-b IP flap error = %v", err)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != updatesBefore {
			t.Errorf("Unpublish(node-a) issued %d PATCHes, want 0", got-updatesBefore)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("Unpublish(node-a) revoked live node-b's IP after flap (-want +got):\n%s", diff)
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-b", ipA) {
			t.Errorf("live node-b was falsely pruned from s.published after IP flap")
		}
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("expected dead node-a to be forgotten from s.published")
		}
	})

	t.Run("rwx_live_co_owner_preserved_after_same_name_recreation", func(t *testing.T) {
		nodeA := testNode("node-a", internalIPs(ipA)...)
		nodeB := testNode("node-b", internalIPs(ipA)...)
		r, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeB}, nodeB)
		cs, fs := newPublishTestController(t)
		cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
		cs.published.record(testPublishVolumeName, "node-a", ipA, false, nil, nil)
		cs.published.record(testPublishVolumeName, "node-b", ipA, false, nil, nil)
		r.nodeDeleted(nodeA)

		// node-b is deleted and recreated with the same name and IP.
		r.nodeDeleted(nodeB)
		r.nodeAdded(nodeB)

		updatesBefore := fs.calls["UpdateVolumePoolVolumeIpAcls"]
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("Unpublish(node-a) after node-b recreation error = %v", err)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != updatesBefore {
			t.Errorf("Unpublish(node-a) issued %d PATCHes, want 0", got-updatesBefore)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("Unpublish(node-a) revoked live node-b's IP after recreation (-want +got):\n%s", diff)
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-b", ipA) {
			t.Errorf("live node-b was falsely pruned from s.published after recreation")
		}
	})

	t.Run("rwx_live_co_owner_preserved_even_with_stale_deleted_cache_confirmed_via_NodeIPFresh", func(t *testing.T) {
		nodeB := testNode("node-b", internalIPs(ipA)...)
		// Lister and API server both have live node-b at ipA, while node-a is
		// deleted from both. Simulate a stale deleted[node-b]=ipA entry (e.g.,
		// DeleteFunc ran before AddFunc/UpdateFunc cleared it).
		r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeB}, nodeB)
		r.nodeDeleted(nodeB)
		freshGets := 0
		client.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if ga, ok := action.(k8stesting.GetAction); ok && ga.GetName() == "node-b" {
				freshGets++
			}
			return false, nil, nil
		})
		cs, fs := newPublishTestController(t)
		cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
		cs.published.record(testPublishVolumeName, "node-a", ipA, false, nil, nil)
		cs.published.record(testPublishVolumeName, "node-b", ipA, false, nil, nil)

		updatesBefore := fs.calls["UpdateVolumePoolVolumeIpAcls"]
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("Unpublish(node-a) with stale deleted[node-b] error = %v", err)
		}
		if freshGets != 1 {
			t.Errorf("NodeIPFresh API GETs for node-b = %d, want 1", freshGets)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != updatesBefore {
			t.Errorf("Unpublish(node-a) issued %d PATCHes, want 0", got-updatesBefore)
		}
		if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
			t.Errorf("Unpublish(node-a) revoked live node-b's IP despite API server confirmation (-want +got):\n%s", diff)
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-b", ipA) {
			t.Errorf("live node-b was falsely pruned despite API server confirming it live at %s", ipA)
		}
	})

	t.Run("rwx_stale_deleted_co_owner_absent_on_api_server_pruned_via_NodeIPFresh", func(t *testing.T) {
		nodeB := testNode("node-b", internalIPs(ipA)...)
		// Lister still lags with node-b at ipA while API server has neither
		// node-a nor node-b, and deleted[node-b]=ipA is recorded. Unpublish(node-a)
		// (excludeLiveAtCandidate=false) confirms via NodeIPFresh that node-b is
		// gone, prunes it, and revokes ipA.
		r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeB})
		r.nodeDeleted(nodeB)
		freshGets := 0
		client.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if ga, ok := action.(k8stesting.GetAction); ok && ga.GetName() == "node-b" {
				freshGets++
			}
			return false, nil, nil
		})
		cs, fs := newPublishTestController(t)
		cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
		cs.published.record(testPublishVolumeName, "node-a", ipA, false, nil, nil)
		cs.published.record(testPublishVolumeName, "node-b", ipA, false, nil, nil)

		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("Unpublish(node-a) error = %v", err)
		}
		if freshGets != 1 {
			t.Errorf("NodeIPFresh API GETs for node-b = %d, want 1", freshGets)
		}
		if acls := testVolumeIpAcls(t, fs); len(acls) != 0 {
			t.Errorf("IP ACLs after pruning dead node-b = %v, want empty", acls)
		}
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-b", ipA) {
			t.Errorf("dead node-b should have been pruned from s.published")
		}
	})
}

// TestControllerUnpublishVolume_RecreatedNodeReusedDeletedIPCountsUnknownNode
// verifies that when a recreated node has a new IP (so ips is non-empty) and
// its remembered deletedIP is in vol.IpAcls and currently held by another live
// node while s.published has no publish record (e.g., post-restart):
//   - if nothing was removed (no-op), unpublish logs
//     event=volumepool_unpublish_acl_not_revoked and increments
//     filestorecsi_volume_pool_unpublish_unknown_node_total once;
//   - if PATCH removes the node's current IP (partial removal), unpublish logs
//     a plain warning without event=volumepool_unpublish_acl_not_revoked and
//     does NOT increment the unknown-node metric (avoiding RWX false alerts);
//   - if PATCH fails, neither the event key nor the metric is recorded.
func TestControllerUnpublishVolume_RecreatedNodeReusedDeletedIPCountsUnknownNode(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name             string
		initial          []file.VolumePoolNfsExportOptions
		wantAcls         []file.VolumePoolNfsExportOptions
		wantUpdates      int
		wantMetricDelta  float64
		wantEventKey     bool
		wantLogSubstring string
	}{
		{
			name:             "only_old_deleted_ip_in_acls_no_patch",
			initial:          []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantAcls:         []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUpdates:      0,
			wantMetricDelta:  1,
			wantEventKey:     true,
			wantLogSubstring: `event=volumepool_unpublish_acl_not_revoked reason=reused_previous_ip`,
		},
		{
			name:             "both_old_deleted_ip_and_new_ip_in_acls_removes_new_ip_only",
			initial:          []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
			wantAcls:         []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUpdates:      1,
			wantMetricDelta:  0,
			wantEventKey:     false,
			wantLogSubstring: `live node "node-z" currently holds ` + ipA,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodeARecreated := testNode("node-a", internalIPs(ipB)...)
			nodeZ := testNode("node-z", internalIPs(ipA)...)
			r, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeARecreated, nodeZ}, nodeARecreated, nodeZ)
			// node-a previously held ipA before recreation at ipB.
			r.nodeDeleted(testNode("node-a", internalIPs(ipA)...))
			r.nodeAdded(nodeARecreated)

			cs, fs := newPublishTestController(t)
			cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
			mm := metrics.NewMetricsManager()
			mm.RegisterVolumePoolUnpublishUnknownNodeCountMetric()
			cs.config.metricsManager = mm
			setTestVolumeIpAcls(t, fs, tc.initial)
			// s.published intentionally has no record (e.g., post-restart).
			startUnknown := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total")
			logs := captureKlog(t)

			if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
				t.Fatalf("ControllerUnpublishVolume(node-a) error = %v", err)
			}
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != tc.wantUpdates {
				t.Errorf("IP ACLs updated %d times, want %d", got, tc.wantUpdates)
			}
			if diff := cmp.Diff(tc.wantAcls, testVolumeIpAcls(t, fs)); diff != "" {
				t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
			}
			if got := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total") - startUnknown; got != tc.wantMetricDelta {
				t.Errorf("filestorecsi_volume_pool_unpublish_unknown_node_total incremented by %v, want %v", got, tc.wantMetricDelta)
			}
			gotLogs := logs()
			if !strings.Contains(gotLogs, tc.wantLogSubstring) {
				t.Errorf("logs missing %q:\n%s", tc.wantLogSubstring, gotLogs)
			}
			hasEventKey := strings.Contains(gotLogs, "event=volumepool_unpublish_acl_not_revoked")
			if hasEventKey != tc.wantEventKey {
				t.Errorf("logs contain event=volumepool_unpublish_acl_not_revoked = %v, want %v:\n%s", hasEventKey, tc.wantEventKey, gotLogs)
			}
		})
	}

	t.Run("failed_patch_does_not_increment_unknown_node_metric", func(t *testing.T) {
		nodeARecreated := testNode("node-a", internalIPs(ipB)...)
		nodeZ := testNode("node-z", internalIPs(ipA)...)
		r, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeARecreated, nodeZ}, nodeARecreated, nodeZ)
		r.nodeDeleted(testNode("node-a", internalIPs(ipA)...))
		r.nodeAdded(nodeARecreated)

		cs, fs := newPublishTestController(t)
		cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
		mm := metrics.NewMetricsManager()
		mm.RegisterVolumePoolUnpublishUnknownNodeCountMetric()
		cs.config.metricsManager = mm
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)})
		fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, file.FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "transient backend error")
		}
		startUnknown := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total")
		logs := captureKlog(t)

		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
		expectCode(t, err, codes.Internal)
		if got := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total") - startUnknown; got != 0 {
			t.Errorf("filestorecsi_volume_pool_unpublish_unknown_node_total incremented by %v on failed PATCH, want 0", got)
		}
		if got := logs(); strings.Contains(got, "event=volumepool_unpublish_acl_not_revoked") {
			t.Errorf("unexpected event=volumepool_unpublish_acl_not_revoked on failed PATCH:\n%s", got)
		}
	})
}

// TestControllerUnpublishVolume_RawNotFoundAndStateHandling verifies:
//   - a non-*googleapi.Error containing "NOT_FOUND" on unpublish PATCH does NOT
//     fail open with OK (only HTTP 404 *googleapi.Error counts as deleted);
//   - non-serving transitional/unknown states with non-empty IP ACLs return
//     Aborted with zero PATCH calls;
//   - non-busy, non-allowlist FAILED_PRECONDITION on unpublish PATCH re-GETs
//     the volume and maps NotFound/WARM/COLD to OK, transient GET errors to
//     volumePoolStatusError, non-serving states to Aborted, and still-HOT to
//     FailedPrecondition.
func TestControllerUnpublishVolume_RawNotFoundAndStateHandling(t *testing.T) {
	ctx := context.Background()

	t.Run("non_googleapi_NOT_FOUND_substring_does_not_return_OK", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
		cs.published.record(testPublishVolumeName, "node-a", ipA, true, nil, nil)
		fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, errors.New("oauth2: token endpoint returned NOT_FOUND")
		}

		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
		if err == nil {
			t.Fatalf("ControllerUnpublishVolume() returned nil on non-googleapi NOT_FOUND error, want failure")
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("published record was forgotten despite failed unpublish")
		}
	})

	for _, state := range []string{file.VolumePoolVolumeStateCreating, "DELETING", "FUTURE_TRANSITIONAL"} {
		t.Run("non_serving_state_with_acls_aborts_"+state, func(t *testing.T) {
			logs := captureKlog(t)
			cs, fs := newPublishTestController(t)
			fs.getVolume = volumeWithIpAcls(state, rw(ipA))

			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
			expectCode(t, err, codes.Aborted)
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
				t.Errorf("IP ACLs updated %d times, want 0", got)
			}
			if !strings.Contains(logs(), state) {
				t.Errorf("expected warning log mentioning state %q:\n%s", state, logs())
			}
		})
	}

	for _, tc := range []struct {
		name     string
		regetVol *file.PoolVolume
		regetErr error
		wantCode codes.Code
	}{
		{
			name:     "reget_404_returns_OK",
			regetErr: file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "deleted"),
			wantCode: codes.OK,
		},
		{
			name:     "reget_WARM_returns_OK",
			regetVol: &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateWarm},
			wantCode: codes.OK,
		},
		{
			name:     "reget_COLD_returns_OK",
			regetVol: &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateCold},
			wantCode: codes.OK,
		},
		{
			name:     "reget_transient_503_propagates_Internal",
			regetErr: file.FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "backend down"),
			wantCode: codes.Internal,
		},
		{
			name:     "reget_DELETING_returns_Aborted",
			regetVol: &file.PoolVolume{Name: testPublishVolumeName, State: "DELETING"},
			wantCode: codes.Aborted,
		},
		{
			name:     "reget_still_HOT_returns_FailedPrecondition",
			regetVol: &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateHot, IpAddress: "10.1.1.9", MountName: "vol_existing", IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}},
			wantCode: codes.FailedPrecondition,
		},
	} {
		t.Run("failed_precondition_"+tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
			cs.published.record(testPublishVolumeName, "node-a", ipA, true, nil, nil)
			gets := 0
			fs.getVolume = func(ctx context.Context, name string) (*file.PoolVolume, error) {
				gets++
				if gets == 1 {
					return fs.Service.GetVolumePoolVolume(ctx, name)
				}
				return tc.regetVol, tc.regetErr
			}
			fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume state changed")
			}

			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
			expectCode(t, err, tc.wantCode)
			if gets != 2 {
				t.Errorf("GetVolumePoolVolume called %d times, want 2 (initial + re-GET)", gets)
			}
			if tc.wantCode == codes.OK && cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
				t.Errorf("expected published record to be forgotten on OK")
			}
			if tc.wantCode == codes.Aborted && !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
				t.Errorf("expected published record to be preserved on Aborted")
			}
		})
	}

	t.Run("non_busy_failed_precondition_unpublish_is_idempotent_across_retry", func(t *testing.T) {
		logs := captureKlog(t)
		cs, fs := newWarmTestController(t)
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
		cs.published.record(testPublishVolumeName, "node-a", ipA, true, nil, nil)
		fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume cannot transition to WARM")
		}

		// Call 1: HOT with non-empty IP ACLs -> WARM fails with non-busy,
		// non-allowlist FAILED_PRECONDITION -> clears IP ACLs via fallback and returns OK.
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("first ControllerUnpublishVolume() error = %v, want nil", err)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 1 {
			t.Errorf("after call 1: UpdateVolumePoolVolumeIpAcls called %d times, want 1", got)
		}
		if acls := testVolumeIpAcls(t, fs); len(acls) != 0 {
			t.Errorf("after call 1: IP ACLs = %v, want empty", acls)
		}

		// Call 2: Retry on now-empty HOT volume with the same FAILED_PRECONDITION
		// -> warns and returns OK without another IP ACL PATCH.
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("retry ControllerUnpublishVolume() error = %v, want nil", err)
		}
		if got := fs.calls["UpdateVolumePoolVolumeState"]; got != 2 {
			t.Errorf("after call 2: UpdateVolumePoolVolumeState called %d times, want 2", got)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 1 {
			t.Errorf("after call 2: UpdateVolumePoolVolumeIpAcls called %d times, want 1 (no extra fallback PATCH)", got)
		}
		if got := logs(); !strings.Contains(got, "leaving it as is") {
			t.Errorf("expected warning log containing %q on retry, got:\n%s", "leaving it as is", got)
		}
	})
}

// TestControllerUnpublishVolume_WarmConcurrentAndRawNotFound verifies B5, B6,
// and M7 on makeVolumePoolVolumeWarm:
//   - non-*googleapi.Error containing "NOT_FOUND" or "INVALID_ARGUMENT" on
//     UpdateVolumePoolVolumeState or fallback UpdateVolumePoolVolumeIpAcls
//     never fails open with OK;
//   - non-busy, non-allowlist FAILED_PRECONDITION re-GETs the volume before any
//     fallback: concurrent WARM/COLD/404 returns OK with zero fallback calls,
//     concurrent DELETING returns Aborted with zero fallback calls, and
//     transient re-GET errors propagate via volumePoolStatusError.
func TestControllerUnpublishVolume_WarmConcurrentAndRawNotFound(t *testing.T) {
	ctx := context.Background()

	t.Run("non_googleapi_NOT_FOUND_on_updateState_does_not_return_OK", func(t *testing.T) {
		cs, fs := newWarmTestController(t)
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
		cs.published.record(testPublishVolumeName, "node-a", ipA, true, nil, nil)
		fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, errors.New("oauth2: token endpoint returned NOT_FOUND")
		}

		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
		if err == nil {
			t.Fatalf("ControllerUnpublishVolume() returned nil on non-googleapi NOT_FOUND error, want error")
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("published record was forgotten despite failed unpublish")
		}
	})

	t.Run("non_googleapi_INVALID_ARGUMENT_on_updateState_does_not_fallback_or_return_OK", func(t *testing.T) {
		cs, fs := newWarmTestController(t)
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
		cs.published.record(testPublishVolumeName, "node-a", ipA, true, nil, nil)
		fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, errors.New("oauth2: token endpoint returned INVALID_ARGUMENT")
		}

		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
		if err == nil {
			t.Fatalf("ControllerUnpublishVolume() returned nil on non-googleapi INVALID_ARGUMENT error, want error")
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
			t.Errorf("UpdateVolumePoolVolumeIpAcls called %d times, want 0", got)
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("published record was forgotten despite failed unpublish")
		}
	})

	t.Run("non_googleapi_NOT_FOUND_on_fallback_updateIpAcls_does_not_return_OK", func(t *testing.T) {
		cs, fs := newWarmTestController(t)
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
		cs.published.record(testPublishVolumeName, "node-a", ipA, true, nil, nil)
		fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "cannot transition to WARM")
		}
		fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, errors.New("proxy error: NOT_FOUND")
		}

		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
		if err == nil {
			t.Fatalf("ControllerUnpublishVolume() returned nil on fallback non-googleapi NOT_FOUND error, want error")
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("published record was forgotten despite failed fallback unpublish")
		}
	})

	for _, tc := range []struct {
		name             string
		initialAcls      []file.VolumePoolNfsExportOptions
		regetVol         *file.PoolVolume
		regetErr         error
		wantCode         codes.Code
		wantIpAclUpdates int
	}{
		{
			name:        "concurrent_freeze_to_COLD_returns_OK_without_fallback",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			regetVol:    &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateCold},
			wantCode:    codes.OK,
		},
		{
			name:        "concurrent_move_to_WARM_returns_OK_without_fallback",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			regetVol:    &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateWarm},
			wantCode:    codes.OK,
		},
		{
			name:        "concurrent_delete_404_returns_OK_without_fallback",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			regetErr:    file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "deleted"),
			wantCode:    codes.OK,
		},
		{
			name:        "concurrent_DELETING_returns_Aborted_without_fallback",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			regetVol:    &file.PoolVolume{Name: testPublishVolumeName, State: "DELETING"},
			wantCode:    codes.Aborted,
		},
		{
			name:        "reget_503_propagates_Internal_without_fallback",
			initialAcls: []file.VolumePoolNfsExportOptions{rw(ipA)},
			regetErr:    file.FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "backend down"),
			wantCode:    codes.Internal,
		},
		{
			name:        "empty_HOT_concurrent_freeze_to_COLD_returns_OK",
			initialAcls: []file.VolumePoolNfsExportOptions{},
			regetVol:    &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateCold},
			wantCode:    codes.OK,
		},
		{
			name:        "empty_HOT_still_HOT_warns_and_returns_OK",
			initialAcls: []file.VolumePoolNfsExportOptions{},
			regetVol:    &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateHot, IpAddress: "10.1.1.9", MountName: "vol_existing"},
			wantCode:    codes.OK,
		},
		{
			name:             "empty_HOT_reget_non_empty_returns_Aborted_without_clearing_IP_ACLs",
			initialAcls:      []file.VolumePoolNfsExportOptions{},
			regetVol:         &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateHot, IpAddress: "10.1.1.9", MountName: "vol_existing", IpAcls: []file.VolumePoolNfsExportOptions{rw(ipB)}},
			wantCode:         codes.Aborted,
			wantIpAclUpdates: 0,
		},
		{
			name:             "non_empty_HOT_reget_gained_other_node_IP_returns_Aborted_without_fallback",
			initialAcls:      []file.VolumePoolNfsExportOptions{rw(ipA)},
			regetVol:         &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateHot, IpAddress: "10.1.1.9", MountName: "vol_existing", IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)}},
			wantCode:         codes.Aborted,
			wantIpAclUpdates: 0,
		},
		{
			name:             "non_empty_HOT_reget_replaced_with_other_node_IP_returns_Aborted_without_fallback",
			initialAcls:      []file.VolumePoolNfsExportOptions{rw(ipA)},
			regetVol:         &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateHot, IpAddress: "10.1.1.9", MountName: "vol_existing", IpAcls: []file.VolumePoolNfsExportOptions{rw(ipB)}},
			wantCode:         codes.Aborted,
			wantIpAclUpdates: 0,
		},
		{
			name:             "non_empty_HOT_reget_already_empty_warns_and_returns_OK_without_fallback",
			initialAcls:      []file.VolumePoolNfsExportOptions{rw(ipA)},
			regetVol:         &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateHot, IpAddress: "10.1.1.9", MountName: "vol_existing"},
			wantCode:         codes.OK,
			wantIpAclUpdates: 0,
		},
		{
			name:             "non_empty_HOT_still_HOT_unchanged_falls_back_to_clear_IP_ACLs",
			initialAcls:      []file.VolumePoolNfsExportOptions{rw(ipA)},
			regetVol:         &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateHot, IpAddress: "10.1.1.9", MountName: "vol_existing", IpAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}},
			wantCode:         codes.OK,
			wantIpAclUpdates: 1,
		},
	} {
		t.Run("warm_failed_precondition_"+tc.name, func(t *testing.T) {
			logs := captureKlog(t)
			cs, fs := newWarmTestController(t)
			setTestVolumeIpAcls(t, fs, tc.initialAcls)
			cs.published.record(testPublishVolumeName, "node-a", ipA, true, nil, nil)
			gets := 0
			fs.getVolume = func(ctx context.Context, name string) (*file.PoolVolume, error) {
				gets++
				if gets == 1 {
					return fs.Service.GetVolumePoolVolume(ctx, name)
				}
				return tc.regetVol, tc.regetErr
			}
			fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume state changed")
			}

			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
			expectCode(t, err, tc.wantCode)
			if gets != 2 {
				t.Errorf("GetVolumePoolVolume called %d times, want 2", gets)
			}
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != tc.wantIpAclUpdates {
				t.Errorf("UpdateVolumePoolVolumeIpAcls called %d times, want %d", got, tc.wantIpAclUpdates)
			}
			if tc.wantCode == codes.OK && cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
				t.Errorf("expected published record to be forgotten on OK")
			}
			if tc.wantCode == codes.Aborted && len(tc.initialAcls) > 0 && !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
				t.Errorf("expected published record to be preserved on Aborted")
			}
			if tc.name == "non_empty_HOT_reget_already_empty_warns_and_returns_OK_without_fallback" {
				if got := logs(); !strings.Contains(got, "leaving it as is") {
					t.Errorf("expected warning log containing %q, got:\n%s", "leaving it as is", got)
				}
			}
		})
	}

	t.Run("non_empty_HOT_out_of_band_ACL_addition_preserves_new_ACL", func(t *testing.T) {
		cs, fs := newWarmTestController(t)
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
		cs.published.record(testPublishVolumeName, "node-a", ipA, true, nil, nil)
		fs.updateState = func(ctx context.Context, name, _ string, _ []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			// Simulate another writer adding node-b's IP before this unpublish
			// PATCH failed with FAILED_PRECONDITION.
			if _, err := fs.Service.UpdateVolumePoolVolumeIpAcls(ctx, name, []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)}); err != nil {
				t.Fatalf("simulate out-of-band ACL update: %v", err)
			}
			return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "cannot move to WARM")
		}

		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
		expectCode(t, err, codes.Aborted)
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
			t.Errorf("UpdateVolumePoolVolumeIpAcls called %d times, want 0", got)
		}
		if !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("expected published record to be preserved on Aborted")
		}
		wantAcls := []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)}
		if gotAcls := testVolumeIpAcls(t, fs); !equalVolumePoolIpAcls(gotAcls, wantAcls) {
			t.Errorf("IP ACLs = %s, want out-of-band ACL preserved (%s)", volumePoolIpAclsString(gotAcls), volumePoolIpAclsString(wantAcls))
		}
	})

	t.Run("non_busy_failed_precondition_unpublish_is_idempotent_across_retry", func(t *testing.T) {
		logs := captureKlog(t)
		cs, fs := newWarmTestController(t)
		setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA)})
		cs.published.record(testPublishVolumeName, "node-a", ipA, true, nil, nil)
		fs.updateState = func(context.Context, string, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume cannot transition to WARM")
		}

		// Call 1: HOT with non-empty IP ACLs -> WARM fails with non-busy,
		// non-allowlist FAILED_PRECONDITION -> clears IP ACLs via fallback and returns OK.
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("first ControllerUnpublishVolume() error = %v, want nil", err)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 1 {
			t.Errorf("after call 1: UpdateVolumePoolVolumeIpAcls called %d times, want 1", got)
		}
		if acls := testVolumeIpAcls(t, fs); len(acls) != 0 {
			t.Errorf("after call 1: IP ACLs = %v, want empty", acls)
		}

		// Call 2: Retry on now-empty HOT volume with the same FAILED_PRECONDITION
		// -> warns and returns OK without another IP ACL PATCH.
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Fatalf("retry ControllerUnpublishVolume() error = %v, want nil", err)
		}
		if got := fs.calls["UpdateVolumePoolVolumeState"]; got != 2 {
			t.Errorf("after call 2: UpdateVolumePoolVolumeState called %d times, want 2", got)
		}
		if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 1 {
			t.Errorf("after call 2: UpdateVolumePoolVolumeIpAcls called %d times, want 1 (no extra fallback PATCH)", got)
		}
		if got := logs(); !strings.Contains(got, "leaving it as is") {
			t.Errorf("expected warning log containing %q on retry, got:\n%s", "leaving it as is", got)
		}
	})
}
