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
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilcache "k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

const (
	// volumePoolNodeCacheWarnAfter is how long the node cache may take to
	// sync before the controller warns about it. Listing nodes takes
	// seconds at most, so a cache that hasn't synced by then most likely
	// can't list them.
	volumePoolNodeCacheWarnAfter = time.Minute
	// volumePoolNodeCachePollPeriod is how often the controller checks
	// whether the node cache has synced.
	volumePoolNodeCachePollPeriod = 100 * time.Millisecond

	// maxDeletedVolumePoolNodes is how many deleted nodes or nodes whose
	// address changed (and recent API-fallback node IPs) the controller
	// remembers at most.
	maxDeletedVolumePoolNodes = 10000
	// deletedVolumePoolNodeTTL is how long the controller remembers the
	// address of a deleted node, or the previous address of a node whose
	// address changed. An orchestrator unpublishes the volumes of a node that
	// is gone when it stops or moves their workloads, well within this window.
	deletedVolumePoolNodeTTL = 24 * time.Hour
	// recentVolumePoolNodeTTL is how long a node fetched from the API
	// server on a cache miss is remembered by IP while the Node informer
	// watch catches up.
	recentVolumePoolNodeTTL = time.Minute

	// volumePoolNodeSyncWaitTimeout bounds how long LiveNodesWithIPs waits for
	// the Node informer's initial cache sync before returning Unavailable.
	volumePoolNodeSyncWaitTimeout = 15 * time.Second
	// volumePoolNodeSyncWaitPoll is how often LiveNodesWithIPs checks
	// HasSynced while waiting for initial cache sync.
	volumePoolNodeSyncWaitPoll = 50 * time.Millisecond
)

// volumePoolNodes looks up the nodes that volume pool volumes are published
// to. All receiver methods are nil-safe so callers never reach directly into
// the underlying resolver.
type volumePoolNodes struct {
	// informers holds the Node informer behind ips. It is nil when ips needs
	// no informer, as in tests.
	informers informers.SharedInformerFactory
	ips       nodeIPResolver
}

// newVolumePoolNodes returns a volumePoolNodes that looks nodes up through a
// Node informer on kubeClient, and through kubeClient itself when the
// informer's cache can't answer. The informer starts with the controller.
func newVolumePoolNodes(kubeClient kubernetes.Interface) *volumePoolNodes {
	factory := informers.NewSharedInformerFactory(kubeClient, 0)
	return &volumePoolNodes{
		informers: factory,
		ips:       newInformerNodeIPResolver(factory, kubeClient),
	}
}

// Start starts the Node informer that publishing volume pool volumes relies
// on, if there is one, and logs when its cache syncs.
func (n *volumePoolNodes) Start(stopCh <-chan struct{}) {
	if n == nil || n.informers == nil {
		return
	}
	if r, ok := n.ips.(*informerNodeIPResolver); ok {
		r.setStopCh(stopCh)
	}
	n.informers.Start(stopCh)
	go waitForVolumePoolNodeCache(stopCh, n.informers.Core().V1().Nodes().Informer().HasSynced, volumePoolNodeCacheWarnAfter, volumePoolNodeCachePollPeriod)
}

// NodeIP returns the IP address that node nodeName mounts volume pool volumes
// from. The error has the codes that nodeIPResolver.NodeIP returns, or Internal
// if the controller has no Kubernetes client to look up nodes.
func (n *volumePoolNodes) NodeIP(ctx context.Context, nodeName string) (string, error) {
	if n == nil || n.ips == nil {
		return "", status.Error(codes.Internal, "the controller has no Kubernetes client to look up nodes")
	}
	return n.ips.NodeIP(ctx, nodeName)
}

// freshNodeIPResolver is optionally implemented by nodeIPResolver
// implementations backed by a local cache so callers can confirm a node's IP
// directly against the Kubernetes API server when cache state is contradictory.
type freshNodeIPResolver interface {
	NodeIPFresh(ctx context.Context, nodeName string) (string, error)
}

