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
	"fmt"
	"net/http"
	"net/url"
	"regexp"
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
	paramKeyVolumePool  = "volume-pool"
	volumePoolURLScheme = "volumepool"
	volumePoolURLPrefix = volumePoolURLScheme + "://"
	// volumePoolCleanupTimeout bounds the delete of a volume that CreateVolume
	// created but can't return: one that came back WARM, without
	// --feature-volume-pool-warm, or with a quota outside the requested
	// capacity range.
	volumePoolCleanupTimeout = 15 * time.Second
)

func buildVolumePoolVolumeID(parentPool, volumeID, ipAddress string) string {
	// Scheme format: volumepool://{project}/{location}/{volume_pool}/volumes/{uuid}?ip={ip_address}
	// parentPool format: projects/{project}/locations/{location}/volumePools/{volume_pool}

	hostPath := strings.Replace(parentPool, "projects/", volumePoolURLPrefix, 1)
	hostPath = strings.Replace(hostPath, "/locations/", "/", 1)
	hostPath = strings.Replace(hostPath, "/volumePools/", "/", 1)

	return fmt.Sprintf("%s/volumes/%s?ip=%s", hostPath, volumeID, ipAddress)
}

func parseVolumePoolVolumeID(volumeID string) (parent, volID, ipAddress string, err error) {
	// url.Parse lowercases the scheme, so check the exact prefix first:
	// CreateVolume only returns IDs that start with it.
	if !strings.HasPrefix(volumeID, volumePoolURLPrefix) {
		return "", "", "", fmt.Errorf("invalid composite volume ID %q: want the prefix %q", volumeID, volumePoolURLPrefix)
	}
	u, err := url.Parse(volumeID)
	if err != nil {
		return "", "", "", err
	}

	// Require exactly {project} as the host and
	// /{location}/{pool}/volumes/{volume} as the path, with no percent-escapes
	// in the path (such as an escaped slash or space) and no fragment, not even
	// an empty one. The ip query parameter is optional here: DeleteVolume
	// identifies the volume without it.
	if u.Host == "" || u.EscapedPath() != u.Path || u.Opaque != "" || u.User != nil ||
		strings.Contains(volumeID, "#") {
		return "", "", "", fmt.Errorf("invalid composite volume ID: %q", volumeID)
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] != "volumes" || parts[3] == "" {
		return "", "", "", fmt.Errorf("invalid composite volume ID path: %q", volumeID)
	}

	project := u.Host
	location := parts[0]
	poolName := parts[1]
	volID = parts[3]

	parent = fmt.Sprintf("projects/%s/locations/%s/volumePools/%s", project, location, poolName)
	ipAddress = u.Query().Get("ip")

	return
}

// isVolumePoolVolumeID reports whether volumeID starts with the exact
// "volumepool://" prefix that CreateVolume returns.
func isVolumePoolVolumeID(volumeID string) bool {
	return strings.HasPrefix(volumeID, volumePoolURLPrefix)
}

// hasVolumePoolURLScheme reports whether volumeID starts with "volumepool://"
// in any case. ControllerPublishVolume, ControllerUnpublishVolume, and
// NodeStageVolume use it to reject wrong-case IDs such as "VolumePool://..."
// with InvalidArgument instead of falling through to a non-VolumePool branch.
// Other RPCs keep isVolumePoolVolumeID so their behavior for such IDs is
// unchanged.
func hasVolumePoolURLScheme(volumeID string) bool {
	return len(volumeID) >= len(volumePoolURLPrefix) && strings.EqualFold(volumeID[:len(volumePoolURLPrefix)], volumePoolURLPrefix)
}

var (
	// volumePoolVolumeIDRE is the format Filestore accepts for a Volume Pool
	// volume ID: 1 to 63 lowercase letters, digits and hyphens, starting with
	// a letter and not ending with a hyphen. CO-generated names such as
	// pvc-<uuid> match it.
	volumePoolVolumeIDRE = regexp.MustCompile(`^[a-z](?:[-a-z0-9]{0,61}[a-z0-9])?$`)
	// volumePoolNameRE matches a Volume Pool resource name,
	// projects/{project}/locations/{location}/volumePools/{pool}.
	volumePoolNameRE = regexp.MustCompile(`^projects/([a-z0-9][-a-z0-9]*)/locations/([a-z][-a-z0-9]*)/volumePools/([a-z](?:[-a-z0-9]{0,61}[a-z0-9])?)$`)
)

// checkVolumePoolVolumeName returns InvalidArgument unless name is a valid
// Volume Pool volume ID. The ID becomes part of the API request path, so a
// name such as "..", or one containing "/", "?" or "#", would otherwise reach
// a different API method.
func checkVolumePoolVolumeName(name string) error {
	if !volumePoolVolumeIDRE.MatchString(name) {
		return status.Errorf(codes.InvalidArgument, "invalid volume name %q for a volume pool volume: want 1 to 63 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen", name)
	}
	return nil
}

