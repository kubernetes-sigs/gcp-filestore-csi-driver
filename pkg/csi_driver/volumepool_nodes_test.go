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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilcache "k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/metrics"
)

func testNode(name string, addresses ...v1.NodeAddress) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     v1.NodeStatus{Addresses: addresses},
	}
}

func internalIPs(addresses ...string) []v1.NodeAddress {
	var result []v1.NodeAddress
	for _, a := range addresses {
		result = append(result, v1.NodeAddress{Type: v1.NodeInternalIP, Address: a})
	}
	return result
}

func TestVolumePoolNodes_NilSafe(t *testing.T) {
	ctx := context.Background()
	for _, n := range []*volumePoolNodes{nil, {}} {
		n.Start(make(chan struct{}))
		if _, err := n.NodeIP(ctx, "node-a"); status.Code(err) != codes.Internal {
			t.Errorf("NodeIP() error = %v, want Internal", err)
		}
		if _, err := n.LiveNodesWithIPs(ctx, []string{ipA}); status.Code(err) != codes.Internal {
			t.Errorf("LiveNodesWithIPs() error = %v, want Internal", err)
		}
		if ip, ok := n.DeletedNodeIP("node-a"); ok || ip != "" {
			t.Errorf("DeletedNodeIP() = %q, %v; want \"\", false", ip, ok)
		}
		if node, ok := n.PreviousNodeWithIP(ipA); ok || node != "" {
			t.Errorf("PreviousNodeWithIP() = %q, %v; want \"\", false", node, ok)
		}
	}
}

func waitForEvent(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case got := <-ch:
			if got == want {
				return
			}
		case <-timeout:
			t.Fatalf("timed out waiting for informer event %q", want)
		}
	}
}

// TestInformerNodeIPResolver is the single informer integration test verifying
// SharedInformer wiring (sync, cache lookup, UpdateFunc, DeleteFunc, AddFunc)
// using event-handler channels with zero sleep polling.
func TestInformerNodeIPResolver(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset(
		testNode("node-a",
			v1.NodeAddress{Type: v1.NodeExternalIP, Address: "34.1.2.3"},
			v1.NodeAddress{Type: v1.NodeInternalIP, Address: "fd00::1"},
			v1.NodeAddress{Type: v1.NodeInternalIP, Address: "10.128.0.11"},
		),
		testNode("node-ipv6", v1.NodeAddress{Type: v1.NodeInternalIP, Address: "fd00::2"}),
		testNode("node-external", v1.NodeAddress{Type: v1.NodeExternalIP, Address: "34.1.2.4"}),
	)
	nodes := newVolumePoolNodes(client)
	resolver := nodes.ips.(*informerNodeIPResolver)
	events := make(chan string, 16)
	resolver.onEvent = func(ev string) { events <- ev }
	adds := make(chan string, 16)
	if _, err := nodes.informers.Core().V1().Nodes().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if n, ok := obj.(*v1.Node); ok {
				adds <- "add:" + n.Name
			}
		},
	}); err != nil {
		t.Fatalf("AddEventHandler() error = %v", err)
	}

	// Before the cache syncs, NodeIP falls back to the API server, while
	// LiveNodesWithIPs waits briefly for initial sync and returns Unavailable
	// when the informer has not started yet.
	if ip, err := nodes.NodeIP(ctx, "node-a"); err != nil || ip != "10.128.0.11" {
		t.Errorf("NodeIP() before the cache synced = %q, %v; want %q, nil", ip, err, "10.128.0.11")
	}
	resolver.syncWaitTimeout = 20 * time.Millisecond
	resolver.syncWaitPoll = 5 * time.Millisecond
	if _, err := nodes.LiveNodesWithIPs(ctx, []string{"10.128.0.11"}); status.Code(err) != codes.Unavailable {
		t.Errorf("LiveNodesWithIPs() before the cache synced error = %v, want Unavailable", err)
	}
	resolver.syncWaitTimeout = 0
	resolver.syncWaitPoll = 0

	stopCh := make(chan struct{})
	defer nodes.informers.Shutdown()
	defer close(stopCh)
	nodes.Start(stopCh)
	nodes.informers.WaitForCacheSync(stopCh)

	tests := []struct {
		node     string
		wantIP   string
		wantCode codes.Code
	}{
		{node: "node-a", wantIP: "10.128.0.11"},
		{node: "node-ipv6", wantCode: codes.FailedPrecondition},
		{node: "node-external", wantCode: codes.FailedPrecondition},
		{node: "missing", wantCode: codes.NotFound},
	}
	for _, tc := range tests {
		t.Run(tc.node, func(t *testing.T) {
			ip, err := nodes.NodeIP(ctx, tc.node)
			if code := status.Code(err); code != tc.wantCode {
				t.Fatalf("NodeIP(%q) error = %v (code %v), want code %v", tc.node, err, code, tc.wantCode)
			}
			if ip != tc.wantIP {
				t.Errorf("NodeIP(%q) = %q, want %q", tc.node, ip, tc.wantIP)
			}
		})
	}

	// LiveNodesWithIPs finds cached node-a and reports absent IP from the synced cache with 0 API calls.
	if live, err := nodes.LiveNodesWithIPs(ctx, []string{"10.128.0.11"}); err != nil || live["10.128.0.11"] != "node-a" {
		t.Errorf("LiveNodesWithIPs(10.128.0.11) = %v, %v; want node-a", live, err)
	}
	if live, err := nodes.LiveNodesWithIPs(ctx, []string{"10.128.0.250"}); err != nil || len(live) != 0 {
		t.Errorf("LiveNodesWithIPs(10.128.0.250) = %v, %v; want empty map", live, err)
	}

	// Update node-a's IP and wait on the informer event channel.
	nodeA, err := client.CoreV1().Nodes().Get(ctx, "node-a", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get node-a: %v", err)
	}
	nodeA.Status.Addresses = []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: "10.128.0.99"}}
	if _, err := client.CoreV1().Nodes().Update(ctx, nodeA, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("failed to update node-a: %v", err)
	}
	waitForEvent(t, events, "update:node-a")
	if ip, err := nodes.NodeIP(ctx, "node-a"); err != nil || ip != "10.128.0.99" {
		t.Errorf("NodeIP(node-a) after update = %q, %v; want 10.128.0.99, nil", ip, err)
	}
	if ip, ok := nodes.DeletedNodeIP("node-a"); !ok || ip != "10.128.0.11" {
		t.Errorf("DeletedNodeIP(node-a) after update = %q, %v; want 10.128.0.11, true", ip, ok)
	}
	if prev, ok := nodes.PreviousNodeWithIP("10.128.0.11"); !ok || prev != "node-a" {
		t.Errorf("PreviousNodeWithIP(10.128.0.11) = %q, %v; want node-a, true", prev, ok)
	}

	// Delete node-a and wait on the informer event channel.
	if err := client.CoreV1().Nodes().Delete(ctx, "node-a", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("failed to delete node-a: %v", err)
	}
	waitForEvent(t, events, "delete:node-a")
	if _, err := nodes.NodeIP(ctx, "node-a"); status.Code(err) != codes.NotFound {
		t.Errorf("NodeIP(node-a) after delete error = %v, want NotFound", err)
	}
	if ip, ok := nodes.DeletedNodeIP("node-a"); !ok || ip != "10.128.0.99" {
		t.Errorf("DeletedNodeIP(node-a) after delete = %q, %v; want 10.128.0.99, true", ip, ok)
	}

	// Create node-z reusing 10.128.0.99: DeletedNodeIP and PreviousNodeWithIP
	// still remember node-a's previous IP while LiveNodesWithIPs reports node-z.
	if _, err := client.CoreV1().Nodes().Create(ctx, testNode("node-z", v1.NodeAddress{Type: v1.NodeInternalIP, Address: "10.128.0.99"}), metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create node-z: %v", err)
	}
	waitForEvent(t, adds, "add:node-z")
	if ip, ok := nodes.DeletedNodeIP("node-a"); !ok || ip != "10.128.0.99" {
		t.Errorf("DeletedNodeIP(node-a) after IP reuse = %q, %v; want 10.128.0.99, true", ip, ok)
	}
	if prev, ok := nodes.PreviousNodeWithIP("10.128.0.99"); !ok || prev != "node-a" {
		t.Errorf("PreviousNodeWithIP(10.128.0.99) = %q, %v; want node-a, true", prev, ok)
	}
	if live, err := nodes.LiveNodesWithIPs(ctx, []string{"10.128.0.99"}); err != nil || live["10.128.0.99"] != "node-z" {
		t.Errorf("LiveNodesWithIPs(10.128.0.99) = %v, %v; want node-z", live, err)
	}
}

