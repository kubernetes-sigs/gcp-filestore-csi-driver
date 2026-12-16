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
	"cmp"
	"container/list"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/util"
)

const (
	// volumePoolFreezeThawDisabledPhrase is the part, in lower case, of the
	// API's answer to an IP ACL update, a state change or an unfreeze from a
	// project that may not use the API's freeze and thaw calls, which IP ACL
	// updates also need: "Volume Freeze and Thaw APIs are not enabled".
	volumePoolFreezeThawDisabledPhrase = "freeze and thaw apis are not enabled"

	// volumePoolFreezeThawAllowlistHint is the hint that the errors for that
	// answer carry, whichever call got it: retrying doesn't help until the
	// project is allowlisted.
	volumePoolFreezeThawAllowlistHint = "the project must be allowlisted for the Volume Freeze and Thaw APIs"

	// volumePoolUnfreezeRegetTimeout bounds the re-GET performed inside the
	// detached unfreeze goroutine after a non-busy, non-allowlist
	// FAILED_PRECONDITION so a hung HTTP request cannot hold the volume lock
	// indefinitely.
	volumePoolUnfreezeRegetTimeout = 30 * time.Second

	methodControllerPublishVolume   = "ControllerPublishVolume"
	methodControllerUnpublishVolume = "ControllerUnpublishVolume"

	// maxTrackedPublishedVolumePoolVolumes bounds the in-memory publish
	// ownership tracker in case volumes are deleted out of band without
	// DeleteVolume or ControllerUnpublishVolume.
	maxTrackedPublishedVolumePoolVolumes = 100000
)

type volumePoolPublishedEntry struct {
	volume string
	nodes  map[string]string // nodeName -> internal IPv4 address
}

// volumePoolPublishedTracker records which nodes this controller process
// published to each Volume Pool volume (volumeName -> nodeName -> IPv4).
// The zero value is ready to use and safe for concurrent access.
type volumePoolPublishedTracker struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	order   list.List
	maxSize int
}

func (t *volumePoolPublishedTracker) limit() int {
	if t.maxSize > 0 {
		return t.maxSize
	}
	return maxTrackedPublishedVolumePoolVolumes
}

// record stores that volume is published to nodeName at ip. When exclusive is
// true (single-node publish), any previous node records for volume are
// replaced; otherwise entries whose recorded IP is in evictedIPs or whose node
// name is in prunedNodes are removed before recording nodeName.
func (t *volumePoolPublishedTracker) record(volume, nodeName, ip string, exclusive bool, evictedIPs, prunedNodes []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = make(map[string]*list.Element)
	}
	if el, ok := t.entries[volume]; ok {
		entry := el.Value.(*volumePoolPublishedEntry)
		if exclusive {
			entry.nodes = map[string]string{nodeName: ip}
		} else {
			for _, evictedIP := range evictedIPs {
				for n, recordedIP := range entry.nodes {
					if n != nodeName && recordedIP == evictedIP {
						delete(entry.nodes, n)
					}
				}
			}
			for _, prunedNode := range prunedNodes {
				if prunedNode != nodeName {
					delete(entry.nodes, prunedNode)
				}
			}
			entry.nodes[nodeName] = ip
		}
		t.order.MoveToFront(el)
		return
	}
	if t.order.Len() >= t.limit() {
		if back := t.order.Back(); back != nil {
			t.order.Remove(back)
			delete(t.entries, back.Value.(*volumePoolPublishedEntry).volume)
		}
	}
	el := t.order.PushFront(&volumePoolPublishedEntry{
		volume: volume,
		nodes:  map[string]string{nodeName: ip},
	})
	t.entries[volume] = el
}

func (t *volumePoolPublishedTracker) forgetNode(volume, nodeName string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	el, ok := t.entries[volume]
	if !ok {
		return
	}
	entry := el.Value.(*volumePoolPublishedEntry)
	delete(entry.nodes, nodeName)
	if len(entry.nodes) == 0 {
		t.order.Remove(el)
		delete(t.entries, volume)
	}
}

func (t *volumePoolPublishedTracker) forgetNodeAndIPs(volume, nodeName string, removedIPs ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	el, ok := t.entries[volume]
	if !ok {
		return
	}
	entry := el.Value.(*volumePoolPublishedEntry)
	delete(entry.nodes, nodeName)
	for _, removedIP := range removedIPs {
		for n, recordedIP := range entry.nodes {
			if recordedIP == removedIP {
				delete(entry.nodes, n)
			}
		}
	}
	if len(entry.nodes) == 0 {
		t.order.Remove(el)
		delete(t.entries, volume)
	}
}

func (t *volumePoolPublishedTracker) forgetVolume(volume string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	el, ok := t.entries[volume]
	if !ok {
		return
	}
	t.order.Remove(el)
	delete(t.entries, volume)
}

func (t *volumePoolPublishedTracker) nodeIP(volume, nodeName string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	el, ok := t.entries[volume]
	if !ok {
		return "", false
	}
	ip, ok := el.Value.(*volumePoolPublishedEntry).nodes[nodeName]
	if ok {
		t.order.MoveToFront(el)
	}
	return ip, ok
}

func (t *volumePoolPublishedTracker) isPublishedToNode(volume, nodeName, ip string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	el, ok := t.entries[volume]
	if !ok {
		return false
	}
	recordedIP, ok := el.Value.(*volumePoolPublishedEntry).nodes[nodeName]
	if ok && recordedIP == ip {
		t.order.MoveToFront(el)
		return true
	}
	return false
}

func (t *volumePoolPublishedTracker) otherPublishedNodesWithIP(volume, excludeNode, ip string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	el, ok := t.entries[volume]
	if !ok {
		return nil
	}
	var matches []string
	for n, recordedIP := range el.Value.(*volumePoolPublishedEntry).nodes {
		if n != excludeNode && recordedIP == ip {
			matches = append(matches, n)
		}
	}
	if len(matches) > 0 {
		t.order.MoveToFront(el)
		slices.Sort(matches)
	}
	return matches
}

// ControllerPublishVolume lets the node req.NodeId mount the volume. Only volume
// pool volumes restrict NFS access per node: publishing one puts the node's IP
// address in the volume's IP ACLs. With --feature-volume-pool-warm, publishing
// a COLD volume unfreezes it and publishing a WARM one makes it HOT; without
// the flag, both return FailedPrecondition without mutating the volume. The
// publish context of a volume pool volume holds the volume's mount point,
// which NodeStageVolume mounts. Volume IDs that start with "volumepool://" in
// another case are rejected with InvalidArgument rather than ignored. Other
// volumes need no publishing.
//
// Without the Volume Pools feature, the controller doesn't advertise
// PUBLISH_UNPUBLISH_VOLUME, and the call returns Unimplemented, whatever the
// request.
func (s *controllerServer) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	if !s.volumePoolsEnabled() {
		return nil, status.Error(codes.Unimplemented, "ControllerPublishVolume is supported only with the Volume Pools feature")
	}
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume volume ID must be provided")
	}
	if req.GetNodeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerPublishVolume node ID must be provided")
	}
	if err := s.config.driver.validateVolumeCapability(req.GetVolumeCapability()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "ControllerPublishVolume volume capability is invalid: %v", err)
	}
	if !hasVolumePoolURLScheme(volumeID) {
		return &csi.ControllerPublishVolumeResponse{}, nil
	}

	start := time.Now()
	vol, err := s.publishVolumePoolVolume(ctx, req)
	s.config.metricsManager.RecordOperationMetrics(err, methodControllerPublishVolume, modeVolumePool, time.Since(start))
	if err != nil {
		return nil, err
	}
	// The mount point can differ from the one in the volume context: an
	// unfrozen volume is on another share, and a volume created WARM had
	// none. Every publish returns the volume's current one, so that a retry
	// after a publish that unfroze the volume gets it too.
	return &csi.ControllerPublishVolumeResponse{
		PublishContext: map[string]string{
			attrIP:     vol.IpAddress,
			attrVolume: vol.MountName,
		},
	}, nil
}