// canonicalVolumePoolName returns the canonical form of pool, the value of the
// volume-pool parameter, or InvalidArgument if it isn't a Volume Pool resource
// name, projects/{project}/locations/{location}/volumePools/{pool}. Surrounding
// whitespace and slashes are removed. The name must also survive the round
// trip through a volume ID, so that DeleteVolume sees the pool, and takes the
// lock, that CreateVolume used.
func canonicalVolumePoolName(pool string) (string, error) {
	canonical := strings.Trim(strings.TrimSpace(pool), "/")
	if !volumePoolNameRE.MatchString(canonical) {
		return "", status.Errorf(codes.InvalidArgument, "invalid %s parameter %q: want projects/{project}/locations/{location}/volumePools/{pool}", paramKeyVolumePool, pool)
	}
	if parent, _, _, err := parseVolumePoolVolumeID(buildVolumePoolVolumeID(canonical, "volume", "")); err != nil || parent != canonical {
		return "", status.Errorf(codes.InvalidArgument, "unsupported %s parameter %q: it can't be encoded in a volume ID", paramKeyVolumePool, pool)
	}
	return canonical, nil
}

// volumePoolVolumeName returns the resource name of the volume volumeID in the
// pool poolName. CreateVolume and DeleteVolume use it both for the API calls
// and as the key of the per-volume lock, so that both lock the same key.
func volumePoolVolumeName(poolName, volumeID string) string {
	return fmt.Sprintf("%s/volumes/%s", poolName, volumeID)
}

// volumePoolVolumeNameFromID returns the resource name of the volume pool
// volume with CSI volume ID volumeID. It checks and canonicalizes the ID's
// parts so CreateVolume, DeleteVolume, ControllerPublishVolume and
// ControllerUnpublishVolume all act on, and lock, the same volume. An ID that
// doesn't parse, or that names an invalid volume or volume pool, gives
// InvalidArgument.
func volumePoolVolumeNameFromID(volumeID string) (string, error) {
	parent, volID, _, err := parseVolumePoolVolumeID(volumeID)
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument, "failed to parse composite volume ID: %v", err)
	}
	if err := checkVolumePoolVolumeName(volID); err != nil {
		return "", err
	}
	pool, err := canonicalVolumePoolName(parent)
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument, "invalid volume pool in volume ID %q: want volumepool://{project}/{location}/{pool}/volumes/{volume}", volumeID)
	}
	return volumePoolVolumeName(pool, volID), nil
}

// volumePoolStatusError converts an error from a Volume Pool API call to a gRPC
// status error. An HTTP 409 ABORTED (concurrent claims on the same pool volume)
// becomes codes.Aborted, which tells the caller that an immediate retry can
// succeed. An HTTP 400 FAILED_PRECONDITION (for example a volume that is busy
// or can't be deleted in its current state, or a requested quota when quota
// updates aren't enabled for the project) becomes codes.FailedPrecondition
// instead of InvalidArgument. An HTTP 504 (DEADLINE_EXCEEDED) means that the
// API stopped waiting for the call, whose outcome is then unknown, so it
// becomes codes.DeadlineExceeded instead of codes.Internal. Everything else,
// including HTTP 409 ALREADY_EXISTS, keeps the mapping of file.StatusError,
// which the non-Volume Pool paths also use. DeleteVolume,
// ControllerPublishVolume and ControllerUnpublishVolume use
// volumePoolBusyStatusError instead, which returns Aborted for a volume that
// another operation holds.
func volumePoolStatusError(err error) error {
	if file.IsAbortedErr(err) {
		return status.Error(codes.Aborted, err.Error())
	}
	if file.IsFailedPreconditionErr(err) {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) && apiErr.Code == http.StatusGatewayTimeout {
		return status.Error(codes.DeadlineExceeded, err.Error())
	}
	// googleapi.Error.Error() doesn't print the canonical status, so log the
	// body of any other HTTP 409 to show why it wasn't treated as ABORTED.
	var googleErr *googleapi.Error
	if errors.As(err, &googleErr) && googleErr.Code == http.StatusConflict {
		klog.Warningf("Volume Pool call failed with HTTP 409 that is not ABORTED, response body: %s", googleErr.Body)
	}
	return file.StatusError(err)
}

// volumePoolBusyStatusError converts an error from a Volume Pool API call to a
// gRPC status error like volumePoolStatusError, except that the API's
// FAILED_PRECONDITION for a volume that another operation holds
// (isVolumePoolVolumeBusy) becomes Aborted: the CSI spec's answer for an
// operation pending for the volume, which the caller retries once that
// operation ends. CreateVolume keeps volumePoolStatusError.
func volumePoolBusyStatusError(err error) error {
	if isVolumePoolVolumeBusy(err) {
		return status.Error(codes.Aborted, err.Error())
	}
	return volumePoolStatusError(err)
}