// NodeIPFresh returns the IP address of node nodeName directly from the
// Kubernetes API server when supported by the underlying resolver (bypassing
// any informer cache), falling back to NodeIP otherwise.
func (n *volumePoolNodes) NodeIPFresh(ctx context.Context, nodeName string) (string, error) {
	if n == nil || n.ips == nil {
		return "", status.Error(codes.Internal, "the controller has no Kubernetes client to look up nodes")
	}
	if fresh, ok := n.ips.(freshNodeIPResolver); ok {
		return fresh.NodeIPFresh(ctx, nodeName)
	}
	return n.ips.NodeIP(ctx, nodeName)
}

// LiveNodesWithIPs returns a map from each IPv4 address in ips that is
// currently owned by a live cluster node to that node's name, reading the
// synced Node informer cache (plus the short-lived API-fallback index) with
// zero cluster-wide Nodes().List calls. If the cache has not finished its
// initial sync yet, it waits briefly before returning Unavailable. The error
// has the codes that nodeIPResolver.LiveNodesWithIPs returns, or Internal if
// the controller has no Kubernetes client to look up nodes.
func (n *volumePoolNodes) LiveNodesWithIPs(ctx context.Context, ips []string) (map[string]string, error) {
	if n == nil || n.ips == nil {
		return nil, status.Error(codes.Internal, "the controller has no Kubernetes client to look up nodes")
	}
	return n.ips.LiveNodesWithIPs(ctx, ips)
}

// DeletedNodeIP returns the internal IPv4 address that nodeName had before it
// was last deleted or changed its address, if known (even if another live node
// now holds that address).
func (n *volumePoolNodes) DeletedNodeIP(nodeName string) (string, bool) {
	if n == nil || n.ips == nil {
		return "", false
	}
	return n.ips.DeletedNodeIP(nodeName)
}

// PreviousNodeWithIP returns the name of the node that most recently lost ip
// (by being deleted or changing its address) during this controller's lifetime,
// if known.
func (n *volumePoolNodes) PreviousNodeWithIP(ip string) (string, bool) {
	if n == nil || n.ips == nil {
		return "", false
	}
	return n.ips.PreviousNodeWithIP(ip)
}

// waitForVolumePoolNodeCache waits until synced reports that the node cache
// has synced, or until stopCh is closed, and reports whether the cache synced.
// It logs when the cache syncs, and warns if it hasn't after warnAfter: if the
// controller can't list nodes, the only other trace in its logs is client-go's
// errors about *v1.Node.
func waitForVolumePoolNodeCache(stopCh <-chan struct{}, synced cache.InformerSynced, warnAfter, pollPeriod time.Duration) bool {
	warn := time.NewTimer(warnAfter)
	defer warn.Stop()
	poll := time.NewTicker(pollPeriod)
	defer poll.Stop()
	return waitForVolumePoolNodeCacheLoop(stopCh, synced, warnAfter, warn.C, poll.C)
}

func waitForVolumePoolNodeCacheLoop(stopCh <-chan struct{}, synced cache.InformerSynced, warnAfter time.Duration, warnCh, pollCh <-chan time.Time) bool {
	start := time.Now()
	for !synced() {
		select {
		case <-stopCh:
			return false
		case <-warnCh:
			klog.Warningf("The node cache for publishing Volume Pool volumes has not synced after %v. Until it does, ControllerPublishVolume and ControllerUnpublishVolume of Volume Pool volumes get each node from the API server. Check that the controller's service account can list and watch nodes, and look for errors about *v1.Node in these logs.", warnAfter)
		case <-pollCh:
		}
	}
	klog.Infof("The node cache for publishing Volume Pool volumes synced after %v", time.Since(start).Round(time.Millisecond))
	return true
}

