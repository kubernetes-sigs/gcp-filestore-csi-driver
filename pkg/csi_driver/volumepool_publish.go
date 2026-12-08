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
	"context"
	"errors"
	"fmt"
	"net"
	"runtime/debug"
	"slices"
	"strings"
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

	// volumePoolInsufficientCapacity is the violation type, of a
	// google.rpc.PreconditionFailure, that an unfreeze operation is expected
	// to fail with when the volume pool has no free share to restore the
	// volume onto. It is unverified: no unfreeze has been seen to fail so.
	volumePoolInsufficientCapacity = "insufficient_pool_capacity"

	// volumePoolUnfreezeTimeout bounds an unfreeze, which outlives the
	// ControllerPublishVolume call that starts it: the file service's default
	// wait for the unfreeze operation, file.VolumePoolOpTimeout, plus a minute
	// for the requests around it. Tests that shorten the wait do it with
	// file.WithVolumePoolPollOpts, and leave this bound as it is.
	volumePoolUnfreezeTimeout = file.VolumePoolOpTimeout + time.Minute

	methodControllerPublishVolume   = "ControllerPublishVolume"
	methodControllerUnpublishVolume = "ControllerUnpublishVolume"
)

// ControllerPublishVolume lets the node req.NodeId mount the volume. Only volume
// pool volumes restrict NFS access per node: publishing one puts the node's IP
// address in the volume's IP ACLs. Publishing a COLD volume unfreezes it, and
// publishing a WARM one makes it HOT. The publish context of a volume pool
// volume holds the volume's mount point, which NodeStageVolume mounts. Volume
// IDs that start with "volumepool://" in another case are rejected with
// InvalidArgument rather than ignored. Other volumes need no publishing.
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
// are already empty) moves the volume to WARM so that the Volume Pool
// reconciler can auto-freeze it while idle. If the node's address is unknown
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
// mounts. A HOT volume gets the node's IP address in its IP ACLs; a WARM one is
// made HOT, and a COLD one is unfrozen, with the node's entry as their IP ACLs.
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
	// A WARM or COLD volume is exported to no client, so its target IP ACLs
	// are the requesting node's entry alone, bypassing planVolumePoolPublish.
	switch vol.State {
	case file.VolumePoolVolumeStateWarm:
		if len(vol.IpAcls) > 0 {
			klog.Warningf("WARM Volume Pool volume %q has unexpected IP ACLs %s; replacing them with node %q (%s) only", name, volumePoolIpAclsString(vol.IpAcls), nodeID, nodeIP)
		}
		return s.makeVolumePoolVolumeHot(ctx, name, nodeID, []file.VolumePoolNfsExportOptions{rule})
	case file.VolumePoolVolumeStateCold:
		if len(vol.IpAcls) > 0 {
			klog.Warningf("COLD Volume Pool volume %q has unexpected IP ACLs %s; replacing them with node %q (%s) only", name, volumePoolIpAclsString(vol.IpAcls), nodeID, nodeIP)
		}
		handoff := unlock
		unlock = nil
		return s.unfreezeVolumePoolVolume(ctx, name, nodeID, []file.VolumePoolNfsExportOptions{rule}, handoff)
	}

	// The API changes the IP ACLs only of a volume that can be mounted, so a
	// volume that isn't WARM or COLD gets CreateVolume's check: a volume that
	// is still being created, or that has no mount point, gives Aborted.
	if err := checkVolumePoolVolumeMountable(vol); err != nil {
		return nil, err
	}
	acls, others, err := s.planVolumePoolPublish(name, nodeID, mode, vol.IpAcls, rule)
	if err != nil {
		return nil, err
	}
	if equalVolumePoolIpAcls(acls, vol.IpAcls) {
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
	if len(others) > 0 {
		klog.Warningf("Published Volume Pool volume %q to node %q (%s), removing the entry for %s, which no node has: a node that is gone left it", name, nodeID, nodeIP, strings.Join(others, ", "))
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
// this returns Aborted so the caller retries.
func (s *controllerServer) makeVolumePoolVolumeHot(ctx context.Context, name, nodeID string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
	vol, err := s.config.fileService.UpdateVolumePoolVolumeState(ctx, name, file.VolumePoolVolumeStateHot, acls)
	if err != nil {
		if file.IsFailedPreconditionErr(err) && !isVolumePoolVolumeBusy(err) && !isVolumePoolFreezeThawDisabled(err) {
			if current, getErr := s.config.fileService.GetVolumePoolVolume(ctx, name); getErr == nil && current != nil && current.State != file.VolumePoolVolumeStateWarm {
				return nil, status.Errorf(codes.Aborted, "Volume Pool volume %q changed state from WARM to %s while publishing it; retry", name, current.State)
			}
		}
		return nil, volumePoolStateChangeError(fmt.Sprintf("make WARM volume %q HOT", name), err)
	}
	if err := checkVolumePoolVolumeHot("UpdateVolume", name, vol, acls); err != nil {
		return nil, err
	}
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
// from ctx and bounded by volumePoolUnfreezeTimeout. If ctx ends while it
// runs, the call returns DeadlineExceeded or Canceled, the goroutine logs the
// outcome of the unfreeze when it ends, and until then every CSI call that
// takes the volume's lock, including CreateVolume, DeleteVolume,
// ControllerPublishVolume and ControllerUnpublishVolume, gets Aborted. Without
// the lock, an unpublish during the unfreeze would see the volume COLD and
// return OK, and the volume would then come back HOT, exported to the node.
//
// The lock can still go while the API unfreezes the volume: when the
// controller restarts, and whenever UnfreezeVolumePoolVolume returns an error
// other than an HTTP 4xx answer to the unfreeze request, a failed operation or
// an error of the final read (see file.Service), such as an HTTP 5xx answer to
// the unfreeze request, or the end of opCtx: volumePoolUnfreezeTimeout runs
// from before the unfreeze request, so it ends before the wait's own 5-minute
// timeout if that request takes more than a minute. In that window, a volume
// being unfrozen is expected to read COLD, and the API is expected to refuse a
// second unfreeze while the first one runs ("ongoing operation"), so a publish
// returns Aborted until the unfreeze ends, while an unpublish returns OK
// without a change.
func (s *controllerServer) unfreezeVolumePoolVolume(ctx context.Context, name, nodeID string, acls []file.VolumePoolNfsExportOptions, unlock func()) (*file.PoolVolume, error) {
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
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), volumePoolUnfreezeTimeout)
	s.unfreezeWg.Add(1)
	go func() {
		defer s.unfreezeWg.Done()
		start := time.Now()
		vol, err := func() (vol *file.PoolVolume, err error) {
			// Defers run LIFO: recover converts any panic into an Internal
			// error, cancel ends opCtx, and unlock releases the volume lock
			// strictly before the result can reach the caller, so that the
			// CO's next call for the volume isn't refused.
			defer unlock()
			defer cancel()
			defer func() {
				if r := recover(); r != nil {
					klog.Errorf("Panic while unfreezing Volume Pool volume %q: %v\n%s", name, r, debug.Stack())
					vol = nil
					err = status.Errorf(codes.Internal, "panic while unfreezing Volume Pool volume %q: %v", name, r)
				}
			}()
			vol, err = s.config.fileService.UnfreezeVolumePoolVolume(opCtx, name, acls)
			if err != nil {
				return nil, volumePoolUnfreezeError(name, err)
			}
			if err = checkVolumePoolVolumeHot("UnfreezeVolume", name, vol, acls); err != nil {
				return nil, err
			}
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

// volumePoolUnfreezeError returns the gRPC error for err, the error of the
// unfreeze of the volume name:
//   - another operation holds the volume, such as the backup that the API
//     still runs after a freeze, or an earlier unfreeze: Aborted, whether the
//     API refuses the request ("ongoing operation") or the unfreeze operation
//     fails with such a FAILED_PRECONDITION;
//   - the project may not use the API's freeze and thaw calls:
//     FailedPrecondition with volumePoolFreezeThawAllowlistHint, whether the
//     API refuses the request or the unfreeze operation fails so;
//   - the unfreeze operation fails because the volume pool has no free share,
//     with volumePoolInsufficientCapacity, in any case, as a violation type or
//     in its message: ResourceExhausted. This mapping is unverified, and a
//     refusal of the request itself keeps the API's code;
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
		case strings.Contains(msg, volumePoolInsufficientCapacity):
			return status.Errorf(codes.ResourceExhausted, "cannot unfreeze volume %q: its volume pool has no free share: %s", name, st.Message())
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

// unpublishVolumePoolVolume removes the IP addresses of node req.NodeId, its
// current one and the one it had before it was last deleted or changed its
// address, from the IP ACLs of the volume pool volume req.VolumeId. When
// --feature-volume-pool-warm is enabled and a serving-state volume's IP ACLs
// are empty (already empty or emptied by this unpublish), it moves the volume
// to WARM so that the Volume Pool reconciler can auto-freeze it while idle.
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
			klog.Infof("Volume Pool volume %q not found, so it is not published to node %q", name, nodeID)
			return nil
		}
		return volumePoolStatusError(err)
	}
	if vol == nil {
		return status.Errorf(codes.Internal, "the Volume Pool API returned no volume for %q", name)
	}
	if isVolumePoolStateRestoredByPublish(vol.State) {
		// A COLD or WARM volume is exported to no clients: the API requires
		// its IP ACLs to be empty before it freezes the volume or makes it
		// WARM, and doesn't let them change until the volume is HOT again.
		// Returning without a PATCH also avoids resetting the idle timer of a
		// volume that is already WARM.
		if len(vol.IpAcls) > 0 {
			klog.Warningf("%s Volume Pool volume %q unexpectedly has IP ACLs %s while unpublishing from node %q; leaving them unchanged because the API does not allow IP ACL updates in %s state", vol.State, name, volumePoolIpAclsString(vol.IpAcls), nodeID, vol.State)
		}
		klog.V(4).Infof("Volume Pool volume %q is %s, so it is not published to node %q", name, vol.State, nodeID)
		return nil
	}
	if len(vol.IpAcls) == 0 {
		if s.volumePoolWarmEnabled() && isVolumePoolStateServingMountPoint(vol.State) {
			nodes := "every node"
			if nodeID != "" {
				nodes = fmt.Sprintf("node %q", nodeID)
			}
			return s.makeVolumePoolVolumeWarm(ctx, name, nodeID, nodes, vol)
		}
		klog.V(4).Infof("Volume Pool volume %q has no IP ACLs, so it is not published to node %q", name, nodeID)
		return nil
	}

	// An empty node ID unpublishes the volume from every node.
	var acls []file.VolumePoolNfsExportOptions
	nodes := "every node"
	if nodeID != "" {
		var ips []string
		// A node that doesn't exist, has no IPv4 address, or whose ID isn't a
		// valid node name has no current address to remove. Any other error,
		// such as a canceled lookup, says nothing about the node.
		nodeIP, err := s.config.volumePoolNodes.NodeIP(ctx, nodeID)
		switch code := status.Code(err); {
		case err == nil:
			ips = append(ips, nodeIP)
		case code != codes.NotFound && code != codes.FailedPrecondition && code != codes.InvalidArgument:
			return err
		}
		// A node that is gone, that GKE deleted and created again with
		// another address, as when it repairs the node, or whose address
		// changed can have left its old address in the IP ACLs.
		if deletedIP, ok := s.config.volumePoolNodes.DeletedNodeIP(nodeID); ok && deletedIP != nodeIP {
			ips = append(ips, deletedIP)
		}
		if len(ips) == 0 {
			klog.Warningf("Leaving the IP ACLs of Volume Pool volume %q unchanged, because the IP address of node %q is unknown: %v. If the controller saw the node deleted or change its address, either another node has its old address now, so the node's entry can't be told apart from that node's, or the node cache hasn't synced yet. A single-node publish to another node replaces the entry only if it is the sole node entry and no cached node has its address; otherwise unpublish with an empty node ID.", name, nodeID, err)
			s.config.metricsManager.RecordVolumePoolUnpublishUnknownNode()
			warnVolumePoolWideIpRanges(name, nodeID, vol.IpAcls)
			return nil
		}
		acls = vol.IpAcls
		for _, ip := range ips {
			acls = volumePoolIpAclsWithout(acls, ip)
		}
		nodes = fmt.Sprintf("node %q (%s)", nodeID, strings.Join(ips, ", "))
	}
	if equalVolumePoolIpAcls(acls, vol.IpAcls) {
		klog.V(4).Infof("Volume Pool volume %q is not published to node %q", name, nodeID)
		warnVolumePoolWideIpRanges(name, nodeID, acls)
		return nil
	}
	if len(acls) == 0 && s.volumePoolWarmEnabled() && isVolumePoolStateServingMountPoint(vol.State) {
		return s.makeVolumePoolVolumeWarm(ctx, name, nodeID, nodes, vol)
	}
	if _, err := s.updateVolumePoolIpAcls(ctx, name, acls); err != nil {
		if status.Code(err) == codes.NotFound {
			// The volume was deleted out of band after it was read. No node
			// can mount it anymore.
			klog.Infof("Volume Pool volume %q was deleted, so it is no longer published to node %q", name, nodeID)
			return nil
		}
		return err
	}
	klog.Infof("Unpublished Volume Pool volume %q from %s: its IP ACLs went from %s to %s", name, nodes, volumePoolIpAclsString(vol.IpAcls), volumePoolIpAclsString(acls))
	warnVolumePoolWideIpRanges(name, nodeID, acls)
	return nil
}

// makeVolumePoolVolumeWarm moves the volume pool volume name to WARM with empty
// IP ACLs, so that the Volume Pool reconciler can auto-freeze it while idle.
// A volume that was deleted out of band (NotFound) counts as unpublished.
// If the API permanently rejects the WARM transition (non-busy, non-allowlist
// FailedPrecondition or InvalidArgument, for example if STATE_UNSPECIFIED ->
// WARM is rejected), an already-empty volume succeeds with a warning and a
// non-empty volume falls back to revoking its IP ACLs only.
func (s *controllerServer) makeVolumePoolVolumeWarm(ctx context.Context, name, nodeID, nodes string, vol *file.PoolVolume) error {
	updated, rawErr := s.config.fileService.UpdateVolumePoolVolumeState(ctx, name, file.VolumePoolVolumeStateWarm, nil)
	if rawErr != nil {
		allowlistDisabled := isVolumePoolFreezeThawDisabled(rawErr)
		err := volumePoolStateChangeError(fmt.Sprintf("move volume %q to WARM", name), rawErr)
		code := status.Code(err)
		if code == codes.NotFound {
			// The volume was deleted out of band after it was read. No node
			// can mount it anymore.
			klog.Infof("Volume Pool volume %q was deleted, so it is no longer published to node %q", name, nodeID)
			return nil
		}
		if ctx.Err() == nil && !allowlistDisabled && (code == codes.FailedPrecondition || code == codes.InvalidArgument) {
			if len(vol.IpAcls) == 0 {
				klog.Warningf("Could not move Volume Pool volume %q (state %q) with empty IP ACLs to WARM (%v); leaving it as is", name, vol.State, err)
				return nil
			}
			klog.Warningf("Could not move Volume Pool volume %q (state %q) to WARM while unpublishing from %s (%v); falling back to clearing its IP ACLs only", name, vol.State, nodes, err)
			if _, fbErr := s.updateVolumePoolIpAcls(ctx, name, nil); fbErr != nil {
				if status.Code(fbErr) == codes.NotFound {
					klog.Infof("Volume Pool volume %q was deleted, so it is no longer published to node %q", name, nodeID)
					return nil
				}
				return fbErr
			}
			klog.Infof("Unpublished Volume Pool volume %q from %s: its IP ACLs went from %s to %s", name, nodes, volumePoolIpAclsString(vol.IpAcls), volumePoolIpAclsString(nil))
			return nil
		}
		return err
	}
	if err := checkVolumePoolVolumeWarm("UpdateVolume", name, updated); err != nil {
		return err
	}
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

// updateVolumePoolIpAcls sets the IP ACLs of the volume name to acls, verifies
// that the API's response matches the target volume and requested IP ACLs, and
// returns the updated volume. An error of the update gets the code that
// volumePoolStateChangeError gives it: Aborted for a volume that another
// operation, such as a backup, holds, so that the caller retries once it
// ends, and FailedPrecondition with volumePoolFreezeThawAllowlistHint for a
// project that may not update IP ACLs.
func (s *controllerServer) updateVolumePoolIpAcls(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
	updated, err := s.config.fileService.UpdateVolumePoolVolumeIpAcls(ctx, name, acls)
	if err != nil {
		return nil, volumePoolStateChangeError(fmt.Sprintf("update the IP ACLs of volume %q", name), err)
	}
	if err := checkVolumePoolUpdate("UpdateVolume", name, updated, acls); err != nil {
		return nil, err
	}
	return updated, nil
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

// planVolumePoolPublish computes the target IP ACLs for publishing volume name
// to nodeID with rule under access mode mode, and returns any stale single-node
// IP ranges that the publish will evict.
//
// The IP ACLs of a published volume list only single-node IP addresses; entries
// for wider IP ranges (such as the default private-network rule on a new
// volume) are removed, and the node's address gets rule's options (see
// volumePoolNodeIpAcl). Access-mode conflicts are enforced in one pass over
// volumePoolIpAclsOfNodes(current):
//   - If rule's IP is already published with a different access mode, return
//     AlreadyExists.
//   - With a single-node access mode, refuse shared volumes (>=2 node ranges)
//     and any sole other range owned by a live node with FailedPrecondition;
//     a sole other range owned by no live node is returned in evicted to be
//     replaced.
//   - With MULTI_NODE_SINGLE_WRITER and a writable request, refuse any other
//     writable range with FailedPrecondition (checked before the 64-range cap).
//   - With multi-node access modes, group rule with any matching entry and
//     enforce file.MaxVolumePoolIpAclRanges.
func (s *controllerServer) planVolumePoolPublish(name, nodeID string, mode csi.VolumeCapability_AccessMode_Mode, current []file.VolumePoolNfsExportOptions, rule file.VolumePoolNfsExportOptions) ([]file.VolumePoolNfsExportOptions, []string, error) {
	ip := rule.IpRanges[0]
	nodes := volumePoolIpAclsOfNodes(current)
	if existingMode, ok := volumePoolNodeAccessMode(nodes, ip); ok && existingMode != rule.AccessMode {
		return nil, nil, status.Errorf(codes.AlreadyExists, "cannot publish volume %q to node %q: the volume is already published to %s as %s, and the request asks for %s", name, nodeID, ip, existingMode, rule.AccessMode)
	}
	if isSingleNodeAccessMode(mode) {
		if published := volumePoolIpAclRanges(nodes); len(published) > 1 {
			return nil, nil, status.Errorf(codes.FailedPrecondition, "cannot publish volume %q to node %q: the volume is published to %d nodes (%s), and a volume published with a single-node access mode is exported to one node only", name, nodeID, len(published), strings.Join(published, ", "))
		}
		others := volumePoolIpAclRanges(volumePoolIpAclsWithout(nodes, ip))
		for _, r := range others {
			otherIP := singleIPRangeAddress(r)
			other, err := s.config.volumePoolNodes.NodeWithIP(otherIP)
			switch status.Code(err) {
			case codes.OK:
				return nil, nil, status.Errorf(codes.FailedPrecondition, "cannot publish volume %q to node %q: it is published to node %q (%s), and a volume with access mode %v can be published to one node at a time; unpublish it from that node first", name, nodeID, other, otherIP, mode)
			case codes.NotFound:
			default:
				return nil, nil, err
			}
		}
		return []file.VolumePoolNfsExportOptions{rule}, others, nil
	}
	if mode == csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER && rule.AccessMode == file.VolumePoolAccessModeReadWrite {
		if conflicts := otherWritableRanges(nodes, ip); len(conflicts) > 0 {
			otherIP := singleIPRangeAddress(conflicts[0])
			if other, lookupErr := s.config.volumePoolNodes.NodeWithIP(otherIP); lookupErr == nil {
				return nil, nil, status.Errorf(codes.FailedPrecondition, "cannot publish volume %q to node %q as writable: it is already published as writable to node %q (%s), and access mode %v allows one writer at a time; unpublish it from that node first", name, nodeID, other, otherIP, mode)
			}
			return nil, nil, status.Errorf(codes.FailedPrecondition, "cannot publish volume %q to node %q as writable: it already has a writable entry for %s, and access mode %v allows one writer at a time; unpublish it first", name, nodeID, otherIP, mode)
		}
	}

	acls := volumePoolIpAclsWith(nodes, rule)
	if n := len(volumePoolIpAclRanges(acls)); n > file.MaxVolumePoolIpAclRanges {
		return nil, nil, status.Errorf(codes.ResourceExhausted, "cannot publish volume %q to node %q: the volume would be exported to %d IP ranges, but at most %d are allowed", name, nodeID, n, file.MaxVolumePoolIpAclRanges)
	}
	return acls, nil, nil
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

// isSingleIPRange reports whether the IP range r is a single IPv4 address,
// written either as an address or as a /32 range.
func isSingleIPRange(r string) bool {
	if ip := net.ParseIP(r); ip != nil {
		return ip.To4() != nil
	}
	ip, ipNet, err := net.ParseCIDR(r)
	if err != nil || ip.To4() == nil {
		return false
	}
	ones, bits := ipNet.Mask.Size()
	return ones == bits
}

// singleIPRangeAddress returns the address of r, a single IPv4 address written
// either as an address or as a /32 range. Non-/32 CIDR ranges are returned
// unchanged so callers never collapse a wider subnet to a host IP.
func singleIPRangeAddress(r string) string {
	if ip, ipNet, err := net.ParseCIDR(r); err == nil && ip.To4() != nil {
		if ones, bits := ipNet.Mask.Size(); ones == bits {
			return ip.To4().String()
		}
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

func containsIPRange(ranges []string, ip string) bool {
	return slices.ContainsFunc(ranges, func(r string) bool {
		return r == ip || r == ip+"/32"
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
		if r != ip && r != ip+"/32" {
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

// canonicalIpRange normalizes an IPv4 address or CIDR range for comparison:
// bare IPv4 addresses become "<ip>/32", and IPv4 CIDRs become their canonical
// network form "<network>/<prefix>" so differing prefix lengths never compare
// equal.
func canonicalIpRange(r string) string {
	if ip := net.ParseIP(r); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return v4.String() + "/32"
		}
		return r
	}
	if ip, ipNet, err := net.ParseCIDR(r); err == nil && ip.To4() != nil {
		return ipNet.String()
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
