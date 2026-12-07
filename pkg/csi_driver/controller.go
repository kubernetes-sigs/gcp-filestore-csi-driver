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
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/net/context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
	cloud "sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/metrics"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/util"
)

const (
	modeInstance      = "modeInstance"
	modeVolumePool    = "modeVolumePool"
	newInstanceVolume = "vol1"

	defaultTier      = "standard"
	enterpriseTier   = "enterprise"
	premiumTier      = "premium"
	basicHDDTier     = "basic_hdd"
	basicSSDTier     = "basic_ssd"
	highScaleTier    = "high_scale_ssd"
	zonalTier        = "zonal"
	regionalTier     = "regional"
	defaultNetwork   = "default"
	v3FileProtocol   = "NFS_V3"
	v4_1FileProtocol = "NFS_V4_1"

	defaultTierMinSize       = 100 * util.Gb
	defaultTierMaxSize       = 639 * util.Tb / 10
	enterpriseTierMinSize    = 1 * util.Tb
	enterpriseTierMaxSize    = 10 * util.Tb
	highScaleTierMinSize     = 10 * util.Tb
	highScaleTierMaxSize     = 100 * util.Tb
	zonalSmallTierMinSize    = 1 * util.Tb
	zonalSmallTierMaxSize    = 9984 * util.Gb
	zonalLargeTierMinSize    = 10 * util.Tb
	zonalLargeTierMaxSize    = 100 * util.Tb
	regionalSmallTierMinSize = 100 * util.Gb
	regionalSmallTierMaxSize = 9984 * util.Gb
	regionalLargeTierMinSize = 10 * util.Tb
	regionalLargeTierMaxSize = 100 * util.Tb
	premiumTierMinSize       = 25 * util.Tb / 10
	premiumTierMaxSize       = 639 * util.Tb / 10

	directPeering         = "DIRECT_PEERING"
	privateServiceAccess  = "PRIVATE_SERVICE_ACCESS"
	privateServiceConnect = "PRIVATE_SERVICE_CONNECT"

	// Keys for Topology.
	TopologyKeyZone = "topology.gke.io/zone"
)

// Volume attributes
const (
	attrIP                 = "ip"
	attrVolume             = "volume"
	attrSupportLockRelease = "supportLockRelease"
	attrFileProtocol       = "fileProtocol"
	attrMountOptions       = "mountOptions"
)

// CreateVolume parameters
const (
	paramTier               = "tier"
	paramLocation           = "location"
	paramNetwork            = "network"
	ParamReservedIPV4CIDR   = "reserved-ipv4-cidr"
	ParamReservedIPRange    = "reserved-ip-range"
	ParamConnectMode        = "connect-mode"
	ParamPscEndpointProject = "psc-endpoint-project"
	// ParamPscEndpointSubnetwork specifies the subnetwork for the PSC endpoint IP in manual mode
	// (precedence: StorageClass param > --psc-endpoint-subnetwork > gce.conf subnetwork-name).
	// Full resource path (projects/<network-project>/regions/<region>/subnetworks/<subnet>) is recommended;
	// short names resolve in the network project and instance region.
	ParamPscEndpointSubnetwork     = "psc-endpoint-subnetwork"
	ParamPscRequestedIPAddress     = "psc-requested-ip-address"
	paramMultishare                = "multishare"
	ParamInstanceEncryptionKmsKey  = "instance-encryption-kms-key"
	ParamMultishareInstanceScLabel = "instance-storageclass-label"
	ParamNfsExportOptions          = "nfs-export-options-on-create"
	paramMaxVolumeSize             = "max-volume-size"
	paramFileProtocol              = "protocol"
	paramMountOptions              = "mount-options"

	// Keys for PV and PVC parameters as reported by external-provisioner
	ParameterKeyPVCName      = "csi.storage.k8s.io/pvc/name"
	ParameterKeyPVCNamespace = "csi.storage.k8s.io/pvc/namespace"
	ParameterKeyPVName       = "csi.storage.k8s.io/pv/name"

	// User provided labels
	ParameterKeyLabels = "labels"

	// Keys for tags to attach to the provisioned Filestore shares and instances.
	tagKeyCreatedForClaimNamespace = "kubernetes_io_created-for_pvc_namespace"
	tagKeyCreatedForClaimName      = "kubernetes_io_created-for_pvc_name"
	tagKeyCreatedForVolumeName     = "kubernetes_io_created-for_pv_name"
	tagKeyCreatedBy                = "storage_gke_io_created-by"
	tagKeySnapshotName             = "storage_gke_io_created-for_csi_snapshot_name"
	TagKeyClusterName              = "storage_gke_io_cluster_name"
	TagKeyClusterLocation          = "storage_gke_io_cluster_location"
)

// Parameters to define capacity range for Filestore tiers
var (
	defaultRange       = capacityRangeForTier{min: defaultTierMinSize, max: defaultTierMaxSize}
	enterpriseRange    = capacityRangeForTier{min: enterpriseTierMinSize, max: enterpriseTierMaxSize}
	highScaleRange     = capacityRangeForTier{min: highScaleTierMinSize, max: highScaleTierMaxSize}
	premiumRange       = capacityRangeForTier{min: premiumTierMinSize, max: premiumTierMaxSize}
	zonalSmallRange    = capacityRangeForTier{min: zonalSmallTierMinSize, max: zonalSmallTierMaxSize}
	zonalLargeRange    = capacityRangeForTier{min: zonalLargeTierMinSize, max: zonalLargeTierMaxSize}
	regionalSmallRange = capacityRangeForTier{min: regionalSmallTierMinSize, max: regionalSmallTierMaxSize}
	regionalLargeRange = capacityRangeForTier{min: regionalLargeTierMinSize, max: regionalLargeTierMaxSize}
)

// tierToCapacityRange maps tier names to their corresponding capacity ranges
var tierToCapacityRange map[string]capacityRangeForTier = map[string]capacityRangeForTier{
	defaultTier:    defaultRange,
	enterpriseTier: enterpriseRange,
	highScaleTier:  highScaleRange,
	zonalTier:      zonalSmallRange,
	premiumTier:    premiumRange,
	basicSSDTier:   premiumRange, //these two are aliases
	basicHDDTier:   defaultRange, //these two are aliases
	regionalTier:   regionalSmallRange,
}

// capacityRangeForTier represents minimum and maximum capacity values for a tier
type capacityRangeForTier struct {
	min int64
	max int64
}

// controllerServer handles volume provisioning
type controllerServer struct {
	csi.UnimplementedControllerServer
	config *controllerServerConfig
	// published tracks in-memory (volumeName -> nodeName -> IPv4) ownership for
	// volume pool volumes published by this controller process, so unpublish
	// and publish can distinguish a deleted node's reused IP from an IP
	// legitimately published to the new node.
	published volumePoolPublishedTracker
	// unfreezeWg is an unexported test seam tracking detached unfreeze
	// goroutines so unit tests can wait deterministically for them to exit
	// after RPC calls finish (GCFSDriver.Run has no graceful shutdown drain).
	unfreezeWg           sync.WaitGroup
	pscManualProvisioner *pscManualProvisioner
}