// fakeClock is a utilcache.Clock whose time the test sets.
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

func TestInformerNodeIPResolver_DeletedNodeIP(t *testing.T) {
	// node-b, which is in the cache, now has the address that node-old had.
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(testNode("node-b", v1.NodeAddress{Type: v1.NodeInternalIP, Address: ipB})); err != nil {
		t.Fatalf("failed to cache node-b: %v", err)
	}
	clock := &fakeClock{now: time.Now()}
	r := &informerNodeIPResolver{
		lister:      corelisters.NewNodeLister(indexer),
		synced:      func() bool { return true },
		deleted:     utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock),
		deletedByIP: utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock),
		recentByIP:  utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock),
	}
	r.nodeDeleted(testNode("node-gone", v1.NodeAddress{Type: v1.NodeInternalIP, Address: ipD}))
	// A tombstone for a node deleted while the informer was disconnected.
	r.nodeDeleted(cache.DeletedFinalStateUnknown{Key: "node-missed", Obj: testNode("node-missed", v1.NodeAddress{Type: v1.NodeInternalIP, Address: ipC})})
	r.nodeDeleted(cache.DeletedFinalStateUnknown{Key: "node-unknown"})
	r.nodeDeleted(testNode("node-old", v1.NodeAddress{Type: v1.NodeInternalIP, Address: ipB}))
	r.nodeDeleted(testNode("node-ipv6", v1.NodeAddress{Type: v1.NodeInternalIP, Address: "fd00::1"}))

	for _, tc := range []struct {
		node   string
		wantIP string
		wantOK bool
	}{
		{node: "node-gone", wantIP: ipD, wantOK: true},
		{node: "node-missed", wantIP: ipC, wantOK: true},
		{node: "node-unknown"},
		// Remembered even though node-b now holds ipB; publish ownership
		// tracking determines whether to keep or remove it.
		{node: "node-old", wantIP: ipB, wantOK: true},
		{node: "node-ipv6"}, // it had no IPv4 address
		{node: "node-b"},    // not deleted
	} {
		if ip, ok := r.DeletedNodeIP(tc.node); ip != tc.wantIP || ok != tc.wantOK {
			t.Errorf("DeletedNodeIP(%q) = %q, %v; want %q, %v", tc.node, ip, ok, tc.wantIP, tc.wantOK)
		}
	}
	for ip, wantPrev := range map[string]string{
		ipD: "node-gone",
		ipC: "node-missed",
		ipB: "node-old",
	} {
		if got, ok := r.PreviousNodeWithIP(ip); !ok || got != wantPrev {
			t.Errorf("PreviousNodeWithIP(%s) = %q, %v; want %q, true", ip, got, ok, wantPrev)
		}
	}

	// The resolver forgets deleted nodes and their IP index after a day.
	clock.now = clock.now.Add(deletedVolumePoolNodeTTL + time.Second)
	if ip, ok := r.DeletedNodeIP("node-gone"); ok {
		t.Errorf("DeletedNodeIP(node-gone) a day after the deletion = %q, true; want false", ip)
	}
	if prev, ok := r.PreviousNodeWithIP(ipD); ok {
		t.Errorf("PreviousNodeWithIP(%s) a day after the deletion = %q, true; want false", ipD, prev)
	}
}

// TestInformerNodeIPResolver_LiveNodesWithIPs checks that LiveNodesWithIPs
// waits boundedly for initial informer sync (returning Canceled/DeadlineExceeded
// on context cancellation, or Unavailable on timeout/stop), and once synced
// resolves owners purely from the local lister and recentByIP cache with zero
// cluster-wide Nodes().List API calls.
func TestInformerNodeIPResolver_LiveNodesWithIPs(t *testing.T) {
	ctx := context.Background()
	nodeA := testNode("node-a", internalIPs(ipA)...)
	nodeB := testNode("node-b", internalIPs(ipB)...)

	t.Run("empty ips returns nil without waiting for sync", func(t *testing.T) {
		r, _ := newCachedNodeIPResolver(t, nil)
		r.synced = func() bool { return false }
		owners, err := r.LiveNodesWithIPs(ctx, nil)
		if err != nil || owners != nil {
			t.Errorf("LiveNodesWithIPs(nil) = %v, %v; want nil, nil", owners, err)
		}
	})

	t.Run("synced lister hit makes zero API calls", func(t *testing.T) {
		r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA)
		apiCalls := 0
		client.PrependReactor("*", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			apiCalls++
			return false, nil, nil
		})
		owners, err := r.LiveNodesWithIPs(ctx, []string{ipA + "/32"})
		if err != nil {
			t.Fatalf("LiveNodesWithIPs() error = %v", err)
		}
		if diff := cmp.Diff(map[string]string{ipA: "node-a"}, owners); diff != "" {
			t.Errorf("owners mismatch (-want +got):\n%s", diff)
		}
		if apiCalls != 0 {
			t.Errorf("API calls = %d, want 0", apiCalls)
		}
	})

	t.Run("recentByIP hit makes zero API calls", func(t *testing.T) {
		r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA, nodeB)
		r.recentByIP.Add(ipB, "node-b", recentVolumePoolNodeTTL)
		apiCalls := 0
		client.PrependReactor("*", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			apiCalls++
			return false, nil, nil
		})
		owners, err := r.LiveNodesWithIPs(ctx, []string{ipB})
		if err != nil {
			t.Fatalf("LiveNodesWithIPs() error = %v", err)
		}
		if diff := cmp.Diff(map[string]string{ipB: "node-b"}, owners); diff != "" {
			t.Errorf("owners mismatch (-want +got):\n%s", diff)
		}
		if apiCalls != 0 {
			t.Errorf("API calls = %d, want 0", apiCalls)
		}
	})

	t.Run("synced miss returns absent with zero API calls", func(t *testing.T) {
		r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA)
		apiCalls := 0
		client.PrependReactor("*", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			apiCalls++
			return false, nil, nil
		})
		owners, err := r.LiveNodesWithIPs(ctx, []string{ipD})
		if err != nil {
			t.Fatalf("LiveNodesWithIPs() error = %v", err)
		}
		if len(owners) != 0 {
			t.Errorf("owners = %v, want empty", owners)
		}
		if apiCalls != 0 {
			t.Errorf("API calls = %d, want 0", apiCalls)
		}
	})

	t.Run("wait for sync succeeds when informer syncs mid-wait", func(t *testing.T) {
		r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA)
		var synced atomic.Bool
		r.synced = synced.Load
		r.syncWaitTimeout = 2 * time.Second
		r.syncWaitPoll = 5 * time.Millisecond
		lists := 0
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			lists++
			return false, nil, nil
		})

		go func() {
			time.Sleep(20 * time.Millisecond)
			synced.Store(true)
		}()

		owners, err := r.LiveNodesWithIPs(ctx, []string{ipA})
		if err != nil {
			t.Fatalf("LiveNodesWithIPs() error = %v, want nil", err)
		}
		if diff := cmp.Diff(map[string]string{ipA: "node-a"}, owners); diff != "" {
			t.Errorf("owners mismatch (-want +got):\n%s", diff)
		}
		if lists != 0 {
			t.Errorf("API Nodes().List called %d times, want 0", lists)
		}
	})

	t.Run("wait for sync times out with Unavailable", func(t *testing.T) {
		r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA)
		r.synced = func() bool { return false }
		r.syncWaitTimeout = 25 * time.Millisecond
		r.syncWaitPoll = 5 * time.Millisecond
		lists := 0
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			lists++
			return false, nil, nil
		})

		_, err := r.LiveNodesWithIPs(ctx, []string{ipA})
		expectCode(t, err, codes.Unavailable)
		if !strings.Contains(err.Error(), "not synced") {
			t.Errorf("error = %q, want message mentioning not synced", err.Error())
		}
		if lists != 0 {
			t.Errorf("API Nodes().List called %d times, want 0", lists)
		}
	})

	t.Run("wait for sync exits cleanly on stopCh close", func(t *testing.T) {
		r, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA)
		r.synced = func() bool { return false }
		r.syncWaitTimeout = 5 * time.Second
		r.syncWaitPoll = 5 * time.Millisecond
		stopCh := make(chan struct{})
		r.setStopCh(stopCh)

		go func() {
			time.Sleep(15 * time.Millisecond)
			close(stopCh)
		}()

		_, err := r.LiveNodesWithIPs(ctx, []string{ipA})
		expectCode(t, err, codes.Unavailable)
	})

	t.Run("context canceled while waiting returns Canceled", func(t *testing.T) {
		r, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA)
		r.synced = func() bool { return false }
		r.syncWaitTimeout = 5 * time.Second
		r.syncWaitPoll = 5 * time.Millisecond

		cancelCtx, cancel := context.WithCancel(ctx)
		go func() {
			time.Sleep(15 * time.Millisecond)
			cancel()
		}()

		_, err := r.LiveNodesWithIPs(cancelCtx, []string{ipA})
		expectCode(t, err, codes.Canceled)
	})

	t.Run("already canceled or expired context returns matching code", func(t *testing.T) {
		r, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA)
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		_, err := r.LiveNodesWithIPs(canceledCtx, []string{ipA})
		expectCode(t, err, codes.Canceled)

		expiredCtx, cancelExpired := context.WithDeadline(ctx, time.Unix(0, 0))
		defer cancelExpired()
		_, err = r.LiveNodesWithIPs(expiredCtx, []string{ipA})
		expectCode(t, err, codes.DeadlineExceeded)
	})
}