// nodeIPResolver looks up the IP address that a Kubernetes node mounts NFS
// shares from. A volume pool volume's IP ACLs must allow that address.
type nodeIPResolver interface {
	// NodeIP returns the node's internal IPv4 address. The error has code
	// InvalidArgument if nodeName isn't a valid node name, NotFound if the
	// node does not exist, FailedPrecondition if it has no internal IPv4
	// address, Internal if the node cache fails, Canceled or
	// DeadlineExceeded if ctx ends or the request to the API server times
	// out, and Unavailable if the API server fails otherwise.
	NodeIP(ctx context.Context, nodeName string) (string, error)
	// LiveNodesWithIPs returns a map from each internal IPv4 address in ips
	// currently owned by a live cluster node to that node's name, using the
	// synced node cache and short-lived API-fallback index. The error has code
	// Internal if the node cache fails, Canceled or DeadlineExceeded if ctx
	// ends, and Unavailable if the node cache has not synced yet.
	LiveNodesWithIPs(ctx context.Context, ips []string) (map[string]string, error)
	// DeletedNodeIP returns the internal IPv4 address that nodeName had before
	// it was last deleted or changed its address, if that was recently, even
	// if another live node now holds that address. ok is false otherwise.
	DeletedNodeIP(nodeName string) (ip string, ok bool)
	// PreviousNodeWithIP returns the name of the node that most recently lost
	// ip (by deletion or IP change) during this controller's lifetime, if that
	// was recently. ok is false otherwise.
	PreviousNodeWithIP(ip string) (nodeName string, ok bool)
}

// informerNodeIPResolver looks nodes up in a Node informer's cache, so that a
// lookup usually makes no API call. When the cache can't answer, because it
// hasn't synced yet or doesn't have the node yet, it gets the node from the API
// server and remembers its IP briefly while the informer watch catches up. It
// also remembers the addresses of the nodes that the informer sees deleted, and
// the previous addresses of the nodes that it sees change their address.
type informerNodeIPResolver struct {
	lister corelisters.NodeLister
	synced cache.InformerSynced
	client kubernetes.Interface
	// deletedMu serializes updates and check-and-removes across deleted and
	// deletedByIP so both maps stay consistent without ever holding deletedMu
	// across recentMu, lister, or API server calls.
	deletedMu sync.Mutex
	// deleted maps the names of nodes that were recently deleted or changed
	// their address to the internal IPv4 addresses they had before.
	deleted *utilcache.LRUExpireCache
	// deletedByIP maps internal IPv4 addresses recently lost by a deleted or
	// IP-changed node to that node's name.
	deletedByIP *utilcache.LRUExpireCache
	// recentByIP maps internal IPv4 addresses to node names resolved via
	// single-node API-server fallback (NodeIP / NodeIPFresh) so cache lookups
	// recognize newly joined nodes before the informer watch delivers them.
	recentByIP *utilcache.LRUExpireCache
	// recentMu serializes the changes to recentByIP, so that an entry that
	// is removed because it is stale is the one that was checked, not one
	// that an API fallback added since. It is never held while calling the
	// lister or the API server.
	recentMu sync.Mutex
	// stopMu guards stopCh, captured when volumePoolNodes.Start starts the
	// informer so initial-sync waits exit promptly on shutdown.
	stopMu sync.Mutex
	stopCh <-chan struct{}
	// syncWaitTimeout and syncWaitPoll override the default initial-sync wait
	// timeout and poll interval when positive (used by unit tests).
	syncWaitTimeout time.Duration
	syncWaitPoll    time.Duration
	// onEvent, if set in tests, is invoked after nodeAdded, nodeUpdated, or
	// nodeDeleted finishes recording state so informer tests can synchronize
	// without sleep.
	onEvent func(event string)
}