// volumePoolsEnabled reports whether the controller runs with the Volume Pools
// feature (--feature-volume-pools).
func (s *controllerServer) volumePoolsEnabled() bool {
	return s.config.features != nil &&
		s.config.features.FeatureVolumePools != nil &&
		s.config.features.FeatureVolumePools.Enabled
}

// volumePoolWarmEnabled reports whether the controller runs with both
// --feature-volume-pools and --feature-volume-pool-warm. CreateVolume then
// returns WARM and COLD volumes, ControllerPublishVolume transitions WARM
// volumes to HOT and unfreezes COLD volumes, and ControllerUnpublishVolume
// moves volume pool volumes to WARM when their last IP ACL entry is removed.
func (s *controllerServer) volumePoolWarmEnabled() bool {
	return s.volumePoolsEnabled() && s.config.features.FeatureVolumePools.WarmEnabled
}

// volumePoolBusyPhrases are parts, in lower case, of the messages of the
// Volume Pool API's HTTP 400 FAILED_PRECONDITION answers for a volume that
// another operation holds, such as a backup, a restore, a freeze or an
// unfreeze. Their wording depends on the call.
var volumePoolBusyPhrases = []string{
	"another operation is in progress",
	"in use by another operation",
	"ongoing operation",
	"conflicting operation",
}

// isVolumePoolVolumeBusy reports whether err, the error of a Volume Pool API
// call, is the API's FAILED_PRECONDITION for a volume that another operation
// holds. That clears when the other operation ends, so the RPCs that the CO
// retries on Aborted, such as ControllerPublishVolume, return Aborted for it.
// The answers carry no machine-readable reason, so the message is matched
// against volumePoolBusyPhrases. An answer with other wording stays
// FailedPrecondition, as volumePoolStatusError returns it.
func isVolumePoolVolumeBusy(err error) bool {
	return file.IsFailedPreconditionErr(err) && containsVolumePoolBusyPhrase(err.Error())
}