// TestInformerNodeIPResolver_RecentFallbackPreventsEvictionAndRevocation checks
// that a live node fetched through NodeIP's API-server fallback before the
// informer watch delivers it is still recognized by LiveNodesWithIPs, so
// neither a competing single-node publish nor an unpublish of an older deleted
// node that previously held the same IP strips the live node's ACL.
func TestInformerNodeIPResolver_RecentFallbackPreventsEvictionAndRevocation(t *testing.T) {
	ctx := context.Background()
	nodeA := testNode("node-a", internalIPs(ipA)...)
	nodeNew := testNode("node-new", internalIPs(ipD)...)

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(nodeA); err != nil {
		t.Fatalf("failed to cache node-a: %v", err)
	}
	client := fake.NewSimpleClientset(nodeA, nodeNew)
	clock := &fakeClock{now: time.Now()}
	r := &informerNodeIPResolver{
		lister:      corelisters.NewNodeLister(indexer),
		synced:      func() bool { return true },
		client:      client,
		deleted:     utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock),
		deletedByIP: utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock),
		recentByIP:  utilcache.NewLRUExpireCacheWithClock(maxDeletedVolumePoolNodes, clock),
	}
	// node-old previously held ipD and was deleted before node-new reused ipD.
	r.nodeDeleted(testNode("node-old", internalIPs(ipD)...))

	cs, fs := newPublishTestController(t)
	cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER

	// Publish to node-new via API-server fallback.
	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-new", snw)); err != nil {
		t.Fatalf("ControllerPublishVolume(node-new) error = %v", err)
	}
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipD)}, testVolumeIpAcls(t, fs)); diff != "" {
		t.Fatalf("IP ACLs after publishing to node-new mismatch (-want +got):\n%s", diff)
	}

	// Competing single-node publish to node-a must NOT evict live node-new.
	_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `published to node "node-new"`) {
		t.Fatalf("ControllerPublishVolume(node-a) error = %v, want FailedPrecondition naming node-new", err)
	}
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipD)}, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("node-new's IP ACL was evicted (-want +got):\n%s", diff)
	}

	// Unpublishing node-old (which previously held ipD) must NOT strip live
	// node-new's IP because this controller published the volume to node-new.
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-old"}); err != nil {
		t.Fatalf("ControllerUnpublishVolume(node-old) error = %v", err)
	}
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipD)}, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("unpublishing node-old stripped live node-new's IP ACL (-want +got):\n%s", diff)
	}

	// Once node-new is deleted from the API server and informer, node-a can take over.
	if err := client.CoreV1().Nodes().Delete(ctx, "node-new", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("failed to delete node-new from API server: %v", err)
	}
	r.nodeDeleted(nodeNew)
	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw)); err != nil {
		t.Fatalf("ControllerPublishVolume(node-a) after node-new deleted: error = %v", err)
	}
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("IP ACLs after taking over deleted node-new mismatch (-want +got):\n%s", diff)
	}

	// Re-create node-new to test recentByIP TTL expiry and in-place updates directly.
	if _, err := client.CoreV1().Nodes().Create(ctx, nodeNew, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to re-create node-new: %v", err)
	}
	if _, err := r.NodeIP(ctx, "node-new"); err != nil {
		t.Fatalf("NodeIP(node-new) error = %v", err)
	}
	if owners, err := r.cachedNodesWithIPs(map[string]struct{}{ipD: {}}); err != nil || owners[ipD] != "node-new" {
		t.Fatalf("cachedNodesWithIPs(%s) before TTL = %v, %v; want node-new", ipD, owners, err)
	}
	clock.now = clock.now.Add(recentVolumePoolNodeTTL + time.Second)
	if owners, err := r.cachedNodesWithIPs(map[string]struct{}{ipD: {}}); err != nil || len(owners) != 0 {
		t.Errorf("cachedNodesWithIPs(%s) after TTL = %v, %v; want empty", ipD, owners, err)
	}

	// If the informer caches an ADDED event for node-new before Status.Addresses
	// populates an InternalIP, cachedNodesWithIPs must retain the recentByIP entry.
	if _, err := r.NodeIP(ctx, "node-new"); err != nil {
		t.Fatalf("NodeIP(node-new) before in-place update error = %v", err)
	}
	if err := indexer.Add(testNode("node-new")); err != nil {
		t.Fatalf("failed to cache addressless node-new: %v", err)
	}
	if owners, err := r.cachedNodesWithIPs(map[string]struct{}{ipD: {}}); err != nil || owners[ipD] != "node-new" {
		t.Errorf("cachedNodesWithIPs(%s) while cached node has no IP = %v, %v; want node-new", ipD, owners, err)
	}

	// Once the informer updates node-new in place with a different IP (no
	// Delete event), cachedNodesWithIPs must evict the stale recentByIP entry.
	const ipE = "10.128.0.15"
	if err := indexer.Update(testNode("node-new", internalIPs(ipE)...)); err != nil {
		t.Fatalf("failed to update cached node-new: %v", err)
	}
	if owners, err := r.cachedNodesWithIPs(map[string]struct{}{ipD: {}}); err != nil || len(owners) != 0 {
		t.Errorf("cachedNodesWithIPs(%s) after in-place IP update = %v, %v; want empty", ipD, owners, err)
	}
	if owners, err := r.cachedNodesWithIPs(map[string]struct{}{ipE: {}}); err != nil || owners[ipE] != "node-new" {
		t.Errorf("cachedNodesWithIPs(%s) after in-place IP update = %v, %v; want node-new", ipE, owners, err)
	}
}