type controllerServerConfig struct {
	driver               *GCFSDriver
	fileService          file.Service
	cloud                *cloud.Cloud
	ipAllocator          *util.IPAllocator
	volumeLocks          *util.VolumeLocks
	enableMultishare     bool
	statefulController   *MultishareStatefulController
	multiShareController *MultishareController
	reconciler           *MultishareReconciler
	metricsManager       *metrics.MetricsManager
	ecfsDescription      string
	isRegional           bool
	clusterName          string
	features             *GCFSDriverFeatureOptions
	extraVolumeLabels    map[string]string
	tagManager           cloud.TagService
	// volumePoolNodes looks up the nodes that volume pool volumes are
	// published to. It is nil when the Volume Pools feature is off, and when
	// the feature has no Kubernetes client, as in tests. Publishing a volume
	// pool volume without it returns Internal, or Unimplemented when the
	// feature is off.
	volumePoolNodes *volumePoolNodes
	pscEndpointMode string
}

func newControllerServer(config *controllerServerConfig) csi.ControllerServer {
	cs := &controllerServer{config: config}
	cs.pscManualProvisioner = newPSCManualProvisioner(cs)
	config.ipAllocator = util.NewIPAllocator(make(map[string]bool))
	if config.enableMultishare {
		config.multiShareController = NewMultishareController(config)
		config.multiShareController.opsManager.controllerServer = cs
		features := config.features
		if features != nil {
			if features.FeatureStateful.Enabled {
				config.statefulController = NewMultishareStatefulController(config)
				config.statefulController.mc = config.multiShareController
			}

		}
	}
	if config.reconciler != nil {
		klog.Infof("stateful reconciler enabled, setting its controller server")
		config.reconciler.controllerServer = cs
	}
	return cs
}

// NewTenantControllerServer constructs an isolated per-tenant CSI
// ControllerServer with multishare disabled, a dedicated VolumeLocks instance,
// no IPAllocator, and a tenant-scoped TagManager free of host --resource-tags.
func NewTenantControllerServer(config *GCFSDriverConfig, tenantCloud *cloud.Cloud, tagManager cloud.TagService) (csi.ControllerServer, error) {
	if config == nil {
		return nil, fmt.Errorf("driver config must not be nil")
	}
	if config.Name == "" {
		return nil, fmt.Errorf("driver name missing")
	}
	if tenantCloud == nil || tenantCloud.File == nil {
		return nil, fmt.Errorf("tenantCloud and tenantCloud.File must not be nil")
	}
	if tagManager == nil {
		tagManager = cloud.NewTagManager(tenantCloud)
	}

	features := &GCFSDriverFeatureOptions{
		FeatureLockRelease:              &FeatureLockRelease{Enabled: false},
		FeatureStateful:                 &FeatureStateful{Enabled: false},
		FeatureMaxSharesPerInstance:     &FeatureMaxSharesPerInstance{Enabled: false},
		FeatureMultishareBackups:        &FeatureMultishareBackups{Enabled: false},
		FeatureVolumePools:              &FeatureVolumePools{Enabled: false},
		FeatureNFSExportOptionsOnCreate: &FeatureNFSExportOptionsOnCreate{Enabled: false},
		FeatureNFSv4Support:             &FeatureNFSv4Support{Enabled: false},
	}
	if config.FeatureOptions != nil {
		if config.FeatureOptions.FeatureNFSExportOptionsOnCreate != nil {
			v := *config.FeatureOptions.FeatureNFSExportOptionsOnCreate
			features.FeatureNFSExportOptionsOnCreate = &v
		}
		if config.FeatureOptions.FeatureNFSv4Support != nil {
			v := *config.FeatureOptions.FeatureNFSv4Support
			features.FeatureNFSv4Support = &v
		}
	}

	var extraLabels map[string]string
	if len(config.ExtraVolumeLabels) > 0 {
		extraLabels = make(map[string]string, len(config.ExtraVolumeLabels))
		for k, v := range config.ExtraVolumeLabels {
			extraLabels[k] = v
		}
	}

	tenantDriverConfig := &GCFSDriverConfig{
		Name:              config.Name,
		Version:           config.Version,
		RunController:     true,
		Cloud:             tenantCloud,
		Metrics:           config.Metrics,
		IsRegional:        config.IsRegional,
		ClusterName:       config.ClusterName,
		FeatureOptions:    features,
		ExtraVolumeLabels: extraLabels,
		TagManager:        tagManager,
	}
	baseDriver := newBaseDriver(tenantDriverConfig)
	baseDriver.addControllerServiceCapabilities(defaultControllerServiceCapabilities)

	cs := &controllerServer{
		config: &controllerServerConfig{
			driver:            baseDriver,
			fileService:       tenantCloud.File,
			cloud:             tenantCloud,
			ipAllocator:       nil,
			volumeLocks:       util.NewVolumeLocks(),
			enableMultishare:  false,
			metricsManager:    config.Metrics,
			isRegional:        config.IsRegional,
			clusterName:       config.ClusterName,
			features:          features,
			extraVolumeLabels: extraLabels,
			tagManager:        tagManager,
		},
	}
	cs.pscManualProvisioner = newPSCManualProvisioner(cs)
	return cs, nil
}

func (m *controllerServer) Run(stopCh <-chan struct{}) {
	m.config.volumePoolNodes.Start(stopCh)
	if m.config.multiShareController == nil {
		return
	}

	m.config.multiShareController.Run(stopCh)
}