// containsVolumePoolBusyPhrase reports whether msg, the message of a Volume Pool
// API answer, contains one of volumePoolBusyPhrases, in any case.
func containsVolumePoolBusyPhrase(msg string) bool {
	msg = strings.ToLower(msg)
	for _, phrase := range volumePoolBusyPhrases {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}

// isVolumePoolNotFound reports whether err, the error of a Volume Pool API
// call, says that the volume doesn't exist.
func isVolumePoolNotFound(err error) bool {
	return file.IsNotFoundErr(err) || file.IsHTTPNotFoundErr(err)
}

func (s *controllerServer) volumePoolQuotaEnabled() bool {
	return s.config.features != nil &&
		s.config.features.FeatureVolumePools != nil &&
		s.config.features.FeatureVolumePools.QuotaEnabled
}

func (s *controllerServer) handleCreateVolumePoolVolume(ctx context.Context, req *csi.CreateVolumeRequest, poolPath string) (*csi.CreateVolumeResponse, error) {
	name := req.GetName()
	if len(name) == 0 {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume name must be provided")
	}
	if err := checkVolumePoolVolumeName(name); err != nil {
		return nil, err
	}
	poolPath, err := canonicalVolumePoolName(poolPath)
	if err != nil {
		return nil, err
	}
	quotaEnabled := s.volumePoolQuotaEnabled()
	var quotaMib int64
	if quotaEnabled {
		if quotaMib, err = volumePoolVolumeQuotaMib(req.GetCapacityRange()); err != nil {
			return nil, err
		}
	}

	klog.V(4).Infof("Creating Volume Pool volume: pool %q, requestID %q, quota %d MiB (0 for the volume pool's default)", poolPath, name, quotaMib)
	volumeName := volumePoolVolumeName(poolPath, name)
	// Serialize operations on the same volume, as the other CreateVolume and
	// DeleteVolume paths do. The lock is per controller pod: across replicas,
	// safety relies on Filestore keeping volume names unique. If another pod
	// creates the same volume concurrently, this pod's create gets HTTP 409
	// ALREADY_EXISTS (or 429 if that create took the last free share) and this
	// pod looks the volume up; on HTTP 409 ABORTED the caller retries.
	if acquired := s.config.volumeLocks.TryAcquire(volumeName); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeName)
	}
	defer s.config.volumeLocks.Release(volumeName)

	poolVol, created, err := s.createVolumePoolVolume(ctx, poolPath, name, quotaMib)
	if err != nil {
		return nil, err
	}
	if poolVol == nil {
		return nil, status.Error(codes.Internal, "the Volume Pool API returned no volume")
	}
	warmEnabled := s.volumePoolWarmEnabled()
	// Without --feature-volume-pool-warm, the CO gets no volume ID for a
	// volume that can't be mounted, so it could never delete one that this
	// call created WARM: delete it now, while still holding the lock. An
	// existing WARM or COLD volume may hold data, so it is never deleted.
	if created && poolVol.State == file.VolumePoolVolumeStateWarm && !warmEnabled {
		return nil, s.deleteCreatedWarmVolumePoolVolume(ctx, volumeName)
	}

	// Check the volume before capacity, however it was found (new or
	// existing): a volume that isn't ready (such as CREATING, an unknown
	// state, or a HOT volume without a mount point) may not yet report its
	// final quota and should fail with Aborted rather than a capacity error,
	// and without --feature-volume-pool-warm an existing WARM or COLD volume
	// should fail with FailedPrecondition.
	checkVolume := checkVolumePoolVolumeMountable
	if warmEnabled {
		checkVolume = checkVolumePoolVolumeCreated
	}
	if err := checkVolume(poolVol); err != nil {
		return nil, err
	}
	capacityBytes, err := s.volumePoolCapacityBytes(ctx, poolVol, created, req.GetCapacityRange(), quotaMib, volumeName)
	if err != nil {
		return nil, err
	}

	// Always emit an empty ip query parameter so CreateVolume returns the same
	// deterministic volume ID across HOT, WARM, and COLD states (and after
	// unfreezes, which move the volume to another share). parseVolumePoolVolumeID
	// still accepts legacy ?ip=<ip> volume IDs for existing PVs.
	//
	// A WARM or COLD volume, which CreateVolume returns only with
	// --feature-volume-pool-warm, has no mount point, so its volume context
	// omits ip and volume; ControllerPublishVolume makes it HOT or unfreezes
	// it and returns its current mount point in the publish context.
	mountable := !isVolumePoolStateRestoredByPublish(poolVol.State)
	compositeVolumeID := buildVolumePoolVolumeID(poolPath, name, "")

	if created {
		klog.Infof("Successfully created Volume Pool volume: %q, Composite ID: %q, State: %q, IP: %q, MountName: %q, Capacity: %d bytes", poolVol.Name, compositeVolumeID, poolVol.State, poolVol.IpAddress, poolVol.MountName, capacityBytes)
	} else {
		klog.Infof("Successfully found existing Volume Pool volume: %q, Composite ID: %q, State: %q, IP: %q, MountName: %q, Capacity: %d bytes", poolVol.Name, compositeVolumeID, poolVol.State, poolVol.IpAddress, poolVol.MountName, capacityBytes)
	}

	fileProtocol := v3FileProtocol
	if protocol, ok := req.GetParameters()[paramFileProtocol]; ok {
		if strings.ToUpper(protocol) == v4_1FileProtocol {
			fileProtocol = v4_1FileProtocol
		}
	}

	resp := &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      compositeVolumeID,
			CapacityBytes: capacityBytes,
			VolumeContext: map[string]string{
				attrFileProtocol: fileProtocol,
			},
		},
	}
	if mountable {
		resp.Volume.VolumeContext[attrIP] = poolVol.IpAddress
		resp.Volume.VolumeContext[attrVolume] = poolVol.MountName
	}

	if mountOpts, ok := req.GetParameters()[paramMountOptions]; ok {
		resp.Volume.VolumeContext[attrMountOptions] = mountOpts
	}

	return resp, nil
}

// lookupVolumePoolVolume returns the volume named volumeName, whatever its
// state, or nil if it does not exist.
//
// The driver sends no ip_acls, so a volume gets the access rules of the share
// it is bound to (which is why some new volumes come back WARM). Without
// --feature-volume-pool-quota, it sends no quota either, so the volume gets the
// pool's default quota (or its share's size), and two CreateVolume requests
// with the same name for the same pool can't ask for different backend
// volumes: the response fields (capacity, protocol, mount options) come from
// the request. With the flag, the quota comes from the capacity range, so
// CreateVolume checks the quota of an existing volume against the request and
// returns codes.AlreadyExists if it doesn't satisfy it.
//
// Only an HTTP 404 from the API means that the volume doesn't exist. Any other
// error is returned as is; the caller logs and maps it.
func (s *controllerServer) lookupVolumePoolVolume(ctx context.Context, volumeName string) (*file.PoolVolume, error) {
	vol, err := s.config.fileService.GetVolumePoolVolume(ctx, volumeName)
	if err == nil {
		return vol, nil
	}
	if file.IsHTTPNotFoundErr(err) {
		return nil, nil
	}
	return nil, err
}