// newInformerNodeIPResolver returns a resolver backed by factory's Node
// informer, and by client when the informer's cache can't answer. The cache
// keeps only what NodeIP reads; see stripVolumePoolNode.
func newInformerNodeIPResolver(factory informers.SharedInformerFactory, client kubernetes.Interface) *informerNodeIPResolver {
	nodes := factory.Core().V1().Nodes()
	informer := nodes.Informer()
	if err := informer.SetTransform(stripVolumePoolNode); err != nil {
		// SetTransform fails only if the informer has already started, and
		// the factory starts later, with the controller.
		klog.Warningf("The node cache for publishing Volume Pool volumes keeps whole Node objects: %v", err)
	}
	r := &informerNodeIPResolver{
		lister:      nodes.Lister(),
		synced:      informer.HasSynced,
		client:      client,
		deleted:     utilcache.NewLRUExpireCache(maxDeletedVolumePoolNodes),
		deletedByIP: utilcache.NewLRUExpireCache(maxDeletedVolumePoolNodes),
		recentByIP:  utilcache.NewLRUExpireCache(maxDeletedVolumePoolNodes),
	}
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: r.nodeAdded, UpdateFunc: r.nodeUpdated, DeleteFunc: r.nodeDeleted}); err != nil {
		// AddEventHandler fails only once the informer has stopped.
		klog.Warningf("Unpublishing Volume Pool volumes won't know the previous addresses of nodes that are deleted or change their address: %v", err)
	}
	return r
}

// nodeAdded clears remembered deletion/IP-change history when a node appears
// (for example, same-name recreation) with the same name and internal IPv4
// address.
func (r *informerNodeIPResolver) nodeAdded(obj interface{}) {
	node, ok := obj.(*v1.Node)
	if !ok {
		return
	}
	if ip, err := nodeInternalIPv4(node); err == nil {
		r.forgetPreviousNodeIP(node.Name, ip)
	}
	if r.onEvent != nil {
		r.onEvent("add:" + node.Name)
	}
}

// nodeDeleted remembers the internal IPv4 address of obj, a deleted Node or the
// tombstone of one.
func (r *informerNodeIPResolver) nodeDeleted(obj interface{}) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	node, ok := obj.(*v1.Node)
	if !ok {
		return
	}
	if ip, err := nodeInternalIPv4(node); err == nil {
		r.rememberPreviousNodeIP(node.Name, ip)
	}
	if r.onEvent != nil {
		r.onEvent("delete:" + node.Name)
	}
}

// nodeUpdated remembers the internal IPv4 address that a Node had before an
// update changed it or removed it, as nodeDeleted does for a deleted Node: the
// node may have left that address in a volume's IP ACLs. When an update sets
// or restores an internal IPv4 address (including flap recovery from "" to an
// address), it clears any matching remembered history for (name, newIP).
// oldObj and newObj are the Node before and after the update; anything else is
// ignored.
func (r *informerNodeIPResolver) nodeUpdated(oldObj, newObj interface{}) {
	oldNode, ok := oldObj.(*v1.Node)
	if !ok {
		return
	}
	newNode, ok := newObj.(*v1.Node)
	if !ok {
		return
	}
	oldIP, oldErr := nodeInternalIPv4(oldNode)
	newIP, newErr := nodeInternalIPv4(newNode)
	if oldErr == nil && newErr == nil && newIP == oldIP {
		return
	}
	if oldErr != nil && newErr != nil {
		return
	}
	if oldErr == nil {
		r.rememberPreviousNodeIP(oldNode.Name, oldIP)
	}
	if newErr == nil {
		r.forgetPreviousNodeIP(newNode.Name, newIP)
	}
	if r.onEvent != nil {
		r.onEvent("update:" + oldNode.Name)
	}
}

// rememberPreviousNodeIP remembers that node name had the internal IPv4
// address ip until it was deleted or its address changed, replacing any address
// remembered for it before, and forgets the API-server fallback's entry that
// maps ip to the node, if there is one.
func (r *informerNodeIPResolver) rememberPreviousNodeIP(name, ip string) {
	r.deletedMu.Lock()
	if r.deleted != nil {
		r.deleted.Add(name, ip, deletedVolumePoolNodeTTL)
	}
	if r.deletedByIP != nil {
		r.deletedByIP.Add(ip, name, deletedVolumePoolNodeTTL)
	}
	r.deletedMu.Unlock()
	r.forgetRecentNodeIP(name, ip)
}