// CreateVolume creates a GCFS instance
func (s *controllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	volumePoolPath := req.GetParameters()[paramKeyVolumePool]
	if volumePoolPath != "" {
		if hasParamIgnoreCase(req.GetParameters(), ParamPscEndpointSubnetwork) {
			return nil, status.Errorf(codes.InvalidArgument, "%s parameter can only be used in PSC manual mode with %s", ParamPscEndpointSubnetwork, privateServiceConnect)
		}
		if s.config.features.FeatureVolumePools == nil || !s.config.features.FeatureVolumePools.Enabled {
			return nil, status.Error(codes.FailedPrecondition, "cannot create volume pool volume: Volume Pools feature is disabled")
		}
		return s.handleCreateVolumePoolVolume(ctx, req, volumePoolPath)
	}

	if strings.ToLower(req.GetParameters()[paramMultishare]) == "true" {
		mode, err := resolvePSCEndpointMode(req.GetParameters(), s.config.pscEndpointMode)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if mode == PSCEndpointModeManual {
			return nil, status.Error(codes.InvalidArgument, "multishare volumes are not supported in PSC manual endpoint creation mode")
		}
		if hasParamIgnoreCase(req.GetParameters(), ParamPscEndpointSubnetwork) {
			return nil, status.Errorf(codes.InvalidArgument, "%s parameter can only be used in PSC manual mode with %s", ParamPscEndpointSubnetwork, privateServiceConnect)
		}
		if s.config.multiShareController == nil {
			return nil, status.Error(codes.InvalidArgument, "multishare controller not enabled")
		}
		start := time.Now()
		var response *csi.CreateVolumeResponse
		if s.config.features.FeatureStateful.Enabled {
			response, err = s.config.statefulController.CreateVolume(ctx, req)
		} else {
			response, err = s.config.multiShareController.CreateVolume(ctx, req)
		}
		duration := time.Since(start)
		s.config.metricsManager.RecordOperationMetrics(err, methodCreateVolume, modeMultishare, duration)

		if err != nil {
			klog.Errorf("CreateVolume returned an error %v, for request %+v", err, req)
			return nil, file.StatusError(err)
		}
		klog.Infof("CreateVolume response %v, for request %+v", response, req)
		return response, nil
	}

	pscMode, err := resolvePSCEndpointMode(req.GetParameters(), s.config.pscEndpointMode)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	connectMode, _ := getParamIgnoreCase(req.GetParameters(), ParamConnectMode)
	if pscMode == PSCEndpointModeManual && strings.EqualFold(connectMode, privateServiceConnect) {
		return s.pscManualProvisioner.Create(ctx, req)
	}

	klog.V(4).Infof("CreateVolume called with request %+v", req)
	name := req.GetName()
	if len(name) == 0 {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume name must be provided")
	}

	if err := s.config.driver.validateVolumeCapabilities(req.GetVolumeCapabilities()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	tier := getTierFromParams(req.GetParameters())
	capBytes, err := getRequestCapacity(req.GetCapacityRange(), tier)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	klog.V(5).Infof("Using capacity bytes %d for volume %q", capBytes, name)

	mutableParams := req.GetMutableParameters()
	newFiler, err := s.generateNewFileInstance(name, capBytes, req.GetParameters(), mutableParams, req.GetAccessibilityRequirements())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	volumeID := getVolumeIDFromFileInstance(newFiler, modeInstance)
	if acquired := s.config.volumeLocks.TryAcquire(volumeID); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer s.config.volumeLocks.Release(volumeID)

	if req.GetVolumeContentSource() != nil {
		if req.GetVolumeContentSource().GetVolume() != nil {
			return nil, status.Error(codes.InvalidArgument, "Unsupported volume content source")
		}

		if req.GetVolumeContentSource().GetSnapshot() != nil {
			id := req.GetVolumeContentSource().GetSnapshot().GetSnapshotId()
			isBackupSource, err := util.IsBackupHandle(id)
			if err != nil || !isBackupSource {
				return nil, status.Errorf(codes.InvalidArgument, "Unsupported volume content source %v", id)
			}
			_, err = s.config.fileService.GetBackup(ctx, id)
			if err != nil {
				klog.Errorf("Failed to get volume %v source snapshot %v: %v", name, id, err.Error())
				return nil, file.StatusError(err)
			}
			newFiler.BackupSource = id
		}
	}

	// Check if the instance already exists
	filer, err := s.config.fileService.GetInstance(ctx, newFiler)
	// No error is returned if the instance is not found during CreateVolume.
	if err != nil && !file.IsNotFoundErr(err) {
		// Failed to GetInstance, however the Filestore instance may already be created.
		// The error should be non-final.
		return nil, file.StatusError(err)
	}

	// If tags are used, check if they exist
	if tags, ok := req.GetParameters()[cloud.ParameterKeyResourceTags]; ok {
		_, err = s.config.tagManager.ValidateResourceTags(ctx, "CreateVolumeRequest", tags)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}

	if filer != nil {
		klog.V(4).Infof("Found existing instance %+v, current instance %+v\n", filer, newFiler)
		// Instance already exists, check if it meets the request
		if err = file.CompareInstances(newFiler, filer); err != nil {
			return nil, status.Error(codes.AlreadyExists, err.Error())
		}
		// Check if the filestore instance is in the process of getting created.
		if filer.State == "CREATING" {
			msg := fmt.Sprintf("Volume %v not ready, current state: %v", name, filer.State)
			klog.V(4).Info(msg)
			return nil, status.Error(codes.DeadlineExceeded, msg)
		}
		if filer.State != "READY" {
			msg := fmt.Sprintf("Volume %v not ready, current state: %v", name, filer.State)
			klog.V(4).Info(msg)
			return nil, status.Error(codes.Unavailable, msg)
		}
	} else {
		param := req.GetParameters()
		// If we are creating a new instance, we need to pick an unused CIDR range from reserved-ipv4-cidr
		// If the param was not provided, we default reservedIPRange to "" and cloud provider takes care of the allocation
		if newFiler.Network.ConnectMode == privateServiceAccess {
			if reservedIPRange, ok := param[ParamReservedIPRange]; ok {
				if IsCIDR(reservedIPRange) {
					return nil, status.Errorf(codes.InvalidArgument, "When using connect mode PRIVATE_SERVICE_ACCESS, if reserved IP range is specified, it must be a named address range instead of direct CIDR value %v", reservedIPRange)
				}
				newFiler.Network.ReservedIpRange = reservedIPRange
			}
		} else if reservedIPV4CIDR, ok := param[ParamReservedIPV4CIDR]; ok {
			if s.config.ipAllocator == nil {
				return nil, status.Error(codes.InvalidArgument, "reserved-ipv4-cidr is not supported when IP allocator is disabled")
			}
			reservedIPRange, err := s.reserveIPRange(ctx, newFiler, reservedIPV4CIDR)

			// Possible cases are 1) CreateInstanceAborted, 2)CreateInstance running in background
			// The ListInstances response will contain the reservedIPRange if the operation was started
			// In case of abort, the CIDR IP is released and available for reservation
			defer s.config.ipAllocator.ReleaseIPRange(reservedIPRange)
			if err != nil {
				return nil, file.StatusError(err)
			}

			// Adding the reserved IP range to the instance object
			newFiler.Network.ReservedIpRange = reservedIPRange
		}

		// Add labels.
		labels, err := extractLabels(param, s.config.extraVolumeLabels, s.config.driver.config.Name)
		if err != nil {
			return nil, file.StatusError(err)
		}
		newFiler.Labels = labels

		// Create the instance
		var createErr error
		filer, createErr = s.config.fileService.CreateInstance(ctx, newFiler)
		if createErr != nil {
			klog.Errorf("Create volume for volume Id %s failed: %v", volumeID, createErr.Error())
			return nil, file.StatusError(createErr)
		}
	}

	if err := s.config.tagManager.AttachResourceTags(ctx, cloud.FilestoreInstance, filer.Name, filer.Location, req.GetName(), req.GetParameters()); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	resp := &csi.CreateVolumeResponse{Volume: s.fileInstanceToCSIVolume(filer, modeInstance)}
	if mountOptions, ok := req.GetParameters()[paramMountOptions]; ok && mountOptions != "" {
		if resp.Volume.VolumeContext == nil {
			resp.Volume.VolumeContext = make(map[string]string)
		}
		resp.Volume.VolumeContext[attrMountOptions] = mountOptions
	}

	klog.Infof("CreateVolume succeeded: %+v", resp)
	return resp, nil
}

// reserveIPRange returns the available IP in the cidr
func (s *controllerServer) reserveIPRange(ctx context.Context, filer *file.ServiceInstance, cidr string) (string, error) {
	if s.config.ipAllocator == nil {
		return "", status.Error(codes.InvalidArgument, "reserved-ipv4-cidr is not supported when IP allocator is disabled")
	}
	cloudInstancesReservedIPRanges, err := s.getCloudInstancesReservedIPRanges(ctx, filer)
	if err != nil {
		return "", err
	}
	ipRangeSize := util.IpRangeSize
	if filer.Tier == enterpriseTier || filer.Tier == zonalTier || filer.Tier == regionalTier {
		ipRangeSize = util.IpRangeSizeEnterprise
	}
	if filer.Tier == highScaleTier {
		ipRangeSize = util.IpRangeSizeHighScale
	}
	unreservedIPBlock, err := s.config.ipAllocator.GetUnreservedIPRange(cidr, ipRangeSize, cloudInstancesReservedIPRanges)
	if err != nil {
		return "", err
	}
	return unreservedIPBlock, nil
}

// getCloudInstancesReservedIPRanges gets the list of reservedIPRanges from cloud instances
func (s *controllerServer) getCloudInstancesReservedIPRanges(ctx context.Context, filer *file.ServiceInstance) (map[string]bool, error) {
	instances, err := s.config.fileService.ListInstances(ctx, filer)
	if err != nil {
		return nil, status.Error(codes.Aborted, err.Error())
	}
	// Due to unreachable location some instances may not show up here.
	// TODO: create a new function to take a list of locations
	// and return error if unreachable contained the region of interest.
	multiShareInstances, err := s.config.fileService.ListMultishareInstances(ctx, &file.ListFilter{Project: filer.Project, Location: "-"})
	if err != nil {
		return nil, status.Error(codes.Aborted, err.Error())
	}

	// Initialize an empty reserved list. It will be populated with all the
	// reservedIPRanges obtained from the cloud instances in the same VPC network
	// as the ServiceInstance.
	cloudInstancesReservedIPRanges := make(map[string]bool)
	for _, instance := range instances {
		if strings.EqualFold(instance.Network.Name, filer.Network.Name) {
			cloudInstancesReservedIPRanges[instance.Network.ReservedIpRange] = true
		}
	}
	for _, instance := range multiShareInstances {
		if strings.EqualFold(instance.Network.Name, filer.Network.Name) {
			cloudInstancesReservedIPRanges[instance.Network.ReservedIpRange] = true
		}
	}
	return cloudInstancesReservedIPRanges, nil
}

// DeleteVolume deletes a GCFS instance
func (s *controllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	klog.Infof("DeleteVolume called with request %+v", req)
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id is empty")
	}

	if isVolumePoolVolumeID(volumeID) {
		if s.config.features.FeatureVolumePools == nil || !s.config.features.FeatureVolumePools.Enabled {
			return nil, status.Errorf(codes.FailedPrecondition, "cannot delete volume pool volume %q: Volume Pools feature is disabled", volumeID)
		}
		return s.handleDeleteVolumePoolVolume(ctx, req, volumeID)
	}

	if isMultishareVolId(volumeID) {
		if s.config.multiShareController == nil {
			return nil, status.Error(codes.InvalidArgument, "multishare controller not enabled")
		}
		start := time.Now()
		var response *csi.DeleteVolumeResponse
		var err error
		if s.config.features.FeatureStateful.Enabled {
			response, err = s.config.statefulController.DeleteVolume(ctx, req)
		} else {
			response, err = s.config.multiShareController.DeleteVolume(ctx, req)
		}
		duration := time.Since(start)
		s.config.metricsManager.RecordOperationMetrics(err, methodDeleteVolume, modeMultishare, duration)
		if err != nil {
			klog.Errorf("Deletevolume returned error %v, for request: %+v", err, req)
			return nil, file.StatusError(err)
		}
		klog.Infof("Deletevolume response %+v, for request: %+v", response, req)
		return response, nil
	}

	pscMode, err := resolvePSCEndpointMode(nil, s.config.pscEndpointMode)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if pscMode == PSCEndpointModeManual {
		return s.pscManualProvisioner.Delete(ctx, req)
	}

	filer, _, err := getFileInstanceFromID(volumeID)
	if err != nil {
		// An invalid ID should be treated as doesn't exist
		klog.V(5).Infof("failed to get instance for volume %v deletion: %v", volumeID, err)
		return &csi.DeleteVolumeResponse{}, nil
	}

	if acquired := s.config.volumeLocks.TryAcquire(volumeID); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer s.config.volumeLocks.Release(volumeID)

	filer.Project = s.config.cloud.Project
	filer, err = s.config.fileService.GetInstance(ctx, filer)
	if err != nil {
		if file.IsNotFoundErr(err) {
			return &csi.DeleteVolumeResponse{}, nil
		}
		return nil, file.StatusError(err)
	}

	if filer.State == "DELETING" {
		return nil, status.Errorf(codes.DeadlineExceeded, "Volume %s is in state: %s", volumeID, filer.State)
	}

	err = s.config.fileService.DeleteInstance(ctx, filer)
	if err != nil {
		klog.Errorf("Delete volume for volume Id %s failed: %v", volumeID, err.Error())
		return nil, file.StatusError(err)
	}

	klog.Infof("DeleteVolume succeeded for volume %v", volumeID)
	return &csi.DeleteVolumeResponse{}, nil
}

