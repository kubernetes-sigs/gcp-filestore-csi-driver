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
	"net"
	"net/url"
	"strings"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	cloud "sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/compute"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/util"
)

type pscManualProvisioner struct {
	cs *controllerServer
}

func newPSCManualProvisioner(cs *controllerServer) *pscManualProvisioner {
	return &pscManualProvisioner{cs: cs}
}

type pscManualRequest struct {
	instance         *file.ServiceInstance
	region           string
	subnetwork       string
	filestoreNetwork string
	computeNetwork   string
	requestedIP      string
	mountOptions     string
	pscResourceName  string
	ownershipDesc    string
}

func (p *pscManualProvisioner) Create(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	klog.V(4).Infof("PSC manual CreateVolume called with request %+v", req)

	parsed, err := p.validateAndBuildRequest(req)
	if err != nil {
		return nil, err
	}
	volumeID := getVolumeIDFromFileInstance(parsed.instance, modeInstance)
	if !p.cs.config.volumeLocks.TryAcquire(volumeID) {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer p.cs.config.volumeLocks.Release(volumeID)

	if err := p.populateVolumeContentSource(ctx, req, parsed.instance); err != nil {
		return nil, err
	}
	if tags, ok := req.GetParameters()[cloud.ParameterKeyResourceTags]; ok && p.cs.config.tagManager != nil {
		if _, err := p.cs.config.tagManager.ValidateResourceTags(ctx, "CreateVolumeRequest", tags); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	if p.cs.config.cloud == nil || p.cs.config.cloud.Compute == nil {
		return nil, status.Error(codes.Internal, "compute service is not initialized for PSC manual mode")
	}

	project := p.cs.config.cloud.Project
	addr, err := p.cs.config.cloud.Compute.GetOrCreateAddress(ctx, compute.AddressSpec{
		Project: project, Region: parsed.region, Name: parsed.pscResourceName,
		Subnetwork: parsed.subnetwork, RequestedIP: parsed.requestedIP, Owner: parsed.ownershipDesc,
	})
	if err != nil {
		return nil, mapComputeError(err)
	}

	filer, err := p.cs.config.fileService.GetInstance(ctx, parsed.instance)
	if err != nil && !(file.IsNotFoundErr(err) || file.IsHTTPNotFoundErr(err)) {
		return nil, mapFilestoreError(err)
	}
	if filer != nil {
		if cmpErr := compareManualPSCInstances(parsed.instance, filer, parsed.filestoreNetwork); cmpErr != nil {
			return nil, status.Error(codes.AlreadyExists, cmpErr.Error())
		}
	} else {
		labels, labelErr := extractLabels(req.GetParameters(), p.cs.config.extraVolumeLabels, p.cs.config.driver.config.Name)
		if labelErr != nil {
			return nil, file.StatusError(labelErr)
		}
		parsed.instance.Labels = labels
		parsed.instance.ManualPSC = true
		filer, err = p.cs.config.fileService.CreateInstance(ctx, parsed.instance)
		if err != nil {
			return nil, mapFilestoreError(err)
		}
	}

	if filer.State == "CREATING" {
		return nil, status.Errorf(codes.DeadlineExceeded, "Volume %v not ready, current state: %v", parsed.instance.Name, filer.State)
	}
	if filer.State != "READY" {
		return nil, status.Errorf(codes.Unavailable, "Volume %v not ready, current state: %v", parsed.instance.Name, filer.State)
	}

	pscInfo, err := p.cs.config.fileService.GetPscServiceAttachment(ctx, filer)
	if err != nil {
		return nil, mapFilestoreError(err)
	}
	if isAutoPSCInstance(pscInfo) {
		return nil, status.Errorf(codes.AlreadyExists, "Filestore instance %s already exists with a non-manual PSC network configuration", parsed.instance.Name)
	}
	if pscInfo.ServiceAttachmentURI == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "Filestore instance %s is READY without serviceAttachmentUri (project %s may be missing visibility label for PSC manual mode)", parsed.instance.Name, project)
	}

	fr, err := p.ensureForwardingRuleAndRegistration(ctx, parsed, project, addr, filer, pscInfo)
	if err != nil {
		return nil, err
	}

	switch fr.PscConnectionStatus {
	case compute.ForwardingRuleStatusAccepted:
	case compute.ForwardingRuleStatusRejected, compute.ForwardingRuleStatusClosed:
		return nil, status.Errorf(codes.FailedPrecondition, "PSC forwarding rule %s has terminal connection status %s", fr.Name, fr.PscConnectionStatus)
	default:
		return nil, status.Errorf(codes.DeadlineExceeded, "PSC forwarding rule %s is not ACCEPTED yet, current status: %q", fr.Name, fr.PscConnectionStatus)
	}

	if p.cs.config.tagManager != nil {
		if err := p.cs.config.tagManager.AttachResourceTags(ctx, cloud.FilestoreInstance, filer.Name, filer.Location, req.GetName(), req.GetParameters()); err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
	}

	filerWithIP := *filer
	filerWithIP.Network.Ip = addr.IP
	resp := &csi.CreateVolumeResponse{Volume: p.cs.fileInstanceToCSIVolume(&filerWithIP, modeInstance)}
	if parsed.mountOptions != "" {
		if resp.Volume.VolumeContext == nil {
			resp.Volume.VolumeContext = make(map[string]string)
		}
		resp.Volume.VolumeContext[attrMountOptions] = parsed.mountOptions
	}
	klog.Infof("PSC manual CreateVolume succeeded: %+v", resp)
	return resp, nil
}