func TestInformerNodeIPResolver_CacheCantAnswer(t *testing.T) {
	// The cache has node-a. The API server has node-a and node-b, which it
	// added after the cache last heard from it.
	nodeA := testNode("node-a", v1.NodeAddress{Type: v1.NodeInternalIP, Address: ipA})
	nodeB := testNode("node-b", v1.NodeAddress{Type: v1.NodeInternalIP, Address: ipB})
	forbidden := apierrors.NewForbidden(v1.Resource("nodes"), "node-b", errors.New("the service account may not get nodes"))
	for _, tc := range []struct {
		name   string
		synced bool
		node   string
		// getErr is the error that the API server returns for GETs.
		getErr   error
		wantIP   string
		wantCode codes.Code
		wantMsg  string
		wantGets int
	}{
		{name: "in the cache", synced: true, node: "node-a", wantIP: ipA},
		{name: "not in the cache yet", synced: true, node: "node-b", wantIP: ipB, wantGets: 1},
		{name: "cache not synced", node: "node-a", wantIP: ipA, wantGets: 1},
		{name: "deleted", synced: true, node: "node-c", wantCode: codes.NotFound, wantGets: 1},
		{name: "API server refuses", synced: true, node: "node-b", getErr: forbidden, wantCode: codes.Unavailable, wantMsg: "may not get nodes", wantGets: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := indexer.Add(nodeA); err != nil {
				t.Fatalf("failed to cache node-a: %v", err)
			}
			client := fake.NewSimpleClientset(nodeA, nodeB)
			gets := 0
			client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
				gets++
				if tc.getErr != nil {
					return true, nil, tc.getErr
				}
				return false, nil, nil
			})
			r := &informerNodeIPResolver{
				lister:     corelisters.NewNodeLister(indexer),
				synced:     func() bool { return tc.synced },
				client:     client,
				recentByIP: utilcache.NewLRUExpireCache(maxDeletedVolumePoolNodes),
			}

			ip, err := r.NodeIP(context.Background(), tc.node)
			if code := status.Code(err); code != tc.wantCode {
				t.Fatalf("NodeIP(%q) error = %v (code %v), want code %v", tc.node, err, code, tc.wantCode)
			}
			if msg := status.Convert(err).Message(); !strings.Contains(msg, tc.wantMsg) {
				t.Errorf("NodeIP(%q) error message = %q, want it to contain %q", tc.node, msg, tc.wantMsg)
			}
			if ip != tc.wantIP {
				t.Errorf("NodeIP(%q) = %q, want %q", tc.node, ip, tc.wantIP)
			}
			if gets != tc.wantGets {
				t.Errorf("NodeIP(%q) got the node from the API server %d times, want %d", tc.node, gets, tc.wantGets)
			}
		})
	}
}

func TestNewVolumePoolNodes_CachesOnlyAddresses(t *testing.T) {
	node := testNode("node-a", v1.NodeAddress{Type: v1.NodeInternalIP, Address: ipA})
	node.Labels = map[string]string{"cloud.google.com/gke-nodepool": "default-pool"}
	node.Status.Conditions = []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}}
	node.Status.Images = []v1.ContainerImage{{Names: []string{"registry.example/agent:1"}, SizeBytes: 1 << 20}}
	nodes := newVolumePoolNodes(fake.NewSimpleClientset(node))

	stopCh := make(chan struct{})
	defer nodes.informers.Shutdown()
	defer close(stopCh)
	nodes.informers.Start(stopCh)
	nodes.informers.WaitForCacheSync(stopCh)

	cached, err := nodes.informers.Core().V1().Nodes().Lister().Get("node-a")
	if err != nil {
		t.Fatalf("node-a is not in the node cache: %v", err)
	}
	want := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status:     v1.NodeStatus{Addresses: node.Status.Addresses},
	}
	// The fake API server may or may not set resource versions.
	if diff := cmp.Diff(want, cached, cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion")); diff != "" {
		t.Errorf("cached node-a diff (-want +got):\n%s", diff)
	}
}

func TestStripVolumePoolNode(t *testing.T) {
	addresses := []v1.NodeAddress{
		{Type: v1.NodeInternalIP, Address: ipA},
		{Type: v1.NodeHostName, Address: "node-a"},
	}
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "node-a",
			ResourceVersion: "42",
			UID:             "0b5d6a3e",
			Labels:          map[string]string{"cloud.google.com/gke-nodepool": "default-pool"},
			Annotations:     map[string]string{"node.alpha.kubernetes.io/ttl": "0"},
			ManagedFields:   []metav1.ManagedFieldsEntry{{Manager: "kubelet"}},
		},
		Spec: v1.NodeSpec{PodCIDR: "10.4.0.0/24"},
		Status: v1.NodeStatus{
			Addresses:  slices.Clone(addresses),
			Conditions: []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}},
			Images:     []v1.ContainerImage{{Names: []string{"registry.example/agent:1"}, SizeBytes: 1 << 20}},
		},
	}
	want := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a", ResourceVersion: "42"},
		Status:     v1.NodeStatus{Addresses: addresses},
	}

	got, err := stripVolumePoolNode(node)
	if err != nil {
		t.Fatalf("stripVolumePoolNode() error = %v", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("stripVolumePoolNode() diff (-want +got):\n%s", diff)
	}
	// The copy doesn't share its addresses with the original.
	if stripped, ok := got.(*v1.Node); ok && len(stripped.Status.Addresses) > 0 {
		stripped.Status.Addresses[0].Address = ipB
		if node.Status.Addresses[0].Address != ipA {
			t.Errorf("changing the stripped Node changed the original's addresses")
		}
	}

	// A tombstone holds the node as cached, which is already stripped.
	tombstone := cache.DeletedFinalStateUnknown{Key: "node-b", Obj: testNode("node-b")}
	got, err = stripVolumePoolNode(tombstone)
	if err != nil {
		t.Fatalf("stripVolumePoolNode(tombstone) error = %v", err)
	}
	if diff := cmp.Diff(tombstone, got); diff != "" {
		t.Errorf("stripVolumePoolNode(tombstone) diff (-want +got):\n%s", diff)
	}
}

const (
	logNodeCacheSynced    = "Volume Pool volumes synced after"
	logNodeCacheNotSynced = "Volume Pool volumes has not synced after"
)

// TestWaitForVolumePoolNodeCache drives the cache-sync loop through explicit
// warn/poll channels so it never depends on wall-clock timers.
func TestWaitForVolumePoolNodeCache(t *testing.T) {
	for _, tc := range []struct {
		name       string
		syncAfter  int
		warnAfter  time.Duration
		sendWarn   bool
		polls      int
		stopAtEnd  bool
		wantSynced bool
		wantLogs   []string
		noLogs     []string
	}{
		{
			name:       "already synced",
			warnAfter:  time.Hour,
			wantSynced: true,
			wantLogs:   []string{logNodeCacheSynced},
			noLogs:     []string{logNodeCacheNotSynced},
		},
		{
			name:       "synced soon",
			syncAfter:  3,
			warnAfter:  time.Hour,
			polls:      3,
			wantSynced: true,
			wantLogs:   []string{logNodeCacheSynced},
			noLogs:     []string{logNodeCacheNotSynced},
		},
		{
			name:       "synced after the warning",
			syncAfter:  3,
			warnAfter:  time.Minute,
			sendWarn:   true,
			polls:      2,
			wantSynced: true,
			wantLogs:   []string{logNodeCacheNotSynced + " 1m0s", logNodeCacheSynced},
		},
		{
			name:      "never synced",
			syncAfter: -1,
			warnAfter: time.Minute,
			sendWarn:  true,
			stopAtEnd: true,
			wantLogs:  []string{logNodeCacheNotSynced + " 1m0s"},
			noLogs:    []string{logNodeCacheSynced},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureKlog(t)
			calls := 0
			synced := func() bool {
				calls++
				return tc.syncAfter >= 0 && calls > tc.syncAfter
			}
			stopCh := make(chan struct{})
			warnCh := make(chan time.Time)
			pollCh := make(chan time.Time)

			done := make(chan bool, 1)
			go func() {
				done <- waitForVolumePoolNodeCacheLoop(stopCh, synced, tc.warnAfter, warnCh, pollCh)
			}()

			if tc.sendWarn {
				warnCh <- time.Now()
			}
			for i := 0; i < tc.polls; i++ {
				pollCh <- time.Now()
			}
			if tc.stopAtEnd {
				close(stopCh)
			}

			if got := <-done; got != tc.wantSynced {
				t.Errorf("waitForVolumePoolNodeCacheLoop() = %v, want %v", got, tc.wantSynced)
			}
			got := logs()
			for _, want := range tc.wantLogs {
				if !strings.Contains(got, want) {
					t.Errorf("logs don't contain %q:\n%s", want, got)
				}
			}
			for _, unwanted := range tc.noLogs {
				if strings.Contains(got, unwanted) {
					t.Errorf("logs contain %q:\n%s", unwanted, got)
				}
			}
		})
	}
}

