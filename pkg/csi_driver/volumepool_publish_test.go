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
	"testing"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/fake"
	cloud "sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/metrics"
)

func TestNewGCFSDriver_VolumePoolNodes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		feature   *FeatureVolumePools
		wantNodes bool
	}{
		{name: "feature off", feature: &FeatureVolumePools{Enabled: false, KubeClient: fake.NewSimpleClientset()}},
		{name: "feature on without a client", feature: &FeatureVolumePools{Enabled: true}},
		{name: "feature on with a client", feature: &FeatureVolumePools{Enabled: true, KubeClient: fake.NewSimpleClientset()}, wantNodes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver := initTestControllerDriver(t, tc.feature)
			if got := driver.cs.(*controllerServer).config.volumePoolNodes != nil; got != tc.wantNodes {
				t.Errorf("controller has a node lookup = %v, want %v", got, tc.wantNodes)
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

func (fakeNodeIPs) DeletedNodeIP(string) (string, bool) { return "", false }

func (f fakeNodeIPs) NodeWithIP(ip string) (string, error) {
	for name, nodeIP := range f {
		if nodeIP == ip {
			return name, nil
		}
	}
	return "", status.Errorf(codes.NotFound, "no node has address %s", ip)
}

// unsyncedNodeIPs is fakeNodeIPs before the node cache syncs: nodes can be
// looked up by name, from the API server, but not by IP address.
type unsyncedNodeIPs struct {
	fakeNodeIPs
}

func (unsyncedNodeIPs) NodeWithIP(string) (string, error) {
	return "", status.Error(codes.Unavailable, "the node cache is not synced yet")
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

// unavailableNodeIPs fails every lookup, as the node lookup does when neither
// the node cache nor the API server can answer.
type unavailableNodeIPs struct{}

func (unavailableNodeIPs) NodeIP(context.Context, string) (string, error) {
	return "", status.Error(codes.Unavailable, "failed to get node: the API server can't be reached")
}

func (unavailableNodeIPs) DeletedNodeIP(string) (string, bool) { return "", false }

func (unavailableNodeIPs) NodeWithIP(string) (string, error) {
	return "", status.Error(codes.Unavailable, "the node cache is not synced yet")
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

	var manyRanges []file.VolumePoolNfsExportOptions
	for i := 1; i <= file.MaxVolumePoolIpAclRanges; i++ {
		manyRanges = append(manyRanges, rw(fmt.Sprintf("10.0.0.%d", i)))
	}

	tests := []struct {
		name string
		// initialAcls replaces the IP ACLs of the new volume, which allow all
		// private IPv4 ranges, if it is set.
		initialAcls []file.VolumePoolNfsExportOptions
		// state, if set, is the state that the volume is put in, after its
		// IP ACLs.
		state    string
		setup    func(cs *controllerServer, fs *publishTestService)
		req      *csi.ControllerPublishVolumeRequest
		wantCode codes.Code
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
			name:        "multi-node publish over the IP range limit",
			initialAcls: manyRanges,
			req:         publishRequest("node-a", mnmw),
			wantCode:    codes.ResourceExhausted,
			wantAcls:    manyRanges,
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
			// Behavior change: a COLD volume used to give FailedPrecondition.
			name:          "unfreezes a COLD volume for the node only",
			state:         file.VolumePoolVolumeStateCold,
			req:           publishRequest("node-a", snw),
			wantAcls:      []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantUnfreezes: 1,
		},
		{
			name:  "unfreezes a COLD volume read-only",
			state: file.VolumePoolVolumeStateCold,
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
			name:  "COLD volume held by another operation",
			state: file.VolumePoolVolumeStateCold,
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
			name:  "unfreezing not enabled for the project",
			state: file.VolumePoolVolumeStateCold,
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
			// Behavior change: a WARM volume used to give FailedPrecondition.
			name:             "makes a WARM volume HOT for the node only",
			state:            file.VolumePoolVolumeStateWarm,
			req:              publishRequest("node-a", snw),
			wantAcls:         []file.VolumePoolNfsExportOptions{rw(ipA)},
			wantStateChanges: 1,
		},
		{
			name:  "WARM volume held by another operation",
			state: file.VolumePoolVolumeStateWarm,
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
			name:  "making a WARM volume HOT not enabled for the project",
			state: file.VolumePoolVolumeStateWarm,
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
			name:  "makes a WARM volume HOT read-only",
			state: file.VolumePoolVolumeStateWarm,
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
// volume that is still attached. If it may not list them, its informer never
// syncs and it provisions nothing, so the ClusterRole that the deploy manifests
// give it must allow get, list and watch on them.
func TestProvisionerRoleAllowsVolumeAttachments(t *testing.T) {
	const manifest = "../../deploy/kubernetes/base/controller/setup_cluster.yaml"
	const roleName = "gcp-filestore-csi-provisioner-role"
	const bindingName = "gcp-filestore-csi-provisioner-binding"
	const controllerSA = "gcp-filestore-csi-controller-sa"

	driver := initTestControllerDriver(t, &FeatureVolumePools{Enabled: true})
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
	}
	// Verify exact read-only get/list/watch allowlist (and no subresource rules)
	// on both storage.k8s.io/volumeattachments and core/nodes.
	wantVerbs := []string{"get", "list", "watch"}
	for _, target := range []struct {
		group    string
		resource string
	}{
		{group: "storage.k8s.io", resource: "volumeattachments"},
		{group: "", resource: "nodes"},
	} {
		found := false
		for _, rule := range role.Rules {
			if !slices.Contains(rule.APIGroups, target.group) {
				continue
			}
			for _, res := range rule.Resources {
				if strings.HasPrefix(res, target.resource+"/") {
					t.Errorf("ClusterRole %s grants unexpected subresource rule %s/%s: %+v", roleName, target.group, res, rule)
				}
			}
			if !slices.Contains(rule.Resources, target.resource) {
				continue
			}
			found = true
			gotVerbs := slices.Clone(rule.Verbs)
			slices.Sort(gotVerbs)
			if diff := cmp.Diff(wantVerbs, gotVerbs); diff != "" {
				t.Errorf("ClusterRole %s verbs for %s/%s mismatch (-want +got):\n%s", roleName, target.group, target.resource, diff)
			}
		}
		if !found {
			t.Errorf("ClusterRole %s in %s has no rule for %s/%s", roleName, manifest, target.group, target.resource)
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
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	for _, tc := range []struct {
		name        string
		current     []file.VolumePoolNfsExportOptions
		mode        csi.VolumeCapability_AccessMode_Mode
		wantEvicted []string
	}{
		{name: "new volume", current: newVolumeIpAcls(), mode: snw},
		{name: "published to the node", current: []file.VolumePoolNfsExportOptions{rw(ipA)}, mode: snw},
		{name: "published to a gone node", current: []file.VolumePoolNfsExportOptions{rw(ipD)}, mode: snw, wantEvicted: []string{ipD}},
		{name: "published to a gone node, with wider ranges", current: append(newVolumeIpAcls(), rw(ipD+"/32")), mode: snw, wantEvicted: []string{ipD + "/32"}},
		{name: "multi-node", current: append(newVolumeIpAcls(), rw(ipB)), mode: mnmw},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, _ := newPublishTestController(t)
			_, evicted, err := cs.planVolumePoolPublish(testPublishVolumeName, "node-a", tc.mode, tc.current, rw(ipA))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.wantEvicted, evicted); diff != "" {
				t.Errorf("evicted IP ranges mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// A single-node publish that replaces the entry of a node that is gone counts
// an eviction in filestorecsi_volume_pool_publish_eviction_count. Publishing
// again, or refusing a volume published to another node, doesn't.
func TestControllerPublishVolume_CountsEvictions(t *testing.T) {
	ctx := context.Background()
	mm := metrics.NewMetricsManager()
	mm.RegisterVolumePoolPublishEvictionCountMetric()
	cs, fs := newPublishTestController(t)
	cs.config.metricsManager = mm
	// The counter is global, so other tests may have counted evictions too.
	evictions := func() float64 {
		return counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_count")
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
	// The counter is global, so other tests may have counted too.
	unknownNodes := func() float64 {
		return counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_count")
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
// MULTI_NODE_SINGLE_WRITER allows at most one writable node at a time while
// permitting additional read-only nodes and idempotent retries by the writer.
func TestControllerPublishVolume_MultiNodeSingleWriter(t *testing.T) {
	ctx := context.Background()
	mnsw := csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER
	cs, fs := newPublishTestController(t)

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
	// Second writable node fails with FailedPrecondition naming node-a.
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
	// Third writable node fails even when the existing writable IP belongs to no live node.
	setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipD), ro(ipB)})
	_, err = cs.ControllerPublishVolume(ctx, publishRequest("node-c", mnsw))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), ipD) {
		t.Fatalf("writer publish over stale writable IP error = %v, want FailedPrecondition naming %s", err, ipD)
	}
	// Unsynced node cache still returns FailedPrecondition (not Unavailable)
	// with the raw conflicting IP rather than turning a known conflict into a
	// retryable lookup error.
	cs.config.volumePoolNodes = &volumePoolNodes{ips: unsyncedNodeIPs{fakeNodeIPs{"node-c": ipC}}}
	_, err = cs.ControllerPublishVolume(ctx, publishRequest("node-c", mnsw))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), ipD) {
		t.Fatalf("writer publish with unsynced cache error = %v, want FailedPrecondition naming %s", err, ipD)
	}
	// Single-writer conflict is checked before the 64-range cap.
	full := make([]string, 0, file.MaxVolumePoolIpAclRanges-1)
	for i := 1; i < file.MaxVolumePoolIpAclRanges; i++ {
		full = append(full, fmt.Sprintf("10.128.2.%d", i))
	}
	setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipD), ro(full...)})
	_, err = cs.ControllerPublishVolume(ctx, publishRequest("node-c", mnsw))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("writer publish at 64 ranges error = %v, want FailedPrecondition (before ResourceExhausted)", err)
	}
}

// TestControllerPublishVolume_MultiNodeGroupsEntries checks that multi-node
// publishes group nodes with identical export options into one entry, keeping
// driver-managed entries to at most 2 (RW + RO) even past 10 nodes, and that
// idempotent retries issue zero PATCHes.
func TestControllerPublishVolume_MultiNodeGroupsEntries(t *testing.T) {
	ctx := context.Background()
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	mnro := csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY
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
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest(fmt.Sprintf("node-%d", i), mnro)); err != nil {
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
		node string
		mode csi.VolumeCapability_AccessMode_Mode
	}{
		{"node-1", mnmw},
		{"node-15", mnmw},
		{"node-16", mnro},
	} {
		if _, err := cs.ControllerPublishVolume(ctx, publishRequest(tc.node, tc.mode)); err != nil {
			t.Fatalf("retry %s error = %v", tc.node, err)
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
		return counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_count")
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
		cs, fs := newPublishTestController(t)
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
				cs, fs := newPublishTestController(t)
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
		startEvictions := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_count")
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
		if got := counterValue(t, mm, "filestorecsi_volume_pool_publish_eviction_count") - startEvictions; got != 0 {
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
				cs, fs := newPublishTestController(t)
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

// TestControllerPublishVolume_WarmResponseWithoutMountPoint checks that a
// publish whose WARM to HOT update returns no mount point fails with Aborted,
// and that the retry finds the volume HOT and returns its mount point without
// changing its state again.
func TestControllerPublishVolume_WarmResponseWithoutMountPoint(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	cs, fs := newPublishTestController(t)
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
			name:     "unverified: the operation fails without a free share, with the violation type",
			err:      status.Error(codes.FailedPrecondition, "operation op-1 failed: the volume pool has no available capacity; details: "+noFreeShareDetails),
			wantCode: codes.ResourceExhausted,
		},
		{
			name:     "unverified: the operation fails without a free share, in the message only",
			err:      status.Error(codes.FailedPrecondition, "operation op-1 failed: insufficient_pool_capacity: no free share in the volume pool"),
			wantCode: codes.ResourceExhausted,
		},
		{
			name:     "unverified: the operation fails without a free share, in upper case",
			err:      status.Error(codes.FailedPrecondition, "operation op-1 failed: INSUFFICIENT_POOL_CAPACITY: no free share in the volume pool"),
			wantCode: codes.ResourceExhausted,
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
		{name: "the unfreeze's own deadline passes", err: fmt.Errorf("get volume: %w", context.DeadlineExceeded), wantCode: codes.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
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
// empty ip, as CreateVolume returns for a WARM or COLD volume, publishes the
// volume.
func TestControllerPublishVolume_VolumeIDWithoutIP(t *testing.T) {
	cs, fs := newPublishTestController(t)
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
			name: "already-empty STATE_UNSPECIFIED volume moves to WARM",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls(file.VolumePoolVolumeStateUnspecified)
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
		},
		{
			name: "already-empty volume with no reported state moves to WARM",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls("")
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
		},
		{
			name: "emptying non-empty IP ACLs on STATE_UNSPECIFIED moves to WARM",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls(file.VolumePoolVolumeStateUnspecified, rw(ipA))
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
		},
		{
			name: "emptying non-empty IP ACLs on unset state moves to WARM",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls("", rw(ipA))
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateWarm,
			wantStateChanges: 1,
		},
		{
			name: "CREATING volume with non-empty IP ACLs does not move to WARM",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls(file.VolumePoolVolumeStateCreating, rw(ipA))
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateHot,
			wantIpAclUpdates: 1,
		},
		{
			name: "unknown-state volume with non-empty IP ACLs does not move to WARM",
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeWithIpAcls("DELETING", rw(ipA))
			},
			nodeID:           "node-a",
			wantState:        file.VolumePoolVolumeStateHot,
			wantIpAclUpdates: 1,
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
			name:        "non-allowlist FAILED_PRECONDITION for already-empty volume warns and returns OK",
			initialAcls: []file.VolumePoolNfsExportOptions{},
			setup: func(_ *controllerServer, fs *publishTestService) {
				fs.getVolume = volumeInState(file.VolumePoolVolumeStateUnspecified)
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
			startUnknown := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_count")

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
			if got := counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_count") - startUnknown; got != tc.wantUnknownNode {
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
// to WARM -> simulated reconciler auto-freeze moves it to COLD (with busy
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
	if vol := volume(); vol.State != file.VolumePoolVolumeStateWarm || len(vol.IpAcls) != 0 {
		t.Fatalf("volume after unpublish(node-a) = %+v, want WARM with empty ACLs", vol)
	}

	// 3. Publish(node-b): WARM -> HOT, stage on node-b, then Unpublish(node-b) -> WARM.
	second := publish("node-b")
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
	if vol := volume(); vol.State != file.VolumePoolVolumeStateWarm || len(vol.IpAcls) != 0 {
		t.Fatalf("volume after unpublish(node-b) = %+v, want WARM with empty ACLs", vol)
	}

	// 4. Simulate VolumePool reconciler auto-freezing the idle WARM volume to COLD.
	if _, err := fs.Service.UpdateVolumePoolVolumeState(ctx, volumePath, file.VolumePoolVolumeStateCold, nil); err != nil {
		t.Fatalf("simulated reconciler auto-freeze error = %v", err)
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
	if vol := volume(); vol.State != file.VolumePoolVolumeStateWarm || len(vol.IpAcls) != 0 {
		t.Fatalf("volume after final unpublish = %+v, want WARM with empty ACLs", vol)
	}
	_, err = cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: volumeID})
	expectCode(t, err, codes.OK)
	if got := fs.calls["DeleteVolumePoolVolume"]; got != 2 {
		t.Errorf("DeleteVolumePoolVolume called %d times, want 2: the busy one and the final one", got)
	}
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
			name:      "re-read error falls back to FailedPrecondition",
			patchErr:  file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume is COLD"),
			rereadErr: file.FakeVolumePoolError(http.StatusInternalServerError, "INTERNAL", "temporary error"),
			wantCode:  codes.FailedPrecondition,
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
			cs, fs := newPublishTestController(t)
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