func (s *controllerServer) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id is empty")
	}
	caps := req.GetVolumeCapabilities()
	if len(caps) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume capabilities is empty")
	}

	// Check that the volume exists
	filer, _, err := getFileInstanceFromID(volumeID)
	if err != nil {
		// An invalid id format is treated as doesn't exist
		return nil, status.Error(codes.NotFound, err.Error())
	}

	filer.Project = s.config.cloud.Project
	newFiler, err := s.config.fileService.GetInstance(ctx, filer)
	if err != nil && !file.IsNotFoundErr(err) {
		return nil, file.StatusError(err)
	}
	if newFiler == nil {
		return nil, status.Errorf(codes.NotFound, "volume %v doesn't exist", volumeID)
	}

	// Validate that the volume matches the capabilities
	// Note that there is nothing in the instance that we actually need to validate
	if err := s.config.driver.validateVolumeCapabilities(caps); err != nil {
		return &csi.ValidateVolumeCapabilitiesResponse{
			Message: err.Error(),
		}, status.Error(codes.InvalidArgument, err.Error())
	}

	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeContext:      req.GetVolumeContext(),
			VolumeCapabilities: req.GetVolumeCapabilities(),
			Parameters:         req.GetParameters(),
		},
	}, nil
}

func (s *controllerServer) ControllerGetCapabilities(ctx context.Context, req *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	return &csi.ControllerGetCapabilitiesResponse{
		Capabilities: s.config.driver.cscap,
	}, nil
}