// ControllerUnpublishVolume takes away the node req.NodeId's access to the
// volume. For a volume pool volume, the node's IP address is removed from the
// volume's IP ACLs, and so is the address that the node had before it was last
// deleted or changed its address, if that was recently: the node may be gone,
// or GKE may have created it again with another address. An empty node ID
// removes every entry. With --feature-volume-pool-warm, emptying the IP ACLs
// of a serving-state volume (or finding a serving-state volume whose IP ACLs
// are already empty) moves the volume to WARM so it can be automatically frozen
// after the pool's auto_freeze_delay. If the node's address is unknown
// (or the node ID isn't a valid node name) and the volume's IP ACLs are
// non-empty, the controller leaves the IP ACLs unchanged, logs a warning,
// increments the unknown-node metric, and returns OK (a documented deviation
// from the CSI spec so orchestrators can finish unpublishing gone nodes).
// Volume IDs that start with "volumepool://" in another case are rejected with
// InvalidArgument rather than ignored. Other volumes need no unpublishing.
//
// Without the Volume Pools feature, the call returns Unimplemented, like
// ControllerPublishVolume.
func (s *controllerServer) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	if !s.volumePoolsEnabled() {
		return nil, status.Error(codes.Unimplemented, "ControllerUnpublishVolume is supported only with the Volume Pools feature")
	}
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerUnpublishVolume volume ID must be provided")
	}
	if !hasVolumePoolURLScheme(volumeID) {
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}

	start := time.Now()
	err := s.unpublishVolumePoolVolume(ctx, req)
	s.config.metricsManager.RecordOperationMetrics(err, methodControllerUnpublishVolume, modeVolumePool, time.Since(start))
	if err != nil {
		return nil, err
	}
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// publishVolumePoolVolume publishes the volume pool volume req.VolumeId to the
// node req.NodeId, and returns the volume, with the mount point that the node
// mounts. A HOT volume gets the node's IP address in its IP ACLs; with
// --feature-volume-pool-warm, a WARM one is made HOT and a COLD one is
// unfrozen, with the node's entry as their IP ACLs.
func (s *controllerServer) publishVolumePoolVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*file.PoolVolume, error) {
	volumeID, nodeID := req.GetVolumeId(), req.GetNodeId()
	name, err := volumePoolVolumeNameFromID(volumeID)
	if err != nil {
		return nil, err
	}
	unlock, err := s.lockVolumePoolVolume(name)
	if err != nil {
		return nil, err
	}
	// An unfreeze takes the lock over, and releases it when it ends.
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()

	nodeIP, err := s.config.volumePoolNodes.NodeIP(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	vol, err := s.config.fileService.GetVolumePoolVolume(ctx, name)
	if err != nil {
		return nil, volumePoolStatusError(err)
	}
	if vol == nil {
		return nil, status.Errorf(codes.Internal, "the Volume Pool API returned no volume for %q", name)
	}

	mode := req.GetVolumeCapability().GetAccessMode().GetMode()
	rule := volumePoolNodeIpAcl(nodeIP, req.GetReadonly() || isReadOnlyAccessMode(mode))
	if s.volumePoolWarmEnabled() {
		// A WARM or COLD volume is exported to no client, so its target IP ACLs
		// are the requesting node's entry alone, bypassing planVolumePoolPublish.
		switch vol.State {
		case file.VolumePoolVolumeStateWarm:
			if len(vol.IpAcls) > 0 {
				klog.Warningf("WARM Volume Pool volume %q has unexpected IP ACLs %s; replacing them with node %q (%s) only", name, volumePoolIpAclsString(vol.IpAcls), nodeID, nodeIP)
			}
			return s.makeVolumePoolVolumeHot(ctx, name, nodeID, nodeIP, []file.VolumePoolNfsExportOptions{rule})
		case file.VolumePoolVolumeStateCold:
			if len(vol.IpAcls) > 0 {
				klog.Warningf("COLD Volume Pool volume %q has unexpected IP ACLs %s; replacing them with node %q (%s) only", name, volumePoolIpAclsString(vol.IpAcls), nodeID, nodeIP)
			}
			handoff := unlock
			unlock = nil
			return s.unfreezeVolumePoolVolume(ctx, name, nodeID, nodeIP, []file.VolumePoolNfsExportOptions{rule}, handoff)
		}
	}

	// The API changes the IP ACLs only of a volume that can be mounted, so a
	// volume that isn't handled above gets CreateVolume's check: WARM or COLD
	// without --feature-volume-pool-warm gives FailedPrecondition, and a volume
	// that is still being created or has no mount point gives Aborted.
	if err := checkVolumePoolVolumeMountable(vol); err != nil {
		return nil, err
	}
	acls, others, err := s.planVolumePoolPublish(ctx, name, nodeID, mode, vol.IpAcls, rule)
	if err != nil {
		return nil, err
	}
	if equalVolumePoolIpAcls(acls, vol.IpAcls) {
		s.published.record(name, nodeID, nodeIP, isSingleNodeAccessMode(mode), nil, s.staleReusedNodes(name, nodeIP, nodeID))
		klog.V(4).Infof("Volume Pool volume %q is already published to node %q (%s)", name, nodeID, nodeIP)
		return vol, nil
	}
	updated, err := s.updateVolumePoolIpAcls(ctx, name, acls)
	if err != nil {
		return nil, err
	}
	if !isVolumePoolStateServingMountPoint(updated.State) {
		return nil, status.Errorf(codes.Internal, "unexpected UpdateVolume response for volume %q: state %q after an IP ACL update, want a state with a mount point", name, updated.State)
	}
	s.published.record(name, nodeID, nodeIP, isSingleNodeAccessMode(mode), uniqueSingleIPs(others), s.staleReusedNodes(name, nodeIP, nodeID))
	evictedOthers := withoutIPRange(others, nodeIP)
	if len(evictedOthers) > 0 {
		klog.Warningf("event=volumepool_publish_stale_acl_evicted Published Volume Pool volume %q to node %q (%s), removing stale entry %s left by a node that is gone", name, nodeID, nodeIP, strings.Join(evictedOthers, ", "))
		s.config.metricsManager.RecordVolumePoolPublishEviction()
	}
	klog.Infof("Published Volume Pool volume %q to node %q (%s): its IP ACLs went from %s to %s", name, nodeID, nodeIP, volumePoolIpAclsString(vol.IpAcls), volumePoolIpAclsString(acls))
	// An IP ACL update doesn't move the volume, so if the response has no
	// mount point, the one that the volume had is still current.
	if !hasVolumePoolMountPoint(updated) {
		updated.IpAddress, updated.MountName = vol.IpAddress, vol.MountName
	}
	return updated, nil
}

// makeVolumePoolVolumeHot makes the WARM volume name HOT with the IP ACLs acls,
// which publish it to the node nodeID, and returns it. The API changes the IP
// ACLs of a WARM volume only together with its state. If the volume changed
// state concurrently (for example, auto-frozen to COLD between GET and PATCH),
// this returns Aborted so the caller retries; if the re-GET fails, its error
// is propagated via volumePoolStatusError instead of falling back to permanent
// FailedPrecondition.
func (s *controllerServer) makeVolumePoolVolumeHot(ctx context.Context, name, nodeID, nodeIP string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
	vol, err := s.config.fileService.UpdateVolumePoolVolumeState(ctx, name, file.VolumePoolVolumeStateHot, acls)
	if err != nil {
		if file.IsFailedPreconditionErr(err) && !isVolumePoolVolumeBusy(err) && !isVolumePoolFreezeThawDisabled(err) {
			current, getErr := s.config.fileService.GetVolumePoolVolume(ctx, name)
			if getErr != nil {
				return nil, volumePoolStatusError(getErr)
			}
			if current == nil {
				return nil, status.Errorf(codes.Internal, "the Volume Pool API returned no volume for %q", name)
			}
			if current.State != file.VolumePoolVolumeStateWarm {
				return nil, status.Errorf(codes.Aborted, "Volume Pool volume %q changed state from WARM to %s while publishing it; retry", name, current.State)
			}
		}
		return nil, volumePoolStateChangeError(fmt.Sprintf("make WARM volume %q HOT", name), err)
	}
	if err := checkVolumePoolVolumeHot("UpdateVolume", name, vol, acls); err != nil {
		return nil, err
	}
	s.published.record(name, nodeID, nodeIP, true, nil, nil)
	klog.Infof("Made WARM Volume Pool volume %q HOT to publish it to node %q: its mount point is %s:/%s and its IP ACLs are %s", name, nodeID, vol.IpAddress, vol.MountName, volumePoolIpAclsString(vol.IpAcls))
	return vol, nil
}

// unfreezeVolumePoolVolume unfreezes the COLD volume name with the IP ACLs
// acls, which publish it to the node nodeID, and returns it. The volume comes
// back HOT on another share of its volume pool, with another mount point.
//
// The caller holds the volume's lock and hands it over: unlock is called once,
// when the unfreeze ends (after the unfreeze request, the wait for the
// unfreeze operation and the final read of the volume), or immediately if ctx
// has already ended before starting the unfreeze. An unfreeze is an
// asynchronous operation that can take tens of seconds, and the driver doesn't
// cancel it once started, so it runs in a goroutine, under a context detached
// from ctx; the file service owns all timeouts for the unfreeze request,
// operation polling wait, and final read. If ctx ends while it runs, the call
// returns DeadlineExceeded or Canceled, the goroutine logs the outcome of the
// unfreeze when it ends, and until then every CSI call that takes the volume's
// lock, including CreateVolume, DeleteVolume, ControllerPublishVolume and
// ControllerUnpublishVolume, gets Aborted. Without the lock, an unpublish
// during the unfreeze would see the volume COLD and return OK, and the volume
// would then come back HOT, exported to the node.
//
// The lock can still go while the API unfreezes the volume: when the
// controller restarts, and whenever UnfreezeVolumePoolVolume returns an error
// other than an HTTP 4xx answer to the unfreeze request, a failed operation or
// an error of the final read (see file.Service), such as an HTTP 5xx answer or
// request timeout on the unfreeze request, or the operation wait timing out. In
// that window, a volume being unfrozen is expected to read COLD, and the API is
// expected to refuse a second unfreeze while the first one runs ("ongoing
// operation"), so a publish returns Aborted until the unfreeze ends, while an
// unpublish returns OK without a change.
func (s *controllerServer) unfreezeVolumePoolVolume(ctx context.Context, name, nodeID, nodeIP string, acls []file.VolumePoolNfsExportOptions, unlock func()) (*file.PoolVolume, error) {
	if err := ctx.Err(); err != nil {
		unlock()
		return nil, status.FromContextError(err).Err()
	}
	type result struct {
		vol *file.PoolVolume
		err error
	}
	// Buffered, so that the goroutine never blocks on a caller that is gone.
	done := make(chan result, 1)
	opCtx := context.WithoutCancel(ctx)
	s.unfreezeWg.Add(1)
	go func() {
		defer s.unfreezeWg.Done()
		start := time.Now()
		vol, err := func() (vol *file.PoolVolume, err error) {
			// Defers run LIFO: recover converts any panic into an Internal
			// error and unlock releases the volume lock strictly before the
			// result can reach the caller, so that the CO's next call for the
			// volume isn't refused.
			defer unlock()
			defer func() {
				if r := recover(); r != nil {
					klog.Errorf("Panic while unfreezing Volume Pool volume %q: %v\n%s", name, r, debug.Stack())
					vol = nil
					err = status.Errorf(codes.Internal, "panic while unfreezing Volume Pool volume %q: %v", name, r)
				}
			}()
			vol, err = s.config.fileService.UnfreezeVolumePoolVolume(opCtx, name, acls)
			if err != nil {
				if isVolumePoolUnfreezeStateMismatchCandidate(err) {
					getCtx, getCancel := context.WithTimeout(opCtx, volumePoolUnfreezeRegetTimeout)
					current, getErr := s.config.fileService.GetVolumePoolVolume(getCtx, name)
					getCancel()
					if getErr != nil {
						return nil, volumePoolStatusError(getErr)
					}
					if current == nil {
						return nil, status.Errorf(codes.Internal, "the Volume Pool API returned no volume for %q", name)
					}
					if current.State != file.VolumePoolVolumeStateCold {
						return nil, status.Errorf(codes.Aborted, "Volume Pool volume %q changed state from COLD to %s while unfreezing it; retry", name, current.State)
					}
				}
				return nil, volumePoolUnfreezeError(name, err)
			}
			if err = checkVolumePoolVolumeHot("UnfreezeVolume", name, vol, acls); err != nil {
				return nil, err
			}
			s.published.record(name, nodeID, nodeIP, true, nil, nil)
			return vol, nil
		}()
		took := time.Since(start).Round(time.Millisecond)
		if err != nil {
			klog.Errorf("Failed to unfreeze Volume Pool volume %q to publish it to node %q, after %v: %v", name, nodeID, took, err)
		} else {
			klog.Infof("Unfroze Volume Pool volume %q in %v to publish it to node %q: its mount point is now %s:/%s and its IP ACLs are %s", name, took, nodeID, vol.IpAddress, vol.MountName, volumePoolIpAclsString(vol.IpAcls))
		}
		done <- result{vol: vol, err: err}
	}()

	select {
	case r := <-done:
		return r.vol, r.err
	case <-ctx.Done():
		klog.Warningf("ControllerPublishVolume of Volume Pool volume %q to node %q ended (%v) while the volume was being unfrozen; the unfreeze goes on, and other calls for the volume get Aborted until it ends", name, nodeID, ctx.Err())
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

// isVolumePoolUnfreezeStateMismatchCandidate reports whether err is a
// non-busy, non-allowlist FAILED_PRECONDITION (either from POST :unfreeze or
// from the unfreeze operation itself) that may indicate the volume concurrently
// moved out of COLD before/during the unfreeze.
func isVolumePoolUnfreezeStateMismatchCandidate(err error) bool {
	if st, ok := volumePoolOperationStatus(err); ok {
		msg := strings.ToLower(st.Message())
		return st.Code() == codes.FailedPrecondition &&
			!containsVolumePoolBusyPhrase(msg) &&
			!strings.Contains(msg, volumePoolFreezeThawDisabledPhrase)
	}
	return file.IsFailedPreconditionErr(err) && !isVolumePoolVolumeBusy(err) && !isVolumePoolFreezeThawDisabled(err)
}

// isVolumePoolInvalidArgument reports whether err is a raw HTTP 400
// *googleapi.Error that is not FAILED_PRECONDITION (excluding non-API errors
// whose message happens to contain "INVALID_ARGUMENT").
func isVolumePoolInvalidArgument(err error) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusBadRequest && !file.IsFailedPreconditionErr(err)
}

// canMakeVolumePoolVolumeWarm reports whether vol can be moved to WARM on
// unpublish. Explicit HOT volumes are always eligible; unspecified-state
// volumes require a complete mount point so an unmounted/transitional volume
// with an omitted state is not pushed to WARM.
func canMakeVolumePoolVolumeWarm(vol *file.PoolVolume) bool {
	if vol == nil {
		return false
	}
	if vol.State == file.VolumePoolVolumeStateHot {
		return true
	}
	return isVolumePoolStateServingMountPoint(vol.State) && hasVolumePoolMountPoint(vol)
}

// volumePoolUnfreezeError returns the gRPC error for err, the error of the
// unfreeze of the volume name:
//   - another operation holds the volume, such as the backup that the API
//     still runs after a freeze, or an earlier unfreeze: Aborted, whether the
//     API refuses the request ("ongoing operation") or the unfreeze operation
//     fails with such a FAILED_PRECONDITION;
//   - the project may not use the API's freeze and thaw calls:
//     FailedPrecondition with volumePoolFreezeThawAllowlistHint, whether the
//     API refuses the request or the unfreeze operation fails so;
//   - any other gRPC status error of the file service keeps its code: the
//     operation's code for a failed unfreeze operation, DeadlineExceeded for
//     an unfreeze still running when the wait for it times out, Aborted for
//     an operation that a poll didn't find, and InvalidArgument for empty IP
//     ACLs;
//   - anything else as volumePoolStateChangeError returns it.
func volumePoolUnfreezeError(name string, err error) error {
	if st, ok := volumePoolOperationStatus(err); ok {
		msg := strings.ToLower(st.Message())
		switch {
		case st.Code() == codes.FailedPrecondition && containsVolumePoolBusyPhrase(msg):
			return status.Errorf(codes.Aborted, "cannot unfreeze volume %q now: %s", name, st.Message())
		case st.Code() == codes.FailedPrecondition && strings.Contains(msg, volumePoolFreezeThawDisabledPhrase):
			return status.Errorf(codes.FailedPrecondition, "cannot unfreeze volume %q: %s; %s", name, st.Message(), volumePoolFreezeThawAllowlistHint)
		}
		return err
	}
	return volumePoolStateChangeError(fmt.Sprintf("unfreeze volume %q", name), err)
}

// volumePoolOperationStatus returns the gRPC status of err, and true, if err is
// one of the gRPC status errors that the file service returns for an unfreeze
// instead of an answer of the API: for an operation that failed, that didn't
// end in time or that a poll didn't find, or for empty IP ACLs. The API's
// answers to requests are googleapi errors instead.
func volumePoolOperationStatus(err error) (*status.Status, bool) {
	var googleErr *googleapi.Error
	if errors.As(err, &googleErr) {
		return nil, false
	}
	return status.FromError(err)
}

// volumePoolStateChangeError returns the gRPC error for err, the error of a
// call that changes the IP ACLs or the state of a Volume Pool volume, which
// what describes, such as `move volume "x" to WARM`: FailedPrecondition with
// volumePoolFreezeThawAllowlistHint if the project may not use the API's
// freeze and thaw calls, since retrying doesn't help until it is allowlisted,
// and otherwise the error that volumePoolBusyStatusError returns, such as
// Aborted for a volume that another operation holds.
func volumePoolStateChangeError(what string, err error) error {
	if isVolumePoolFreezeThawDisabled(err) {
		return status.Errorf(codes.FailedPrecondition, "cannot %s: %v; %s", what, err, volumePoolFreezeThawAllowlistHint)
	}
	return volumePoolBusyStatusError(err)
}

type volumePoolUnpublishPlan struct {
	acls            []file.VolumePoolNfsExportOptions
	ips             []string
	nodes           string
	preservedIP     string
	preservedNode   string
	unownedLiveIP   string
	unownedLiveNode string
	lookupErr       error
}

// unpublishVolumePoolVolume removes the IP addresses of node req.NodeId, its
// current one and the one it had before it was last deleted or changed its
// address, from the IP ACLs of the volume pool volume req.VolumeId. When
// --feature-volume-pool-warm is enabled and a serving-state volume's IP ACLs
// are empty (already empty or emptied by this unpublish), it moves the volume
// to WARM so it can be automatically frozen after the pool's auto_freeze_delay.
func (s *controllerServer) unpublishVolumePoolVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) error {
	volumeID, nodeID := req.GetVolumeId(), req.GetNodeId()
	name, err := volumePoolVolumeNameFromID(volumeID)
	if err != nil {
		return err
	}
	unlock, err := s.lockVolumePoolVolume(name)
	if err != nil {
		return err
	}
	defer unlock()

	vol, err := s.config.fileService.GetVolumePoolVolume(ctx, name)
	if err != nil {
		if isVolumePoolNotFound(err) {
			s.published.forgetVolume(name)
			klog.Infof("Volume Pool volume %q not found, so it is not published to node %q", name, nodeID)
			return nil
		}
		return volumePoolStatusError(err)
	}
	if vol == nil {
		return status.Errorf(codes.Internal, "the Volume Pool API returned no volume for %q", name)
	}
	switch {
	case isVolumePoolStateRestoredByPublish(vol.State):
		// A COLD or WARM volume is exported to no clients: the API requires
		// its IP ACLs to be empty before it freezes the volume or makes it
		// WARM, and doesn't let them change until the volume is HOT again.
		// Returning without a PATCH also avoids resetting the idle timer of a
		// volume that is already WARM.
		s.published.forgetVolume(name)
		if len(vol.IpAcls) > 0 {
			klog.Warningf("%s Volume Pool volume %q unexpectedly has IP ACLs %s while unpublishing from node %q; leaving them unchanged because the API does not allow IP ACL updates in %s state", vol.State, name, volumePoolIpAclsString(vol.IpAcls), nodeID, vol.State)
		}
		klog.V(4).Infof("Volume Pool volume %q is %s, so it is not published to node %q", name, vol.State, nodeID)
		return nil
	case len(vol.IpAcls) == 0:
		s.published.forgetVolume(name)
		if s.volumePoolWarmEnabled() && canMakeVolumePoolVolumeWarm(vol) {
			nodes := "every node"
			if nodeID != "" {
				nodes = fmt.Sprintf("node %q", nodeID)
			}
			return s.makeVolumePoolVolumeWarm(ctx, name, nodeID, nodes, vol)
		}
		klog.V(4).Infof("Volume Pool volume %q has no IP ACLs, so it is not published to node %q", name, nodeID)
		return nil
	case !isVolumePoolStateServingMountPoint(vol.State):
		// A transitional or unknown state (such as CREATING or DELETING) with
		// non-empty IP ACLs cannot safely have its IP ACLs updated yet: fail
		// closed with Aborted so the caller retries once the state settles.
		klog.Warningf("Volume Pool volume %q is in non-serving state %q with non-empty IP ACLs (%s); refusing to unpublish node %q until state settles", name, vol.State, volumePoolIpAclsString(vol.IpAcls), nodeID)
		return status.Errorf(codes.Aborted, "volume %q is in state %q and cannot have its IP ACLs updated yet", name, vol.State)
	}

	plan, err := s.resolveVolumePoolUnpublishIPs(ctx, name, nodeID, vol)
	if err != nil {
		return err
	}
	if nodeID != "" && len(plan.ips) == 0 {
		if plan.preservedIP != "" {
			s.published.forgetNode(name, nodeID)
			klog.Infof("Leaving IP %s in Volume Pool volume %q while unpublishing node %q: the volume is also published to node %q at that address", plan.preservedIP, name, nodeID, plan.preservedNode)
			warnVolumePoolWideIpRanges(name, nodeID, vol.IpAcls)
			return nil
		}
		if plan.unownedLiveIP != "" {
			klog.Warningf("event=volumepool_unpublish_acl_not_revoked reason=reused_previous_ip Leaving the IP ACLs of Volume Pool volume %q unchanged while unpublishing node %q: previous address %s is now held by live node %q and this controller has no publish record for node %q on this volume; unpublish with an empty node ID if the entry is stale.", name, nodeID, plan.unownedLiveIP, plan.unownedLiveNode, nodeID)
		} else {
			klog.Warningf("event=volumepool_unpublish_acl_not_revoked reason=unknown_node Leaving the IP ACLs of Volume Pool volume %q unchanged, because the IP address of node %q is unknown: %v. A later publish removes stale entries confirmed absent from live cluster nodes (or left by a node whose IP was reused by a node never published to this volume); otherwise unpublish with an empty node ID.", name, nodeID, plan.lookupErr)
		}
		s.config.metricsManager.RecordVolumePoolUnpublishUnknownNode()
		warnVolumePoolWideIpRanges(name, nodeID, vol.IpAcls)
		return nil
	}
	if equalVolumePoolIpAcls(plan.acls, vol.IpAcls) {
		if nodeID == "" {
			s.published.forgetVolume(name)
		} else {
			s.published.forgetNode(name, nodeID)
		}
		if plan.unownedLiveIP != "" {
			klog.Warningf("event=volumepool_unpublish_acl_not_revoked reason=reused_previous_ip Leaving the IP ACLs of Volume Pool volume %q unchanged while unpublishing node %q: previous address %s is now held by live node %q and this controller has no publish record for node %q on this volume; unpublish with an empty node ID if the entry is stale.", name, nodeID, plan.unownedLiveIP, plan.unownedLiveNode, nodeID)
			s.config.metricsManager.RecordVolumePoolUnpublishUnknownNode()
		}
		klog.V(4).Infof("Volume Pool volume %q is not published to node %q", name, nodeID)
		warnVolumePoolWideIpRanges(name, nodeID, plan.acls)
		return nil
	}
	if len(plan.acls) == 0 && s.volumePoolWarmEnabled() && canMakeVolumePoolVolumeWarm(vol) {
		return s.makeVolumePoolVolumeWarm(ctx, name, nodeID, plan.nodes, vol)
	}
	applied, err := s.applyVolumePoolUnpublishPatch(ctx, name, nodeID, plan)
	if err != nil || !applied {
		return err
	}
	s.finishVolumePoolUnpublish(name, nodeID, vol, plan)
	return nil
}

// resolveVolumePoolUnpublishIPs determines which IP addresses to remove from
// vol.IpAcls when unpublishing nodeID (or every node when nodeID is empty).
func (s *controllerServer) resolveVolumePoolUnpublishIPs(ctx context.Context, name, nodeID string, vol *file.PoolVolume) (volumePoolUnpublishPlan, error) {
	// An empty node ID unpublishes the volume from every node.
	if nodeID == "" {
		return volumePoolUnpublishPlan{nodes: "every node"}, nil
	}
	plan := volumePoolUnpublishPlan{}
	// A node that doesn't exist, has no IPv4 address, or whose ID isn't a
	// valid node name has no current address to remove. Any other error,
	// such as a canceled lookup, says nothing about the node.
	nodeIP, err := s.config.volumePoolNodes.NodeIP(ctx, nodeID)
	switch code := status.Code(err); {
	case err == nil:
	case code != codes.NotFound && code != codes.FailedPrecondition && code != codes.InvalidArgument:
		return volumePoolUnpublishPlan{}, err
	}
	plan.lookupErr = err

	// Never remove an IP that a live co-owner recorded in s.published
	// still holds (pruning dead/stale/IP-changed co-owners). For a
	// remembered deleted/previous IP without positive publish ownership of
	// (name, nodeID) at that IP, confirm via LiveNodesWithIPs that no other
	// live node currently holds it before removing it; fail closed if
	// another live node holds it or lookup fails.
	addOwnedIP := func(candidate string) error {
		if candidate == "" || slices.Contains(plan.ips, candidate) {
			return nil
		}
		otherNode, liveErr := s.liveOtherPublishedNodeWithIP(ctx, name, nodeID, candidate, candidate == nodeIP)
		if liveErr != nil {
			return liveErr
		}
		if otherNode != "" {
			plan.preservedIP, plan.preservedNode = candidate, otherNode
			return nil
		}
		plan.ips = append(plan.ips, candidate)
		return nil
	}

	if err := addOwnedIP(nodeIP); err != nil {
		return volumePoolUnpublishPlan{}, err
	}
	recordedIP, hasRecorded := s.published.nodeIP(name, nodeID)
	if hasRecorded {
		if err := addOwnedIP(recordedIP); err != nil {
			return volumePoolUnpublishPlan{}, err
		}
	}
	if deletedIP, ok := s.config.volumePoolNodes.DeletedNodeIP(nodeID); ok && deletedIP != nodeIP && (!hasRecorded || deletedIP != recordedIP) {
		otherNode, liveErr := s.liveOtherPublishedNodeWithIP(ctx, name, nodeID, deletedIP, false)
		if liveErr != nil {
			return volumePoolUnpublishPlan{}, liveErr
		}
		if otherNode != "" {
			plan.preservedIP, plan.preservedNode = deletedIP, otherNode
		} else if containsIPRange(volumePoolIpAclRanges(vol.IpAcls), deletedIP) {
			liveOwners, liveErr := s.config.volumePoolNodes.LiveNodesWithIPs(ctx, []string{deletedIP})
			if liveErr != nil {
				return volumePoolUnpublishPlan{}, liveErr
			}
			if liveNode, live := liveOwners[deletedIP]; live && liveNode != nodeID {
				plan.unownedLiveIP, plan.unownedLiveNode = deletedIP, liveNode
			} else {
				plan.ips = append(plan.ips, deletedIP)
			}
		} else {
			plan.ips = append(plan.ips, deletedIP)
		}
	}
	if len(plan.ips) == 0 {
		return plan, nil
	}
	acls := vol.IpAcls
	for _, ip := range plan.ips {
		acls = volumePoolIpAclsWithout(acls, ip)
	}
	plan.acls = acls
	plan.nodes = fmt.Sprintf("node %q (%s)", nodeID, strings.Join(plan.ips, ", "))
	return plan, nil
}

// recheckUnpublishFailedPrecondition re-reads volume name after a non-busy,
// non-allowlist FAILED_PRECONDITION during unpublish. It returns done=true
// (with err=nil) when the volume was deleted or became WARM/COLD, an Aborted
// error if the volume entered another non-serving state, a mapped status error
// on re-GET failure, or (current, false, nil) when the volume is still in a
// serving state.
func (s *controllerServer) recheckUnpublishFailedPrecondition(ctx context.Context, name, nodeID, action string) (*file.PoolVolume, bool, error) {
	current, getErr := s.config.fileService.GetVolumePoolVolume(ctx, name)
	if getErr != nil {
		if isVolumePoolNotFound(getErr) {
			s.published.forgetVolume(name)
			klog.Infof("Volume Pool volume %q was deleted, so it is no longer published to node %q", name, nodeID)
			return nil, true, nil
		}
		return nil, false, volumePoolStatusError(getErr)
	}
	if current == nil {
		return nil, false, status.Errorf(codes.Internal, "the Volume Pool API returned no volume for %q", name)
	}
	if isVolumePoolStateRestoredByPublish(current.State) {
		s.published.forgetVolume(name)
		klog.V(4).Infof("Volume Pool volume %q became %s, so it is not published to node %q", name, current.State, nodeID)
		return current, true, nil
	}
	if !isVolumePoolStateServingMountPoint(current.State) {
		return current, false, status.Errorf(codes.Aborted, "volume %q changed to state %q while %s", name, current.State, action)
	}
	return current, false, nil
}

// applyVolumePoolUnpublishPatch applies plan.acls to volume name. It returns
// applied=false, err=nil when the volume was deleted or became WARM/COLD out
// of band so the caller returns OK without running finishVolumePoolUnpublish.
func (s *controllerServer) applyVolumePoolUnpublishPatch(ctx context.Context, name, nodeID string, plan volumePoolUnpublishPlan) (bool, error) {
	_, rawErr, err := s.updateVolumePoolIpAclsRaw(ctx, name, plan.acls)
	if err == nil {
		return true, nil
	}
	if rawErr != nil && isVolumePoolNotFound(rawErr) {
		// The volume was deleted out of band after it was read. No node
		// can mount it anymore.
		s.published.forgetVolume(name)
		klog.Infof("Volume Pool volume %q was deleted, so it is no longer published to node %q", name, nodeID)
		return false, nil
	}
	if ctx.Err() == nil && rawErr != nil && file.IsFailedPreconditionErr(rawErr) && !isVolumePoolFreezeThawDisabled(rawErr) && !isVolumePoolVolumeBusy(rawErr) {
		_, done, recheckErr := s.recheckUnpublishFailedPrecondition(ctx, name, nodeID, "updating IP ACLs")
		if recheckErr != nil {
			return false, recheckErr
		}
		if done {
			return false, nil
		}
	}
	return false, err
}

func (s *controllerServer) finishVolumePoolUnpublish(name, nodeID string, vol *file.PoolVolume, plan volumePoolUnpublishPlan) {
	if nodeID == "" || len(plan.acls) == 0 {
		s.published.forgetVolume(name)
	} else {
		s.published.forgetNodeAndIPs(name, nodeID, plan.ips...)
	}
	if plan.unownedLiveIP != "" {
		klog.Warningf("Leaving IP %s in Volume Pool volume %q while unpublishing node %q: live node %q currently holds %s and this controller has no publish record for node %q on this volume", plan.unownedLiveIP, name, nodeID, plan.unownedLiveNode, plan.unownedLiveIP, nodeID)
	}
	klog.Infof("Unpublished Volume Pool volume %q from %s: its IP ACLs went from %s to %s", name, plan.nodes, volumePoolIpAclsString(vol.IpAcls), volumePoolIpAclsString(plan.acls))
	warnVolumePoolWideIpRanges(name, nodeID, plan.acls)
}

func (s *controllerServer) fallbackClearVolumePoolIpAcls(ctx context.Context, name, nodeID, nodes string, vol *file.PoolVolume, warmErr error) error {
	klog.Warningf("Could not move Volume Pool volume %q (state %q) to WARM while unpublishing from %s (%v); falling back to clearing its IP ACLs only", name, vol.State, nodes, warmErr)
	if _, fbRawErr, fbErr := s.updateVolumePoolIpAclsRaw(ctx, name, nil); fbErr != nil {
		if fbRawErr != nil && isVolumePoolNotFound(fbRawErr) {
			s.published.forgetVolume(name)
			klog.Infof("Volume Pool volume %q was deleted, so it is no longer published to node %q", name, nodeID)
			return nil
		}
		if ctx.Err() == nil && fbRawErr != nil && file.IsFailedPreconditionErr(fbRawErr) && !isVolumePoolFreezeThawDisabled(fbRawErr) && !isVolumePoolVolumeBusy(fbRawErr) {
			_, done, recheckErr := s.recheckUnpublishFailedPrecondition(ctx, name, nodeID, "clearing its IP ACLs")
			if recheckErr != nil {
				return recheckErr
			}
			if done {
				return nil
			}
		}
		return fbErr
	}
	s.published.forgetVolume(name)
	klog.Infof("Unpublished Volume Pool volume %q from %s: its IP ACLs went from %s to %s", name, nodes, volumePoolIpAclsString(vol.IpAcls), volumePoolIpAclsString(nil))
	return nil
}

// makeVolumePoolVolumeWarm moves the volume pool volume name to WARM with empty
// IP ACLs, so it can be automatically frozen after the pool's auto_freeze_delay.
// A volume that was deleted out of band (HTTP 404) or concurrently moved to
// WARM/COLD counts as unpublished (OK). On non-busy, non-allowlist
// FAILED_PRECONDITION, it re-reads the volume first: non-serving transitional
// states return Aborted and re-GET errors propagate. If the volume is still
// serving:
//   - if it originally had IP ACLs planned for removal (len(vol.IpAcls) > 0)
//     and re-GET shows its IP ACLs are already empty, it forgets the volume,
//     logs a warning, and returns OK without a redundant PATCH;
//   - if it originally had IP ACLs planned for removal and re-GET shows its IP
//     ACLs changed out of band, it returns Aborted without clearing them so
//     the caller retries from a fresh GET;
//   - if it originally had IP ACLs planned for removal and re-GET shows them
//     unchanged, it falls back to revoking its IP ACLs only;
//   - if it originally had empty IP ACLs but re-GET shows IP ACLs added out of
//     band (len(current.IpAcls) > 0), it returns Aborted without clearing them
//     so the caller retries from a fresh GET;
//   - otherwise (both empty, whether HOT or STATE_UNSPECIFIED/unset), it warns
//     and returns OK so unpublish remains idempotent across retries after a
//     fallback clear (matching HTTP 400 INVALID_ARGUMENT).
func (s *controllerServer) makeVolumePoolVolumeWarm(ctx context.Context, name, nodeID, nodes string, vol *file.PoolVolume) error {
	updated, rawErr := s.config.fileService.UpdateVolumePoolVolumeState(ctx, name, file.VolumePoolVolumeStateWarm, nil)
	if rawErr != nil {
		if isVolumePoolNotFound(rawErr) {
			// The volume was deleted out of band after it was read. No node
			// can mount it anymore.
			s.published.forgetVolume(name)
			klog.Infof("Volume Pool volume %q was deleted, so it is no longer published to node %q", name, nodeID)
			return nil
		}
		allowlistDisabled := isVolumePoolFreezeThawDisabled(rawErr)
		err := volumePoolStateChangeError(fmt.Sprintf("move volume %q to WARM", name), rawErr)
		if ctx.Err() == nil && !allowlistDisabled && file.IsFailedPreconditionErr(rawErr) && !isVolumePoolVolumeBusy(rawErr) {
			current, done, recheckErr := s.recheckUnpublishFailedPrecondition(ctx, name, nodeID, "moving it to WARM")
			if recheckErr != nil {
				return recheckErr
			}
			if done {
				return nil
			}
			if len(vol.IpAcls) > 0 {
				if len(current.IpAcls) == 0 {
					s.published.forgetVolume(name)
					klog.Warningf("Could not move Volume Pool volume %q (state %q) to WARM (%v), and its IP ACLs are already empty; leaving it as is", name, current.State, err)
					return nil
				}
				if !equalVolumePoolIpAcls(current.IpAcls, vol.IpAcls) {
					return status.Errorf(codes.Aborted, "Volume Pool volume %q IP ACLs changed while moving it to WARM; retry", name)
				}
				return s.fallbackClearVolumePoolIpAcls(ctx, name, nodeID, nodes, vol, err)
			}
			if len(current.IpAcls) > 0 {
				return status.Errorf(codes.Aborted, "Volume Pool volume %q gained IP ACLs while moving it to WARM; retry", name)
			}
			s.published.forgetVolume(name)
			klog.Warningf("Could not move Volume Pool volume %q (state %q) with empty IP ACLs to WARM (%v); leaving it as is", name, current.State, err)
			return nil
		}
		if ctx.Err() == nil && !allowlistDisabled && isVolumePoolInvalidArgument(rawErr) {
			if len(vol.IpAcls) > 0 {
				return s.fallbackClearVolumePoolIpAcls(ctx, name, nodeID, nodes, vol, err)
			}
			s.published.forgetVolume(name)
			klog.Warningf("Could not move Volume Pool volume %q (state %q) with empty IP ACLs to WARM (%v); leaving it as is", name, vol.State, err)
			return nil
		}
		return err
	}
	if err := checkVolumePoolVolumeWarm("UpdateVolume", name, updated); err != nil {
		return err
	}
	s.published.forgetVolume(name)
	if len(vol.IpAcls) == 0 {
		klog.Infof("Unpublished Volume Pool volume %q from %s and moved it to WARM: its IP ACLs were already empty", name, nodes)
	} else {
		klog.Infof("Unpublished Volume Pool volume %q from %s and moved it to WARM: its IP ACLs went from %s to empty", name, nodes, volumePoolIpAclsString(vol.IpAcls))
	}
	return nil
}

// warnVolumePoolWideIpRanges warns if acls, the IP ACLs that volume name has
// after it was unpublished from node nodeID, have IP ranges wider than one
// address: clients in them can still mount the volume. Unpublishing doesn't
// remove them, as it can't tell whose they are.
func warnVolumePoolWideIpRanges(name, nodeID string, acls []file.VolumePoolNfsExportOptions) {
	var wide []string
	for _, r := range volumePoolIpAclRanges(acls) {
		if !isSingleIPRange(r) {
			wide = append(wide, r)
		}
	}
	if len(wide) == 0 {
		return
	}
	klog.Warningf("Volume Pool volume %q is unpublished from node %q, but clients in %s can still mount it: either the volume was never published, so it keeps the IP ACLs it was created with, or someone added them. Publishing the volume narrows its IP ACLs to the nodes it is published to, and an unpublish with an empty node ID removes every entry.", name, nodeID, strings.Join(wide, ", "))
}

// lockVolumePoolVolume takes the per-volume lock shared with CreateVolume and
// DeleteVolume for volume name, and returns the function that releases it.
func (s *controllerServer) lockVolumePoolVolume(name string) (func(), error) {
	if !s.config.volumeLocks.TryAcquire(name) {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, name)
	}
	return func() { s.config.volumeLocks.Release(name) }, nil
}