// forgetPreviousNodeIP clears remembered deletion/IP-change history for
// (name, ip) when the same node reappears or recovers at the same IP. It never
// clears deleted[name] when name returns with a different IP (unpublish still
// needs its old IP) and never clears deleted[other] or deletedByIP[ip] when a
// different node takes ip (isStaleReusedIP still needs the previous owner).
func (r *informerNodeIPResolver) forgetPreviousNodeIP(name, ip string) {
	r.deletedMu.Lock()
	defer r.deletedMu.Unlock()
	if r.deleted != nil {
		if v, ok := r.deleted.Get(name); ok && v.(string) == ip {
			r.deleted.Remove(name)
		}
	}
	if r.deletedByIP != nil {
		if v, ok := r.deletedByIP.Get(ip); ok && v.(string) == name {
			r.deletedByIP.Remove(ip)
		}
	}
}

// forgetRecentNodeIP removes the API-server fallback's entry for ip if it still
// maps ip to node name.
func (r *informerNodeIPResolver) forgetRecentNodeIP(name, ip string) {
	if r.recentByIP == nil {
		return
	}
	r.recentMu.Lock()
	defer r.recentMu.Unlock()
	if v, ok := r.recentByIP.Get(ip); ok && v.(string) == name {
		r.recentByIP.Remove(ip)
	}
}

// DeletedNodeIP returns the address that nodeDeleted or nodeUpdated remembered
// for nodeName, the one that the node had before it was last deleted or changed
// its address, even if another live node now holds that address. Callers decide
// whether to preserve the IP based on volume publish ownership.
func (r *informerNodeIPResolver) DeletedNodeIP(nodeName string) (string, bool) {
	r.deletedMu.Lock()
	defer r.deletedMu.Unlock()
	if r.deleted == nil {
		return "", false
	}
	v, ok := r.deleted.Get(nodeName)
	if !ok {
		return "", false
	}
	return v.(string), true
}

// PreviousNodeWithIP returns the name of the node that most recently lost ip
// via nodeDeleted or nodeUpdated.
func (r *informerNodeIPResolver) PreviousNodeWithIP(ip string) (string, bool) {
	r.deletedMu.Lock()
	defer r.deletedMu.Unlock()
	if r.deletedByIP == nil {
		return "", false
	}
	v, ok := r.deletedByIP.Get(ip)
	if !ok {
		return "", false
	}
	return v.(string), true
}

func (r *informerNodeIPResolver) setStopCh(stopCh <-chan struct{}) {
	r.stopMu.Lock()
	r.stopCh = stopCh
	r.stopMu.Unlock()
}

func (r *informerNodeIPResolver) getStopCh() <-chan struct{} {
	r.stopMu.Lock()
	ch := r.stopCh
	r.stopMu.Unlock()
	return ch
}

func (r *informerNodeIPResolver) isSynced() bool {
	return r.synced != nil && r.synced()
}

// waitForSync waits until the Node informer cache completes its initial sync,
// or until ctx ends, stopCh closes, or the bounded sync wait timeout expires.
func (r *informerNodeIPResolver) waitForSync(ctx context.Context) error {
	if r.isSynced() {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return status.FromContextError(ctxErr).Err()
	}
	timeout := r.syncWaitTimeout
	if timeout <= 0 {
		timeout = volumePoolNodeSyncWaitTimeout
	}
	poll := r.syncWaitPoll
	if poll <= 0 {
		poll = volumePoolNodeSyncWaitPoll
	}
	stopCh := r.getStopCh()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for !r.isSynced() {
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-stopCh:
			if ctxErr := ctx.Err(); ctxErr != nil {
				return status.FromContextError(ctxErr).Err()
			}
			if r.isSynced() {
				return nil
			}
			return status.Error(codes.Unavailable, "the node cache is not synced yet")
		case <-timer.C:
			if ctxErr := ctx.Err(); ctxErr != nil {
				return status.FromContextError(ctxErr).Err()
			}
			if r.isSynced() {
				return nil
			}
			return status.Error(codes.Unavailable, "the node cache is not synced yet")
		case <-ticker.C:
		}
	}
	return nil
}