func (s *controllerServer) ControllerModifyVolume(ctx context.Context, req *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) {
	klog.V(4).Infof("ControllerModifyVolume called with request %+v", req)

	// Validation
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID cannot be empty")
	}

	if isVolumePoolVolumeID(volumeID) {
		return nil, status.Error(codes.InvalidArgument, "ControllerModifyVolume is not supported for volumepool volumes")
	}

	params := req.GetMutableParameters()
	// If no params (or empty), return success (no-op)
	if len(params) == 0 {
		klog.V(4).Infof("ControllerModifyVolume: no mutable parameters provided, returning success")
		return &csi.ControllerModifyVolumeResponse{}, nil
	}

	// Lock the volume to prevent conflicts with ExpandVolume and other operations
	if acquired := s.config.volumeLocks.TryAcquire(volumeID); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer s.config.volumeLocks.Release(volumeID)

	// Parse the volume ID to get the instance details
	filer, _, err := getFileInstanceFromID(volumeID)
	if err != nil {
		klog.V(4).Infof("failed to parse volume ID %v: %v", volumeID, err)
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Get current instance state from the cloud provider
	filer.Project = s.config.cloud.Project
	filer, err = s.config.fileService.GetInstance(ctx, filer)
	if err != nil {
		if file.IsNotFoundErr(err) {
			return nil, status.Errorf(codes.NotFound, "Volume %s not found", volumeID)
		}
		klog.Errorf("Failed to get instance for volume %s: %v", volumeID, err)
		return nil, file.StatusError(err)
	}

	// Validate and build performance configuration from mutable parameters
	perfConfig, err := validateAndBuildPerformanceConfig(params, filer.Volume.SizeBytes, filer.Tier)
	if err != nil {
		klog.Warningf("Performance config validation failed for volume %s: %v", volumeID, err)
		return nil, status.Errorf(codes.InvalidArgument, "Validation failed: %v", err)
	}

	// If validation returned nil, it means no relevant performance keys were found
	if perfConfig == nil {
		klog.V(4).Infof("No performance parameters found in request for volume %s, returning success", volumeID)
		return &csi.ControllerModifyVolumeResponse{}, nil
	}

	// Call cloud provider to update instance performance
	err = s.config.fileService.UpdateInstancePerformance(ctx, filer, perfConfig)
	if err != nil {
		klog.Errorf("Update failed for volume %s: %v", volumeID, err)
		return nil, file.StatusError(err)
	}

	klog.Infof("ControllerModifyVolume succeeded for volume %v", volumeID)
	return &csi.ControllerModifyVolumeResponse{}, nil
}

// getTierFromParams returns the provided tier or default
func getTierFromParams(params map[string]string) string {
	if val, ok := params[paramTier]; ok {
		return val
	}

	return defaultTier
}

// validator function to check for invalid capacity size requests
func invalidCapacityRange(requestedCapRange *csi.CapacityRange, tier string, validRange *capacityRangeForTier) error {

	requiredCap := requestedCapRange.GetRequiredBytes()
	requireSet := requiredCap > 0
	limitCap := requestedCapRange.GetLimitBytes()
	limitSet := limitCap > 0

	if limitSet && requireSet && limitCap < requiredCap {
		return fmt.Errorf("limit bytes %vTiB is less than required bytes %vTiB", float64(limitCap)/util.Tb, float64(requiredCap)/util.Tb)
	}

	if requireSet {
		if !limitSet && requiredCap > validRange.max {
			klog.Warningf("Request bytes %vTiB is more than maximum instance size bytes %vTiB for tier %s, but no upper bound was specified. Rounding off capacity request to %vTiB for tier %s", float64(requiredCap)/util.Tb, float64(validRange.max)/util.Tb, tier, float64(validRange.max)/util.Tb, tier)
		} else if requiredCap > validRange.max {
			return fmt.Errorf("Request bytes %vTiB is more than maximum instance size bytes %vTiB for tier %s", float64(requiredCap)/util.Tb, float64(validRange.max)/util.Tb, tier)
		}

		if !limitSet && requiredCap < validRange.min {
			// Avoid surprising users by provisioning more than Requested
			klog.Warningf("Required bytes %vTiB is less than minimum instance size capacity %vTiB for tier %s, but no upper bound was specified. Rounding up capacity request to %vTiB for tier %s.", float64(requiredCap)/util.Tb, float64(validRange.min)/util.Tb, tier, float64(validRange.min)/util.Tb, tier)
		}
	}
	if limitSet {
		if limitCap < validRange.min {
			return fmt.Errorf("limit bytes %vTiB is less than minimum instance size bytes %vTiB for tier %s", float64(limitCap)/util.Tb, float64(validRange.min)/util.Tb, tier)

		}
		if !requireSet && limitCap > validRange.max {
			// Avoid surprising users by provisioning less than Requested
			klog.Warningf("required bytes %vTiB is greater than maximum instance size capacity %vTiB for tier %s, but no lower bound was specified. Rounding down capacity request to %vTiB for tier %s", float64(limitCap)/util.Tb, float64(validRange.max)/util.Tb, tier, float64(validRange.max)/util.Tb, tier)
		}
	}

	return nil
}

// provisionableCapacityForTier returns capacity range for tier
func provisionableCapacityForTier(requestedCapRange *csi.CapacityRange, tier string) *capacityRangeForTier {
	tier = strings.ToLower(tier)
	if tier == zonalTier && requestedCapRange != nil && requestedCapRange.GetRequiredBytes() > zonalSmallTierMaxSize {
		// keep this check simple since the capacity bounds are checked thoroughly in the
		// invalidCapacityRange() later.
		return &zonalLargeRange
	}
	if tier == regionalTier && requestedCapRange != nil && requestedCapRange.GetRequiredBytes() > regionalSmallTierMaxSize {
		// keep this check simple since the capacity bounds are checked thoroughly in the
		// invalidCapacityRange() later.
		return &regionalLargeRange
	}
	validRange, ok := tierToCapacityRange[tier]
	if !ok {
		validRange = tierToCapacityRange[defaultTier]
	}
	return &validRange
}

// getRequestCapacity returns the volume size that should be provisioned
func getRequestCapacity(capRange *csi.CapacityRange, tier string) (int64, error) {
	validRange := provisionableCapacityForTier(capRange, tier)

	if capRange == nil {
		return validRange.min, nil
	}

	if err := invalidCapacityRange(capRange, tier, validRange); err != nil {
		return 0, err
	}

	requiredCap := capRange.GetRequiredBytes()
	requireSet := requiredCap > 0
	maxRequired := capRange.GetLimitBytes()
	limitSet := maxRequired > 0

	if requireSet {
		return util.Max(requiredCap, validRange.min), nil
	} else if limitSet {
		return util.Min(maxRequired, validRange.max), nil
	} else {
		return validRange.min, nil
	}
}

// invalidVolumeExpansionRequest returns true if the volume expansion request is beyond the small
// storage band of Filestore instance tier
func invalidVolumeExpansionRequest(capRange *csi.CapacityRange, currentCapacity int64, tier string) bool {
	requiredCap := capRange.GetRequiredBytes()
	switch strings.ToLower(tier) {
	case zonalTier:
		if currentCapacity <= zonalSmallTierMaxSize && requiredCap > zonalSmallTierMaxSize {
			klog.Warningf("volume expansion request of %v bytes is beyond the small zonal tier capacity (%v bytes)", currentCapacity, requiredCap)
			return true
		}
	case regionalTier:
		if currentCapacity <= regionalSmallTierMaxSize && requiredCap > regionalSmallTierMaxSize {
			klog.Warningf("volume expansion request of %v bytes is beyond the small regional tier capacity (%v bytes)", currentCapacity, requiredCap)
			return true
		}
	}
	return false
}