// createVolumePoolVolume creates the volume name in poolPath with a quota of
// quotaMib MiB (0 for the pool's default), or finds the existing volume of that
// name, and returns it whatever its state and quota. The bool is true only if
// this call's create succeeded.
//
// The create comes first, so a new volume costs one API call. Only two create
// errors lead to a lookup (GET): HTTP 409 ALREADY_EXISTS, and any HTTP 429,
// because Filestore looks for a free share before it checks the name, so a full
// pool returns 429 for an existing name. Every other error, including HTTP 409
// ABORTED (contention), keeps its mapping without a lookup.
func (s *controllerServer) createVolumePoolVolume(ctx context.Context, poolPath, name string, quotaMib int64) (*file.PoolVolume, bool, error) {
	volumeName := volumePoolVolumeName(poolPath, name)
	poolVol, createErr := s.config.fileService.CreateVolumePoolVolume(ctx, poolPath, name, quotaMib)
	if createErr == nil {
		return poolVol, true, nil
	}
	switch {
	case file.IsAlreadyExistsErr(createErr):
		// The volume exists, created by an earlier attempt or a concurrent
		// request, so a failed lookup returns its own error.
		klog.Infof("Volume Pool volume %q already exists (HTTP 409 ALREADY_EXISTS), looking it up", volumeName)
		poolVol, err := s.lookupVolumePoolVolume(ctx, volumeName)
		if err != nil {
			klog.Errorf("Failed to look up Volume Pool volume %q after HTTP 409 ALREADY_EXISTS: %v", volumeName, err)
			return nil, false, volumePoolStatusError(err)
		}
		if poolVol == nil {
			// The volume was deleted between the two calls. Another
			// CreateVolume can succeed, so ask the caller to retry.
			klog.Warningf("Volume Pool volume %q was reported as existing but is not found", volumeName)
			return nil, false, status.Errorf(codes.Aborted, "volume %q was reported as existing but is not found, retry", volumeName)
		}
		return poolVol, false, nil
	case file.IsHTTPTooManyRequestsErr(createErr):
		// A full pool, or rate limiting. This also covers two pods racing for
		// the last free share: the loser's lookup usually finds the volume the
		// other created. If the lookup doesn't return the volume, for whatever
		// reason (404, 403, 429, 5xx, a timeout), the original 429 is returned,
		// as before the lookup was added, and the lookup error is logged.
		klog.Infof("Creating Volume Pool volume %q failed with HTTP 429, looking it up in case it already exists: %v", volumeName, createErr)
		poolVol, err := s.lookupVolumePoolVolume(ctx, volumeName)
		if err != nil {
			klog.Warningf("Failed to look up Volume Pool volume %q after HTTP 429 from its create, returning the 429: %v", volumeName, err)
		}
		if poolVol == nil {
			klog.Errorf("Failed to create Volume Pool volume %q in pool %s: %v", name, poolPath, createErr)
			return nil, false, volumePoolStatusError(createErr)
		}
		klog.Infof("Found existing Volume Pool volume %q after HTTP 429; the pool may be full", volumeName)
		return poolVol, false, nil
	default:
		klog.Errorf("Failed to create Volume Pool volume %q in pool %s, quota %d MiB (0 for the volume pool's default): %v", name, poolPath, quotaMib, createErr)
		return nil, false, volumePoolStatusError(createErr)
	}
}

// hasVolumePoolMountPoint reports whether vol has a complete mount point.
func hasVolumePoolMountPoint(vol *file.PoolVolume) bool {
	return vol.IpAddress != "" && vol.MountName != ""
}

// isVolumePoolStateRestoredByPublish reports whether state is WARM or COLD: a
// volume in that state has no mount point until ControllerPublishVolume makes
// it HOT or unfreezes it. Neither this nor isVolumePoolStateServingMountPoint
// holds for a transitional state, such as CREATING, or a state that this
// driver doesn't know.
func isVolumePoolStateRestoredByPublish(state string) bool {
	return state == file.VolumePoolVolumeStateWarm || state == file.VolumePoolVolumeStateCold
}

// isVolumePoolStateServingMountPoint reports whether state is one in which the
// API serves a volume pool volume's mount point: HOT, unspecified, or no state
// reported. Neither this nor isVolumePoolStateRestoredByPublish holds for a
// transitional state, such as CREATING, or a state that this driver doesn't
// know.
func isVolumePoolStateServingMountPoint(state string) bool {
	switch state {
	case "", file.VolumePoolVolumeStateUnspecified, file.VolumePoolVolumeStateHot:
		return true
	}
	return false
}

// checkVolumePoolVolumeCreated returns nil if CreateVolume can return vol with
// --feature-volume-pool-warm, and otherwise the error to return for it. A
// WARM or COLD volume is returned without a mount point:
// ControllerPublishVolume makes it HOT or unfreezes it. The API creates a
// volume WARM when its share allows no clients, and a volume with the
// requested name may have been frozen after an earlier attempt created it. Any
// other volume must be mountable, as checkVolumePoolVolumeMountable checks: a
// volume that is being created, that is in a state this driver doesn't know,
// or that has no mount point gives Aborted.
func checkVolumePoolVolumeCreated(vol *file.PoolVolume) error {
	if vol != nil && isVolumePoolStateRestoredByPublish(vol.State) {
		return nil
	}
	return checkVolumePoolVolumeMountable(vol)
}