// LiveNodesWithIPs resolves which IPv4 addresses in ips belong to live cluster
// nodes from the synced Node informer cache and short-lived recentByIP index,
// without issuing cluster-wide Nodes().List calls. If the cache has not synced
// yet, it waits briefly (bounded by ctx, stopCh, and syncWaitTimeout) before
// returning Unavailable.
func (r *informerNodeIPResolver) LiveNodesWithIPs(ctx context.Context, ips []string) (map[string]string, error) {
	if len(ips) == 0 {
		return nil, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, status.FromContextError(ctxErr).Err()
	}
	if !r.isSynced() {
		if err := r.waitForSync(ctx); err != nil {
			return nil, err
		}
	}
	wanted := make(map[string]struct{}, len(ips))
	for _, raw := range ips {
		wanted[singleIPRangeAddress(raw)] = struct{}{}
	}
	return r.cachedNodesWithIPs(wanted)
}

// cachedNodesWithIPs checks the synced informer lister and recentByIP fallback
// for the addresses in wanted without making API calls.
func (r *informerNodeIPResolver) cachedNodesWithIPs(wanted map[string]struct{}) (map[string]string, error) {
	nodes, err := r.lister.List(labels.Everything())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to list nodes from the node cache: %v", err)
	}
	owners := make(map[string]string, len(wanted))
	for _, node := range nodes {
		if nodeIP, err := nodeInternalIPv4(node); err == nil {
			if _, ok := wanted[nodeIP]; ok {
				owners[nodeIP] = node.Name
			}
		}
	}
	if r.recentByIP == nil || len(owners) == len(wanted) {
		return owners, nil
	}
	for ip := range wanted {
		if _, found := owners[ip]; found {
			continue
		}
		v, ok := r.recentByIP.Get(ip)
		if !ok {
			continue
		}
		name := v.(string)
		cached, err := r.lister.Get(name)
		if err != nil {
			owners[ip] = name
			continue
		}
		cachedIP, ipErr := nodeInternalIPv4(cached)
		if ipErr != nil {
			// The informer cached the node before Status.Addresses populated its
			// InternalIP; retain the recent fallback entry.
			owners[ip] = name
			continue
		}
		if cachedIP == ip {
			// The informer watch synced this node with ip between List and Get.
			owners[ip] = name
			continue
		}
		// The synced informer cache already contains this node with a different
		// IPv4 address, so the fallback entry is stale. An API fallback may
		// have mapped ip to another node since it was read, so remove it only
		// if it still maps ip to this node.
		r.forgetRecentNodeIP(name, ip)
	}
	return owners, nil
}

// stripVolumePoolNode returns a copy of the Node obj with only what NodeIP
// needs: its name, resource version and addresses. A whole Node also holds its
// conditions, images, labels and annotations, many kilobytes in all, and every
// controller replica caches every node. Anything else is returned unchanged,
// such as the tombstone of a node deleted while the informer was disconnected,
// which holds the node as cached.
func stripVolumePoolNode(obj interface{}) (interface{}, error) {
	node, ok := obj.(*v1.Node)
	if !ok {
		return obj, nil
	}
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:            node.Name,
			ResourceVersion: node.ResourceVersion,
		},
		Status: v1.NodeStatus{
			Addresses: slices.Clone(node.Status.Addresses),
		},
	}, nil
}