func isBasicTier(tier string) bool {
	switch tier {
	case defaultTier, premiumTier, basicHDDTier, basicSSDTier:
		return true
	}
	return false
}

// generateNewFileInstance populates the GCFS Instance object using
// CreateVolume parameters
func (s *controllerServer) generateNewFileInstance(name string, capBytes int64, params map[string]string, mutableParams map[string]string, topo *csi.TopologyRequirement) (*file.ServiceInstance, error) {
	location, err := s.pickZone(topo)
	if err != nil {
		return nil, fmt.Errorf("invalid topology error %w", err)
	}

	// Set default parameters
	tier := defaultTier
	var nfsExportOptions []*file.NfsExportOptions
	network := defaultNetwork
	connectMode := directPeering
	pscEndpointProject := ""
	pscRequestedIPAddress := ""
	reservedIPRange := ""
	reservedIPV4CIDR := ""
	kmsKeyName := ""
	fileProtocol := ""

	// Validate parameters (case-insensitive).
	for k, v := range params {
		switch strings.ToLower(k) {
		// Cloud API will validate these
		case paramTier:
			tier = v
			if tier == enterpriseTier || tier == regionalTier {
				region, err := util.GetRegionFromZone(location)
				if err != nil {
					return nil, fmt.Errorf("failed to get region from zone %s: %w", location, err)
				}
				location = region
			}
		case ParamNfsExportOptions:
			if s.config.features.FeatureNFSExportOptionsOnCreate == nil || !s.config.features.FeatureNFSExportOptionsOnCreate.Enabled {
				return nil, fmt.Errorf("nfsExportOptions are disabled")
			}
			nfsExportOptions, err = parseNfsExportOptions(v)
			if err != nil {
				return nil, fmt.Errorf("failed to parse nfs-export-options-on-create %s: %v", v, err)
			}
		case paramNetwork:
			network = v
		case ParamConnectMode:
			connectMode = v
			if connectMode != directPeering && connectMode != privateServiceAccess && connectMode != privateServiceConnect {
				return nil, fmt.Errorf("connect mode can only be one of %q, %q or %q", directPeering, privateServiceAccess, privateServiceConnect)
			}
		case ParamPscEndpointProject:
			pscEndpointProject = v
		case ParamPscEndpointSubnetwork:
			return nil, fmt.Errorf("%s parameter can only be used in PSC manual mode with %s", ParamPscEndpointSubnetwork, privateServiceConnect)
		case ParamPscRequestedIPAddress:
			pscRequestedIPAddress = v
		case ParamInstanceEncryptionKmsKey:
			kmsKeyName = v
		case ParamReservedIPV4CIDR:
			reservedIPV4CIDR = v
		case ParamReservedIPRange:
			reservedIPRange = v
		case cloud.ParameterKeyResourceTags:
			continue
		case paramFileProtocol:
			if s.config.features.FeatureNFSv4Support.Enabled {
				fileProtocol = v
			}
		case ParameterKeyLabels, ParameterKeyPVCName, ParameterKeyPVCNamespace, ParameterKeyPVName, paramMountOptions:
		case "csiprovisionersecretname", "csiprovisionersecretnamespace":
		default:
			return nil, fmt.Errorf("invalid parameter %q", k)
		}
	}

	if connectMode == privateServiceConnect &&
		(reservedIPRange != "" || reservedIPV4CIDR != "") {
		return nil, fmt.Errorf(
			"reserved IP range parameters cannot be used with PRIVATE_SERVICE_CONNECT",
		)
	}
	if connectMode != privateServiceConnect && pscEndpointProject != "" {
		return nil, fmt.Errorf(
			"%s parameter can only be used with PRIVATE_SERVICE_CONNECT",
			ParamPscEndpointProject,
		)
	}
	if pscRequestedIPAddress != "" {
		if connectMode != privateServiceConnect {
			return nil, fmt.Errorf(
				"%s parameter can only be used with PRIVATE_SERVICE_CONNECT",
				ParamPscRequestedIPAddress,
			)
		}
		if ip := net.ParseIP(pscRequestedIPAddress); ip == nil || ip.To4() == nil {
			return nil, fmt.Errorf("invalid %s %q: must be a valid IPv4 address", ParamPscRequestedIPAddress, pscRequestedIPAddress)
		}
	}

	switch fileProtocol {
	case v4_1FileProtocol:
		if isBasicTier(tier) {
			return nil, status.Errorf(codes.FailedPrecondition, "Filestore does not support NFSv4.1 protocol with Basic tiers")
		}
	case v3FileProtocol:
	default:
		fileProtocol = v3FileProtocol
	}

	// Validate and set performance configuration if provided from mutable params.
	perfConfig, err := validateAndBuildPerformanceConfig(mutableParams, capBytes, tier)
	if err != nil {
		klog.Warningf("Performance config validation failed for volume %s: %v", name, err)
		return nil, status.Errorf(codes.InvalidArgument, "Validation failed: %v", err)
	}
	if perfConfig != nil {
		klog.V(4).Infof("Setting performance configuration for new volume %s: %+v", name, perfConfig)
	}

	return &file.ServiceInstance{
		Project:  s.config.cloud.Project,
		Name:     name,
		Location: location,
		Tier:     tier,
		Network: file.Network{
			Name:                  network,
			ConnectMode:           connectMode,
			PscEndpointProject:    pscEndpointProject,
			PscRequestedIPAddress: pscRequestedIPAddress,
		},
		Volume: file.Volume{
			Name:      newInstanceVolume,
			SizeBytes: capBytes,
		},
		KmsKeyName:        kmsKeyName,
		NfsExportOptions:  nfsExportOptions,
		Protocol:          fileProtocol,
		PerformanceConfig: perfConfig,
	}, nil
}

// fileInstanceToCSIVolume generates a CSI volume spec from the cloud Instance
func (s *controllerServer) fileInstanceToCSIVolume(instance *file.ServiceInstance, mode string) *csi.Volume {
	resp := &csi.Volume{
		VolumeId:      getVolumeIDFromFileInstance(instance, mode),
		CapacityBytes: instance.Volume.SizeBytes,
		VolumeContext: map[string]string{
			attrIP:     instance.Network.Ip,
			attrVolume: instance.Volume.Name,
		},
	}
	if instance.BackupSource != "" {
		contentSource := &csi.VolumeContentSource{
			Type: &csi.VolumeContentSource_Snapshot{
				Snapshot: &csi.VolumeContentSource_SnapshotSource{
					SnapshotId: instance.BackupSource,
				},
			},
		}
		resp.ContentSource = contentSource
	}

	switch instance.Protocol {
	case v4_1FileProtocol:
		resp.VolumeContext[attrFileProtocol] = v4_1FileProtocol
	case v3FileProtocol:
		resp.VolumeContext[attrFileProtocol] = v3FileProtocol
		if s.config.features.FeatureLockRelease.Enabled && strings.ToLower(instance.Tier) == enterpriseTier {
			resp.VolumeContext[attrSupportLockRelease] = "true"
		}
	default:
		resp.VolumeContext[attrFileProtocol] = v3FileProtocol
	}

	return resp
}