func TestStartVolumePoolNodes_LogsCacheSync(t *testing.T) {
	syncedCh := make(chan struct{}, 1)
	logs := captureKlogMatching(t, logNodeCacheSynced, syncedCh)
	nodes := newVolumePoolNodes(fake.NewSimpleClientset())
	stopCh := make(chan struct{})
	defer nodes.informers.Shutdown()
	defer close(stopCh)
	nodes.Start(stopCh)

	select {
	case <-syncedCh:
	case <-time.After(10 * time.Second):
		t.Fatalf("no log says that the node cache synced:\n%s", logs())
	}
}

// TestNodeInternalIPv4_OnlyUnicast checks that publishing uses a node's address
// only if it is a unicast address, which an NFS client can have, so that a
// volume's IP ACLs never get 0.0.0.0 or a loopback, broadcast, multicast or
// link-local address that a misconfigured node reports.
func TestNodeInternalIPv4_OnlyUnicast(t *testing.T) {
	for _, tc := range []struct {
		name      string
		addresses []v1.NodeAddress
		wantIP    string
		wantCode  codes.Code
	}{
		{name: "private address", addresses: internalIPs("10.128.0.11"), wantIP: "10.128.0.11"},
		{name: "public address", addresses: internalIPs("34.1.2.3"), wantIP: "34.1.2.3"},
		{name: "unspecified address", addresses: internalIPs("0.0.0.0"), wantCode: codes.FailedPrecondition},
		{name: "loopback address", addresses: internalIPs("127.0.0.1"), wantCode: codes.FailedPrecondition},
		{name: "broadcast address", addresses: internalIPs("255.255.255.255"), wantCode: codes.FailedPrecondition},
		{name: "multicast address", addresses: internalIPs("224.0.0.1"), wantCode: codes.FailedPrecondition},
		{name: "link-local address", addresses: internalIPs("169.254.1.1"), wantCode: codes.FailedPrecondition},
		{name: "IPv4-mapped IPv6 address rejected", addresses: internalIPs("::ffff:10.128.0.11"), wantCode: codes.FailedPrecondition},
		{name: "unicast address after IPv4-mapped IPv6", addresses: internalIPs("::ffff:10.128.0.11", "10.128.0.11"), wantIP: "10.128.0.11"},
		{name: "unicast address after a loopback one", addresses: internalIPs("127.0.0.1", "10.128.0.11"), wantIP: "10.128.0.11"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ip, err := nodeInternalIPv4(testNode("node-a", tc.addresses...))
			if code := status.Code(err); code != tc.wantCode {
				t.Fatalf("nodeInternalIPv4() error = %v (code %v), want code %v", err, code, tc.wantCode)
			}
			if ip != tc.wantIP {
				t.Errorf("nodeInternalIPv4() = %q, want %q", ip, tc.wantIP)
			}
		})
	}
}

// TestControllerPublishVolume_NodeWithoutUnicastAddress checks that publishing
// to a node that reports only 0.0.0.0 fails with FailedPrecondition and leaves
// the volume's IP ACLs unchanged.
func TestControllerPublishVolume_NodeWithoutUnicastAddress(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset(testNode("node-zero", internalIPs("0.0.0.0")...))
	cs, fs := newPublishTestController(t)
	cs.config.volumePoolNodes = newVolumePoolNodes(client)
	before := testVolumeIpAcls(t, fs)

	_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-zero", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
	if code := status.Code(err); code != codes.FailedPrecondition {
		t.Fatalf("ControllerPublishVolume() error = %v (code %v), want code %v", err, code, codes.FailedPrecondition)
	}
	if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
		t.Errorf("IP ACLs updated %d times, want 0", got)
	}
	if diff := cmp.Diff(before, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("IP ACLs changed (-before +after):\n%s", diff)
	}
}

// newCachedNodeIPResolver returns a resolver whose node cache has synced and
// has the nodes cached, and whose API server has the nodes apiNodes, and the
// fake client of that API server.
func newCachedNodeIPResolver(t *testing.T, cached []*v1.Node, apiNodes ...runtime.Object) (*informerNodeIPResolver, *fake.Clientset) {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, node := range cached {
		if err := indexer.Add(node); err != nil {
			t.Fatalf("failed to cache %s: %v", node.Name, err)
		}
	}
	client := fake.NewSimpleClientset(apiNodes...)
	return &informerNodeIPResolver{
		lister:      corelisters.NewNodeLister(indexer),
		synced:      func() bool { return true },
		client:      client,
		deleted:     utilcache.NewLRUExpireCache(maxDeletedVolumePoolNodes),
		deletedByIP: utilcache.NewLRUExpireCache(maxDeletedVolumePoolNodes),
		recentByIP:  utilcache.NewLRUExpireCache(maxDeletedVolumePoolNodes),
	}, client
}

// hookNodeLister is a NodeLister that calls onGet, if set, before each Get, so
// that a test can count the calls, or run a call in the middle of one that
// reads the node cache.
type hookNodeLister struct {
	corelisters.NodeLister
	onGet func(name string)
}

func (l *hookNodeLister) Get(name string) (*v1.Node, error) {
	if l.onGet != nil {
		l.onGet(name)
	}
	return l.NodeLister.Get(name)
}

// TestInformerNodeIPResolver_NodeUpdated checks that the resolver remembers the
// address that a node had before an update changed or removed it, without the
// Node being deleted, as it does for a deleted node.
func TestInformerNodeIPResolver_NodeUpdated(t *testing.T) {
	nodeX := func(addresses ...string) *v1.Node { return testNode("node-x", internalIPs(addresses...)...) }
	for _, tc := range []struct {
		name           string
		oldObj, newObj interface{}
		// cached are the nodes in the cache after the update.
		cached []*v1.Node
		// recentNode, if set, is the node that the API-server fallback maps
		// ipA to before the update.
		recentNode string
		// wantRemembered is the address that the resolver remembers for
		// node-x, or "" for none.
		wantRemembered string
		// wantDeletedIP is what DeletedNodeIP returns for node-x, or "" if
		// it returns no address.
		wantDeletedIP string
		// wantRecent is whether the fallback still maps ipA to recentNode.
		wantRecent bool
	}{
		{name: "address changed", oldObj: nodeX(ipA), newObj: nodeX(ipB), cached: []*v1.Node{nodeX(ipB)}, wantRemembered: ipA, wantDeletedIP: ipA},
		{name: "address unchanged", oldObj: nodeX(ipA), newObj: nodeX(ipA), cached: []*v1.Node{nodeX(ipA)}},
		{name: "address added", oldObj: nodeX(), newObj: nodeX(ipA), cached: []*v1.Node{nodeX(ipA)}},
		{name: "address removed", oldObj: nodeX(ipA), newObj: nodeX(), cached: []*v1.Node{nodeX()}, wantRemembered: ipA, wantDeletedIP: ipA},
		{
			name:           "address removed, and another node has it now",
			oldObj:         nodeX(ipA),
			newObj:         nodeX(),
			cached:         []*v1.Node{nodeX(), testNode("node-y", internalIPs(ipA)...)},
			wantRemembered: ipA,
			wantDeletedIP:  ipA,
		},
		{name: "old object not a Node", oldObj: "node-x", newObj: nodeX(ipB), cached: []*v1.Node{nodeX(ipB)}},
		{name: "new object not a Node", oldObj: nodeX(ipA), newObj: cache.DeletedFinalStateUnknown{Key: "node-x", Obj: nodeX(ipB)}, cached: []*v1.Node{nodeX(ipB)}},
		{
			name:           "fallback entry for the old address forgotten",
			oldObj:         nodeX(ipA),
			newObj:         nodeX(ipB),
			cached:         []*v1.Node{nodeX(ipB)},
			recentNode:     "node-x",
			wantRemembered: ipA,
			wantDeletedIP:  ipA,
		},
		{
			// node-z, which the cache doesn't have yet, has ipA now.
			name:           "fallback entry of another node kept",
			oldObj:         nodeX(ipA),
			newObj:         nodeX(ipB),
			cached:         []*v1.Node{nodeX(ipB)},
			recentNode:     "node-z",
			wantRemembered: ipA,
			wantDeletedIP:  ipA,
			wantRecent:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newCachedNodeIPResolver(t, tc.cached)
			if tc.recentNode != "" {
				r.recentByIP.Add(ipA, tc.recentNode, recentVolumePoolNodeTTL)
			}

			r.nodeUpdated(tc.oldObj, tc.newObj)

			r.deletedMu.Lock()
			remembered := ""
			if v, ok := r.deleted.Get("node-x"); ok {
				remembered = v.(string)
			}
			r.deletedMu.Unlock()
			if remembered != tc.wantRemembered {
				t.Errorf("address remembered for node-x = %q, want %q", remembered, tc.wantRemembered)
			}
			if ip, ok := r.DeletedNodeIP("node-x"); ip != tc.wantDeletedIP || ok != (tc.wantDeletedIP != "") {
				t.Errorf("DeletedNodeIP(node-x) = %q, %v; want %q, %v", ip, ok, tc.wantDeletedIP, tc.wantDeletedIP != "")
			}
			if tc.recentNode != "" {
				v, ok := r.recentByIP.Get(ipA)
				if kept := ok && v.(string) == tc.recentNode; kept != tc.wantRecent {
					t.Errorf("fallback entry %s -> %s kept = %v, want %v", ipA, tc.recentNode, kept, tc.wantRecent)
				}
			}
		})
	}
}