func (p *pscManualProvisioner) ensureForwardingRuleAndRegistration(
	ctx context.Context, parsed *pscManualRequest, project string, addr *compute.Address, filer *file.ServiceInstance, pscInfo *file.PscInstanceInfo,
) (*compute.ForwardingRule, error) {
	addrTarget := addr.SelfLink
	if addrTarget == "" {
		addrTarget = addr.IP
	}

	var fr *compute.ForwardingRule
	var err error
	needCreateFR := true
	needRegister := true

	if pscInfo.Network != "" && len(pscInfo.UserCreatedPscEndpoints) > 0 {
		fr, err = p.cs.config.cloud.Compute.GetForwardingRule(ctx, project, parsed.region, parsed.pscResourceName)
		if err == nil {
			if fr.Description != parsed.ownershipDesc {
				return nil, status.Errorf(codes.AlreadyExists, "forwarding rule %s already exists with unexpected description %q", fr.Name, fr.Description)
			}
			if fr.IPAddress == "" || fr.IPAddress != addr.IP {
				return nil, status.Errorf(codes.AlreadyExists, "forwarding rule %s already exists with IP %q, expected %q", fr.Name, fr.IPAddress, addr.IP)
			}
			if !compute.ServiceAttachmentTargetsMatch(fr.Target, pscInfo.ServiceAttachmentURI) {
				return nil, status.Errorf(codes.AlreadyExists, "forwarding rule %s already exists targeting %q, expected %q", fr.Name, fr.Target, pscInfo.ServiceAttachmentURI)
			}
			if !computeNetworksMatch(fr.Network, parsed.computeNetwork) {
				return nil, status.Errorf(codes.AlreadyExists, "forwarding rule %s already exists in network %q, expected %q", fr.Name, fr.Network, parsed.computeNetwork)
			}
			needCreateFR = false
			needRegister = !hasMatchingConnectionID(pscInfo.UserCreatedPscEndpoints, fr.PscConnectionID)
		} else if !compute.IsNotFoundErr(err) {
			return nil, mapComputeError(err)
		}
	}

	if needCreateFR {
		hasPending, err := p.cs.config.fileService.HasOperations(ctx, filer, "update", false)
		if err != nil {
			return nil, mapFilestoreError(err)
		}
		if hasPending {
			return nil, status.Errorf(codes.DeadlineExceeded, "Update operation ongoing for volume %v", parsed.instance.Name)
		}
		fr, err = p.cs.config.cloud.Compute.GetOrCreatePSCForwardingRule(ctx, compute.PSCForwardingRuleSpec{
			Project: project, Region: parsed.region, Name: parsed.pscResourceName,
			Address: addrTarget, ExpectedIP: addr.IP, TargetServiceAttachment: pscInfo.ServiceAttachmentURI,
			Network: parsed.computeNetwork, Owner: parsed.ownershipDesc,
		})
		if err != nil {
			return nil, mapComputeError(err)
		}
	}

	if !needRegister {
		return fr, nil
	}
	if fr.PscConnectionID == "" {
		return nil, status.Errorf(codes.DeadlineExceeded, "PSC forwarding rule %s does not have a pscConnectionId yet", fr.Name)
	}
	if !needCreateFR {
		hasPending, err := p.cs.config.fileService.HasOperations(ctx, filer, "update", false)
		if err != nil {
			return nil, mapFilestoreError(err)
		}
		if hasPending {
			return nil, status.Errorf(codes.DeadlineExceeded, "Update operation ongoing for volume %v", parsed.instance.Name)
		}
	}
	if err := p.cs.config.fileService.RegisterPscEndpoint(ctx, parsed.instance, parsed.filestoreNetwork, fr.PscConnectionID, addr.IP); err != nil {
		return nil, mapFilestoreError(err)
	}
	refreshed, err := p.cs.config.cloud.Compute.GetForwardingRule(ctx, project, parsed.region, parsed.pscResourceName)
	if err != nil {
		if compute.IsNotFoundErr(err) {
			return fr, nil
		}
		return nil, mapComputeError(err)
	}
	return refreshed, nil
}