// checkVolumePoolVolumeMountable returns nil if vol can be mounted, and
// otherwise the error to return for it. The API reports a mount point only for
// HOT and unspecified-state volumes.
//
// A COLD or WARM volume gives FailedPrecondition, because it stays so until it
// is unfrozen or made HOT. Without --feature-volume-pool-warm, the CO then
// gets no volume ID that it could delete, so the volume must be unfrozen, made
// HOT or deleted out of band. That happens if a volume with the requested name
// was frozen after an earlier attempt created it, or if an earlier create made
// it WARM (which it does when the share it gets allows no clients) and the
// volume wasn't deleted: that create's response was lost, or the delete
// failed. A volume that this call's create returned WARM is deleted before
// this check. With the flag, CreateVolume uses checkVolumePoolVolumeCreated
// instead, and ControllerPublishVolume handles COLD and WARM volumes before
// this check.
//
// The create returns a new volume HOT or WARM, never CREATING. A lookup reports
// CREATING only for a volume that is being restored from a backup, which this
// driver doesn't do, so CREATING gives Aborted only as a defensive case. A
// volume without a mount point gives Aborted too, so that the caller retries
// until it has one: for example, the API reports a volume whose instance is
// being recovered as unspecified-state, without a mount point. A state this
// driver doesn't know also gives Aborted, with a warning.
func checkVolumePoolVolumeMountable(vol *file.PoolVolume) error {
	if vol == nil {
		return status.Error(codes.Internal, "the Volume Pool API returned no volume")
	}
	switch vol.State {
	case "", file.VolumePoolVolumeStateUnspecified, file.VolumePoolVolumeStateHot, file.VolumePoolVolumeStateCreating,
		file.VolumePoolVolumeStateWarm, file.VolumePoolVolumeStateCold:
	default:
		klog.Warningf("Volume Pool volume %q is in unknown state %q", vol.Name, vol.State)
		return status.Errorf(codes.Aborted, "volume %q is in state %q, which can't be mounted", vol.Name, vol.State)
	}
	switch {
	case vol.State == file.VolumePoolVolumeStateCold:
		return status.Errorf(codes.FailedPrecondition, "volume %q is COLD; unfreeze it first", vol.Name)
	case vol.State == file.VolumePoolVolumeStateWarm:
		return status.Errorf(codes.FailedPrecondition, "volume %q is WARM, which cannot be mounted; make it HOT first", vol.Name)
	case vol.State == file.VolumePoolVolumeStateCreating:
		return status.Errorf(codes.Aborted, "volume %q is still being created", vol.Name)
	case !hasVolumePoolMountPoint(vol):
		// HOT, unspecified or no state reported, without a mount point.
		return status.Errorf(codes.Aborted, "volume %q has no mount point yet: its state is %q", vol.Name, vol.State)
	}
	return nil
}

// volumePoolVolumeQuotaMib returns the quota, in MiB, that a new volume pool
// volume gets for capRange, the capacity range of a CreateVolume request. It
// returns 0 if capRange asks for no capacity: the volume then gets its volume
// pool's default volume quota.
//
// The quota is the required capacity rounded up to a whole MiB and raised to at
// least file.MinVolumePoolVolumeQuotaMib, so that the volume is at least as
// large as required. With only a limit, it is the limit rounded down to a whole
// MiB, and at most file.MaxVolumePoolVolumeQuotaMib, so that the volume is not
// larger than the limit.
//
// A malformed capacity range gives InvalidArgument. A capacity range that no
// quota the API accepts, from file.MinVolumePoolVolumeQuotaMib to
// file.MaxVolumePoolVolumeQuotaMib, satisfies gives OutOfRange, as the CSI spec
// requires for an unsupported capacity range.
func volumePoolVolumeQuotaMib(capRange *csi.CapacityRange) (int64, error) {
	required := capRange.GetRequiredBytes()
	limit := capRange.GetLimitBytes()
	switch {
	case required < 0 || limit < 0:
		return 0, status.Errorf(codes.InvalidArgument, "invalid capacity range: required bytes (%d) and limit bytes (%d) must not be negative", required, limit)
	case limit > 0 && required > limit:
		return 0, status.Errorf(codes.InvalidArgument, "invalid capacity range: required bytes (%d) exceed limit bytes (%d)", required, limit)
	case required == 0 && limit == 0:
		return 0, nil
	}

	if limit > 0 && limit < file.MinVolumePoolVolumeQuotaMib*util.Mb {
		return 0, status.Errorf(codes.OutOfRange, "capacity limit of %d bytes is less than the minimum volume pool volume size of %d MiB", limit, file.MinVolumePoolVolumeQuotaMib)
	}

	if required == 0 {
		return min(limit/util.Mb, file.MaxVolumePoolVolumeQuotaMib), nil
	}

	if required > file.MaxVolumePoolVolumeQuotaMib*util.Mb {
		return 0, status.Errorf(codes.OutOfRange, "required capacity of %d bytes exceeds the maximum volume pool volume size of %d MiB", required, file.MaxVolumePoolVolumeQuotaMib)
	}
	quotaMib := (required + util.Mb - 1) / util.Mb
	if quotaMib < file.MinVolumePoolVolumeQuotaMib {
		klog.Warningf("Required capacity of %d bytes is less than the minimum volume pool volume size of %d MiB; rounding up to %d MiB", required, file.MinVolumePoolVolumeQuotaMib, file.MinVolumePoolVolumeQuotaMib)
		return file.MinVolumePoolVolumeQuotaMib, nil
	}
	if limit > 0 && quotaMib*util.Mb > limit {
		return 0, status.Errorf(codes.OutOfRange, "capacity range from %d to %d bytes contains no whole number of MiB", required, limit)
	}
	return quotaMib, nil
}