// TestControllerUnpublishVolume_NodeAddressChangedInPlace checks that
// unpublishing a node whose address changed without the Node being deleted
// removes both its new address and the one it had before.
func TestControllerUnpublishVolume_NodeAddressChangedInPlace(t *testing.T) {
	ctx := context.Background()
	before := testNode("node-x", internalIPs(ipA)...)
	after := testNode("node-x", internalIPs(ipB)...)
	r, _ := newCachedNodeIPResolver(t, []*v1.Node{after}, after)
	r.nodeUpdated(before, after)
	cs, fs := newPublishTestController(t)
	cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
	setTestVolumeIpAcls(t, fs, []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB), ro(ipC)})

	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-x"}); err != nil {
		t.Fatalf("ControllerUnpublishVolume(node-x) error = %v", err)
	}
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{ro(ipC)}, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
	}
	if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 1 {
		t.Errorf("IP ACLs updated %d times, want 1", got)
	}
}

// TestInformerNodeIPResolver_NodeIPErrors checks that NodeIP refuses an invalid
// node name without any lookup, gets a cached node that has no address yet from
// the API server, and returns the code that matches each error of the API
// server.
func TestInformerNodeIPResolver_NodeIPErrors(t *testing.T) {
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelExpired()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	connReset := errors.New("connection reset by peer")
	for _, tc := range []struct {
		name string
		// ctx is the call's context; nil means a live one.
		ctx    context.Context
		node   string
		cached []*v1.Node
		// apiNode is the node that the API server has, if any.
		apiNode *v1.Node
		// getErr is the error that the API server returns for GETs.
		getErr       error
		wantIP       string
		wantCode     codes.Code
		wantMsg      string
		wantLookups  bool
		wantGets     int
		wantFallback bool
	}{
		{name: "name with a slash", node: "a/b", wantCode: codes.InvalidArgument, wantMsg: `invalid node name "a/b"`},
		{name: "name with upper case letters", node: "Node-A", wantCode: codes.InvalidArgument, wantMsg: `invalid node name "Node-A"`},
		{name: "name too long", node: strings.Repeat("n", 254), wantCode: codes.InvalidArgument, wantMsg: "invalid node name"},
		{name: "empty name", node: "", wantCode: codes.InvalidArgument, wantMsg: "invalid node name"},
		{
			name:         "cached without an address, which the API server has",
			node:         "node-a",
			cached:       []*v1.Node{testNode("node-a")},
			apiNode:      testNode("node-a", internalIPs(ipA)...),
			wantIP:       ipA,
			wantLookups:  true,
			wantGets:     1,
			wantFallback: true,
		},
		{
			name:        "cached without an address, and the API server has none either",
			node:        "node-a",
			cached:      []*v1.Node{testNode("node-a")},
			apiNode:     testNode("node-a"),
			wantCode:    codes.FailedPrecondition,
			wantMsg:     `node "node-a" has no internal IPv4 address`,
			wantLookups: true,
			wantGets:    1,
		},
		{name: "deadline passed", ctx: expired, node: "node-b", getErr: connReset, wantCode: codes.DeadlineExceeded, wantMsg: `failed to get node "node-b"`},
		{name: "call canceled", ctx: canceled, node: "node-c", getErr: connReset, wantCode: codes.Canceled, wantMsg: `failed to get node "node-c"`},
		{name: "wrapped deadline error", node: "node-d", getErr: fmt.Errorf("waiting for the API server: %w", context.DeadlineExceeded), wantCode: codes.DeadlineExceeded, wantMsg: `failed to get node "node-d"`, wantLookups: true, wantGets: 1},
		{name: "canceled error", node: "node-e", getErr: context.Canceled, wantCode: codes.Canceled, wantMsg: `failed to get node "node-e"`, wantLookups: true, wantGets: 1},
		{name: "not found", node: "node-f", wantCode: codes.NotFound, wantMsg: `node "node-f" not found`, wantLookups: true, wantGets: 1},
		{name: "other error", node: "node-g", getErr: connReset, wantCode: codes.Unavailable, wantMsg: `failed to get node "node-g": connection reset by peer`, wantLookups: true, wantGets: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var apiNodes []runtime.Object
			if tc.apiNode != nil {
				apiNodes = append(apiNodes, tc.apiNode)
			}
			r, client := newCachedNodeIPResolver(t, tc.cached, apiNodes...)
			lookups := 0
			r.lister = &hookNodeLister{NodeLister: r.lister, onGet: func(string) { lookups++ }}
			gets := 0
			client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
				gets++
				if tc.getErr != nil {
					return true, nil, tc.getErr
				}
				return false, nil, nil
			})
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}

			ip, err := r.NodeIP(ctx, tc.node)
			if code := status.Code(err); code != tc.wantCode {
				t.Fatalf("NodeIP(%q) error = %v (code %v), want code %v", tc.node, err, code, tc.wantCode)
			}
			if msg := status.Convert(err).Message(); !strings.Contains(msg, tc.wantMsg) {
				t.Errorf("NodeIP(%q) error message = %q, want it to contain %q", tc.node, msg, tc.wantMsg)
			}
			if ip != tc.wantIP {
				t.Errorf("NodeIP(%q) = %q, want %q", tc.node, ip, tc.wantIP)
			}
			if tc.ctx != nil && tc.ctx.Err() != nil {
				// A call whose context has already ended may fail before it
				// looks the node up.
				if gets > 1 {
					t.Errorf("NodeIP(%q) got the node from the API server %d times, want at most 1", tc.node, gets)
				}
			} else {
				if (lookups > 0) != tc.wantLookups {
					t.Errorf("NodeIP(%q) looked the node up in the cache %d times, want lookups = %v", tc.node, lookups, tc.wantLookups)
				}
				if gets != tc.wantGets {
					t.Errorf("NodeIP(%q) got the node from the API server %d times, want %d", tc.node, gets, tc.wantGets)
				}
			}
			v, ok := r.recentByIP.Get(ipA)
			if fallback := ok && v.(string) == tc.node; fallback != tc.wantFallback {
				t.Errorf("fallback maps %s to %q = %v, want %v", ipA, tc.node, fallback, tc.wantFallback)
			}
		})
	}
}

// TestControllerUnpublishVolume_NodeLookupErrors checks that an unpublish
// returns the error of a node lookup that was canceled or ran out of time,
// which tells nothing about the node, rather than treating the node's address
// as unknown, and leaves the IP ACLs unchanged.
func TestControllerUnpublishVolume_NodeLookupErrors(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		node     string
		getErr   error
		wantCode codes.Code
	}{
		{name: "deadline exceeded", node: "node-b", getErr: context.DeadlineExceeded, wantCode: codes.DeadlineExceeded},
		{name: "canceled", node: "node-c", getErr: context.Canceled, wantCode: codes.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, client := newCachedNodeIPResolver(t, nil)
			client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
				if tc.getErr != nil {
					return true, nil, tc.getErr
				}
				return false, nil, nil
			})
			cs, fs := newPublishTestController(t)
			cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
			initial := []file.VolumePoolNfsExportOptions{rw(ipA)}
			setTestVolumeIpAcls(t, fs, initial)

			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: tc.node})
			expectCode(t, err, tc.wantCode)
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
				t.Errorf("IP ACLs updated %d times, want 0", got)
			}
			if diff := cmp.Diff(initial, testVolumeIpAcls(t, fs)); diff != "" {
				t.Errorf("IP ACLs changed (-before +after):\n%s", diff)
			}
		})
	}
}