// liveOtherPublishedNodeWithIP reports whether another node recorded in
// s.published for (name, candidate) still holds candidate. Recorded co-owners
// whose current NodeIP returns NotFound/FailedPrecondition/InvalidArgument or a
// different IP are pruned from s.published.
//
// When otherNode resolves to candidate from NodeIP and either
// excludeLiveAtCandidate is true (excludeNode also resolved to candidate, which
// is contradictory for two distinct nodes in the informer lister) or informer
// deletion/IP-change history still marks otherNode stale at candidate (which
// can lag after an IP flap or same-name recreation), we confirm otherNode
// directly against the Kubernetes API server via NodeIPFresh before pruning or
// preserving it. If the API server reports otherNode dead or moved, it is
// pruned. When excludeLiveAtCandidate is true and otherNode is confirmed live
// at candidate, we also confirm excludeNode via NodeIPFresh: if excludeNode is
// dead or moved, otherNode is returned; if the API server still reports both
// nodes at candidate, Aborted is returned until cluster node state converges.
// Transient NodeIP/NodeIPFresh errors fail closed.
func (s *controllerServer) liveOtherPublishedNodeWithIP(ctx context.Context, name, excludeNode, candidate string, excludeLiveAtCandidate bool) (string, error) {
	otherNodes := s.published.otherPublishedNodesWithIP(name, excludeNode, candidate)
	if len(otherNodes) == 0 {
		return "", nil
	}
	stale := s.staleReusedNodes(name, candidate, excludeNode)
	var firstErr error
	var ambiguousOther string
	var excludeFreshChecked bool
	var excludeFreshLive bool
	var excludeFreshErr error
	for _, otherNode := range otherNodes {
		otherIP, err := s.config.volumePoolNodes.NodeIP(ctx, otherNode)
		if err == nil && otherIP == candidate && (excludeLiveAtCandidate || slices.Contains(stale, otherNode)) {
			otherIP, err = s.config.volumePoolNodes.NodeIPFresh(ctx, otherNode)
		}
		switch code := status.Code(err); {
		case err == nil:
			if otherIP != candidate {
				s.published.forgetNode(name, otherNode)
				continue
			}
			if !excludeLiveAtCandidate {
				return otherNode, nil
			}
			if !excludeFreshChecked {
				excludeFreshChecked = true
				exclIP, exclErr := s.config.volumePoolNodes.NodeIPFresh(ctx, excludeNode)
				switch exclCode := status.Code(exclErr); {
				case exclErr == nil && exclIP == candidate:
					excludeFreshLive = true
				case exclErr == nil || exclCode == codes.NotFound || exclCode == codes.FailedPrecondition || exclCode == codes.InvalidArgument:
					excludeFreshLive = false
				default:
					excludeFreshErr = exclErr
				}
			}
			if excludeFreshErr != nil {
				if firstErr == nil {
					firstErr = excludeFreshErr
				}
				continue
			}
			if !excludeFreshLive {
				return otherNode, nil
			}
			if ambiguousOther == "" {
				ambiguousOther = otherNode
			}
		case code == codes.NotFound || code == codes.FailedPrecondition || code == codes.InvalidArgument:
			s.published.forgetNode(name, otherNode)
		default:
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr != nil {
		return "", firstErr
	}
	if ambiguousOther != "" {
		return "", status.Errorf(codes.Aborted, "nodes %q and %q both report internal IP %s for Volume Pool volume %q; retry once cluster node state converges", excludeNode, ambiguousOther, candidate, name)
	}
	return "", nil
}

// updateVolumePoolIpAcls sets the IP ACLs of the volume name to acls, verifies
// that the API's response matches the target volume and requested IP ACLs, and
// returns the updated volume. An error of the update gets the code that
// volumePoolStateChangeError gives it: Aborted for a volume that another
// operation, such as a backup, holds, so that the caller retries once it
// ends, and FailedPrecondition with volumePoolFreezeThawAllowlistHint for a
// project that may not update IP ACLs.
func (s *controllerServer) updateVolumePoolIpAcls(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
	updated, _, err := s.updateVolumePoolIpAclsRaw(ctx, name, acls)
	return updated, err
}

// updateVolumePoolIpAclsRaw sets the IP ACLs of the volume name to acls,
// verifies the response, and returns the updated volume, the raw file.Service
// error (if the API call failed), and the mapped gRPC status error. Returning
// the raw error lets callers check HTTP-level errors (such as
// isVolumePoolNotFound or file.IsFailedPreconditionErr) without relying on
// substring-mapped gRPC codes.
func (s *controllerServer) updateVolumePoolIpAclsRaw(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (updated *file.PoolVolume, rawErr, statusErr error) {
	updated, err := s.config.fileService.UpdateVolumePoolVolumeIpAcls(ctx, name, acls)
	if err != nil {
		return nil, err, volumePoolStateChangeError(fmt.Sprintf("update the IP ACLs of volume %q", name), err)
	}
	if err := checkVolumePoolUpdate("UpdateVolume", name, updated, acls); err != nil {
		return nil, nil, err
	}
	return updated, nil, nil
}

// checkVolumePoolUpdate returns Internal unless vol, the API's response to the
// call call that set the IP ACLs of the volume name to acls, is that volume,
// with those IP ACLs.
func checkVolumePoolUpdate(call, name string, vol *file.PoolVolume, acls []file.VolumePoolNfsExportOptions) error {
	if vol == nil || !sameVolumePoolVolumeName(vol.Name, name) {
		gotName := "<nil>"
		if vol != nil {
			gotName = fmt.Sprintf("%q", vol.Name)
		}
		return status.Errorf(codes.Internal, "unexpected %s response for volume %q: got volume name %s", call, name, gotName)
	}
	if !equalVolumePoolIpAcls(vol.IpAcls, acls) {
		return status.Errorf(codes.Internal, "the IP ACLs of volume %q after update (%s) do not match requested (%s)", name, volumePoolIpAclsString(vol.IpAcls), volumePoolIpAclsString(acls))
	}
	return nil
}

// checkVolumePoolVolumeHot returns nil if vol, the API's response to the call
// call that made the volume name HOT with the IP ACLs acls, is that volume,
// HOT, with those IP ACLs and a mount point. A node must not get a mount point
// that the API didn't confirm, so another volume, state or IP ACLs give
// Internal. A HOT response without a mount point gives Aborted instead, as
// checkVolumePoolVolumeMountable does for a HOT volume that a GET reports so:
// the retry reads the volume's mount point.
func checkVolumePoolVolumeHot(call, name string, vol *file.PoolVolume, acls []file.VolumePoolNfsExportOptions) error {
	if err := checkVolumePoolUpdate(call, name, vol, acls); err != nil {
		return err
	}
	if vol.State != file.VolumePoolVolumeStateHot {
		return status.Errorf(codes.Internal, "unexpected %s response for volume %q: state %q, want HOT", call, name, vol.State)
	}
	if !hasVolumePoolMountPoint(vol) {
		return status.Errorf(codes.Aborted, "volume %q is HOT after %s but has no mount point yet (IP address %q, mount name %q); retry", name, call, vol.IpAddress, vol.MountName)
	}
	return nil
}

// checkVolumePoolVolumeWarm returns nil if vol, the API's response to the call
// call that moved the volume name to WARM, is that volume, WARM, with no IP
// ACLs. Any other volume, state, or IP ACLs give Internal.
func checkVolumePoolVolumeWarm(call, name string, vol *file.PoolVolume) error {
	if err := checkVolumePoolUpdate(call, name, vol, nil); err != nil {
		return err
	}
	if vol.State != file.VolumePoolVolumeStateWarm {
		return status.Errorf(codes.Internal, "unexpected %s response for volume %q: state %q, want WARM", call, name, vol.State)
	}
	return nil
}

// sameVolumePoolVolumeName reports whether got and want name the same volume
// pool volume, accepting either a project ID or project number in the
// "projects/{project}" segment (AIP-122) while rejecting empty names,
// mismatched project IDs or project numbers, or other resource types such as
// operations.
func sameVolumePoolVolumeName(got, want string) bool {
	if got == "" {
		return false
	}
	if got == want {
		return true
	}
	// A volume name has 8 segments. Splitting into at most 9 parts keeps a name
	// with many slashes cheap: a 9th part means too many segments.
	g := strings.SplitN(got, "/", 9)
	w := strings.SplitN(want, "/", 9)
	if len(g) != 8 || len(w) != 8 || g[1] == "" || w[1] == "" {
		return false
	}
	if g[1] != w[1] && isGCPProjectNumber(g[1]) == isGCPProjectNumber(w[1]) {
		return false
	}
	return g[0] == w[0] && slices.Equal(g[2:], w[2:])
}

func isGCPProjectNumber(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isVolumePoolFreezeThawDisabled reports whether err, the error of an update of
// a volume's IP ACLs or state, or of an unfreeze request, is the API's HTTP 400
// FAILED_PRECONDITION for a project that may not use the freeze and thaw
// calls: "Volume Freeze and Thaw APIs are not enabled". Only the message tells
// this apart from other FAILED_PRECONDITION answers, so the whole phrase is
// matched: other "not enabled" answers, such as for a location without Volume
// Pools, don't get the allowlisting hint.
func isVolumePoolFreezeThawDisabled(err error) bool {
	return file.IsFailedPreconditionErr(err) &&
		strings.Contains(strings.ToLower(err.Error()), volumePoolFreezeThawDisabledPhrase)
}

// volumePoolNodeIpAcl returns the IP ACL entry that lets the node with IP
// address ip mount a volume: READ_WRITE, or READ_ONLY if readOnly is set,
// NO_ROOT_SQUASH, the AUTH_SYS security flavor, and no anon UID, anon GID or
// network. It lists AUTH_SYS, like the API's default rule for a new volume,
// rather than no security flavor: the API passes the list to the share
// unchanged.
//
// Publishing always gives the node these options, by design: a single-node
// publish replaces every entry with this one, and a multi-node publish moves
// the node's address into an entry with the same options, as
// sameVolumePoolIpAclOptions compares them. Options set by hand on an entry
// for the node's address aren't kept.
func volumePoolNodeIpAcl(ip string, readOnly bool) file.VolumePoolNfsExportOptions {
	accessMode := file.VolumePoolAccessModeReadWrite
	if readOnly {
		accessMode = file.VolumePoolAccessModeReadOnly
	}
	return file.VolumePoolNfsExportOptions{
		IpRanges:        []string{ip},
		AccessMode:      accessMode,
		SquashMode:      file.VolumePoolSquashModeNoRoot,
		SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys},
	}
}

// confirmLiveVolumePoolOwners returns the live cluster node owning each IP in
// candidateIPs. It reads the synced Node informer cache (plus recentByIP) via
// LiveNodesWithIPs and, for any IP absent from that result that s.published
// still associates with another node on volume name, confirms that tracked
// node directly against the API server via single-node NodeIPFresh (protecting
// against informer watch stalls after recentByIP TTL expiry without ever
// issuing a cluster-wide Nodes().List). Dead/moved tracked nodes are pruned
// from s.published; transient NodeIPFresh errors fail closed.
func (s *controllerServer) confirmLiveVolumePoolOwners(ctx context.Context, name, excludeNode string, candidateIPs []string) (map[string]string, error) {
	liveOwners, err := s.config.volumePoolNodes.LiveNodesWithIPs(ctx, candidateIPs)
	if err != nil {
		return nil, err
	}
	if liveOwners == nil {
		liveOwners = make(map[string]string)
	}
	for _, ip := range uniqueSingleIPs(candidateIPs) {
		if _, ok := liveOwners[ip]; ok {
			continue
		}
		for _, trackedNode := range s.published.otherPublishedNodesWithIP(name, excludeNode, ip) {
			trackedIP, err := s.config.volumePoolNodes.NodeIPFresh(ctx, trackedNode)
			code := status.Code(err)
			switch {
			case err == nil && trackedIP == ip:
				liveOwners[ip] = trackedNode
			case err == nil || code == codes.NotFound || code == codes.FailedPrecondition || code == codes.InvalidArgument:
				s.published.forgetNode(name, trackedNode)
				continue
			default:
				return nil, err
			}
			break
		}
	}
	return liveOwners, nil
}

// planVolumePoolPublish computes the target IP ACLs for publishing volume name
// to nodeID with rule under access mode mode, and returns any stale single-node
// IP ranges that the publish will evict.
//
// The IP ACLs of a published volume list only single-node IP addresses; entries
// for wider IP ranges (such as the default private-network rule on a new
// volume) are removed, and the node's address gets rule's options (see
// volumePoolNodeIpAcl). Access-mode conflicts and stale-node eviction work as
// follows over volumePoolIpAclsOfNodes(current):
//   - If rule's IP is already published with a different access mode, return
//     AlreadyExists unless the entry is demonstrably stale from a deleted or
//     IP-changed node whose IP was reused by nodeID.
//   - With a single-node access mode, verify all other /32 entries via
//     confirmLiveVolumePoolOwners (synced informer cache + recentByIP +
//     single-node NodeIPFresh guard for tracked publish records): refuse with
//     FailedPrecondition if one or more live non-stale nodes hold entries
//     (naming them without mutating ACLs); otherwise sweep all dead/stale
//     entries and publish to rule.
//   - With multi-node access modes (MULTI_NODE_READER_ONLY,
//     MULTI_NODE_SINGLE_WRITER, MULTI_NODE_MULTI_WRITER), check all other /32
//     entries via confirmLiveVolumePoolOwners and drop any entry absent from
//     live cluster nodes (or stale from IP reuse) before checking writer
//     conflicts and before enforcing file.MaxVolumePoolIpAclEntries and
//     file.MaxVolumePoolIpAclRanges. Consequently, hand-added non-node /32
//     entries are not preserved on CSI-managed volumes.
//   - With MULTI_NODE_SINGLE_WRITER and a writable request, or with
//     MULTI_NODE_READER_ONLY, refuse any remaining live writable range with
//     FailedPrecondition (checked before the entry and range caps).
func (s *controllerServer) planVolumePoolPublish(ctx context.Context, name, nodeID string, mode csi.VolumeCapability_AccessMode_Mode, current []file.VolumePoolNfsExportOptions, rule file.VolumePoolNfsExportOptions) ([]file.VolumePoolNfsExportOptions, []string, error) {
	ip := rule.IpRanges[0]
	nodes := volumePoolIpAclsOfNodes(current)
	var replacedReusedIP []string
	if existingMode, ok := volumePoolNodeAccessMode(nodes, ip); ok && existingMode != rule.AccessMode {
		if !s.isStaleReusedIP(name, ip, nodeID) {
			return nil, nil, status.Errorf(codes.AlreadyExists, "cannot publish volume %q to node %q: the volume is already published to %s as %s, and the request asks for %s", name, nodeID, ip, existingMode, rule.AccessMode)
		}
		replacedReusedIP = matchingIPRanges(nodes, ip)
	}
	others := volumePoolIpAclRanges(volumePoolIpAclsWithout(nodes, ip))
	otherIPs := uniqueSingleIPs(others)
	if isSingleNodeAccessMode(mode) {
		return s.planSingleNodePublish(ctx, name, nodeID, mode, rule, replacedReusedIP, others, otherIPs)
	}
	return s.planMultiNodePublish(ctx, name, nodeID, mode, nodes, rule, replacedReusedIP, others, otherIPs)
}

func (s *controllerServer) planSingleNodePublish(ctx context.Context, name, nodeID string, mode csi.VolumeCapability_AccessMode_Mode, rule file.VolumePoolNfsExportOptions, replacedReusedIP, others, otherIPs []string) ([]file.VolumePoolNfsExportOptions, []string, error) {
	if len(otherIPs) == 0 {
		return []file.VolumePoolNfsExportOptions{rule}, replacedReusedIP, nil
	}
	liveOwners, err := s.confirmLiveVolumePoolOwners(ctx, name, nodeID, otherIPs)
	if err != nil {
		return nil, nil, err
	}
	var liveOtherIPs []string
	for _, otherIP := range otherIPs {
		if other, live := liveOwners[otherIP]; live && !s.isStaleReusedIP(name, otherIP, other) {
			liveOtherIPs = append(liveOtherIPs, otherIP)
		}
	}
	switch len(liveOtherIPs) {
	case 0:
		return []file.VolumePoolNfsExportOptions{rule}, append(replacedReusedIP, others...), nil
	case 1:
		otherIP := liveOtherIPs[0]
		other := liveOwners[otherIP]
		return nil, nil, status.Errorf(codes.FailedPrecondition, "cannot publish volume %q to node %q: it is published to node %q (%s), and a volume with access mode %v can be published to one node at a time; unpublish it from that node first", name, nodeID, other, otherIP, mode)
	default:
		ownerDescs := make([]string, len(liveOtherIPs))
		for i, otherIP := range liveOtherIPs {
			ownerDescs[i] = fmt.Sprintf("%q (%s)", liveOwners[otherIP], otherIP)
		}
		return nil, nil, status.Errorf(codes.FailedPrecondition, "cannot publish volume %q to node %q: it is published to %d live nodes (%s), and a volume with access mode %v can be published to one node at a time; unpublish it from those nodes first", name, nodeID, len(liveOtherIPs), strings.Join(ownerDescs, ", "), mode)
	}
}

func (s *controllerServer) planMultiNodePublish(ctx context.Context, name, nodeID string, mode csi.VolumeCapability_AccessMode_Mode, nodes []file.VolumePoolNfsExportOptions, rule file.VolumePoolNfsExportOptions, replacedReusedIP, others, otherIPs []string) ([]file.VolumePoolNfsExportOptions, []string, error) {
	ip := rule.IpRanges[0]
	var liveOwners map[string]string
	evicted := replacedReusedIP
	if len(otherIPs) > 0 {
		var err error
		liveOwners, err = s.confirmLiveVolumePoolOwners(ctx, name, nodeID, otherIPs)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range others {
			otherIP := singleIPRangeAddress(r)
			if other, live := liveOwners[otherIP]; live && !s.isStaleReusedIP(name, otherIP, other) {
				continue
			}
			evicted = append(evicted, r)
		}
		for _, r := range evicted {
			if sameIP(r, ip) {
				continue
			}
			nodes = volumePoolIpAclsWithout(nodes, r)
		}
	}
	if mode == csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER && rule.AccessMode == file.VolumePoolAccessModeReadWrite {
		if conflicts := otherWritableRanges(nodes, ip); len(conflicts) > 0 {
			otherIP := singleIPRangeAddress(conflicts[0])
			other := liveOwners[otherIP]
			return nil, nil, status.Errorf(codes.FailedPrecondition, "cannot publish volume %q to node %q as writable: it is already published as writable to node %q (%s), and access mode %v allows one writer at a time; unpublish it from that node first", name, nodeID, other, otherIP, mode)
		}
	}
	if mode == csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY {
		if conflicts := otherWritableRanges(nodes, ip); len(conflicts) > 0 {
			otherIP := singleIPRangeAddress(conflicts[0])
			other := liveOwners[otherIP]
			return nil, nil, status.Errorf(codes.FailedPrecondition, "cannot publish volume %q to node %q as read-only: it is already published as writable to node %q (%s), and access mode %v does not allow writers; unpublish it from that node first", name, nodeID, other, otherIP, mode)
		}
	}

	acls := volumePoolIpAclsWith(nodes, rule)
	if len(acls) > file.MaxVolumePoolIpAclEntries {
		return nil, nil, status.Errorf(codes.ResourceExhausted, "cannot publish volume %q to node %q: the volume would have %d IP ACL entries, but at most %d are allowed", name, nodeID, len(acls), file.MaxVolumePoolIpAclEntries)
	}
	if n := len(volumePoolIpAclRanges(acls)); n > file.MaxVolumePoolIpAclRanges {
		return nil, nil, status.Errorf(codes.ResourceExhausted, "cannot publish volume %q to node %q: the volume would be exported to %d IP ranges, but at most %d are allowed", name, nodeID, n, file.MaxVolumePoolIpAclRanges)
	}
	return acls, evicted, nil
}

// staleReusedNodes returns the nodes other than liveNode positively recorded
// in s.published as published to (name, ip) that the node resolver saw lose ip
// (via deletion or IP change).
func (s *controllerServer) staleReusedNodes(name, ip, liveNode string) []string {
	otherNodes := s.published.otherPublishedNodesWithIP(name, liveNode, ip)
	if len(otherNodes) == 0 {
		return nil
	}
	prevNode, hasPrev := s.config.volumePoolNodes.PreviousNodeWithIP(ip)
	var stale []string
	for _, otherNode := range otherNodes {
		if hasPrev && prevNode == otherNode {
			stale = append(stale, otherNode)
			continue
		}
		if deletedIP, ok := s.config.volumePoolNodes.DeletedNodeIP(otherNode); ok && deletedIP == ip {
			stale = append(stale, otherNode)
		}
	}
	return stale
}

// isStaleReusedIP reports whether ip, currently held by liveNode, is
// demonstrably stale on volume name:
//   - this controller has NOT recorded volume name as published to liveNode at ip,
//   - this controller positively recorded volume name as published to another
//     node (otherNode != liveNode) at ip, and
//   - the node resolver saw that otherNode lose ip (deleted or IP-changed).
//
// If s.published has no positive record for volume name (for example after a
// controller restart or LRU eviction), this fails closed and returns false.
func (s *controllerServer) isStaleReusedIP(name, ip, liveNode string) bool {
	if s.published.isPublishedToNode(name, liveNode, ip) {
		return false
	}
	return len(s.staleReusedNodes(name, ip, liveNode)) > 0
}

// matchingIPRanges returns all IP range strings in acls that refer to ip.
func matchingIPRanges(acls []file.VolumePoolNfsExportOptions, ip string) []string {
	var matches []string
	for _, acl := range acls {
		for _, r := range acl.IpRanges {
			if sameIP(r, ip) {
				matches = append(matches, r)
			}
		}
	}
	return matches
}

// uniqueSingleIPs returns the distinct bare IPv4 addresses represented by
// ranges in their first-seen order.
func uniqueSingleIPs(ranges []string) []string {
	if len(ranges) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ranges))
	var out []string
	for _, r := range ranges {
		addr := singleIPRangeAddress(r)
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out
}

// otherWritableRanges returns all IP ranges in acls other than excludeIP (and
// excludeIP+"/32") whose entry grants write access (READ_WRITE or default
// unspecified).
func otherWritableRanges(acls []file.VolumePoolNfsExportOptions, excludeIP string) []string {
	var ranges []string
	for _, acl := range acls {
		if canonicalVolumePoolAccessMode(acl.AccessMode) != file.VolumePoolAccessModeReadWrite {
			continue
		}
		ranges = append(ranges, withoutIPRange(acl.IpRanges, excludeIP)...)
	}
	return ranges
}

// volumePoolNodeAccessMode returns the access mode of the entry in acls for
// the IP address ip, written either as an address or as a /32 range, and
// whether there is one. An entry without an access mode (or with
// ACCESS_MODE_UNSPECIFIED) is READ_WRITE, the API's default.
func volumePoolNodeAccessMode(acls []file.VolumePoolNfsExportOptions, ip string) (string, bool) {
	for _, acl := range acls {
		if !containsIPRange(acl.IpRanges, ip) {
			continue
		}
		return canonicalVolumePoolAccessMode(acl.AccessMode), true
	}
	return "", false
}

func canonicalVolumePoolAccessMode(mode string) string {
	if mode == "" || mode == file.VolumePoolAccessModeUnspecified {
		return file.VolumePoolAccessModeReadWrite
	}
	return mode
}

func canonicalVolumePoolSquashMode(mode string) string {
	if mode == "" || mode == file.VolumePoolSquashModeUnspecified {
		return file.VolumePoolSquashModeNoRoot
	}
	return mode
}

// volumePoolIpAclsOfNodes returns the entries of acls for nodes: acls with only
// the IP ranges that are a single IP address, dropping the entries that are
// left with no IP ranges.
func volumePoolIpAclsOfNodes(acls []file.VolumePoolNfsExportOptions) []file.VolumePoolNfsExportOptions {
	var result []file.VolumePoolNfsExportOptions
	for _, acl := range acls {
		var ranges []string
		for _, r := range acl.IpRanges {
			if isSingleIPRange(r) {
				ranges = append(ranges, r)
			}
		}
		if len(ranges) > 0 {
			acl.IpRanges = ranges
			result = append(result, acl)
		}
	}
	return result
}

// isSingleIPRange reports whether the IP range r is a pure single IPv4 address,
// written either as an address or as a /32 range (rejecting IPv6 and
// IPv4-mapped IPv6 forms).
func isSingleIPRange(r string) bool {
	if addr, err := netip.ParseAddr(r); err == nil {
		return addr.Is4()
	}
	p, err := netip.ParsePrefix(r)
	return err == nil && p.Addr().Is4() && p.Bits() == 32
}

// singleIPRangeAddress returns the canonical bare IPv4 address of r, a pure
// single IPv4 address written either as an address or as a /32 range. Non-/32
// CIDR ranges, IPv6, and IPv4-mapped IPv6 strings are returned unchanged so
// callers never collapse a wider subnet or non-IPv4 address.
func singleIPRangeAddress(r string) string {
	if addr, err := netip.ParseAddr(r); err == nil && addr.Is4() {
		return addr.String()
	}
	if p, err := netip.ParsePrefix(r); err == nil && p.Addr().Is4() && p.Bits() == 32 {
		return p.Addr().String()
	}
	return r
}

// sameVolumePoolIpAclOptions reports whether a and b have the same export
// settings apart from their IP ranges, compared in the canonical form that
// equalVolumePoolIpAcls uses, so that grouping a node's address into an entry
// and checking whether the IP ACLs changed agree.
func sameVolumePoolIpAclOptions(a, b file.VolumePoolNfsExportOptions) bool {
	a.IpRanges, b.IpRanges = nil, nil
	return compareVolumePoolIpAcls(canonicalVolumePoolIpAcl(a), canonicalVolumePoolIpAcl(b)) == 0
}

// volumePoolIpAclsWith returns acls with rule's IP address included in an entry
// with rule's export options, as sameVolumePoolIpAclOptions compares them,
// grouping matching export options into one entry so multi-node publishes stay
// compact (at most one RW and one RO entry for driver-managed nodes). If an
// entry with matching options already contains rule's IP address, that entry is
// kept as it is: the address isn't listed twice, and a retry doesn't move it
// into an earlier entry with matching options, so it changes nothing.
func volumePoolIpAclsWith(acls []file.VolumePoolNfsExportOptions, rule file.VolumePoolNfsExportOptions) []file.VolumePoolNfsExportOptions {
	ip := rule.IpRanges[0]
	result := make([]file.VolumePoolNfsExportOptions, 0, len(acls)+1)
	target := -1
	targetHasIP := false
	for i, acl := range acls {
		if sameVolumePoolIpAclOptions(acl, rule) {
			if containsIPRange(acl.IpRanges, ip) {
				target = i
				targetHasIP = true
				break
			}
			if target < 0 {
				target = i
			}
		}
	}
	for i, acl := range acls {
		if i == target {
			if targetHasIP {
				acl.IpRanges = slices.Clone(acl.IpRanges)
			} else {
				acl.IpRanges = append(slices.Clone(acl.IpRanges), ip)
			}
			result = append(result, acl)
			continue
		}
		if ranges := withoutIPRange(acl.IpRanges, ip); len(ranges) > 0 {
			acl.IpRanges = ranges
			result = append(result, acl)
		}
	}
	if target < 0 {
		rule.IpRanges = slices.Clone(rule.IpRanges)
		result = append(result, rule)
	}
	return result
}

// sameIP reports whether rangeStr and ip denote the same single IPv4 address,
// accepting either bare IPv4 or /32 CIDR notation.
func sameIP(rangeStr, ip string) bool {
	return isSingleIPRange(rangeStr) && isSingleIPRange(ip) && canonicalIpRange(rangeStr) == canonicalIpRange(ip)
}

func containsIPRange(ranges []string, ip string) bool {
	return slices.ContainsFunc(ranges, func(r string) bool {
		return sameIP(r, ip)
	})
}

// volumePoolIpAclsWithout returns acls without the IP address ip, dropping the
// entries that are left with no IP ranges.
func volumePoolIpAclsWithout(acls []file.VolumePoolNfsExportOptions, ip string) []file.VolumePoolNfsExportOptions {
	var result []file.VolumePoolNfsExportOptions
	for _, acl := range acls {
		if ranges := withoutIPRange(acl.IpRanges, ip); len(ranges) > 0 {
			acl.IpRanges = ranges
			result = append(result, acl)
		}
	}
	return result
}

// withoutIPRange returns ranges without the IP address ip, written either as an
// address or as a /32 range.
func withoutIPRange(ranges []string, ip string) []string {
	var result []string
	for _, r := range ranges {
		if !sameIP(r, ip) {
			result = append(result, r)
		}
	}
	return result
}

// volumePoolIpAclRanges returns all the IP ranges in acls.
func volumePoolIpAclRanges(acls []file.VolumePoolNfsExportOptions) []string {
	var ranges []string
	for _, acl := range acls {
		ranges = append(ranges, acl.IpRanges...)
	}
	return ranges
}

// volumePoolIpAclsString returns acls as logs show them: each entry's IP
// ranges with all its settings, so that a log shows any change to an entry,
// not only to its IP ranges. Unset settings show as "unset"; anon IDs and the
// network show only when set.
func volumePoolIpAclsString(acls []file.VolumePoolNfsExportOptions) string {
	entries := make([]string, 0, len(acls))
	for _, acl := range acls {
		entry := fmt.Sprintf("%s access=%s squash=%s flavors=%s",
			unsetIfEmpty(strings.Join(acl.IpRanges, ",")),
			unsetIfEmpty(acl.AccessMode),
			unsetIfEmpty(acl.SquashMode),
			unsetIfEmpty(strings.Join(acl.SecurityFlavors, ",")))
		if acl.AnonUid != 0 || acl.AnonGid != 0 {
			entry += fmt.Sprintf(" anonUid=%d anonGid=%d", acl.AnonUid, acl.AnonGid)
		}
		if acl.Network != "" {
			entry += " network=" + acl.Network
		}
		entries = append(entries, entry)
	}
	return "[" + strings.Join(entries, "; ") + "]"
}

// unsetIfEmpty returns s, or "unset" if s is empty.
func unsetIfEmpty(s string) string {
	if s == "" {
		return "unset"
	}
	return s
}

// canonicalIpRange normalizes a pure IPv4 address or CIDR range for comparison:
// bare IPv4 addresses become "<ip>/32", and IPv4 CIDRs become their canonical
// network form "<network>/<prefix>" so differing prefix lengths never compare
// equal. IPv6 and IPv4-mapped IPv6 forms are returned unchanged.
func canonicalIpRange(r string) string {
	if addr, err := netip.ParseAddr(r); err == nil && addr.Is4() {
		return addr.String() + "/32"
	}
	if p, err := netip.ParsePrefix(r); err == nil && p.Addr().Is4() {
		return p.Masked().String()
	}
	return r
}

// equalVolumePoolIpAcls reports whether a and b are the same IP ACLs as the API
// applies them: their entries, each in the canonical form of
// canonicalVolumePoolIpAcl, are compared as a multiset, in any order but with
// duplicates counted. Publish and Unpublish use it to skip an update that
// changes nothing, and to check the IP ACLs that the API returns after an
// update, which may list entries, IP ranges or security flavors in another
// order.
//
// Publish and Unpublish never reorder entries, so ignoring their order only
// decides whether an answer to an update that lists them in another order is
// accepted.
func equalVolumePoolIpAcls(a, b []file.VolumePoolNfsExportOptions) bool {
	if len(a) != len(b) {
		return false
	}
	ca := make([]file.VolumePoolNfsExportOptions, len(a))
	cb := make([]file.VolumePoolNfsExportOptions, len(b))
	for i := range a {
		ca[i], cb[i] = canonicalVolumePoolIpAcl(a[i]), canonicalVolumePoolIpAcl(b[i])
	}
	slices.SortFunc(ca, compareVolumePoolIpAcls)
	slices.SortFunc(cb, compareVolumePoolIpAcls)
	return slices.EqualFunc(ca, cb, func(x, y file.VolumePoolNfsExportOptions) bool {
		return compareVolumePoolIpAcls(x, y) == 0
	})
}

// canonicalVolumePoolIpAcl returns acl in the form that comparisons use: its IP
// ranges in canonicalIpRange form, so that an address equals its /32 range but
// ranges with other prefix lengths stay different, and sorted; READ_WRITE and
// NO_ROOT_SQUASH for an unset or unspecified access or squash mode, which the
// Filestore API documents as the defaults of NfsExportOptions
// (google.golang.org/api/file/v1beta1); and its security flavors sorted,
// without duplicates. The API also documents AUTH_SYS as the default security
// flavor, but no flavor stays different from AUTH_SYS because the driver always
// writes AUTH_SYS: on the pre-update no-op check, that costs at worst one extra
// update if a volume has an empty flavor list, and on post-update verification
// it expects the API to echo AUTH_SYS unchanged as sent. The anon IDs and the
// network stay as they are.
func canonicalVolumePoolIpAcl(acl file.VolumePoolNfsExportOptions) file.VolumePoolNfsExportOptions {
	flavors := slices.Clone(acl.SecurityFlavors)
	slices.Sort(flavors)
	acl.IpRanges = canonicalIpRanges(acl.IpRanges)
	acl.AccessMode = canonicalVolumePoolAccessMode(acl.AccessMode)
	acl.SquashMode = canonicalVolumePoolSquashMode(acl.SquashMode)
	acl.SecurityFlavors = slices.Compact(flavors)
	return acl
}

// compareVolumePoolIpAcls orders IP ACL entries by every field, so that two
// entries in canonical form compare as 0 exactly when they are the same. A nil
// list equals an empty one.
func compareVolumePoolIpAcls(x, y file.VolumePoolNfsExportOptions) int {
	return cmp.Or(
		slices.Compare(x.IpRanges, y.IpRanges),
		cmp.Compare(x.AccessMode, y.AccessMode),
		cmp.Compare(x.SquashMode, y.SquashMode),
		cmp.Compare(x.AnonUid, y.AnonUid),
		cmp.Compare(x.AnonGid, y.AnonGid),
		slices.Compare(x.SecurityFlavors, y.SecurityFlavors),
		cmp.Compare(x.Network, y.Network),
	)
}

func canonicalIpRanges(ranges []string) []string {
	out := make([]string, len(ranges))
	for i, r := range ranges {
		out[i] = canonicalIpRange(r)
	}
	slices.Sort(out)
	return out
}

// isSingleNodeAccessMode reports whether a volume published with access mode
// mode is used by one node at a time.
//
// The driver doesn't list SINGLE_NODE_SINGLE_WRITER or SINGLE_NODE_MULTI_WRITER
// among its access modes, and advertises neither the controller nor the node
// SINGLE_NODE_MULTI_WRITER capability that the CSI spec ties them to, so a CO
// shouldn't send them, and ControllerPublishVolume refuses them with
// InvalidArgument before it gets here. They're listed so that, if the driver
// ever accepts them, a volume published with them is never shared.
func isSingleNodeAccessMode(mode csi.VolumeCapability_AccessMode_Mode) bool {
	switch mode {
	case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
		return true
	}
	return false
}

// isReadOnlyAccessMode reports whether access mode mode allows only reads.
func isReadOnlyAccessMode(mode csi.VolumeCapability_AccessMode_Mode) bool {
	return mode == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY ||
		mode == csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY
}