// ControllerExpandVolume expands a GCFS instance share.
func (s *controllerServer) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	klog.V(4).Infof("ControllerExpandVolume called with request %+v", req)
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "ControllerExpandVolume volume ID must be provided")
	}

	if isVolumePoolVolumeID(volumeID) {
		return nil, status.Error(codes.InvalidArgument, "ControllerExpandVolume is not supported for volumepool volumes")
	}

	if isMultishareVolId(volumeID) {
		if s.config.multiShareController == nil {
			return nil, status.Error(codes.InvalidArgument, "multishare controller not enabled")
		}
		start := time.Now()
		var response *csi.ControllerExpandVolumeResponse
		var err error
		if s.config.features.FeatureStateful.Enabled {
			response, err = s.config.statefulController.ControllerExpandVolume(ctx, req)
		} else {
			response, err = s.config.multiShareController.ControllerExpandVolume(ctx, req)
		}
		duration := time.Since(start)
		s.config.metricsManager.RecordOperationMetrics(err, methodExpandVolume, modeMultishare, duration)
		if err != nil {
			klog.Errorf("ControllerExpandVolume returned error %v, for request: %+v", err, req)
			return nil, err
		}
		klog.Infof("ControllerExpandVolume response %+v, for request: %+v", response, req)
		return response, nil
	}

	if acquired := s.config.volumeLocks.TryAcquire(volumeID); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer s.config.volumeLocks.Release(volumeID)

	filer, _, err := getFileInstanceFromID(volumeID)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	filer.Project = s.config.cloud.Project
	filer, err = s.config.fileService.GetInstance(ctx, filer)
	if err != nil {
		return nil, file.StatusError(err)
	}
	if filer.State != "READY" {
		return nil, fmt.Errorf("Volume %q is not yet ready, current state %q", volumeID, filer.State)
	}

	// if the Filestore instance is in a small band of the tier then verify if the volume expansion
	// request cross the band size.
	invalidExpansion := invalidVolumeExpansionRequest(req.GetCapacityRange(), filer.Volume.SizeBytes, filer.Tier)
	if invalidExpansion {
		return nil, status.Errorf(codes.InvalidArgument, "Volume expansion not supported beyond small %s band. Please create a new instance with higher storage capacity.", filer.Tier)
	}

	// getFileInstanceFromID doesn't have tier info set, we have to check the range after GetInstance call
	reqBytes, err := getRequestCapacity(req.GetCapacityRange(), filer.Tier)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if util.BytesToGb(reqBytes) <= util.BytesToGb(filer.Volume.SizeBytes) {
		klog.Infof("Controller expand volume succeeded for volume %v, existing size(bytes): %v", volumeID, filer.Volume.SizeBytes)
		return &csi.ControllerExpandVolumeResponse{
			CapacityBytes:         filer.Volume.SizeBytes,
			NodeExpansionRequired: false,
		}, nil
	}

	hasPendingOps, err := s.config.fileService.HasOperations(ctx, filer, "update", false /* done */)
	if err != nil {
		return nil, file.StatusError(err)
	}

	if hasPendingOps {
		return nil, status.Errorf(codes.DeadlineExceeded, "Update operation ongoing for volume %v", volumeID)
	}

	filer.Volume.SizeBytes = reqBytes
	newfiler, err := s.config.fileService.ResizeInstance(ctx, filer)
	if err != nil {
		return nil, file.StatusError(err)
	}

	klog.Infof("Controller expand volume succeeded for volume %v, new size(bytes): %v", volumeID, newfiler.Volume.SizeBytes)
	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         newfiler.Volume.SizeBytes,
		NodeExpansionRequired: false,
	}, nil
}

func (s *controllerServer) pickZone(top *csi.TopologyRequirement) (string, error) {
	if top == nil {
		return s.config.cloud.Zone, nil
	}

	return pickZoneFromTopology(top)
}

// Pick the first available topology from preferred list or requisite list in that order.
func pickZoneFromTopology(top *csi.TopologyRequirement) (string, error) {
	reqZones, err := getZonesFromTopology(top.GetRequisite())
	if err != nil {
		return "", fmt.Errorf("could not get zones from requisite topology: %w", err)
	}

	prefZones, err := getZonesFromTopology(top.GetPreferred())
	if err != nil {
		return "", fmt.Errorf("could not get zones from preferred topology: %w", err)
	}

	if len(prefZones) == 0 && len(reqZones) == 0 {
		return "", fmt.Errorf("both requisite and preferred topology list empty")
	}

	if len(prefZones) != 0 {
		return prefZones[0], nil
	}
	return reqZones[0], nil
}

func listZonesFromTopology(top *csi.TopologyRequirement) ([]string, error) {
	reqZones, err := getZonesFromTopology(top.GetRequisite())
	if err != nil {
		return reqZones, fmt.Errorf("could not get zones from requisite topology: %w", err)
	}

	prefZones, err := getZonesFromTopology(top.GetPreferred())
	if err != nil {
		return prefZones, fmt.Errorf("could not get zones from preferred topology: %w", err)
	}

	return append(reqZones, prefZones...), nil
}

func getZonesFromTopology(topList []*csi.Topology) ([]string, error) {
	zones := []string{}
	for _, top := range topList {
		if top.GetSegments() == nil {
			return nil, fmt.Errorf("topologies specified but no segments")
		}

		zone, err := getZoneFromSegment(top.GetSegments())
		if err != nil {
			return nil, fmt.Errorf("could not get zone from topology: %w", err)
		}
		zones = append(zones, zone)
	}
	return zones, nil
}

func getZoneFromSegment(seg map[string]string) (string, error) {
	var zone string
	for k, v := range seg {
		switch k {
		case TopologyKeyZone:
			zone = v
		default:
			return "", fmt.Errorf("topology segment has unknown key %v", k)
		}
	}

	if len(zone) == 0 {
		return "", fmt.Errorf("topology specified but could not find zone in segment: %v", seg)
	}
	return zone, nil
}

func extractLabels(parameters, cliLabels map[string]string, driverName string) (map[string]string, error) {
	labels := make(map[string]string)
	scLables := make(map[string]string)
	for k, v := range parameters {
		switch strings.ToLower(k) {
		case ParameterKeyPVCName:
			labels[tagKeyCreatedForClaimName] = v
		case ParameterKeyPVCNamespace:
			labels[tagKeyCreatedForClaimNamespace] = v
		case ParameterKeyPVName:
			labels[tagKeyCreatedForVolumeName] = v
		case ParameterKeyLabels:
			var err error
			scLables, err = util.ConvertLabelsStringToMap(v)
			if err != nil {
				return nil, fmt.Errorf("parameters contain invalid labels parameter: %w", err)
			}
		}
	}

	labels[tagKeyCreatedBy] = strings.ReplaceAll(driverName, ".", "_")
	return mergeLabels(scLables, labels, cliLabels)
}