func isAutoPSCInstance(pscInfo *file.PscInstanceInfo) bool {
	return pscInfo != nil && pscInfo.Network != "" &&
		pscInfo.PscEndpointCreationMode != file.PscEndpointCreationModeUserCreated &&
		len(pscInfo.UserCreatedPscEndpoints) == 0
}

func (p *pscManualProvisioner) validateAndBuildRequest(req *csi.CreateVolumeRequest) (*pscManualRequest, error) {
	name := req.GetName()
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "CreateVolume name must be provided")
	}
	if err := p.cs.config.driver.validateVolumeCapabilities(req.GetVolumeCapabilities()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	params := req.GetParameters()
	if v, _ := getParamIgnoreCase(params, paramMultishare); strings.EqualFold(v, "true") {
		return nil, status.Error(codes.InvalidArgument, "multishare volumes are not supported in PSC manual endpoint creation mode")
	}

	tier, _ := getParamIgnoreCase(params, paramTier)
	if tier == "" {
		tier = defaultTier
	}
	switch strings.ToLower(tier) {
	case zonalTier, regionalTier, enterpriseTier, highScaleTier:
	default:
		return nil, status.Errorf(codes.InvalidArgument, "tier %q is not supported in PSC manual mode; only scale-out tiers (zonal, regional, enterprise, high_scale_ssd) are supported", tier)
	}
	capBytes, err := getRequestCapacity(req.GetCapacityRange(), tier)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	location, err := p.cs.pickZone(req.GetAccessibilityRequirements())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid topology error %v", err)
	}
	region, err := regionFromLocation(location)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to get region from zone %s: %v", location, err)
	}
	if strings.EqualFold(tier, enterpriseTier) || strings.EqualFold(tier, regionalTier) {
		location = region
	}

	var nfsExportOptions []*file.NfsExportOptions
	scNetwork := defaultNetwork
	var scSubnetwork, pscRequestedIP, kmsKeyName, fileProtocol, mountOptions string

	for k, v := range params {
		switch strings.ToLower(k) {
		case paramTier, ParamConnectMode, cloud.ParameterKeyResourceTags, ParameterKeyLabels, ParameterKeyPVCName, ParameterKeyPVCNamespace, ParameterKeyPVName, "csiprovisionersecretname", "csiprovisionersecretnamespace":
		case paramNetwork:
			if v != "" {
				scNetwork = v
			}
		case ParamReservedIPRange, ParamReservedIPV4CIDR:
			return nil, status.Errorf(codes.InvalidArgument, "%s cannot be used in PSC manual mode", k)
		case ParamPscEndpointProject:
			if v != "" {
				return nil, status.Errorf(codes.InvalidArgument, "%s cannot be used in PSC manual mode", ParamPscEndpointProject)
			}
		case ParamPscEndpointSubnetwork:
			scSubnetwork = v
		case ParamPscRequestedIPAddress:
			pscRequestedIP = v
		case ParamInstanceEncryptionKmsKey:
			kmsKeyName = v
		case ParamNfsExportOptions:
			if p.cs.config.features == nil || p.cs.config.features.FeatureNFSExportOptionsOnCreate == nil || !p.cs.config.features.FeatureNFSExportOptionsOnCreate.Enabled {
				return nil, status.Error(codes.InvalidArgument, "nfsExportOptions are disabled")
			}
			nfsExportOptions, err = parseNfsExportOptions(v)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "failed to parse nfs-export-options-on-create %s: %v", v, err)
			}
		case paramFileProtocol:
			if p.cs.config.features != nil && p.cs.config.features.FeatureNFSv4Support != nil && p.cs.config.features.FeatureNFSv4Support.Enabled {
				fileProtocol = v
			}
		case paramMountOptions:
			mountOptions = v
		default:
			return nil, status.Errorf(codes.InvalidArgument, "invalid parameter %q", k)
		}
	}

	if pscRequestedIP != "" {
		if ip := net.ParseIP(pscRequestedIP); ip == nil || ip.To4() == nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid %s %q: must be a valid IPv4 address", ParamPscRequestedIPAddress, pscRequestedIP)
		}
	}
	if clusterNet := p.cs.config.cloud.NetworkName(); clusterNet != "" && !networksMatchCluster(scNetwork, clusterNet, p.cs.config.cloud.NetworkProjectID()) {
		return nil, status.Errorf(codes.InvalidArgument, "network %q does not match cluster network %q", scNetwork, clusterNet)
	}
	subnetwork, err := p.cs.config.cloud.ResolveEndpointSubnetworkWithOverride(region, scSubnetwork)
	if err != nil {
		if errors.Is(err, cloud.ErrInvalidSubnetwork) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if fileProtocol != v4_1FileProtocol && fileProtocol != v3FileProtocol {
		fileProtocol = v3FileProtocol
	}
	perfConfig, err := validateAndBuildPerformanceConfig(req.GetMutableParameters(), capBytes, tier)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Validation failed: %v", err)
	}

	filestoreNetwork := p.cs.config.cloud.ResolveFilestoreNetwork(scNetwork)
	if extractNetworkProject(strings.TrimSpace(scSubnetwork)) != "" {
		subProj := extractNetworkProject(subnetwork)
		netProj := extractNetworkProject(filestoreNetwork)
		if netProj == "" {
			netProj = p.cs.config.cloud.NetworkProjectID()
		}
		if netProj != "" && subProj != "" && subProj != netProj {
			return nil, status.Errorf(codes.InvalidArgument, "subnetwork project %q does not match network project %q", subProj, netProj)
		}
	}

	return &pscManualRequest{
		instance: &file.ServiceInstance{
			Project: p.cs.config.cloud.Project, Name: name, Location: location, Tier: tier,
			Network:           file.Network{Name: filestoreNetwork, ConnectMode: privateServiceConnect, PscRequestedIPAddress: pscRequestedIP},
			Volume:            file.Volume{Name: newInstanceVolume, SizeBytes: capBytes},
			KmsKeyName:        kmsKeyName,
			NfsExportOptions:  nfsExportOptions,
			Protocol:          fileProtocol,
			PerformanceConfig: perfConfig,
		},
		region: region, subnetwork: subnetwork, filestoreNetwork: filestoreNetwork,
		computeNetwork: p.cs.config.cloud.ResolveComputeNetwork(scNetwork), requestedIP: pscRequestedIP,
		mountOptions: mountOptions, pscResourceName: compute.PSCEndpointResourceName(p.cs.config.cloud.Project, location, name),
		ownershipDesc: compute.BuildPSCOwnershipDescription(p.cs.config.driver.config.Name, p.cs.config.cloud.Project, location, name),
	}, nil
}