// TestControllerPublishUnpublish_InvalidNodeName checks that a node ID that
// isn't a valid node name makes a publish fail with InvalidArgument, and an
// unpublish succeed without changing the IP ACLs, as for a node that doesn't
// exist, counted as an unpublish from an unknown node. Neither looks the node
// up on the API server.
func TestControllerPublishUnpublish_InvalidNodeName(t *testing.T) {
	ctx := context.Background()
	for _, node := range []string{"Node-A", "a/b"} {
		t.Run(node, func(t *testing.T) {
			r, client := newCachedNodeIPResolver(t, nil)
			gets := 0
			client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
				gets++
				return false, nil, nil
			})
			mm := metrics.NewMetricsManager()
			mm.RegisterVolumePoolUnpublishUnknownNodeCountMetric()
			cs, fs := newPublishTestController(t)
			cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
			cs.config.metricsManager = mm
			initial := []file.VolumePoolNfsExportOptions{rw(ipA)}
			setTestVolumeIpAcls(t, fs, initial)
			// The counter is global, so other tests may have counted too.
			unknownNodes := func() float64 {
				return counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_total")
			}
			start := unknownNodes()

			_, err := cs.ControllerPublishVolume(ctx, publishRequest(node, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
			expectCode(t, err, codes.InvalidArgument)
			_, err = cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: node})
			expectCode(t, err, codes.OK)
			if got := unknownNodes() - start; got != 1 {
				t.Errorf("unpublishes from an unknown node counted: %v, want 1", got)
			}
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
				t.Errorf("IP ACLs updated %d times, want 0", got)
			}
			if diff := cmp.Diff(initial, testVolumeIpAcls(t, fs)); diff != "" {
				t.Errorf("IP ACLs changed (-before +after):\n%s", diff)
			}
			if gets != 0 {
				t.Errorf("got the node from the API server %d times, want 0", gets)
			}
		})
	}
}

// TestInformerNodeIPResolver_StaleFallbackEntryKeepsNewerOne checks that when
// cachedNodesWithIPs finds the API-server fallback's entry for an address
// stale, it doesn't remove the entry that NodeIP added for another node
// meanwhile.
func TestInformerNodeIPResolver_StaleFallbackEntryKeepsNewerOne(t *testing.T) {
	ctx := context.Background()
	// node-x had ipA, and the fallback still maps ipA to it, but the cache
	// has it with ipB now. node-y has ipA, and the cache doesn't have it yet.
	nodeX := testNode("node-x", internalIPs(ipB)...)
	nodeY := testNode("node-y", internalIPs(ipA)...)
	r, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeX}, nodeX, nodeY)
	r.recentByIP.Add(ipA, "node-x", recentVolumePoolNodeTTL)
	// While cachedNodesWithIPs reads node-x from the cache, NodeIP gets node-y
	// from the API server and maps ipA to it.
	lister := &hookNodeLister{NodeLister: r.lister}
	lister.onGet = func(name string) {
		if name != "node-x" {
			return
		}
		lister.onGet = nil
		if ip, err := r.NodeIP(ctx, "node-y"); err != nil || ip != ipA {
			t.Errorf("NodeIP(node-y) = %q, %v; want %q, nil", ip, err, ipA)
		}
	}
	r.lister = lister

	if owners, err := r.cachedNodesWithIPs(map[string]struct{}{ipA: {}}); err != nil || len(owners) != 0 {
		t.Errorf("cachedNodesWithIPs(%s) with a stale entry = %v, %v; want empty", ipA, owners, err)
	}
	if lister.onGet != nil {
		t.Fatalf("cachedNodesWithIPs(%s) didn't read node-x from the cache", ipA)
	}
	if owners, err := r.cachedNodesWithIPs(map[string]struct{}{ipA: {}}); err != nil || owners[ipA] != "node-y" {
		t.Errorf("cachedNodesWithIPs(%s) after NodeIP(node-y) = %v, %v; want node-y", ipA, owners, err)
	}
}

// TestInformerNodeIPResolver_WatchSyncsBetweenListAndGet checks that if the
// node informer watch adds a node with ip between cachedNodesWithIPs's List
// scan and its Get check on the recentByIP fallback entry, LiveNodesWithIPs
// returns that node with zero API calls instead of treating the fallback entry
// as stale.
func TestInformerNodeIPResolver_WatchSyncsBetweenListAndGet(t *testing.T) {
	ctx := context.Background()
	nodeA := testNode("node-a", internalIPs(ipA)...)
	nodeY := testNode("node-y", internalIPs(ipB)...)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(nodeA); err != nil {
		t.Fatalf("failed to cache %s: %v", nodeA.Name, err)
	}
	lister := &hookNodeLister{NodeLister: corelisters.NewNodeLister(indexer)}
	lister.onGet = func(name string) {
		if name != "node-y" {
			return
		}
		lister.onGet = nil
		if err := indexer.Add(nodeY); err != nil {
			t.Errorf("failed to add %s to indexer: %v", nodeY.Name, err)
		}
	}
	client := fake.NewSimpleClientset(nodeA, nodeY)
	lists := 0
	client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		lists++
		return false, nil, nil
	})
	r := &informerNodeIPResolver{
		lister:      lister,
		synced:      func() bool { return true },
		client:      client,
		deleted:     utilcache.NewLRUExpireCache(maxDeletedVolumePoolNodes),
		deletedByIP: utilcache.NewLRUExpireCache(maxDeletedVolumePoolNodes),
		recentByIP:  utilcache.NewLRUExpireCache(maxDeletedVolumePoolNodes),
	}
	r.recentByIP.Add(ipB, "node-y", recentVolumePoolNodeTTL)

	owners, err := r.LiveNodesWithIPs(ctx, []string{ipB})
	if err != nil || owners[ipB] != "node-y" {
		t.Fatalf("LiveNodesWithIPs(%s) = %v, %v; want node-y, nil", ipB, owners, err)
	}
	if lists != 0 {
		t.Errorf("API Nodes().List called %d times, want 0", lists)
	}
	if lister.onGet != nil {
		t.Fatalf("LiveNodesWithIPs(%s) didn't consult lister.Get(node-y)", ipB)
	}
	if v, ok := r.recentByIP.Get(ipB); !ok || v.(string) != "node-y" {
		t.Errorf("recentByIP[%s] = %v, %v; want node-y, true", ipB, v, ok)
	}
}

// TestInformerNodeIPResolver_ConcurrentCalls runs the resolver's event handlers
// and lookups concurrently. It guards against deadlocks, such as holding
// recentMu while calling the lister or LiveNodesWithIPs, and lets the race
// detector check any field added later without synchronization. The
// check-then-remove race that recentMu prevents is pinned by
// TestInformerNodeIPResolver_StaleFallbackEntryKeepsNewerOne.
func TestInformerNodeIPResolver_ConcurrentCalls(t *testing.T) {
	ctx := context.Background()
	nodeA := testNode("node-a", internalIPs(ipA)...)
	nodeC := testNode("node-c", internalIPs(ipC)...)
	r, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA, nodeC)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { r.nodeAdded(testNode("node-c", internalIPs(ipC)...)) })
		wg.Go(func() { r.nodeDeleted(testNode("node-gone", internalIPs(ipD)...)) })
		wg.Go(func() { r.nodeUpdated(nodeC, testNode("node-c", internalIPs(ipB)...)) })
		wg.Go(func() { r.NodeIP(ctx, "node-c") })
		wg.Go(func() { r.LiveNodesWithIPs(ctx, []string{ipC, ipD}) })
		wg.Go(func() { r.DeletedNodeIP("node-c") })
		wg.Go(func() { r.PreviousNodeWithIP(ipD) })
	}
	wg.Wait()
	// Whatever order the calls ran in, node-gone's address is remembered.
	if ip, ok := r.DeletedNodeIP("node-gone"); !ok || ip != ipD {
		t.Errorf("DeletedNodeIP(node-gone) = %q, %v; want %q, true", ip, ok, ipD)
	}
	if prev, ok := r.PreviousNodeWithIP(ipD); !ok || prev != "node-gone" {
		t.Errorf("PreviousNodeWithIP(%s) = %q, %v; want node-gone, true", ipD, prev, ok)
	}
}