func mergeLabels(scLabels, metadataLabels, cliLabels map[string]string) (map[string]string, error) {
	result := make(map[string]string)
	for k, v := range metadataLabels {
		result[k] = v
	}

	for k, v := range scLabels {
		if _, ok := result[k]; ok {
			return nil, fmt.Errorf("storage Class labels cannot contain metadata label key %s", k)
		}

		result[k] = v
	}

	// add labels from command line with precedence given to
	// metadata and storage class labels in same order.
	for k, v := range cliLabels {
		if _, ok := result[k]; !ok {
			result[k] = v
		}
	}

	return result, nil
}

func (s *controllerServer) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	klog.V(4).Infof("CreateSnapshot called with request %+v", req)
	if len(req.Name) == 0 {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot name must be provided")
	}
	volumeID := req.GetSourceVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot source volume ID must be provided")
	}

	if isVolumePoolVolumeID(volumeID) {
		return nil, status.Error(codes.InvalidArgument, "CreateSnapshot is not supported for volumepool volumes")
	}
	if isMultishareVolId(volumeID) {
		if s.config.multiShareController == nil {
			return nil, status.Error(codes.InvalidArgument, "multishare controller not enabled")
		}
		start := time.Now()
		response, err := s.config.multiShareController.CreateSnapshot(ctx, req)
		duration := time.Since(start)
		s.config.metricsManager.RecordOperationMetrics(err, methodCreateSnapshot, modeMultishare, duration)
		if err != nil {
			klog.Errorf("CreateSnapshot returned error %v, for request %+v", err, req)
			return nil, err
		}
		klog.Infof("CreateSnapshot response %+v, for request %+v", response, req)
		return response, nil
	}

	if acquired := s.config.volumeLocks.TryAcquire(volumeID); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer s.config.volumeLocks.Release(volumeID)

	backupInfo, err := gatherBackupInfo(req.Name, volumeID, s.config.cloud.Project)
	if err != nil {
		klog.Errorf("Failed to get instance for volumeID %v snapshot, error: %v", volumeID, err.Error())
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	// If parameters are empty we assume 'backup' type by default.
	if req.GetParameters() != nil {
		if _, err := util.IsSnapshotTypeSupported(req.GetParameters()); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}

	// Check for existing snapshot
	backupLocation := util.GetBackupLocation(req.GetParameters())
	backupUri, region, err := file.CreateBackupURI(backupInfo.Location, backupInfo.Project, backupInfo.Name, backupLocation)
	backupInfo.Location = region
	backupInfo.BackupURI = backupUri
	if err != nil {
		klog.Errorf("Failed to create backup URI from given name %s and location %s, error: %v", req.Name, backupLocation, err.Error())
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	existingBackup, err := s.config.fileService.GetBackup(ctx, backupUri)
	backupExists, err := file.CheckBackupExists(existingBackup, err)
	if err != nil {
		return nil, file.StatusError(err)
	}

	var snapshotResponse *csi.CreateSnapshotResponse
	if backupExists {
		// process existing backup
		snapshot, err := file.ProcessExistingBackup(ctx, existingBackup, volumeID, modeInstance)
		if err != nil {
			return nil, err
		}
		snapshotResponse = &csi.CreateSnapshotResponse{
			Snapshot: snapshot,
		}
	} else {
		// create new backup

		labels, err := extractBackupLabels(req.GetParameters(), s.config.extraVolumeLabels, s.config.driver.config.Name, req.Name)
		if err != nil {
			return nil, err
		}
		backupInfo.Labels = labels

		backupObj, err := s.config.fileService.CreateBackup(ctx, backupInfo)
		if err != nil {
			klog.Errorf("Create snapshot for volume Id %s failed: %v", volumeID, err.Error())
			return nil, file.StatusError(err)
		}
		tp, err := util.ParseTimestamp(backupObj.CreateTime)
		if err != nil {
			return nil, file.StatusError(err)
		}
		snapshotResponse = &csi.CreateSnapshotResponse{
			Snapshot: &csi.Snapshot{
				SizeBytes:      util.GbToBytes(backupObj.CapacityGb),
				SnapshotId:     backupObj.Name,
				SourceVolumeId: volumeID,
				CreationTime:   tp,
				ReadyToUse:     true,
			},
		}
		klog.V(4).Infof("CreateSnapshot succeeded for volume %v, Backup Id: %v", volumeID, backupObj.Name)
	}

	if err := s.config.tagManager.AttachResourceTags(ctx, cloud.FilestoreBackUp, backupInfo.Name, backupInfo.Location, req.GetName(), req.GetParameters()); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}

	return snapshotResponse, nil
}

func extractBackupLabels(parameters, cliLabels map[string]string, driverName string, snapshotName string) (map[string]string, error) {
	labels, err := extractLabels(parameters, cliLabels, driverName)
	if err != nil {
		return nil, err
	}
	labels[tagKeySnapshotName] = snapshotName
	return labels, nil
}

func (s *controllerServer) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	id := req.GetSnapshotId()
	if len(id) == 0 {
		return nil, status.Error(codes.InvalidArgument, "DeleteSnapshot snapshot Id must be provided")
	}

	isBackup, err := util.IsBackupHandle(id)
	if err != nil {
		// Sanity tests expects delete to pass for invalid handles.
		klog.Warningf("Could not parse snapshot handle %v", id)
		return &csi.DeleteSnapshotResponse{}, nil
	}

	if !isBackup {
		klog.Errorf("Deletion of volume snapshot type %q not supported", id)
		return nil, status.Error(codes.InvalidArgument, "deletion is only supported for volume snapshots of type backup")
	}

	backup, err := s.config.fileService.GetBackup(ctx, id)
	if err != nil {
		if file.IsNotFoundErr(err) {
			klog.Infof("Volume snapshot with ID %v not found", id)
			return &csi.DeleteSnapshotResponse{}, nil
		}
		return nil, file.StatusError(err)
	}

	if backup.Backup.State == "DELETING" {
		return nil, status.Errorf(codes.DeadlineExceeded, "Volume snapshot with ID %v is in state %s", id, backup.Backup.State)
	}

	if err = s.config.fileService.DeleteBackup(ctx, id); err != nil {
		klog.Errorf("Delete snapshot for backup Id %s failed: %v", id, err.Error())
		return nil, file.StatusError(err)
	}

	return &csi.DeleteSnapshotResponse{}, nil
}

func parseNfsExportOptions(optionsString string) ([]*file.NfsExportOptions, error) {
	if optionsString == "" {
		return nil, nil
	}
	var parsedOptions []*file.NfsExportOptions
	err := strictUnmarshal([]byte(optionsString), &parsedOptions)
	if err != nil {
		return nil, err
	}
	return parsedOptions, nil
}

func strictUnmarshal(data []byte, v interface{}) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}