func (p *pscManualProvisioner) populateVolumeContentSource(ctx context.Context, req *csi.CreateVolumeRequest, inst *file.ServiceInstance) error {
	src := req.GetVolumeContentSource()
	if src == nil {
		return nil
	}
	if src.GetVolume() != nil {
		return status.Error(codes.InvalidArgument, "Unsupported volume content source")
	}
	if snap := src.GetSnapshot(); snap != nil {
		id := snap.GetSnapshotId()
		if ok, err := util.IsBackupHandle(id); err != nil || !ok {
			return status.Errorf(codes.InvalidArgument, "Unsupported volume content source %v", id)
		}
		if _, err := p.cs.config.fileService.GetBackup(ctx, id); err != nil {
			return file.StatusError(err)
		}
		inst.BackupSource = id
	}
	return nil
}

func regionFromLocation(location string) (string, error) {
	tokens := strings.Split(location, "-")
	if len(tokens) == 2 || (len(tokens) >= 3 && len(tokens[len(tokens)-1]) > 0 && tokens[len(tokens)-1][len(tokens[len(tokens)-1])-1] >= '0' && tokens[len(tokens)-1][len(tokens[len(tokens)-1])-1] <= '9') {
		return location, nil
	}
	return util.GetRegionFromZone(location)
}

func networksMatchCluster(scNetwork, clusterNet, netProject string) bool {
	if scNetwork == "" {
		scNetwork = defaultNetwork
	}
	if scNetwork == clusterNet {
		return true
	}
	if extractShortNetworkName(scNetwork) != extractShortNetworkName(clusterNet) {
		return false
	}
	if scProj := extractNetworkProject(scNetwork); scProj != "" && netProject != "" {
		return scProj == netProject
	}
	return true
}