// TestInformerNodeIPResolver_ForgetPreviousNodeIP checks that IP flaps and
// same-name recreations at the same IP clear remembered deletion/IP-change
// history for that (node, IP), while preserving history when a different node
// reuses an IP or when the same node returns at a different IP.
func TestInformerNodeIPResolver_ForgetPreviousNodeIP(t *testing.T) {
	t.Run("ip_flap_clears_deleted_history_and_fires_event", func(t *testing.T) {
		r, _ := newCachedNodeIPResolver(t, nil)
		var events []string
		r.onEvent = func(ev string) { events = append(events, ev) }

		// node-b flaps 10.0.0.1 -> "" -> 10.0.0.1.
		r.nodeUpdated(testNode("node-b", internalIPs("10.0.0.1")...), testNode("node-b"))
		if ip, ok := r.DeletedNodeIP("node-b"); !ok || ip != "10.0.0.1" {
			t.Fatalf("after IP drop: DeletedNodeIP(node-b) = %q, %v; want 10.0.0.1, true", ip, ok)
		}
		if prev, ok := r.PreviousNodeWithIP("10.0.0.1"); !ok || prev != "node-b" {
			t.Fatalf("after IP drop: PreviousNodeWithIP(10.0.0.1) = %q, %v; want node-b, true", prev, ok)
		}

		r.nodeUpdated(testNode("node-b"), testNode("node-b", internalIPs("10.0.0.1")...))
		if ip, ok := r.DeletedNodeIP("node-b"); ok {
			t.Errorf("after flap recovery: DeletedNodeIP(node-b) = %q, true; want cleared", ip)
		}
		if prev, ok := r.PreviousNodeWithIP("10.0.0.1"); ok {
			t.Errorf("after flap recovery: PreviousNodeWithIP(10.0.0.1) = %q, true; want cleared", prev)
		}
		if diff := cmp.Diff([]string{"update:node-b", "update:node-b"}, events); diff != "" {
			t.Errorf("onEvent mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("flap_or_add_by_different_node_preserves_deleted_owner", func(t *testing.T) {
		r, _ := newCachedNodeIPResolver(t, nil)
		// node-old dies at 10.0.0.1.
		r.nodeDeleted(testNode("node-old", internalIPs("10.0.0.1")...))
		// Different node-new appears via AddFunc and UpdateFunc at 10.0.0.1.
		r.nodeAdded(testNode("node-new", internalIPs("10.0.0.1")...))
		r.nodeUpdated(testNode("node-new"), testNode("node-new", internalIPs("10.0.0.1")...))

		if ip, ok := r.DeletedNodeIP("node-old"); !ok || ip != "10.0.0.1" {
			t.Errorf("DeletedNodeIP(node-old) = %q, %v; want 10.0.0.1, true", ip, ok)
		}
		if prev, ok := r.PreviousNodeWithIP("10.0.0.1"); !ok || prev != "node-old" {
			t.Errorf("PreviousNodeWithIP(10.0.0.1) = %q, %v; want node-old, true", prev, ok)
		}
	})

	t.Run("same_node_returning_at_different_ip_preserves_old_ip", func(t *testing.T) {
		r, _ := newCachedNodeIPResolver(t, nil)
		// node-b lost 10.0.0.1, then returns at 10.0.0.2 (via AddFunc or UpdateFunc).
		r.nodeDeleted(testNode("node-b", internalIPs("10.0.0.1")...))
		r.nodeAdded(testNode("node-b", internalIPs("10.0.0.2")...))
		if ip, ok := r.DeletedNodeIP("node-b"); !ok || ip != "10.0.0.1" {
			t.Errorf("after AddFunc at new IP: DeletedNodeIP(node-b) = %q, %v; want 10.0.0.1, true", ip, ok)
		}
		if prev, ok := r.PreviousNodeWithIP("10.0.0.1"); !ok || prev != "node-b" {
			t.Errorf("after AddFunc at new IP: PreviousNodeWithIP(10.0.0.1) = %q, %v; want node-b, true", prev, ok)
		}

		// Also verify UpdateFunc "" -> 10.0.0.2 preserves deleted[node-b]=10.0.0.1.
		r.nodeUpdated(testNode("node-b"), testNode("node-b", internalIPs("10.0.0.2")...))
		if ip, ok := r.DeletedNodeIP("node-b"); !ok || ip != "10.0.0.1" {
			t.Errorf("after UpdateFunc at new IP: DeletedNodeIP(node-b) = %q, %v; want 10.0.0.1, true", ip, ok)
		}
		if prev, ok := r.PreviousNodeWithIP("10.0.0.1"); !ok || prev != "node-b" {
			t.Errorf("after UpdateFunc at new IP: PreviousNodeWithIP(10.0.0.1) = %q, %v; want node-b, true", prev, ok)
		}
	})

	t.Run("same_name_recreation_at_same_ip_clears_deleted_history_via_informer", func(t *testing.T) {
		ctx := context.Background()
		client := fake.NewSimpleClientset(testNode("node-b", internalIPs("10.0.0.1")...))
		nodes := newVolumePoolNodes(client)
		resolver := nodes.ips.(*informerNodeIPResolver)
		events := make(chan string, 16)
		resolver.onEvent = func(ev string) { events <- ev }

		stopCh := make(chan struct{})
		defer nodes.informers.Shutdown()
		defer close(stopCh)
		nodes.Start(stopCh)
		nodes.informers.WaitForCacheSync(stopCh)
		waitForEvent(t, events, "add:node-b")

		if err := client.CoreV1().Nodes().Delete(ctx, "node-b", metav1.DeleteOptions{}); err != nil {
			t.Fatalf("delete node-b: %v", err)
		}
		waitForEvent(t, events, "delete:node-b")
		if ip, ok := nodes.DeletedNodeIP("node-b"); !ok || ip != "10.0.0.1" {
			t.Fatalf("after delete: DeletedNodeIP(node-b) = %q, %v; want 10.0.0.1, true", ip, ok)
		}
		if prev, ok := nodes.PreviousNodeWithIP("10.0.0.1"); !ok || prev != "node-b" {
			t.Fatalf("after delete: PreviousNodeWithIP(10.0.0.1) = %q, %v; want node-b, true", prev, ok)
		}

		// Recreate node-b with the same name and IP: AddFunc clears deleted history.
		if _, err := client.CoreV1().Nodes().Create(ctx, testNode("node-b", internalIPs("10.0.0.1")...), metav1.CreateOptions{}); err != nil {
			t.Fatalf("recreate node-b: %v", err)
		}
		waitForEvent(t, events, "add:node-b")
		if ip, ok := nodes.DeletedNodeIP("node-b"); ok {
			t.Errorf("after same-name recreation at same IP: DeletedNodeIP(node-b) = %q, true; want cleared", ip)
		}
		if prev, ok := nodes.PreviousNodeWithIP("10.0.0.1"); ok {
			t.Errorf("after same-name recreation at same IP: PreviousNodeWithIP(10.0.0.1) = %q, true; want cleared", prev)
		}
	})
}

// captureKlog sends klog's output to a buffer until the test ends, and returns
// a function that returns what was logged so far.
func captureKlog(t *testing.T) func() string {
	t.Helper()
	return captureKlogMatching(t, "", nil)
}

func captureKlogMatching(t *testing.T, substr string, notify chan<- struct{}) func() string {
	t.Helper()
	buf := &syncBuffer{match: substr, notify: notify}
	klog.SetOutput(buf)
	klog.LogToStderr(false)
	t.Cleanup(func() {
		klog.LogToStderr(true)
		klog.SetOutput(os.Stderr)
	})
	return func() string {
		klog.Flush()
		return buf.String()
	}
}

// syncBuffer is a bytes.Buffer that is safe for concurrent use and optionally
// signals notify when a write contains match.
type syncBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	match  string
	notify chan<- struct{}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	matched := b.notify != nil && b.match != "" && strings.Contains(b.buf.String(), b.match)
	b.mu.Unlock()
	if matched {
		select {
		case b.notify <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