// volumePoolVolumeCapacityBytes returns the capacity, in bytes, of vol, a
// volume that CreateVolume created or found for capRange, after asking for a
// quota of requestedQuotaMib MiB.
//
// If the API omits the quota (0), it logs a warning and reports
// requestedQuotaMib instead (or 0, meaning unknown, if none was requested). If
// the API reports a quota that is negative, exceeds
// file.MaxVolumePoolVolumeQuotaMib, or does not satisfy capRange, it returns an
// error, so that CreateVolume fails rather than returning a volume outside the
// requested capacity range.
func volumePoolVolumeCapacityBytes(vol *file.PoolVolume, capRange *csi.CapacityRange, requestedQuotaMib int64) (int64, error) {
	if vol.QuotaMib == 0 {
		klog.Warningf("Volume Pool volume %q: the API reported no quota; reporting the requested quota of %d MiB (0 for none) as its capacity instead", vol.Name, requestedQuotaMib)
		return requestedQuotaMib * util.Mb, nil
	}
	if vol.QuotaMib < 0 || vol.QuotaMib > file.MaxVolumePoolVolumeQuotaMib {
		return 0, fmt.Errorf("volume pool volume %q has invalid quota %d MiB (supported range: 1 to %d MiB)", vol.Name, vol.QuotaMib, file.MaxVolumePoolVolumeQuotaMib)
	}
	capBytes := vol.QuotaMib * util.Mb
	if required := capRange.GetRequiredBytes(); required > 0 && capBytes < required {
		return 0, fmt.Errorf("volume pool volume %q quota %d MiB (%d bytes) is less than required capacity of %d bytes", vol.Name, vol.QuotaMib, capBytes, required)
	}
	if limit := capRange.GetLimitBytes(); limit > 0 && capBytes > limit {
		return 0, fmt.Errorf("volume pool volume %q quota %d MiB (%d bytes) exceeds capacity limit of %d bytes", vol.Name, vol.QuotaMib, capBytes, limit)
	}
	return capBytes, nil
}

func (s *controllerServer) handleDeleteVolumePoolVolume(ctx context.Context, req *csi.DeleteVolumeRequest, volumeID string) (*csi.DeleteVolumeResponse, error) {
	klog.V(4).Infof("Deleting Volume Pool volume from composite ID: %q", volumeID)

	// The ID came from CreateVolume, which checked its parts. Check them
	// again, as they become part of the API request path, with the parser
	// that ControllerPublishVolume and ControllerUnpublishVolume use, so that
	// all of them act on, and lock, the same volume.
	name, err := volumePoolVolumeNameFromID(volumeID)
	if err != nil {
		klog.Errorf("Invalid composite volume ID %q: %v", volumeID, err)
		return nil, err
	}
	if acquired := s.config.volumeLocks.TryAcquire(name); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, name)
	}
	defer s.config.volumeLocks.Release(name)

	if err := s.deleteVolumePoolVolume(ctx, name); err != nil {
		klog.Errorf("Failed to delete Volume Pool volume %q: %v", volumeID, err)
		// The API refuses to delete a volume that another operation, such as
		// the backup that follows a freeze, holds: Aborted, since the CSI spec
		// gives that answer for an operation pending for the volume.
		return nil, volumePoolBusyStatusError(err)
	}

	klog.Infof("Successfully deleted Volume Pool volume: %q", volumeID)
	return &csi.DeleteVolumeResponse{}, nil
}