// NodeIP returns the internal IPv4 address of node nodeName: from the node
// cache if it has the node with an address, and otherwise from the API server.
func (r *informerNodeIPResolver) NodeIP(ctx context.Context, nodeName string) (string, error) {
	// Kubernetes node names are DNS-1123 subdomains. client-go refuses a name
	// such as "a/b" before it sends a request, with an error that would be
	// returned as Unavailable, which callers retry forever.
	if errs := validation.IsDNS1123Subdomain(nodeName); len(errs) > 0 {
		return "", status.Errorf(codes.InvalidArgument, "invalid node name %q: %s", nodeName, strings.Join(errs, "; "))
	}
	if r.isSynced() {
		node, err := r.lister.Get(nodeName)
		if err == nil {
			if ip, err := nodeInternalIPv4(node); err == nil {
				return ip, nil
			}
			// The cache can lag the node's status, so the node may have an
			// address by now: get it from the API server below.
		} else if !apierrors.IsNotFound(err) {
			return "", status.Errorf(codes.Internal, "failed to get node %q from the node cache: %v", nodeName, err)
		}
	}
	// The cache hasn't synced yet, has the node without an address, or doesn't
	// have it: it was added after the cache last heard from the API server, or
	// it doesn't exist. A GET without a resource version reads the node's
	// latest state.
	ip, err := r.nodeIPFromAPIServer(ctx, nodeName)
	if err == nil {
		klog.V(4).Infof("Got node %q from the API server: the node cache hasn't synced, doesn't have it yet, or has it without an address", nodeName)
	}
	return ip, err
}

// NodeIPFresh returns the internal IPv4 address of node nodeName directly from
// the Kubernetes API server, bypassing the informer lister cache.
func (r *informerNodeIPResolver) NodeIPFresh(ctx context.Context, nodeName string) (string, error) {
	if errs := validation.IsDNS1123Subdomain(nodeName); len(errs) > 0 {
		return "", status.Errorf(codes.InvalidArgument, "invalid node name %q: %s", nodeName, strings.Join(errs, "; "))
	}
	return r.nodeIPFromAPIServer(ctx, nodeName)
}

func (r *informerNodeIPResolver) nodeIPFromAPIServer(ctx context.Context, nodeName string) (string, error) {
	if r.client == nil {
		return "", status.Error(codes.Unavailable, "cannot verify live node: no Kubernetes client is configured")
	}
	node, err := r.client.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		switch {
		case apierrors.IsNotFound(err):
			return "", status.Errorf(codes.NotFound, "node %q not found", nodeName)
		case ctx.Err() != nil:
			return "", status.Errorf(status.FromContextError(ctx.Err()).Code(), "failed to get node %q: %v", nodeName, err)
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return "", status.Errorf(status.FromContextError(err).Code(), "failed to get node %q: %v", nodeName, err)
		default:
			return "", status.Errorf(codes.Unavailable, "failed to get node %q: %v", nodeName, err)
		}
	}
	ip, err := nodeInternalIPv4(node)
	if err == nil && r.recentByIP != nil {
		r.recentMu.Lock()
		r.recentByIP.Add(ip, node.Name, recentVolumePoolNodeTTL)
		r.recentMu.Unlock()
	}
	return ip, err
}

// nodeInternalIPv4 returns the first InternalIP address of node that is a pure
// IPv4 global unicast address (rejecting IPv6 and IPv4-mapped IPv6 forms). The
// NFS client on the node uses that address, because volume pool volumes are
// mounted from the host network. An address that a client can't have, such as
// 0.0.0.0 or a loopback, broadcast, multicast or link-local address that a
// misconfigured node reports, is skipped, so that publishing never puts it in a
// volume's IP ACLs.
func nodeInternalIPv4(node *v1.Node) (string, error) {
	for _, addr := range node.Status.Addresses {
		if addr.Type != v1.NodeInternalIP {
			continue
		}
		if ip, err := netip.ParseAddr(addr.Address); err == nil && ip.Is4() && ip.IsGlobalUnicast() {
			return ip.String(), nil
		}
	}
	return "", status.Errorf(codes.FailedPrecondition, "node %q has no internal IPv4 address", node.Name)
}