func extractNetworkProject(netName string) string {
	const prefix = "projects/"
	if idx := strings.Index(netName, prefix); idx >= 0 {
		rest := netName[idx+len(prefix):]
		if slash := strings.Index(rest, "/"); slash > 0 {
			return rest[:slash]
		}
	}
	return ""
}

func extractShortNetworkName(netName string) string {
	const marker = "/global/networks/"
	if idx := strings.LastIndex(netName, marker); idx >= 0 {
		return netName[idx+len(marker):]
	}
	return netName
}

func parseGlobalNetwork(raw string) (project, name string, ok bool) {
	if raw == "" {
		return "", "", false
	}
	path := raw
	if strings.Contains(path, "://") {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", "", false
		}
		path = u.Path
	} else if idx := strings.IndexAny(path, "?#"); idx >= 0 {
		path = path[:idx]
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) >= 4 && parts[0] == "compute" && parts[1] != "" {
		parts = parts[2:]
	}
	if len(parts) != 5 || parts[0] != "projects" || parts[1] == "" || parts[2] != "global" || parts[3] != "networks" || parts[4] == "" {
		return "", "", false
	}
	return parts[1], parts[4], true
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

func computeNetworksMatch(a, b string) bool {
	pa, na, oka := parseGlobalNetwork(a)
	pb, nb, okb := parseGlobalNetwork(b)
	return oka && okb && na == nb && pa != "" && pb != "" && (pa == pb || isAllDigits(pa) != isAllDigits(pb))
}

func compareManualPSCInstances(expected, actual *file.ServiceInstance, expectedNetwork string) error {
	var mismatches []string
	if !strings.EqualFold(expected.Tier, actual.Tier) {
		mismatches = append(mismatches, "tier")
	}
	if expected.Volume.Name != actual.Volume.Name {
		mismatches = append(mismatches, "volume name")
	}
	if util.RoundBytesToGb(expected.Volume.SizeBytes) != util.RoundBytesToGb(actual.Volume.SizeBytes) {
		mismatches = append(mismatches, "volume size")
	}
	if actual.Network.Name != "" {
		if actual.Network.ConnectMode != privateServiceConnect {
			mismatches = append(mismatches, "connect mode")
		}
		if extractShortNetworkName(expectedNetwork) != extractShortNetworkName(actual.Network.Name) {
			mismatches = append(mismatches, "network name")
		}
	}
	if expected.KmsKeyName != actual.KmsKeyName {
		mismatches = append(mismatches, "kms key name")
	}
	if len(mismatches) > 0 {
		return fmt.Errorf("instance %v already exists but doesn't match expected: %+v", expected.Name, mismatches)
	}
	return nil
}

func hasMatchingConnectionID(endpoints []file.UserCreatedPscEndpoint, connID string) bool {
	for _, ep := range endpoints {
		if connID != "" && ep.ConnectionID == connID {
			return true
		}
	}
	return false
}

func mapContextError(err error) (error, bool) {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, wait.ErrWaitTimeout) {
		return status.Error(codes.DeadlineExceeded, err.Error()), true
	}
	if errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, err.Error()), true
	}
	return nil, false
}

func mapComputeError(err error) error {
	if err == nil {
		return nil
	}
	if st, ok := status.FromError(err); ok {
		return st.Err()
	}
	if ctxErr, ok := mapContextError(err); ok {
		return ctxErr
	}
	switch {
	case compute.IsSubnetExhaustedErr(err):
		return status.Error(codes.ResourceExhausted, err.Error())
	case compute.IsPermissionDeniedErr(err):
		return status.Error(codes.PermissionDenied, err.Error())
	case compute.IsAlreadyExistsErr(err), errors.Is(err, compute.ErrResourceConflict):
		return status.Error(codes.AlreadyExists, err.Error())
	case compute.IsNotFoundErr(err):
		return status.Error(codes.NotFound, err.Error())
	default:
		return status.Error(codes.Unavailable, err.Error())
	}
}

func mapFilestoreError(err error) error {
	if err == nil {
		return nil
	}
	if ctxErr, ok := mapContextError(err); ok {
		return ctxErr
	}
	if opCode, ok := file.OperationErrorCode(err); ok {
		return status.Error(opCode, err.Error())
	}
	return file.StatusError(err)
}