// deleteCreatedWarmVolumePoolVolume deletes the volume volumeName, which this
// CreateVolume call just created WARM, without --feature-volume-pool-warm,
// and returns the error for the call: Aborted if the volume is gone, so that
// the caller retries and gets a new volume, or FailedPrecondition with the
// delete error if it isn't.
//
// The delete is the one deleteCreatedVolumePoolVolume makes.
func (s *controllerServer) deleteCreatedWarmVolumePoolVolume(ctx context.Context, volumeName string) error {
	if err := s.deleteCreatedVolumePoolVolume(ctx, volumeName); err != nil {
		klog.Errorf("Volume Pool volume %q was created WARM, which can't be mounted, and deleting it failed; delete it out of band: %v", volumeName, err)
		return status.Errorf(codes.FailedPrecondition, "volume %q was created WARM, which cannot be mounted, and deleting it failed: %v", volumeName, err)
	}
	klog.Warningf("Volume Pool volume %q was created WARM, which can't be mounted; deleted it, returning Aborted so that the caller retries", volumeName)
	return status.Errorf(codes.Aborted, "volume %q was created WARM, which cannot be mounted, and was deleted; retry to get a new volume", volumeName)
}

// deleteCreatedVolumePoolVolume deletes the volume volumeName, which this
// CreateVolume call just created but can't return. The caller holds the
// volume's lock. The delete gets its own context, detached from the request
// and bounded by volumePoolCleanupTimeout, so that a CO timeout right after the
// create doesn't leak the volume. It is tried once: a Filestore DELETE has no
// precondition, so a late retry could delete a volume that another replica has
// created since. A volume that is already gone counts as deleted.
func (s *controllerServer) deleteCreatedVolumePoolVolume(ctx context.Context, volumeName string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), volumePoolCleanupTimeout)
	defer cancel()
	return s.deleteVolumePoolVolume(cleanupCtx, volumeName)
}

// volumePoolCapacityBytes returns the capacity to report for poolVol, the
// volume that CreateVolume created (created) or found for capRange, with the
// quota of quotaMib MiB that it asked for (0 for the pool's default).
//
// Without --feature-volume-pool-quota, it is the required capacity, as before
// per-volume quotas, with a warning if the volume's quota is smaller.
//
// With it, it is the volume's quota (see volumePoolVolumeCapacityBytes). A
// created volume whose quota doesn't satisfy capRange is deleted, and
// CreateVolume fails with Internal. An existing volume is never deleted: if its
// quota doesn't satisfy capRange, the request asks for another volume than the
// one with its name, and CreateVolume fails with AlreadyExists; if the API
// reports a quota that no volume can have, it fails with Internal.
func (s *controllerServer) volumePoolCapacityBytes(ctx context.Context, poolVol *file.PoolVolume, created bool, capRange *csi.CapacityRange, quotaMib int64, volumeName string) (int64, error) {
	if !s.volumePoolQuotaEnabled() {
		capacityBytes := capRange.GetRequiredBytes()
		if poolVol.QuotaMib > 0 && poolVol.QuotaMib <= file.MaxVolumePoolVolumeQuotaMib && capacityBytes > 0 && poolVol.QuotaMib*util.Mb < capacityBytes {
			klog.Warningf("Volume Pool volume %q created with pool default quota %d MiB, smaller than requested %d bytes (per-volume quota sizing is disabled)", poolVol.Name, poolVol.QuotaMib, capacityBytes)
		}
		return capacityBytes, nil
	}
	capacityBytes, err := volumePoolVolumeCapacityBytes(poolVol, capRange, quotaMib)
	if err == nil {
		return capacityBytes, nil
	}
	switch {
	case created:
		klog.Errorf("Volume Pool volume %q has unusable capacity: %v; deleting volume", volumeName, err)
		if cleanupErr := s.deleteCreatedVolumePoolVolume(ctx, volumeName); cleanupErr != nil {
			klog.Errorf("Failed to delete Volume Pool volume %q after capacity mismatch: %v", volumeName, cleanupErr)
			return 0, status.Errorf(codes.Internal, "%v (cleanup failed; volume may be orphaned: %v)", err, cleanupErr)
		}
		return 0, status.Error(codes.Internal, err.Error())
	case poolVol.QuotaMib < 0 || poolVol.QuotaMib > file.MaxVolumePoolVolumeQuotaMib:
		klog.Errorf("Existing Volume Pool volume %q has unusable capacity: %v", volumeName, err)
		return 0, status.Error(codes.Internal, err.Error())
	default:
		klog.Warningf("Existing Volume Pool volume %q doesn't match the requested capacity: %v", volumeName, err)
		return 0, status.Errorf(codes.AlreadyExists, "volume %q already exists with a capacity that doesn't match the request: %v", volumeName, err)
	}
}

// deleteVolumePoolVolume deletes the Volume Pool volume volumeName. A volume
// that doesn't exist (HTTP 404) counts as deleted. The caller holds the
// volume's lock.
func (s *controllerServer) deleteVolumePoolVolume(ctx context.Context, volumeName string) error {
	err := s.config.fileService.DeleteVolumePoolVolume(ctx, volumeName)
	if err != nil && isVolumePoolNotFound(err) {
		klog.Warningf("Volume Pool volume %q not found, treating it as deleted", volumeName)
		s.published.forgetVolume(volumeName)
		return nil
	}
	if err == nil {
		s.published.forgetVolume(volumeName)
	}
	return err
}
