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

package file

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/uuid"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/common"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/util"

	filev1beta1 "google.golang.org/api/file/v1beta1"
	filev1beta1multishare "google.golang.org/api/file/v1beta1"
)

// PerformanceConfig holds performance parameters for a Filestore instance.
type PerformanceConfig struct {
	FixedIOPS int64 // Fixed IOPS (input/output operations per second).
	IOPSPerTB int64 // IOPS per TiB for density-based provisioning.
}

const (
	testEndpoint    = "test-file.sandbox.googleapis.com"
	stagingEndpoint = "staging-file.sandbox.googleapis.com"
	prodEndpoint    = "file.googleapis.com"
)

type PollOpts struct {
	Interval time.Duration
	Timeout  time.Duration
}

// volumePoolPollOpts configures polling and per-request timeouts for Volume
// Pool operations. Non-positive values fall back to defaults.
type volumePoolPollOpts struct {
	interval       time.Duration
	timeout        time.Duration
	requestTimeout time.Duration
}
type NfsExportOptions struct {
	AccessMode string   `json:"accessMode,omitempty"`
	AnonGid    int64    `json:"anonGid,omitempty,string"`
	AnonUid    int64    `json:"anonUid,omitempty,string"`
	IpRanges   []string `json:"ipRanges,omitempty"`
	SquashMode string   `json:"squashMode,omitempty"`
}

type Share struct {
	Name             string              // only the share name
	Parent           *MultishareInstance // parent captures the project, location details.
	State            string
	MountPointName   string
	Labels           map[string]string
	CapacityBytes    int64
	BackupId         string
	NfsExportOptions []*NfsExportOptions
}

type PoolVolume struct {
	Name string
	// IpAddress and MountName are the volume's mount point. They are empty if
	// the API reported no mount point, for example for a WARM volume.
	IpAddress string
	MountName string
	// State is the volume's lifecycle state, such as VolumePoolVolumeStateHot.
	// It is empty if the API did not report a state.
	State string
	// QuotaMib is the volume's quota: the most data, in MiB, that can be
	// written to it. It is 0 if the API did not report a quota.
	QuotaMib int64
	// IpAcls are the volume's IP ACLs: the clients that its share exports to.
	IpAcls []VolumePoolNfsExportOptions
}

// Lifecycle states of a volume pool volume, as reported by the Filestore API.
// The API reports a mount point only for HOT volumes and for older volumes
// without a recorded state, which it reports as STATE_UNSPECIFIED. A volume
// whose instance is being recovered is STATE_UNSPECIFIED too, but has no mount
// point. CreateVolume returns a new volume HOT, or WARM when its share allows no
// clients; CREATING is reported only for a volume being restored from a backup.
const (
	VolumePoolVolumeStateUnspecified = "STATE_UNSPECIFIED"
	VolumePoolVolumeStateCreating    = "CREATING"
	VolumePoolVolumeStateHot         = "HOT"
	VolumePoolVolumeStateWarm        = "WARM"
	VolumePoolVolumeStateCold        = "COLD"
)

// MinVolumePoolVolumeQuotaMib and MaxVolumePoolVolumeQuotaMib are the smallest
// and largest quotas, in MiB, that the API accepts for a volume pool volume:
// 100 MiB and 100 GiB. They mirror the API's checks, and must change with them.
const (
	MinVolumePoolVolumeQuotaMib = 100
	MaxVolumePoolVolumeQuotaMib = 100 * 1024
)

func poolVolumeFromAPI(v *filev1beta1.Volume) *PoolVolume {
	vol := &PoolVolume{
		Name:     v.Name,
		State:    v.State,
		QuotaMib: v.QuotaMib,
		IpAcls:   nfsExportOptionsFromAPI(v.IpAcls),
	}
	if v.MountPoint != nil {
		vol.IpAddress = v.MountPoint.IpAddress
		vol.MountName = v.MountPoint.MountName
	}
	return vol
}

func nfsExportOptionsFromAPI(in []*filev1beta1.NfsExportOptions) []VolumePoolNfsExportOptions {
	if len(in) == 0 {
		return nil
	}
	out := make([]VolumePoolNfsExportOptions, 0, len(in))
	for _, entry := range in {
		if entry == nil {
			continue
		}
		out = append(out, VolumePoolNfsExportOptions{
			IpRanges:        entry.IpRanges,
			AccessMode:      entry.AccessMode,
			SquashMode:      entry.SquashMode,
			AnonUid:         entry.AnonUid,
			AnonGid:         entry.AnonGid,
			SecurityFlavors: entry.SecurityFlavors,
			Network:         entry.Network,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func nfsExportOptionsToAPI(in []VolumePoolNfsExportOptions) []*filev1beta1.NfsExportOptions {
	out := make([]*filev1beta1.NfsExportOptions, 0, len(in))
	for _, entry := range in {
		out = append(out, &filev1beta1.NfsExportOptions{
			IpRanges:        entry.IpRanges,
			AccessMode:      entry.AccessMode,
			SquashMode:      entry.SquashMode,
			AnonUid:         entry.AnonUid,
			AnonGid:         entry.AnonGid,
			SecurityFlavors: entry.SecurityFlavors,
			Network:         entry.Network,
		})
	}
	return out
}

type MultishareInstance struct {
	Project            string
	Name               string
	Location           string
	Tier               string
	Network            Network
	CapacityBytes      int64
	MaxCapacityBytes   int64
	CapacityStepSizeGb int64
	Labels             map[string]string
	State              string
	KmsKeyName         string
	Description        string
	MaxShareCount      int
	Protocol           string
}

func (i *MultishareInstance) String() string {
	return fmt.Sprintf("%s/%s/%s", i.Project, i.Location, i.Name)
}

type ListFilter struct {
	Project      string
	Location     string
	InstanceName string
}

type ServiceInstance struct {
	Project           string
	Name              string
	Location          string
	Tier              string
	Network           Network
	Volume            Volume
	Labels            map[string]string
	State             string
	KmsKeyName        string
	BackupSource      string
	NfsExportOptions  []*NfsExportOptions
	Protocol          string
	PerformanceConfig *PerformanceConfig
	ManualPSC         bool
}

type Volume struct {
	Name      string
	SizeBytes int64
}

type Network struct {
	Name                  string
	ConnectMode           string
	ReservedIpRange       string
	Ip                    string
	PscEndpointProject    string
	PscRequestedIPAddress string
}

type Backup struct {
	Backup            *filev1beta1.Backup
	SourceInstance    string
	SourceShare       string
	FileSystemProtocl string
}

type BackupInfo struct {
	Name               string
	SourceVolumeId     string
	BackupURI          string
	SourceInstance     string
	SourceInstanceName string
	SourceShare        string
	Project            string
	Location           string
	Tier               string
	Labels             map[string]string
}

func (bi *BackupInfo) SourceVolumeLocation() string {
	splitId := strings.Split(bi.SourceVolumeId, "/")
	// Format: "modeInstance/us-central1/myinstance/myshare",

	return splitId[1]
}

func (bi *BackupInfo) BackupSource() string {
	if isMultishareVolId(bi.SourceVolumeId) {
		return shareURI(bi.Project, bi.SourceVolumeLocation(), bi.SourceInstanceName, bi.SourceShare)
	} else {
		return instanceURI(bi.Project, bi.SourceVolumeLocation(), bi.SourceInstanceName)
	}
}

type Service interface {
	CreateInstance(ctx context.Context, obj *ServiceInstance) (*ServiceInstance, error)
	DeleteInstance(ctx context.Context, obj *ServiceInstance) error
	GetInstance(ctx context.Context, obj *ServiceInstance) (*ServiceInstance, error)
	ListInstances(ctx context.Context, obj *ServiceInstance) ([]*ServiceInstance, error)
	ResizeInstance(ctx context.Context, obj *ServiceInstance) (*ServiceInstance, error)
	UpdateInstancePerformance(ctx context.Context, obj *ServiceInstance, perfConfig *PerformanceConfig) error
	GetPscServiceAttachment(ctx context.Context, obj *ServiceInstance) (*PscInstanceInfo, error)
	RegisterPscEndpoint(ctx context.Context, obj *ServiceInstance, network, connectionID, ipAddress string) error
	GetBackup(ctx context.Context, backupUri string) (*Backup, error)
	CreateBackup(ctx context.Context, backupInfo *BackupInfo) (*filev1beta1.Backup, error)
	DeleteBackup(ctx context.Context, backupId string) error
	HasOperations(ctx context.Context, obj *ServiceInstance, operationType string, done bool) (bool, error)
	// Multishare ops
	GetMultishareInstance(ctx context.Context, obj *MultishareInstance) (*MultishareInstance, error)
	ListMultishareInstances(ctx context.Context, filter *ListFilter) ([]*MultishareInstance, error)
	StartCreateMultishareInstanceOp(ctx context.Context, obj *MultishareInstance) (*filev1beta1multishare.Operation, error)
	StartDeleteMultishareInstanceOp(ctx context.Context, obj *MultishareInstance) (*filev1beta1multishare.Operation, error)
	StartResizeMultishareInstanceOp(ctx context.Context, obj *MultishareInstance) (*filev1beta1multishare.Operation, error)
	ListShares(ctx context.Context, filter *ListFilter) ([]*Share, error)
	GetShare(ctx context.Context, obj *Share) (*Share, error)
	StartCreateShareOp(ctx context.Context, obj *Share) (*filev1beta1multishare.Operation, error)
	StartDeleteShareOp(ctx context.Context, obj *Share) (*filev1beta1multishare.Operation, error)
	StartResizeShareOp(ctx context.Context, obj *Share) (*filev1beta1multishare.Operation, error)
	WaitForOpWithOpts(ctx context.Context, op string, opts PollOpts) error
	GetOp(ctx context.Context, op string) (*filev1beta1multishare.Operation, error)
	IsOpDone(op *filev1beta1multishare.Operation) (bool, error)
	ListOps(ctx context.Context, resource *ListFilter) ([]*filev1beta1multishare.Operation, error)
	// Volume pool ops
	CreateVolumePoolVolume(ctx context.Context, parentPool string, volumeID string, quotaMib int64) (*PoolVolume, error)
	GetVolumePoolVolume(ctx context.Context, name string) (*PoolVolume, error)
	DeleteVolumePoolVolume(ctx context.Context, name string) error
	UpdateVolumePoolVolumeIpAcls(ctx context.Context, name string, acls []VolumePoolNfsExportOptions) (*PoolVolume, error)
	// UpdateVolumePoolVolumeState sets the state and the IP ACLs of a volume
	// pool volume in one synchronous call. An error response of the API is
	// returned as a *googleapi.Error, as for the other Volume Pool calls: for
	// example HTTP 404 NOT_FOUND, HTTP 400 FAILED_PRECONDITION for a volume
	// that another operation holds or whose state can't change so, or HTTP 400
	// INVALID_ARGUMENT.
	UpdateVolumePoolVolumeState(ctx context.Context, name, state string, acls []VolumePoolNfsExportOptions) (*PoolVolume, error)
	// UnfreezeVolumePoolVolume unfreezes a COLD volume pool volume, exported
	// to the clients in acls, waits for the unfreeze operation to end, and
	// returns the volume. It returns:
	//   - for empty acls, a gRPC InvalidArgument status error, without any
	//     request: the API is expected to give the volume the IP ACLs of the
	//     share that it restores the volume onto;
	//   - for the unfreeze request, the request's error: a *googleapi.Error
	//     for an error response of the API, as above, or the HTTP client's
	//     error, or a plain error for an HTTP 200 answer that can't be
	//     decoded or that names no operation;
	//   - for the wait for the unfreeze operation: a gRPC status error with
	//     the canonical code of a failed operation, DeadlineExceeded when the
	//     wait or ctx's deadline times out (naming the operation and any last
	//     transient poll error), Canceled when ctx is canceled, Aborted when a
	//     poll no longer finds the operation (HTTP 404), or the poll's error
	//     for another non-transient poll error (such as an HTTP 400, 401 or
	//     403 answer). Transient poll errors (such as HTTP 5xx, 408, 429,
	//     409 ABORTED, per-poll timeouts, transport errors or truncated bodies)
	//     are retried until the wait times out;
	//   - for the final read of the volume, GetVolumePoolVolume's error.
	//
	// An error can come while the API still unfreezes the volume, unless it
	// is the error for empty acls, an HTTP 4xx answer to the unfreeze
	// request, a failed operation or an error of the final read. The API may
	// have started the unfreeze when the answer to the unfreeze request is
	// lost, can't be read, names no operation or is an HTTP 5xx error, such
	// as a 504 after the backend accepted the request, and the unfreeze may
	// still run when the wait ends before a poll finds the operation done.
	UnfreezeVolumePoolVolume(ctx context.Context, name string, acls []VolumePoolNfsExportOptions) (*PoolVolume, error)
}

type gcfsServiceManager struct {
	httpClient                   *http.Client
	fileService                  *filev1beta1.Service
	instancesService             *filev1beta1.ProjectsLocationsInstancesService
	operationsService            *filev1beta1.ProjectsLocationsOperationsService
	backupService                *filev1beta1.ProjectsLocationsBackupsService
	volumePoolsVolumesService    *filev1beta1.ProjectsLocationsVolumePoolsVolumesService
	volumePoolsOperationsService *filev1beta1.ProjectsLocationsOperationsService

	// multishare definitions
	fileMultishareService            *filev1beta1multishare.Service
	multishareInstancesService       *filev1beta1multishare.ProjectsLocationsInstancesService
	multishareInstancesSharesService *filev1beta1multishare.ProjectsLocationsInstancesSharesService
	multishareOperationsServices     *filev1beta1multishare.ProjectsLocationsOperationsService

	// volumePoolPoll sets how often, and for how long, Volume Pool operations
	// are polled, and bounds each individual HTTP request in an unfreeze. Zero
	// values mean the defaults; see resolveVolumePoolPollOpts.
	volumePoolPoll volumePoolPollOpts

	// opPoll optionally overrides the interval and timeout used by waitForOp;
	// see resolveOpPollOpts.
	opPoll PollOpts
}

const (
	locationURIFmt  = "projects/%s/locations/%s"
	instanceURIFmt  = locationURIFmt + "/instances/%s"
	operationURIFmt = locationURIFmt + "/operations/%s"
	backupURIFmt    = locationURIFmt + "/backups/%s"
	shareSuffixFmt  = "/shares/%s"
	shareURIFmt     = instanceURIFmt + shareSuffixFmt
	// Patch update masks
	fileShareUpdateMask          = "file_shares"
	multishareCapacityUpdateMask = "capacity_gb"
	prodBasePath                 = "https://file.googleapis.com/"
)

var _ Service = &gcfsServiceManager{}

var (
	instanceUriRegex = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/instances/([^/]+)$`)
	shareUriRegex    = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/instances/([^/]+)/shares/([^/]+)$`)
)

// userErrorCodeMap tells how API error types are translated to error codes.
var userErrorCodeMap = map[int]codes.Code{
	http.StatusForbidden:       codes.PermissionDenied,
	http.StatusBadRequest:      codes.InvalidArgument,
	http.StatusTooManyRequests: codes.ResourceExhausted,
	http.StatusNotFound:        codes.NotFound,
}

// serviceOption configures optional settings on a Service created by
// newGCFSService.
type serviceOption func(*gcfsServiceManager)

// withVolumePoolPollOpts configures how often, and for how long, Volume Pool
// operations are polled, as well as the per-request HTTP timeout. Non-positive
// values keep the defaults.
func withVolumePoolPollOpts(opts volumePoolPollOpts) serviceOption {
	return func(manager *gcfsServiceManager) {
		manager.volumePoolPoll = opts
	}
}

func NewGCFSService(version string, client *http.Client, primaryFilestoreServiceEndpoint, testFilestoreServiceEndpoint string) (Service, error) {
	return newGCFSService(version, client, primaryFilestoreServiceEndpoint, testFilestoreServiceEndpoint)
}

func newGCFSService(version string, client *http.Client, primaryFilestoreServiceEndpoint, testFilestoreServiceEndpoint string, opts ...serviceOption) (Service, error) {
	ctx := context.Background()

	userAgent := fmt.Sprintf("Google Cloud Filestore CSI Driver/%s (%s %s)", version, runtime.GOOS, runtime.GOARCH)
	fsOpts := []option.ClientOption{
		option.WithHTTPClient(client),
		option.WithUserAgent(userAgent),
	}
	vpOpts := []option.ClientOption{
		option.WithHTTPClient(limitResponseBodyClient(client, maxVolumePoolResponseBytes)),
		option.WithUserAgent(userAgent),
	}

	if primaryFilestoreServiceEndpoint != "" {
		fsOpts = append(fsOpts, option.WithEndpoint(primaryFilestoreServiceEndpoint))
		vpOpts = append(vpOpts, option.WithEndpoint(primaryFilestoreServiceEndpoint))
	} else if testFilestoreServiceEndpoint != "" {
		endpoint, err := createFilestoreEndpointUrlBasePath(testFilestoreServiceEndpoint)
		if err != nil {
			return nil, err
		}
		fsOpts = append(fsOpts, option.WithEndpoint(endpoint))
		vpOpts = append(vpOpts, option.WithEndpoint(endpoint))
	}

	fileService, err := filev1beta1.NewService(ctx, fsOpts...)
	if err != nil {
		return nil, err
	}

	klog.Infof("Using endpoint %q for non-multishare filestore", fileService.BasePath)

	volumePoolFileService, err := filev1beta1.NewService(ctx, vpOpts...)
	if err != nil {
		return nil, err
	}

	fileMultishareService, err := filev1beta1multishare.NewService(ctx, fsOpts...)
	if err != nil {
		return nil, err
	}

	klog.Infof("Using endpoint %q for multishare filestore", fileMultishareService.BasePath)

	manager := &gcfsServiceManager{
		httpClient:                       client,
		fileService:                      fileService,
		instancesService:                 filev1beta1.NewProjectsLocationsInstancesService(fileService),
		operationsService:                filev1beta1.NewProjectsLocationsOperationsService(fileService),
		backupService:                    filev1beta1.NewProjectsLocationsBackupsService(fileService),
		volumePoolsVolumesService:        filev1beta1.NewProjectsLocationsVolumePoolsVolumesService(volumePoolFileService),
		volumePoolsOperationsService:     filev1beta1.NewProjectsLocationsOperationsService(volumePoolFileService),
		fileMultishareService:            fileMultishareService,
		multishareInstancesService:       filev1beta1multishare.NewProjectsLocationsInstancesService(fileMultishareService),
		multishareInstancesSharesService: filev1beta1multishare.NewProjectsLocationsInstancesSharesService(fileMultishareService),
		multishareOperationsServices:     filev1beta1multishare.NewProjectsLocationsOperationsService(fileMultishareService),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(manager)
		}
	}
	return manager, nil
}

func (manager *gcfsServiceManager) CreateInstance(ctx context.Context, obj *ServiceInstance) (*ServiceInstance, error) {
	var networks []*filev1beta1.NetworkConfig
	var forceSendFields []string
	var nfsExportOptions []*filev1beta1multishare.NfsExportOptions
	if obj.ManualPSC {
		// Manual PSC instances are created with networks=[] and no export options or reserved range;
		// the network and export options are applied later when registering the consumer PSC endpoint.
		forceSendFields = []string{"Networks"}
	} else {
		networks = []*filev1beta1.NetworkConfig{
			{
				Network:         obj.Network.Name,
				Modes:           []string{"MODE_IPV4"},
				ReservedIpRange: obj.Network.ReservedIpRange,
				ConnectMode:     obj.Network.ConnectMode,
				PscConfig:       buildPscConfigForNetwork(obj.Network),
			},
		}
		nfsExportOptions = extractNfsShareExportOptions(obj.NfsExportOptions, obj.Network.Name)
	}

	instance := &filev1beta1.Instance{
		Tier: obj.Tier,
		FileShares: []*filev1beta1.FileShareConfig{
			{
				Name:             obj.Volume.Name,
				CapacityGb:       util.RoundBytesToGb(obj.Volume.SizeBytes),
				SourceBackup:     obj.BackupSource,
				NfsExportOptions: nfsExportOptions,
			},
		},
		Networks:        networks,
		ForceSendFields: forceSendFields,
		KmsKeyName:      obj.KmsKeyName,
		Labels:          obj.Labels,
		State:           obj.State,
		Protocol:        obj.Protocol,
	}

	// Add performance config if provided. Only one of FixedIOPS or IOPSPerTB
	// may be set at a time.
	if obj.PerformanceConfig != nil {
		if obj.PerformanceConfig.FixedIOPS > 0 && obj.PerformanceConfig.IOPSPerTB > 0 {
			return nil, fmt.Errorf("performance config must have only one of FixedIOPS or IOPSPerTB set")
		}
		instance.PerformanceConfig = &filev1beta1.PerformanceConfig{}
		if obj.PerformanceConfig.FixedIOPS > 0 {
			instance.PerformanceConfig.FixedIops = &filev1beta1.FixedIOPS{
				MaxIops: obj.PerformanceConfig.FixedIOPS,
			}
		}
		if obj.PerformanceConfig.IOPSPerTB > 0 {
			instance.PerformanceConfig.IopsPerTb = &filev1beta1.IOPSPerTB{
				MaxIopsPerTb: obj.PerformanceConfig.IOPSPerTB,
			}
		}
	}

	var netName, ipRange, connectMode string
	if len(instance.Networks) > 0 {
		netName = instance.Networks[0].Network
		ipRange = instance.Networks[0].ReservedIpRange
		connectMode = instance.Networks[0].ConnectMode
	}
	klog.V(4).Infof("Creating instance %q: location %v, tier %q, capacity %v, network %q, ipRange %q, connectMode %q, KmsKeyName %q, labels %v, backup source %q, protocol %v, performance config %+v",
		obj.Name,
		obj.Location,
		instance.Tier,
		instance.FileShares[0].CapacityGb,
		netName,
		ipRange,
		connectMode,
		instance.KmsKeyName,
		instance.Labels,
		instance.FileShares[0].SourceBackup,
		obj.Protocol,
		obj.PerformanceConfig)
	op, err := manager.instancesService.Create(locationURI(obj.Project, obj.Location), instance).InstanceId(obj.Name).Context(ctx).Do()
	if err != nil {
		klog.Errorf("CreateInstance operation failed for instance %v: %v", obj.Name, err)
		return nil, err
	}

	klog.V(4).Infof("For instance %v, waiting for create instance op %v to complete", obj.Name, op.Name)
	err = manager.waitForOp(ctx, op)
	if err != nil {
		klog.Errorf("WaitFor CreateInstance op %s failed: %v", op.Name, err)
		return nil, common.NewTemporaryError(codes.Unavailable, fmt.Errorf("unknown error when polling the operation: %w", err))
	}
	serviceInstance, err := manager.GetInstance(ctx, obj)
	if err != nil {
		klog.Errorf("failed to get instance after creation: %v", err)
		return nil, err
	}
	return serviceInstance, nil
}

func (manager *gcfsServiceManager) GetInstance(ctx context.Context, obj *ServiceInstance) (*ServiceInstance, error) {
	instanceUri := instanceURI(obj.Project, obj.Location, obj.Name)
	instance, err := manager.instancesService.Get(instanceUri).Context(ctx).Do()
	if err != nil {
		klog.Errorf("Failed to get instance %v", instanceUri)
		if IsNotFoundErr(err) {
			return nil, err
		}
		return nil, common.NewTemporaryError(codes.Unavailable, err)
	}

	if instance != nil {
		klog.V(4).Infof("GetInstance call fetched instance %+v", instance)
		serviceInstance, err := cloudInstanceToServiceInstance(instance)
		if err != nil {
			return nil, common.NewTemporaryError(codes.Unavailable, err)
		}
		return serviceInstance, nil
	}
	return nil, common.NewTemporaryError(codes.Unavailable, fmt.Errorf("failed to get instance %v", instanceUri))
}

func cloudInstanceToServiceInstance(instance *filev1beta1.Instance) (*ServiceInstance, error) {
	if instance == nil {
		return nil, fmt.Errorf("instance is nil")
	}
	project, location, name, err := GetInstanceNameFromURI(instance.Name)
	if err != nil {
		return nil, err
	}
	if len(instance.FileShares) == 0 || instance.FileShares[0] == nil {
		return nil, fmt.Errorf("instance %q has no file shares", instance.Name)
	}
	// Manual PSC instances are created with networks=[] until endpoint registration.
	if len(instance.Networks) > 0 && instance.Networks[0] == nil {
		return nil, fmt.Errorf("instance %q has no network configuration", instance.Name)
	}
	volume := Volume{
		Name:      instance.FileShares[0].Name,
		SizeBytes: util.GbToBytes(instance.FileShares[0].CapacityGb),
	}
	backupSource := instance.FileShares[0].SourceBackup
	var network Network
	if len(instance.Networks) > 0 {
		netCfg := instance.Networks[0]
		ip := ""
		if len(netCfg.IpAddresses) > 0 {
			ip = netCfg.IpAddresses[0]
		}
		network = Network{
			Name:                  netCfg.Network,
			Ip:                    ip,
			ReservedIpRange:       netCfg.ReservedIpRange,
			ConnectMode:           netCfg.ConnectMode,
			PscEndpointProject:    extractPscEndpointProject(netCfg),
			PscRequestedIPAddress: extractPscRequestedIPAddress(netCfg),
		}
	}
	// Map performance config if present
	var perfCfg *PerformanceConfig
	if instance.PerformanceConfig != nil {
		perf := &PerformanceConfig{}
		if instance.PerformanceConfig.FixedIops != nil {
			perf.FixedIOPS = instance.PerformanceConfig.FixedIops.MaxIops
		}
		if instance.PerformanceConfig.IopsPerTb != nil {
			perf.IOPSPerTB = instance.PerformanceConfig.IopsPerTb.MaxIopsPerTb
		}
		perfCfg = perf
	}

	return &ServiceInstance{
		Project:           project,
		Location:          location,
		Name:              name,
		Tier:              instance.Tier,
		Volume:            volume,
		Network:           network,
		KmsKeyName:        instance.KmsKeyName,
		Labels:            instance.Labels,
		State:             instance.State,
		BackupSource:      backupSource,
		Protocol:          instance.Protocol,
		PerformanceConfig: perfCfg,
	}, nil
}

func CompareInstances(a, b *ServiceInstance) error {
	mismatches := []string{}
	if !strings.EqualFold(a.Tier, b.Tier) {
		mismatches = append(mismatches, "tier")
	}
	if a.Volume.Name != b.Volume.Name {
		mismatches = append(mismatches, "volume name")
	}
	if util.RoundBytesToGb(a.Volume.SizeBytes) != util.RoundBytesToGb(b.Volume.SizeBytes) {
		mismatches = append(mismatches, "volume size")
	}
	if a.Network.Name != b.Network.Name {
		mismatches = append(mismatches, "network name")
	}
	// Filestore API does not include key version info in the Instance object, simple string comparison will work
	if a.KmsKeyName != b.KmsKeyName {
		mismatches = append(mismatches, "kms key name")
	}

	if len(mismatches) > 0 {
		return fmt.Errorf("instance %v already exists but doesn't match expected: %+v", a.Name, mismatches)
	}
	return nil
}

func (manager *gcfsServiceManager) DeleteInstance(ctx context.Context, obj *ServiceInstance) error {
	uri := instanceURI(obj.Project, obj.Location, obj.Name)
	klog.V(4).Infof("Starting DeleteInstance cloud operation for instance %s", uri)
	op, err := manager.instancesService.Delete(uri).Context(ctx).Do()
	if err != nil {
		return fmt.Errorf("DeleteInstance operation failed: %w", err)
	}

	klog.V(4).Infof("For instance %s, waiting for delete op %v to complete", uri, op.Name)
	err = manager.waitForOp(ctx, op)
	if err != nil {
		return fmt.Errorf("WaitFor DeleteInstance op %s failed: %w", op.Name, err)
	}

	instance, err := manager.GetInstance(ctx, obj)
	if err != nil && !IsNotFoundErr(err) {
		return fmt.Errorf("failed to get instance after deletion: %w", err)
	}
	if instance != nil {
		return fmt.Errorf("instance %s still exists after delete operation in state %v", uri, instance.State)
	}

	klog.Infof("Instance %s has been deleted", uri)
	return nil
}

// ListInstances returns a list of active instances in a project at a specific location
func (manager *gcfsServiceManager) ListInstances(ctx context.Context, obj *ServiceInstance) ([]*ServiceInstance, error) {
	// Calling cloud provider service to get list of active instances. - indicates we are looking for instances in all the locations for a project
	lCall := manager.instancesService.List(locationURI(obj.Project, "-")).Context(ctx)
	nextPageToken := "pageToken"
	var activeInstances []*ServiceInstance

	for nextPageToken != "" {
		instances, err := lCall.Do()
		if err != nil {
			return nil, err
		}
		if instances == nil {
			return nil, common.NewTemporaryError(codes.Unavailable, fmt.Errorf("failed to list instances in project %s: empty response", obj.Project))
		}

		for _, activeInstance := range instances.Instances {
			if activeInstance == nil || len(activeInstance.FileShares) == 0 {
				// skip nil and multi-share instances
				continue
			}
			serviceInstance, err := cloudInstanceToServiceInstance(activeInstance)
			if err != nil {
				return nil, err
			}
			activeInstances = append(activeInstances, serviceInstance)
		}

		nextPageToken = instances.NextPageToken
		lCall.PageToken(nextPageToken)
	}
	return activeInstances, nil
}

func (manager *gcfsServiceManager) ResizeInstance(ctx context.Context, obj *ServiceInstance) (*ServiceInstance, error) {
	instanceuri := instanceURI(obj.Project, obj.Location, obj.Name)
	// A patch with the "file_shares" mask replaces the whole file share,
	// including its NFS export options. Read the current instance and echo its
	// export options back unchanged so that a resize changes only the capacity.
	current, err := manager.instancesService.Get(instanceuri).Context(ctx).Do()
	if err != nil {
		if isGoogleAPIError(err) != nil || isContextError(err) != nil {
			return nil, fmt.Errorf("failed to get instance %s before resize: %w", instanceuri, err)
		}
		return nil, common.NewTemporaryError(codes.Unavailable, fmt.Errorf("failed to get instance %s before resize: %w", instanceuri, err))
	}
	if current == nil || len(current.FileShares) != 1 || current.FileShares[0] == nil || current.FileShares[0].Name != obj.Volume.Name {
		return nil, status.Errorf(codes.FailedPrecondition, "instance %s does not have exactly one file share named %q", instanceuri, obj.Volume.Name)
	}

	// Create a file instance for the Patch request.
	betaObj := &filev1beta1.Instance{
		Tier: obj.Tier,
		FileShares: []*filev1beta1.FileShareConfig{
			{
				Name: obj.Volume.Name,
				// This is the updated instance size requested.
				CapacityGb:       util.BytesToGb(obj.Volume.SizeBytes),
				NfsExportOptions: current.FileShares[0].NfsExportOptions,
			},
		},
		KmsKeyName: obj.KmsKeyName,
	}
	if obj.Network.Name != "" {
		betaObj.Networks = []*filev1beta1.NetworkConfig{
			{
				Network:         obj.Network.Name,
				Modes:           []string{"MODE_IPV4"},
				ReservedIpRange: obj.Network.ReservedIpRange,
				ConnectMode:     obj.Network.ConnectMode,
			},
		}
	}

	var netName, ipRange, connectMode string
	if len(betaObj.Networks) > 0 {
		netName = betaObj.Networks[0].Network
		ipRange = betaObj.Networks[0].ReservedIpRange
		connectMode = betaObj.Networks[0].ConnectMode
	}
	klog.V(4).Infof("Patching instance %q: location %q, tier %q, capacity %v, nfsExportOptionsCount %d, network %q, ipRange %q, connectMode %q, KmsKeyName %q",
		obj.Name,
		obj.Location,
		betaObj.Tier,
		betaObj.FileShares[0].CapacityGb,
		len(betaObj.FileShares[0].NfsExportOptions),
		netName,
		ipRange,
		connectMode,
		betaObj.KmsKeyName,
	)
	op, err := manager.instancesService.Patch(instanceuri, betaObj).UpdateMask(fileShareUpdateMask).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("patch operation failed: %w", err)
	}

	klog.V(4).Infof("For instance %s, waiting for patch op %v to complete", instanceuri, op.Name)
	err = manager.waitForOp(ctx, op)
	if err != nil {
		return nil, fmt.Errorf("WaitFor patch op %s failed: %w", op.Name, err)
	}

	after, err := manager.instancesService.Get(instanceuri).Context(ctx).Do()
	if err != nil {
		klog.Errorf("Failed to get instance %v after resize: %v", instanceuri, err)
		if IsNotFoundErr(err) {
			return nil, fmt.Errorf("failed to get instance %s after resize: %w", instanceuri, err)
		}
		return nil, common.NewTemporaryError(codes.Unavailable, fmt.Errorf("failed to get instance %s after resize: %w", instanceuri, err))
	}
	if after == nil {
		return nil, common.NewTemporaryError(codes.Unavailable, fmt.Errorf("failed to get instance %s after resize", instanceuri))
	}
	instance, err := cloudInstanceToServiceInstance(after)
	if err != nil {
		return nil, common.NewTemporaryError(codes.Unavailable, fmt.Errorf("failed to convert instance %s after resize: %w", instanceuri, err))
	}
	if len(current.Networks) > 0 && len(after.Networks) == 0 {
		return nil, common.NewTemporaryError(codes.Unavailable, fmt.Errorf("failed to convert instance %s after resize: instance %q has no network configuration", instanceuri, after.Name))
	}
	// Only log if the export options are gone: the resize is already done, a
	// retry would not restore them, and they may have been removed on purpose.
	if len(current.FileShares[0].NfsExportOptions) > 0 && len(after.FileShares[0].NfsExportOptions) == 0 {
		klog.Errorf("Instance %s has no NFS export options after resize (had %d rule(s) before resize); check that its access rules are as intended",
			instanceuri, len(current.FileShares[0].NfsExportOptions))
	}
	klog.V(4).Infof("After resize got instance %#v", instance)
	return instance, nil
}

// UpdateInstancePerformance updates the performance configuration of a Filestore instance.
func (manager *gcfsServiceManager) UpdateInstancePerformance(ctx context.Context, obj *ServiceInstance, perfConfig *PerformanceConfig) error {
	if perfConfig == nil {
		return fmt.Errorf("performance config cannot be nil")
	}

	instanceuri := instanceURI(obj.Project, obj.Location, obj.Name)

	// Validate config and log the intended change
	if perfConfig.FixedIOPS <= 0 && perfConfig.IOPSPerTB <= 0 {
		return fmt.Errorf("performance config must have either FixedIOPS or IOPSPerTB set")
	}
	if perfConfig.FixedIOPS > 0 && perfConfig.IOPSPerTB > 0 {
		return fmt.Errorf("performance config must have only one of FixedIOPS or IOPSPerTB set")
	}

	// Create a file instance for the Patch request with performance config
	betaObj := &filev1beta1.Instance{
		PerformanceConfig: &filev1beta1.PerformanceConfig{},
	}

	if perfConfig.FixedIOPS > 0 {
		klog.V(4).Infof("Updating instance %q with FixedIOPS: %d", obj.Name, perfConfig.FixedIOPS)
		betaObj.PerformanceConfig.FixedIops = &filev1beta1.FixedIOPS{
			MaxIops: perfConfig.FixedIOPS,
		}
	}
	if perfConfig.IOPSPerTB > 0 {
		klog.V(4).Infof("Updating instance %q with IOPSPerTB: %d", obj.Name, perfConfig.IOPSPerTB)
		betaObj.PerformanceConfig.IopsPerTb = &filev1beta1.IOPSPerTB{
			MaxIopsPerTb: perfConfig.IOPSPerTB,
		}
	}

	klog.V(4).Infof("Patching instance %q with performance configuration: %+v", obj.Name, perfConfig)
	op, err := manager.instancesService.Patch(instanceuri, betaObj).UpdateMask("performanceConfig").Context(ctx).Do()
	if err != nil {
		return fmt.Errorf("patch operation failed for performance update: %w", err)
	}

	klog.V(4).Infof("For instance %s, waiting for performance update op %v to complete", instanceuri, op.Name)
	err = manager.waitForOp(ctx, op)
	if err != nil {
		return fmt.Errorf("WaitFor performance update op %s failed: %w", op.Name, err)
	}

	klog.Infof("Successfully updated performance configuration for instance %q", obj.Name)
	return nil
}

func (manager *gcfsServiceManager) GetBackup(ctx context.Context, backupUri string) (*Backup, error) {
	backup, err := manager.backupService.Get(backupUri).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	return &Backup{
		Backup:            backup,
		SourceInstance:    backup.SourceInstance,
		SourceShare:       backup.SourceFileShare,
		FileSystemProtocl: backup.FileSystemProtocol,
	}, nil
}

func (manager *gcfsServiceManager) CreateBackup(ctx context.Context, backupInfo *BackupInfo) (*filev1beta1.Backup, error) {

	backupobj := &filev1beta1.Backup{
		SourceInstance:  backupInfo.BackupSource(),
		SourceFileShare: backupInfo.SourceShare,
		Labels:          backupInfo.Labels,
	}
	klog.V(4).Infof("Creating backup object %+v for the URI %v", *backupobj, backupInfo.BackupURI)
	opbackup, err := manager.backupService.Create(locationURI(backupInfo.Project, backupInfo.Location), backupobj).BackupId(backupInfo.Name).Context(ctx).Do()

	if err != nil {
		klog.Errorf("Create Backup operation failed: %v", err)
		return nil, err
	}

	klog.V(4).Infof("For backup uri %s, waiting for backup op %v to complete", backupInfo.BackupURI, opbackup.Name)
	err = manager.waitForOp(ctx, opbackup)
	if err != nil {
		return nil, fmt.Errorf("WaitFor CreateBackup op %s for source instance %v, backup uri: %v, operation failed: %w", opbackup.Name, backupInfo.BackupSource(), backupInfo.BackupURI, err)
	}

	backupObj, err := manager.backupService.Get(backupInfo.BackupURI).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	if backupObj.State != "READY" {
		return nil, fmt.Errorf("backup %v for source %v is not ready, current state: %v", backupInfo.BackupURI, backupInfo.BackupSource(), backupObj.State)
	}
	klog.Infof("Successfully created backup %+v for source instance %v", backupObj, backupInfo.BackupSource())
	return backupObj, nil
}

func (manager *gcfsServiceManager) DeleteBackup(ctx context.Context, backupId string) error {
	opbackup, err := manager.backupService.Delete(backupId).Context(ctx).Do()
	if err != nil {
		// opbackup is nil when the call fails, so don't read it here.
		return fmt.Errorf("for backup Id %s, delete backup failed: %w", backupId, err)
	}

	klog.V(4).Infof("For backup Id %s, waiting for backup op %v to complete", backupId, opbackup.Name)
	err = manager.waitForOp(ctx, opbackup)
	if err != nil {
		return fmt.Errorf("delete backup: %v, op %s failed: %w", backupId, opbackup.Name, err)
	}

	klog.Infof("Backup %v successfully deleted", backupId)
	return nil
}

func (manager *gcfsServiceManager) waitForOp(ctx context.Context, op *filev1beta1.Operation) error {
	return pollOperation(ctx, manager.operationsService, op.Name, manager.resolveOpPollOpts(), isOpDone)
}

// resolveOpPollOpts returns opPoll with defaults in place of non-positive values.
func (manager *gcfsServiceManager) resolveOpPollOpts() PollOpts {
	opts := manager.opPoll
	if opts.Interval <= 0 {
		opts.Interval = 5 * time.Second
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 5 * time.Minute
	}
	return opts
}

func pollOperation(ctx context.Context, opSvc *filev1beta1.ProjectsLocationsOperationsService, opName string, opts PollOpts, isDone func(*filev1beta1.Operation) (bool, error)) error {
	err := wait.PollUntilContextTimeout(ctx, opts.Interval, opts.Timeout, false, func(ctx context.Context) (bool, error) {
		pollOp, err := opSvc.Get(opName).Context(ctx).Do()
		if err != nil {
			return false, err
		}
		return isDone(pollOp)
	})
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("timed out after %v waiting for operation %s: %w", opts.Timeout, opName, err)
	}
	return err
}

// OperationError represents a failed Filestore long-running operation carrying its RPC status code.
type OperationError struct {
	Code    codes.Code
	Message string
}

func (e *OperationError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// OperationErrorCode extracts the RPC status code from an OperationError wrapped in err.
func OperationErrorCode(err error) (codes.Code, bool) {
	var opErr *OperationError
	if errors.As(err, &opErr) && opErr != nil && opErr.Code > codes.OK && opErr.Code <= codes.Unauthenticated {
		return opErr.Code, true
	}
	return codes.OK, false
}

// TODO: unify this function behavior with IsOpDone
func isOpDone(op *filev1beta1.Operation) (bool, error) {
	if op == nil {
		return false, nil
	}
	if op.Error != nil {
		return true, &OperationError{
			Code:    codes.Code(op.Error.Code),
			Message: fmt.Sprintf("operation %v failed (%v): %v", op.Name, op.Error.Code, op.Error.Message),
		}
	}
	return op.Done, nil
}

func (manager *gcfsServiceManager) IsOpDone(op *filev1beta1multishare.Operation) (bool, error) {
	// TODO: verify this behavior with filestore
	if op == nil {
		return true, nil
	}
	if op.Error != nil {
		return true, fmt.Errorf("operation %v failed (%v): %v", op.Name, op.Error.Code, op.Error.Message)
	}
	return op.Done, nil
}

func locationURI(project, location string) string {
	return fmt.Sprintf(locationURIFmt, project, location)
}

func instanceURI(project, location, name string) string {
	return fmt.Sprintf(instanceURIFmt, project, location, name)
}

func backupURI(project, location, name string) string {
	return fmt.Sprintf(backupURIFmt, project, location, name)
}

func GetInstanceNameFromURI(uri string) (project, location, name string, err error) {
	var uriRegex = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/instances/([^/]+)$`)

	substrings := uriRegex.FindStringSubmatch(uri)
	if substrings == nil {
		err = fmt.Errorf("failed to parse uri %v", uri)
		return
	}
	return substrings[1], substrings[2], substrings[3], nil
}

func IsNotFoundErr(err error) bool {
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) {
		return false
	}

	for _, e := range apiErr.Errors {
		if e.Reason == "notFound" {
			return true
		}
	}
	return false
}

// IsHTTPNotFoundErr reports whether err is a googleapi error with HTTP status
// 404. Unlike IsNotFoundErr, it doesn't need an error reason, which the Volume
// Pool API's JSON error bodies (https://google.aip.dev/193) don't carry.
func IsHTTPNotFoundErr(err error) bool {
	var googleErr *googleapi.Error
	return errors.As(err, &googleErr) && googleErr.Code == http.StatusNotFound
}

// IsHTTPTooManyRequestsErr reports whether err is a googleapi error with HTTP
// status 429: a full Volume Pool (RESOURCE_EXHAUSTED) or rate limiting.
func IsHTTPTooManyRequestsErr(err error) bool {
	var googleErr *googleapi.Error
	return errors.As(err, &googleErr) && googleErr.Code == http.StatusTooManyRequests
}

// IsAbortedErr reports whether err is an HTTP 409 googleapi error whose
// canonical status is ABORTED. The Filestore Volume Pool API returns this when
// concurrent CreateVolume calls contend for the same free volume in a pool
// ("Resource is in an invalid state for update: concurrency contention ...,
// please retry"); a retry succeeds. HTTP 409 is also used for ALREADY_EXISTS,
// so the HTTP code alone does not tell the two apart and the status field of
// the JSON error body (https://google.aip.dev/193) is checked instead.
func IsAbortedErr(err error) bool {
	return isHTTPErrorWithStatus(err, http.StatusConflict, "ABORTED")
}

// IsAlreadyExistsErr reports whether err is an HTTP 409 googleapi error whose
// canonical status is ALREADY_EXISTS, for example a Volume Pool CreateVolume
// call for a volume ID that already exists in the pool.
func IsAlreadyExistsErr(err error) bool {
	return isHTTPErrorWithStatus(err, http.StatusConflict, "ALREADY_EXISTS")
}

// IsFailedPreconditionErr reports whether err is an HTTP 400 googleapi error
// whose canonical status is FAILED_PRECONDITION. The Filestore Volume Pool API
// returns this, for example, when a volume can't be deleted because another
// operation is in progress on it or because of its current state, or when
// Volume Pools aren't enabled in the location. HTTP 400 is also used for
// INVALID_ARGUMENT, so the status field of the JSON error body is checked.
func IsFailedPreconditionErr(err error) bool {
	return isHTTPErrorWithStatus(err, http.StatusBadRequest, "FAILED_PRECONDITION")
}

// isHTTPErrorWithStatus reports whether err is a googleapi error with the HTTP
// status httpCode whose JSON body has the given canonical status.
func isHTTPErrorWithStatus(err error, httpCode int, canonicalStatus string) bool {
	var googleErr *googleapi.Error
	if !errors.As(err, &googleErr) || googleErr.Code != httpCode {
		return false
	}
	var reply struct {
		Error struct {
			Status string `json:"status"`
		} `json:"error"`
	}
	if jsonErr := json.Unmarshal([]byte(googleErr.Body), &reply); jsonErr != nil {
		return false
	}
	return reply.Error.Status == canonicalStatus
}

// isUserError returns a pointer to the grpc error code that maps to the http
// error code for the passed in user googleapi error. Returns nil if the
// given error is not a googleapi error caused by the user. The following
// http error codes are considered user errors:
// (1) http 400 Bad Request, returns grpc InvalidArgument,
// (2) http 403 Forbidden, returns grpc PermissionDenied,
// (3) http 404 Not Found, returns grpc NotFound
// (4) http 429 Too Many Requests, returns grpc ResourceExhausted
func isUserOperationError(err error) *codes.Code {
	// Upwrap the error
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) {
		// Fallback to check for expected error code in the error string
		return containsUserErrStr(err)
	}

	return nil
}

func containsUserErrStr(err error) *codes.Code {
	if err == nil {
		return nil
	}

	// Error string picked up from https://cloud.google.com/apis/design/errors#handling_errors
	if strings.Contains(err.Error(), "PERMISSION_DENIED") {
		return util.ErrCodePtr(codes.PermissionDenied)
	}
	if strings.Contains(err.Error(), "RESOURCE_EXHAUSTED") {
		return util.ErrCodePtr(codes.ResourceExhausted)
	}
	if strings.Contains(err.Error(), "INVALID_ARGUMENT") {
		return util.ErrCodePtr(codes.InvalidArgument)
	}
	if strings.Contains(err.Error(), "NOT_FOUND") {
		return util.ErrCodePtr(codes.NotFound)
	}
	return nil
}

// isFilestoreLimitError returns a pointer to the grpc error code
// ResourceExhausted if the passed in error contains the
// "System limit for internal resources has been reached" string.
func isFilestoreLimitError(err error) *codes.Code {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "System limit for internal resources has been reached") {
		return util.ErrCodePtr(codes.ResourceExhausted)
	}
	return nil
}

// isContextError returns a pointer to the grpc error code DeadlineExceeded
// if the passed in error contains the "context deadline exceeded" string and returns
// the grpc error code Canceled if the error contains the "context canceled" string.
func isContextError(err error) *codes.Code {
	if err == nil {
		return nil
	}

	errStr := err.Error()
	if strings.Contains(errStr, context.DeadlineExceeded.Error()) {
		return util.ErrCodePtr(codes.DeadlineExceeded)
	}
	if strings.Contains(errStr, context.Canceled.Error()) {
		return util.ErrCodePtr(codes.Canceled)
	}
	return nil
}

// existingErrorCode returns a pointer to the grpc error code for the passed in error.
// Returns nil if the error is nil, or if the error cannot be converted to a grpc status.
// Since github.com/googleapis/gax-go/v2/apierror now wraps googleapi errors (returned from
// GCE API calls), and sets their status error code to Unknown, we now have to make sure we
// only return existing error codes from errors that do not wrap googleAPI errors. Otherwise,
// we will return Unknown for all GCE API calls that return googleapi errors.
func existingErrorCode(err error) *codes.Code {
	if err == nil {
		return nil
	}

	var te *common.TemporaryError
	// explicitly check if the error type is a `common.TemporaryError`.
	if errors.As(err, &te) {
		if status, ok := status.FromError(err); ok {
			return util.ErrCodePtr(status.Code())
		}
	}
	// We want to make sure we catch other error types that are statusable.
	// (eg. grpc-go/internal/status/status.go Error struct that wraps a status)
	var googleErr *googleapi.Error
	if !errors.As(err, &googleErr) {
		if status, ok := status.FromError(err); ok {
			return util.ErrCodePtr(status.Code())
		}
	}
	return nil
}

// isGoogleAPIError returns the gRPC status code for the given googleapi error by mapping
// the googleapi error's HTTP code to the corresponding gRPC error code. If the error is
// wrapped in an APIError (github.com/googleapis/gax-go/v2/apierror), it maps the wrapped
// googleAPI error's HTTP code to the corresponding gRPC error code. Returns an error if
// the given error is not a googleapi error.
func isGoogleAPIError(err error) *codes.Code {
	var googleErr *googleapi.Error
	if !errors.As(err, &googleErr) {
		return nil
	}
	var sourceCode int
	var apiErr *apierror.APIError
	if errors.As(err, &apiErr) {
		// When googleapi.Err is used as a wrapper, we return the error code of the wrapped contents.
		sourceCode = apiErr.HTTPCode()
	} else {
		// Rely on error code in googleapi.Err when it is our primary error.
		sourceCode = googleErr.Code
	}
	// Map API error code to user error code.
	if code, ok := userErrorCodeMap[sourceCode]; ok {
		return util.ErrCodePtr(code)
	}
	// Map API error code to user error code.
	return nil
}

// codeForError returns a pointer to the grpc error code that maps to the http
// error code for the passed in user googleapi error or context error. Returns
// codes.Internal if the given error is not a googleapi error caused by the user.
// The following http error codes are considered user errors:
// (1) http 400 Bad Request, returns grpc InvalidArgument,
// (2) http 403 Forbidden, returns grpc PermissionDenied,
// (3) http 404 Not Found, returns grpc NotFound
// (4) http 429 Too Many Requests, returns grpc ResourceExhausted
// The following errors are considered context errors:
// (1) "context deadline exceeded", returns grpc DeadlineExceeded,
// (2) "context canceled", returns grpc Canceled
func codeForError(err error) *codes.Code {
	if err == nil {
		return nil
	}
	if errCode := existingErrorCode(err); errCode != nil {
		return errCode
	}
	if errCode := isUserOperationError(err); errCode != nil {
		return errCode
	}
	if errCode := isContextError(err); errCode != nil {
		return errCode
	}
	if errCode := isFilestoreLimitError(err); errCode != nil {
		return errCode
	}
	if errCode := isGoogleAPIError(err); errCode != nil {
		return errCode
	}

	return util.ErrCodePtr(codes.Internal)
}

// Status error returns the error as a grpc status error, and
// sets the grpc error code according to CodeForError.
func StatusError(err error) error {
	if err == nil {
		return nil
	}
	return status.Error(*codeForError(err), err.Error())
}

// This function will process an existing backup
func ProcessExistingBackup(ctx context.Context, backup *Backup, volumeID string, mode string) (*csi.Snapshot, error) {
	backupSourceCSIHandle, err := util.BackupVolumeSourceToCSIVolumeHandle(mode, backup.SourceInstance, backup.SourceShare)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Cannot determine volume handle from back source instance %s, share %s", backup.SourceInstance, backup.SourceShare)
	}
	if backupSourceCSIHandle != volumeID {
		return nil, status.Errorf(codes.AlreadyExists, "Backup already exists with a different source volume %s, input source volume %s", backupSourceCSIHandle, volumeID)
	}
	// Check if backup is in the process of getting created.
	if backup.Backup.State == "CREATING" || backup.Backup.State == "FINALIZING" {
		return nil, status.Errorf(codes.DeadlineExceeded, "Backup %v not yet ready, current state %s", backup.Backup.Name, backup.Backup.State)
	}
	if backup.Backup.State != "READY" {
		return nil, status.Errorf(codes.Internal, "Backup %v not yet ready, current state %s", backup.Backup.Name, backup.Backup.State)
	}
	tp, err := util.ParseTimestamp(backup.Backup.CreateTime)
	if err != nil {
		err = fmt.Errorf("failed to parse create timestamp for backup %v: %w", backup.Backup.Name, err)
		return nil, StatusError(err)
	}
	klog.V(4).Infof("CreateSnapshot success for volume %v, Backup Id: %v", volumeID, backup.Backup.Name)
	return &csi.Snapshot{
		SizeBytes:      util.GbToBytes(backup.Backup.CapacityGb),
		SnapshotId:     backup.Backup.Name,
		SourceVolumeId: volumeID,
		CreationTime:   tp,
		ReadyToUse:     true,
	}, nil
}

func CheckBackupExists(backupInfo *Backup, err error) (bool, error) {
	if err != nil {
		if !IsNotFoundErr(err) {
			return false, StatusError(err)
		} else {
			//no backup exists
			return false, nil
		}
	}
	//process existing backup
	return true, nil
}

// This function returns the backup URI, the region that was picked to be the backup resource location and error.
func CreateBackupURI(serviceLocation, project, backupName, backupLocation string) (string, string, error) {
	region, err := deduceRegion(serviceLocation, backupLocation)
	if err != nil {
		return "", "", err
	}

	if !hasRegionPattern(region) {
		return "", "", fmt.Errorf("provided location did not match region pattern: %s", region)
	}
	return backupURI(project, region, backupName), region, nil
}

// deduceRegion will either return the provided backupLocation region or deduce
// from the ServiceInstance
func deduceRegion(serviceLocation, backupLocation string) (string, error) {
	region := backupLocation
	if region == "" {
		if hasRegionPattern(serviceLocation) {
			region = serviceLocation
		} else {
			var err error
			region, err = util.GetRegionFromZone(serviceLocation)
			if err != nil {
				return "", err
			}
		}
	}
	return region, nil
}

var regionPattern = regexp.MustCompile(`^[a-z]+(?:-[a-z]+)?-[a-z]+[0-9]+$`)

// hasRegionPattern returns true if the given location matches a 2- or 3-token
// region pattern (for example, us-central1 or us-east-west1).
func hasRegionPattern(location string) bool {
	return regionPattern.MatchString(location)
}

func (manager *gcfsServiceManager) HasOperations(ctx context.Context, obj *ServiceInstance, operationType string, done bool) (bool, error) {
	uri := instanceURI(obj.Project, obj.Location, obj.Name)
	var totalFilteredOps []*filev1beta1.Operation
	var nextToken string
	for {
		resp, err := manager.operationsService.List(locationURI(obj.Project, obj.Location)).PageToken(nextToken).Context(ctx).Do()
		if err != nil {
			return false, fmt.Errorf("list operations for instance %q, token %q failed: %w", uri, nextToken, err)
		}

		filteredOps, err := ApplyFilter(resp.Operations, uri, operationType, done)
		if err != nil {
			return false, err
		}

		totalFilteredOps = append(totalFilteredOps, filteredOps...)
		if resp.NextPageToken == "" {
			break
		}
		nextToken = resp.NextPageToken
	}

	return len(totalFilteredOps) > 0, nil
}

func ApplyFilter(ops []*filev1beta1.Operation, uri string, opType string, done bool) ([]*filev1beta1.Operation, error) {
	var res []*filev1beta1.Operation
	for _, op := range ops {
		var meta filev1beta1.OperationMetadata
		if op.Metadata == nil {
			continue
		}
		if err := json.Unmarshal(op.Metadata, &meta); err != nil {
			return nil, err
		}
		if meta.Target == uri && meta.Verb == opType && op.Done == done {
			klog.V(4).Infof("Operation %q match filter for target %q", op.Name, meta.Target)
			res = append(res, op)
		}
	}
	return res, nil
}

// Multishare functions defined here
func (manager *gcfsServiceManager) GetMultishareInstance(ctx context.Context, obj *MultishareInstance) (*MultishareInstance, error) {
	instanceUri := instanceURI(obj.Project, obj.Location, obj.Name)
	instance, err := manager.multishareInstancesService.Get(instanceUri).Context(ctx).Do()
	if err != nil {
		klog.Errorf("Failed to get instance %v", instanceUri)
		return nil, err
	}

	return cloudInstanceToMultishareInstance(instance)
}

func (manager *gcfsServiceManager) ListMultishareInstances(ctx context.Context, filter *ListFilter) ([]*MultishareInstance, error) {
	lCall := manager.multishareInstancesService.List(locationURI(filter.Project, filter.Location)).Context(ctx)
	nextPageToken := "pageToken"
	var activeInstances []*MultishareInstance

	for nextPageToken != "" {
		instances, err := lCall.Do()
		if err != nil {
			return nil, err
		}

		for _, activeInstance := range instances.Instances {
			if !activeInstance.MultiShareEnabled {
				continue
			}

			instance, err := cloudInstanceToMultishareInstance(activeInstance)
			if err != nil {
				return nil, err
			}
			activeInstances = append(activeInstances, instance)
		}

		nextPageToken = instances.NextPageToken
		lCall.PageToken(nextPageToken)
	}
	return activeInstances, nil
}

func (manager *gcfsServiceManager) StartCreateMultishareInstanceOp(ctx context.Context, instance *MultishareInstance) (*filev1beta1multishare.Operation, error) {
	targetinstance := &filev1beta1multishare.Instance{
		MultiShareEnabled: true,
		Tier:              instance.Tier,
		Networks: []*filev1beta1multishare.NetworkConfig{
			{
				Network:         instance.Network.Name,
				Modes:           []string{"MODE_IPV4"},
				ReservedIpRange: instance.Network.ReservedIpRange,
				ConnectMode:     instance.Network.ConnectMode,
				PscConfig:       buildPscConfigForNetwork(instance.Network),
			},
		},
		CapacityGb:    util.BytesToGb(instance.CapacityBytes),
		KmsKeyName:    instance.KmsKeyName,
		Labels:        instance.Labels,
		Description:   instance.Description,
		MaxShareCount: int64(instance.MaxShareCount),
		Protocol:      instance.Protocol,
	}

	op, err := manager.multishareInstancesService.Create(locationURI(instance.Project, instance.Location), targetinstance).InstanceId(instance.Name).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("CreateInstance operation failed: %w", err)
	}
	klog.Infof("Started create instance op %s, for instance %q project %q, location %q, tier %q, capacity %v, network %q, ipRange %q, connectMode %q, KmsKeyName %q, labels %v, description %s, maxShareCount %d", op.Name, instance.Name, instance.Project, instance.Location, targetinstance.Tier, targetinstance.CapacityGb, targetinstance.Networks[0].Network, targetinstance.Networks[0].ReservedIpRange, targetinstance.Networks[0].ConnectMode, targetinstance.KmsKeyName, targetinstance.Labels, targetinstance.Description, targetinstance.MaxShareCount)
	return op, nil
}

func (manager *gcfsServiceManager) StartDeleteMultishareInstanceOp(ctx context.Context, instance *MultishareInstance) (*filev1beta1multishare.Operation, error) {
	uri := instanceURI(instance.Project, instance.Location, instance.Name)
	op, err := manager.multishareInstancesService.Delete(uri).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("DeleteInstance operation failed: %w", err)
	}
	klog.Infof("Started Delete Instance op %s for instance uri %s", op.Name, uri)
	return op, nil
}

func (manager *gcfsServiceManager) StartResizeMultishareInstanceOp(ctx context.Context, obj *MultishareInstance) (*filev1beta1multishare.Operation, error) {
	instanceuri := instanceURI(obj.Project, obj.Location, obj.Name)
	targetinstance := &filev1beta1multishare.Instance{
		MultiShareEnabled: true,
		Tier:              obj.Tier,
		CapacityGb:        util.BytesToGb(obj.CapacityBytes),
		KmsKeyName:        obj.KmsKeyName,
		Labels:            obj.Labels,
		Description:       obj.Description,
		Protocol:          obj.Protocol,
	}
	op, err := manager.multishareInstancesService.Patch(instanceuri, targetinstance).UpdateMask(multishareCapacityUpdateMask).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("patch operation failed: %w for instance %+v", err, targetinstance)
	}

	klog.Infof("Started instance update operation %s for instance %+v", op.Name, targetinstance)
	return op, nil
}

func (manager *gcfsServiceManager) StartCreateShareOp(ctx context.Context, share *Share) (*filev1beta1multishare.Operation, error) {
	instanceuri := instanceURI(share.Parent.Project, share.Parent.Location, share.Parent.Name)
	targetshare := &filev1beta1multishare.Share{
		CapacityGb:       util.BytesToGb(share.CapacityBytes),
		Labels:           share.Labels,
		MountName:        share.MountPointName,
		Backup:           share.BackupId,
		NfsExportOptions: extractNfsShareExportOptions(share.NfsExportOptions, share.Parent.Network.Name),
	}

	op, err := manager.multishareInstancesSharesService.Create(instanceuri, targetshare).ShareId(share.Name).Context(ctx).Do()
	if err != nil {
		return nil, common.NewTemporaryError(codes.Unavailable, fmt.Errorf("CreateShare operation failed: %w", err))
	}
	klog.Infof("Started Create Share op %s for share %q instance uri %q, with capacity(GB) %v, Labels %v", op.Name, share.Name, instanceuri, targetshare.CapacityGb, targetshare.Labels)
	return op, nil
}

func (manager *gcfsServiceManager) StartDeleteShareOp(ctx context.Context, share *Share) (*filev1beta1multishare.Operation, error) {
	uri := shareURI(share.Parent.Project, share.Parent.Location, share.Parent.Name, share.Name)
	op, err := manager.multishareInstancesSharesService.Delete(uri).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("DeleteShare operation failed: %w", err)
	}
	klog.Infof("Started Delete Share op %s for share uri %q ", op.Name, uri)
	return op, nil
}

func (manager *gcfsServiceManager) StartResizeShareOp(ctx context.Context, share *Share) (*filev1beta1multishare.Operation, error) {
	uri := shareURI(share.Parent.Project, share.Parent.Location, share.Parent.Name, share.Name)
	targetShare := &filev1beta1multishare.Share{
		CapacityGb: util.BytesToGb(share.CapacityBytes),
		Labels:     share.Labels,
		MountName:  share.MountPointName,
	}
	op, err := manager.multishareInstancesSharesService.Patch(uri, targetShare).UpdateMask(multishareCapacityUpdateMask).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("ResizeShare operation failed: %w", err)
	}
	klog.Infof("Started Resize Share op %s for share uri %q ", op.Name, uri)
	return op, nil
}

func (manager *gcfsServiceManager) WaitForOpWithOpts(ctx context.Context, op string, opts PollOpts) error {
	return pollOperation(ctx, manager.multishareOperationsServices, op, opts, manager.IsOpDone)
}

func (manager *gcfsServiceManager) GetOp(ctx context.Context, op string) (*filev1beta1multishare.Operation, error) {
	opInfo, err := manager.multishareOperationsServices.Get(op).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	return opInfo, nil
}

func (manager *gcfsServiceManager) GetShare(ctx context.Context, obj *Share) (*Share, error) {
	sobj, err := manager.multishareInstancesSharesService.Get(shareURI(obj.Parent.Project, obj.Parent.Location, obj.Parent.Name, obj.Name)).Context(ctx).Do()
	if err != nil {
		return nil, common.NewTemporaryError(codes.Unavailable, err)
	}

	_, _, _, shareName, err := util.ParseShareURI(sobj.Name)
	if err != nil {
		return nil, err
	}
	instance, err := manager.GetMultishareInstance(ctx, obj.Parent)
	if err != nil {
		return nil, common.NewTemporaryError(codes.Unavailable, err)
	}

	return &Share{
		Name:           shareName,
		Parent:         instance,
		MountPointName: sobj.MountName,
		CapacityBytes:  sobj.CapacityGb * util.Gb,
		State:          sobj.State,
		Labels:         sobj.Labels,
	}, nil
}

func (manager *gcfsServiceManager) ListShares(ctx context.Context, filter *ListFilter) ([]*Share, error) {

	var shares []*Share

	instanceUri := instanceURI(filter.Project, filter.Location, filter.InstanceName)
	lCall := manager.multishareInstancesSharesService.List(instanceUri).Context(ctx)
	nextPageToken := "pageToken"

	for nextPageToken != "" {
		resp, err := lCall.Do()
		if err != nil {
			klog.Errorf("list share error: %v for parent uri %q", err, instanceUri)
			return nil, err
		}

		klog.V(6).Infof("List Share API call returned %d results in resp.Shares with unreachable %v", len(resp.Shares), resp.Unreachable)

		for _, sobj := range resp.Shares {
			project, location, instanceName, shareName, err := util.ParseShareURI(sobj.Name)
			if err != nil {
				klog.Errorf("Failed to parse share url :%s", sobj.Name)
				return nil, err
			}
			s := &Share{
				Name: shareName,
				Parent: &MultishareInstance{
					Name:     instanceName,
					Project:  project,
					Location: location,
				},
				MountPointName: sobj.MountName,
				CapacityBytes:  sobj.CapacityGb * util.Gb,
				Labels:         sobj.Labels,
				State:          sobj.State,
			}
			shares = append(shares, s)
		}
		nextPageToken = resp.NextPageToken
		lCall.PageToken(nextPageToken)
	}

	return shares, nil
}

func ParseShare(s *Share) (string, string, string, string, error) {
	if s == nil || s.Parent == nil {
		return "", "", "", "", fmt.Errorf("missing parent object for share %s", s.Name)
	}

	if s.Parent.Project == "" || s.Parent.Location == "" || s.Parent.Name == "" || s.Name == "" {
		return "", "", "", "", fmt.Errorf("missing identifier in share")
	}

	return s.Parent.Project, s.Parent.Location, s.Parent.Name, s.Name, nil
}

func GetMultishareInstanceHandle(m *MultishareInstance) (string, error) {
	if m == nil {
		return "", fmt.Errorf("empty multishare instance")
	}
	return fmt.Sprintf("%s/%s/%s", m.Project, m.Location, m.Name), nil
}

func CompareMultishareInstances(a, b *MultishareInstance) error {
	if a == nil || b == nil {
		return fmt.Errorf("empty instance object detected")
	}

	mismatches := []string{}
	if a.Project != b.Project {
		mismatches = append(mismatches, "project")
	}

	if a.Location != b.Location {
		mismatches = append(mismatches, "location")
	}

	if a.Name != b.Name {
		mismatches = append(mismatches, "name")
	}

	if !strings.EqualFold(a.Tier, b.Tier) {
		mismatches = append(mismatches, "tier")
	}

	if a.Network.Name != b.Network.Name {
		mismatches = append(mismatches, "network name")
	}

	// Filestore API does not include key version info in the Instance object, simple string comparison will work
	if a.KmsKeyName != b.KmsKeyName {
		mismatches = append(mismatches, "kms key name")
	}

	if len(mismatches) > 0 {
		return fmt.Errorf("instance %v already exists but doesn't match expected: %+v", a.Name, mismatches)
	}
	return nil
}

func CompareShares(a, b *Share) error {
	if a == nil || b == nil {
		return fmt.Errorf("empty share object detected")
	}

	mismatches := []string{}
	if a.Name != b.Name {
		mismatches = append(mismatches, "tier")
	}
	if util.RoundBytesToGb(a.CapacityBytes) != util.RoundBytesToGb(b.CapacityBytes) {
		mismatches = append(mismatches, "share size")
	}
	if len(mismatches) > 0 {
		return fmt.Errorf("share %v already exists but doesn't match expected: %+v", a.Name, mismatches)
	}
	if err := CompareMultishareInstances(a.Parent, b.Parent); err != nil {
		return err
	}
	return nil
}

func cloudInstanceToMultishareInstance(instance *filev1beta1multishare.Instance) (*MultishareInstance, error) {
	if instance == nil {
		return nil, fmt.Errorf("nil instance")
	}
	project, location, name, err := GetInstanceNameFromURI(instance.Name)
	if err != nil {
		return nil, err
	}
	var network Network
	if len(instance.Networks) > 0 {
		netCfg := instance.Networks[0]
		ip := ""
		if len(netCfg.IpAddresses) > 0 {
			ip = netCfg.IpAddresses[0]
		}
		network = Network{
			Name:                  netCfg.Network,
			Ip:                    ip,
			ReservedIpRange:       netCfg.ReservedIpRange,
			ConnectMode:           netCfg.ConnectMode,
			PscEndpointProject:    extractPscEndpointProject(netCfg),
			PscRequestedIPAddress: extractPscRequestedIPAddress(netCfg),
		}
	}
	return &MultishareInstance{
		Project:            project,
		Location:           location,
		Name:               name,
		Tier:               instance.Tier,
		Network:            network,
		KmsKeyName:         instance.KmsKeyName,
		Labels:             instance.Labels,
		State:              instance.State,
		CapacityBytes:      instance.CapacityGb * util.Gb,
		MaxCapacityBytes:   instance.MaxCapacityGb * util.Gb,
		CapacityStepSizeGb: instance.CapacityStepSizeGb,
		Description:        instance.Description,
		MaxShareCount:      int(instance.MaxShareCount),
		Protocol:           instance.Protocol,
	}, nil
}

func shareURI(project, location, instanceName, shareName string) string {
	return fmt.Sprintf(shareURIFmt, project, location, instanceName, shareName)
}

func createFilestoreEndpointUrlBasePath(endpoint string) (string, error) {
	if endpoint != "" {
		if !isValidEndpoint(endpoint) {
			return "", fmt.Errorf("invalid filestore endpoint %v", endpoint)
		}
		return "https://" + endpoint + "/", nil
	} else {
		return prodBasePath, nil
	}
}

func isValidEndpoint(endpoint string) bool {
	switch endpoint {
	case testEndpoint:
		return true
	case stagingEndpoint:
		return true
	case prodEndpoint:
		return true
	}

	return false
}

func (manager *gcfsServiceManager) ListOps(ctx context.Context, filter *ListFilter) ([]*filev1beta1multishare.Operation, error) {
	lCall := manager.multishareOperationsServices.List(locationURI(filter.Project, filter.Location)).Context(ctx)
	nextPageToken := "pageToken"
	var activeOperations []*filev1beta1multishare.Operation

	for nextPageToken != "" {
		operations, err := lCall.Do()
		if err != nil {
			return nil, err
		}

		activeOperations = append(activeOperations, operations.Operations...)

		nextPageToken = operations.NextPageToken
		lCall.PageToken(nextPageToken)
	}
	return activeOperations, nil
}

func IsInstanceTarget(target string) bool {
	return instanceUriRegex.MatchString(target)
}

func IsShareTarget(target string) bool {
	return shareUriRegex.MatchString(target)
}

func GenerateMultishareInstanceURI(m *MultishareInstance) (string, error) {
	if m == nil {
		return "", fmt.Errorf("nil instance")
	}

	if m.Project == "" || m.Location == "" || m.Name == "" {
		return "", fmt.Errorf("missing project, name or location in instance")
	}

	return instanceURI(m.Project, m.Location, m.Name), nil
}

func GenerateShareURI(s *Share) (string, error) {
	if s == nil || s.Parent == nil {
		return "", fmt.Errorf("missing share parent instance")
	}

	if s.Parent.Project == "" || s.Parent.Location == "" || s.Parent.Name == "" || s.Name == "" {
		return "", fmt.Errorf("missing parent, project, name or location in share parent")
	}

	return shareURI(s.Parent.Project, s.Parent.Location, s.Parent.Name, s.Name), nil
}

func isMultishareVolId(volId string) bool {
	return strings.Contains(volId, "modeMultishare")
}

func extractNfsShareExportOptions(options []*NfsExportOptions, network string) []*filev1beta1multishare.NfsExportOptions {
	var filerOpts []*filev1beta1multishare.NfsExportOptions
	for _, opt := range options {
		filerOpts = append(filerOpts,
			&filev1beta1multishare.NfsExportOptions{
				AccessMode: opt.AccessMode,
				AnonGid:    opt.AnonGid,
				AnonUid:    opt.AnonUid,
				IpRanges:   opt.IpRanges,
				SquashMode: opt.SquashMode,
				Network:    network,
			})
	}
	return filerOpts
}

func buildPscConfig(endpointProject string) *filev1beta1.PscConfig {
	if endpointProject == "" {
		return nil
	}
	return &filev1beta1.PscConfig{
		EndpointProject: endpointProject,
	}
}

func buildPscConfigForNetwork(net Network) *filev1beta1.PscConfig {
	if net.PscEndpointProject == "" && net.PscRequestedIPAddress == "" {
		return nil
	}
	return &filev1beta1.PscConfig{
		EndpointProject:    net.PscEndpointProject,
		RequestedIpAddress: net.PscRequestedIPAddress,
	}
}

func extractPscEndpointProject(networkConfig *filev1beta1.NetworkConfig) string {
	if networkConfig == nil || networkConfig.PscConfig == nil {
		return ""
	}
	return networkConfig.PscConfig.EndpointProject
}

func extractPscRequestedIPAddress(networkConfig *filev1beta1.NetworkConfig) string {
	if networkConfig == nil || networkConfig.PscConfig == nil {
		return ""
	}
	return networkConfig.PscConfig.RequestedIpAddress
}

const (
	betaBasePath = "v1beta1"
	// maxVolumePoolResponseBytes caps Volume Pool response and error bodies
	// read into memory so a malformed or oversized response cannot exhaust memory.
	maxVolumePoolResponseBytes = 10 << 20 // 10 MiB
)

type limitedReadCloser struct {
	io.Reader
	io.Closer
}

// strictMaxBytesReadCloser wraps an HTTP 2xx response body and returns an
// explicit error as soon as the body exceeds maxBytes, even if the prefix up to
// maxBytes would otherwise parse as valid JSON (for example, trailing
// whitespace padding).
type strictMaxBytesReadCloser struct {
	body      io.ReadCloser
	maxBytes  int64
	remaining int64
	exceeded  bool
}

func (r *strictMaxBytesReadCloser) Read(p []byte) (int, error) {
	if r.exceeded {
		return 0, fmt.Errorf("response body exceeds %d byte limit", r.maxBytes)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.remaining == 0 {
		var extra [1]byte
		n, err := r.body.Read(extra[:])
		if n > 0 {
			r.exceeded = true
			return 0, fmt.Errorf("response body exceeds %d byte limit", r.maxBytes)
		}
		return 0, err
	}
	if int64(len(p))-1 > r.remaining {
		p = p[:r.remaining+1]
	}
	n, err := r.body.Read(p)
	if int64(n) > r.remaining {
		r.exceeded = true
		allowed := int(r.remaining)
		r.remaining = 0
		return allowed, fmt.Errorf("response body exceeds %d byte limit", r.maxBytes)
	}
	r.remaining -= int64(n)
	return n, err
}

func (r *strictMaxBytesReadCloser) Close() error {
	return r.body.Close()
}

type maxBytesResponseTransport struct {
	base     http.RoundTripper
	maxBytes int64
}

func (t *maxBytesResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil || t.maxBytes <= 0 {
		return resp, err
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		resp.Body = &strictMaxBytesReadCloser{
			body:      resp.Body,
			maxBytes:  t.maxBytes,
			remaining: t.maxBytes,
			exceeded:  resp.ContentLength > t.maxBytes,
		}
	} else {
		resp.Body = &limitedReadCloser{
			Reader: io.LimitReader(resp.Body, t.maxBytes),
			Closer: resp.Body,
		}
	}
	return resp, nil
}

// limitResponseBodyClient returns a shallow copy of client whose Transport
// bounds every HTTP response body to maxBytes: 2xx responses exceeding maxBytes
// fail with an explicit error, and non-2xx error bodies are truncated at
// maxBytes so googleapi.CheckResponse can still build a *googleapi.Error.
func limitResponseBodyClient(client *http.Client, maxBytes int64) *http.Client {
	var clone http.Client
	if client != nil {
		clone = *client
	}
	clone.Transport = &maxBytesResponseTransport{
		base:     clone.Transport,
		maxBytes: maxBytes,
	}
	return &clone
}

// validateVolumePoolResourceName validates each segment of a resource name,
// such as projects/{project}/locations/{location}/volumePools/{pool}, rejecting
// empty segments, "." / ".." traversal segments, and ASCII control characters
// (0x00-0x1F, 0x7F) before passing it to the generated client.
func validateVolumePoolResourceName(name string) error {
	if name == "" {
		return fmt.Errorf("invalid resource name %q: must not be empty", name)
	}
	segments := strings.Split(name, "/")
	for _, s := range segments {
		if s == "" || s == "." || s == ".." {
			return fmt.Errorf("invalid resource name %q: invalid path segment %q", name, s)
		}
		for j := 0; j < len(s); j++ {
			if s[j] < 0x20 || s[j] == 0x7f {
				return fmt.Errorf("invalid resource name %q: segment contains control character", name)
			}
		}
	}
	return nil
}

// CreateVolumePoolVolume creates the volume volumeID in the volume pool
// parentPool, with a quota of quotaMib MiB. If quotaMib is 0, no quota is sent,
// and the volume gets the volume pool's default volume quota.
func (manager *gcfsServiceManager) CreateVolumePoolVolume(ctx context.Context, parentPool string, volumeID string, quotaMib int64) (*PoolVolume, error) {
	if err := validateVolumePoolResourceName(parentPool); err != nil {
		return nil, err
	}

	// We purposefully populate the Description field to bypass a Google API Gateway
	// REST-to-gRPC transcoding bug. The backend CreateVolumeRequest protobuf marks
	// the `Volume` field as REQUIRED. If we send an empty Go struct `&filev1beta1.Volume{}`,
	// the JSON marshaler emits `{}`. The GCP API Gateway drops empty JSON brackets
	// entirely, leading to a gRPC `nil` pointer for the Volume, which triggers:
	// "INVALID_ARGUMENT: missing volume specification".
	// Providing this description guarantees the gRPC `Volume` object is instantiated,
	// also when no quota is sent.
	reqBody := &filev1beta1.Volume{
		Description: "Provisioned by GCP Filestore CSI driver",
		QuotaMib:    quotaMib,
	}

	vol, err := manager.volumePoolsVolumesService.Create(parentPool, reqBody).VolumeId(volumeID).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	if vol == nil {
		return nil, fmt.Errorf("CreateVolume: nil response body")
	}
	if vol.ServerResponse.HTTPStatusCode != http.StatusOK && vol.ServerResponse.HTTPStatusCode != http.StatusCreated {
		return nil, fmt.Errorf("CreateVolume: unexpected HTTP status %d", vol.ServerResponse.HTTPStatusCode)
	}
	// The volume is returned whatever its state; the caller checks that it
	// can be mounted.
	return poolVolumeFromAPI(vol), nil
}

// GetVolumePoolVolume gets the Volume Pool volume with the given resource name,
// projects/{project}/locations/{location}/volumePools/{pool}/volumes/{volume},
// whatever its state.
func (manager *gcfsServiceManager) GetVolumePoolVolume(ctx context.Context, name string) (*PoolVolume, error) {
	if err := validateVolumePoolResourceName(name); err != nil {
		return nil, err
	}
	vol, err := manager.volumePoolsVolumesService.Get(name).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	if vol == nil {
		return nil, fmt.Errorf("GetVolume: nil response body")
	}
	if vol.ServerResponse.HTTPStatusCode != http.StatusOK {
		return nil, fmt.Errorf("GetVolume: unexpected HTTP status %d", vol.ServerResponse.HTTPStatusCode)
	}
	return poolVolumeFromAPI(vol), nil
}

// DeleteVolumePoolVolume deletes the Volume Pool volume with the given resource
// name. Like the other delete calls, it returns every status other than 200 and
// 204 as an error, including 404; the caller decides whether a missing volume
// counts as deleted. HTTP 200 responses must carry a JSON "{}" body for the
// generated client's Empty response decoder, whereas HTTP 204 returns no body.
func (manager *gcfsServiceManager) DeleteVolumePoolVolume(ctx context.Context, name string) error {
	if err := validateVolumePoolResourceName(name); err != nil {
		return err
	}
	resp, err := manager.volumePoolsVolumesService.Delete(name).Context(ctx).Do()
	if err != nil {
		return err
	}
	if resp == nil {
		return fmt.Errorf("DeleteVolume: nil response body")
	}
	if resp.ServerResponse.HTTPStatusCode != http.StatusOK && resp.ServerResponse.HTTPStatusCode != http.StatusNoContent {
		return fmt.Errorf("DeleteVolume: unexpected HTTP status %d", resp.ServerResponse.HTTPStatusCode)
	}
	return nil
}

// VolumePoolNfsExportOptions is one IP ACL rule of a volume pool volume: the
// NFS export options for the clients in IpRanges. It mirrors every field of the
// API's NfsExportOptions, even those that publishing never sets, such as the
// anon IDs and the network: an update replaces the whole list of rules, so the
// rules that publishing keeps, such as those set by hand, must be written back
// exactly as they were read.
type VolumePoolNfsExportOptions struct {
	IpRanges        []string `json:"ipRanges,omitempty"`
	AccessMode      string   `json:"accessMode,omitempty"`
	SquashMode      string   `json:"squashMode,omitempty"`
	AnonUid         int64    `json:"anonUid,omitempty,string"`
	AnonGid         int64    `json:"anonGid,omitempty,string"`
	SecurityFlavors []string `json:"securityFlavors,omitempty"`
	Network         string   `json:"network,omitempty"`
}

// Values of VolumePoolNfsExportOptions.AccessMode, SquashMode and
// SecurityFlavors.
const (
	VolumePoolAccessModeUnspecified = "ACCESS_MODE_UNSPECIFIED"
	VolumePoolAccessModeReadWrite   = "READ_WRITE"
	VolumePoolAccessModeReadOnly    = "READ_ONLY"
	VolumePoolSquashModeUnspecified = "SQUASH_MODE_UNSPECIFIED"
	VolumePoolSquashModeNoRoot      = "NO_ROOT_SQUASH"
	VolumePoolSquashModeRoot        = "ROOT_SQUASH"
	VolumePoolSecurityFlavorAuthSys = "AUTH_SYS"
	// MaxVolumePoolIpAclEntries is the maximum number of NfsExportOptions
	// entries accepted in a single Volume Pool volume's IP ACLs.
	MaxVolumePoolIpAclEntries = 10
	// MaxVolumePoolIpAclRanges is the maximum number of IP ranges accepted in
	// a single Volume Pool volume's IP ACLs.
	MaxVolumePoolIpAclRanges = 64
)

// UpdateVolumePoolVolumeIpAcls replaces the IP ACLs of the volume pool volume
// name with acls and returns the updated volume. An empty acls revokes all
// client access to the volume. The call is synchronous: when it returns, the
// volume's share exports to exactly the clients in acls.
//
// Like the other Volume Pool calls, it returns an error response as the
// googleapi error that googleapi.CheckResponse builds, so that the caller can
// classify it with IsHTTPNotFoundErr, IsAbortedErr and IsFailedPreconditionErr.
func (manager *gcfsServiceManager) UpdateVolumePoolVolumeIpAcls(ctx context.Context, name string, acls []VolumePoolNfsExportOptions) (*PoolVolume, error) {
	if err := validateVolumePoolResourceName(name); err != nil {
		return nil, err
	}
	reqBody := &filev1beta1.Volume{
		Name:            name,
		IpAcls:          nfsExportOptionsToAPI(acls),
		ForceSendFields: []string{"Name", "IpAcls"},
	}
	vol, err := manager.volumePoolsVolumesService.Patch(name, reqBody).UpdateMask("ipAcls").Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	if vol == nil {
		return nil, fmt.Errorf("UpdateVolume: nil response body")
	}
	if vol.ServerResponse.HTTPStatusCode != http.StatusOK {
		return nil, fmt.Errorf("UpdateVolume: unexpected HTTP status %d", vol.ServerResponse.HTTPStatusCode)
	}
	return poolVolumeFromAPI(vol), nil
}

// UpdateVolumePoolVolumeState sets the state of the volume pool volume name to
// state and its IP ACLs to acls, in one synchronous call, and returns the
// updated volume:
//   - HOT, from WARM: the volume's share exports to the clients in acls. The
//     API changes the IP ACLs of a WARM volume only together with its state.
//   - WARM, from HOT: acls must be empty. The API revokes the share's IP ACLs
//     and moves the volume to WARM so it can be automatically frozen after the
//     pool's auto_freeze_delay.
//
// Like the other Volume Pool calls, it returns an error response as the
// googleapi error that googleapi.CheckResponse builds.
func (manager *gcfsServiceManager) UpdateVolumePoolVolumeState(ctx context.Context, name, state string, acls []VolumePoolNfsExportOptions) (*PoolVolume, error) {
	if err := validateVolumePoolResourceName(name); err != nil {
		return nil, err
	}
	reqBody := &filev1beta1.Volume{
		Name:            name,
		State:           state,
		IpAcls:          nfsExportOptionsToAPI(acls),
		ForceSendFields: []string{"Name", "State", "IpAcls"},
	}
	vol, err := manager.volumePoolsVolumesService.Patch(name, reqBody).UpdateMask("state,ipAcls").Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	if vol == nil {
		return nil, fmt.Errorf("UpdateVolume: nil response body")
	}
	if vol.ServerResponse.HTTPStatusCode != http.StatusOK {
		return nil, fmt.Errorf("UpdateVolume: unexpected HTTP status %d", vol.ServerResponse.HTTPStatusCode)
	}
	return poolVolumeFromAPI(vol), nil
}

// UnfreezeVolumePoolVolume unfreezes the COLD volume pool volume name, waits for
// the unfreeze to end, and returns the volume as GetVolumePoolVolume returns it
// then.
//
// The API restores the volume onto a free share of its volume pool, so its
// mount point usually changes, and the share exports to the clients in acls.
// Without IP ACLs, the API is expected to give the volume the IP ACLs of that
// share, which can allow every private IP range, so empty acls return a gRPC
// InvalidArgument status error before any request. No quota is sent, so the
// volume keeps its quota.
//
// An error response of the API to the request, such as HTTP 400
// FAILED_PRECONDITION for a volume that isn't COLD or that another operation
// holds, is returned as a *googleapi.Error. A request that fails in transport
// returns the HTTP client's error: the API may then have started the unfreeze,
// and only its response was lost.
func (manager *gcfsServiceManager) UnfreezeVolumePoolVolume(ctx context.Context, name string, acls []VolumePoolNfsExportOptions) (*PoolVolume, error) {
	if err := checkVolumePoolUnfreezeIpAcls(name, acls); err != nil {
		return nil, err
	}
	opts := manager.resolveVolumePoolPollOpts()
	startCtx, startCancel := context.WithTimeout(ctx, opts.requestTimeout)
	op, err := manager.startVolumePoolUnfreeze(startCtx, name, acls)
	startCancel()
	if err != nil {
		return nil, err
	}
	klog.V(4).Infof("Waiting for operation %s to unfreeze Volume Pool volume %q", op.Name, name)
	if err := manager.waitForVolumePoolOp(ctx, op); err != nil {
		return nil, err
	}
	getCtx, getCancel := context.WithTimeout(ctx, opts.requestTimeout)
	defer getCancel()
	return manager.GetVolumePoolVolume(getCtx, name)
}

// startVolumePoolUnfreeze issues the POST :unfreeze request, decodes the
// operation response, and validates the returned operation name.
func (manager *gcfsServiceManager) startVolumePoolUnfreeze(ctx context.Context, name string, ipAcls []VolumePoolNfsExportOptions) (*filev1beta1.Operation, error) {
	if err := validateVolumePoolResourceName(name); err != nil {
		return nil, err
	}
	reqBody := &filev1beta1.UnfreezeVolumeRequest{
		IpAcls: nfsExportOptionsToAPI(ipAcls),
		// A new ID for every call: the API returns the original operation
		// when an ID is reused, even if that operation failed.
		RequestId:       uuid.New().String(),
		ForceSendFields: []string{"IpAcls", "RequestId"},
	}
	op, err := manager.volumePoolsVolumesService.Unfreeze(name, reqBody).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	if op == nil {
		return nil, fmt.Errorf("UnfreezeVolume: nil response body")
	}
	if op.ServerResponse.HTTPStatusCode != http.StatusOK {
		return nil, fmt.Errorf("UnfreezeVolume: unexpected HTTP status %d", op.ServerResponse.HTTPStatusCode)
	}
	if err := validateVolumePoolOperationName(name, op.Name); err != nil {
		return nil, err
	}
	return op, nil
}

var (
	volumePoolOpNameRE     = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/operations/([^/]+)$`)
	numericProjectNumberRE = regexp.MustCompile(`^[0-9]+$`)
)

// validateVolumePoolOperationName validates that opName returned by a Volume
// Pool unfreeze matches projects/{project}/locations/{location}/operations/{op}
// for the same location and project (allowing GCP's numeric project number when
// the volume name uses a non-numeric project ID, or vice versa), without ".",
// "..", "?", "#", "\", "%", whitespace, or ASCII control characters before
// passing it to operationsService.Get.
func validateVolumePoolOperationName(volumeName, opName string) error {
	if opName == "" {
		return fmt.Errorf("UnfreezeVolume response for volume %q has no operation name", volumeName)
	}
	volParts := strings.Split(volumeName, "/")
	if len(volParts) != 8 || volParts[0] != "projects" || volParts[2] != "locations" || volParts[4] != "volumePools" || volParts[6] != "volumes" {
		return fmt.Errorf("invalid Volume Pool volume resource name %q", volumeName)
	}
	wantProject, wantLocation := volParts[1], volParts[3]

	m := volumePoolOpNameRE.FindStringSubmatch(opName)
	if m == nil {
		return fmt.Errorf("invalid UnfreezeVolume operation name %q for volume %q", opName, volumeName)
	}
	opProject, opLocation, opID := m[1], m[2], m[3]
	for _, seg := range []string{opProject, opLocation, opID} {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "?#\\%") {
			return fmt.Errorf("invalid UnfreezeVolume operation name %q for volume %q: invalid segment %q", opName, volumeName, seg)
		}
		for i := 0; i < len(seg); i++ {
			if seg[i] <= 0x20 || seg[i] == 0x7f {
				return fmt.Errorf("invalid UnfreezeVolume operation name %q for volume %q: segment contains control or space character", opName, volumeName)
			}
		}
	}
	if opLocation != wantLocation {
		return fmt.Errorf("UnfreezeVolume operation %q location %q does not match volume %q location %q", opName, opLocation, volumeName, wantLocation)
	}
	projectMatches := opProject == wantProject || (numericProjectNumberRE.MatchString(wantProject) != numericProjectNumberRE.MatchString(opProject))
	if !projectMatches {
		return fmt.Errorf("UnfreezeVolume operation %q project %q does not match volume %q project %q", opName, opProject, volumeName, wantProject)
	}
	return nil
}

// checkVolumePoolUnfreezeIpAcls returns a gRPC InvalidArgument status error if
// acls, the IP ACLs to unfreeze the volume pool volume name with, are empty:
// the API is then expected to give the volume the IP ACLs of the share that it
// restores the volume onto, which can allow every private IP range.
func checkVolumePoolUnfreezeIpAcls(name string, acls []VolumePoolNfsExportOptions) error {
	if len(acls) == 0 {
		return status.Errorf(codes.InvalidArgument, "refusing to unfreeze volume %q without IP ACLs: it is expected to get the IP ACLs of the share that it is restored onto", name)
	}
	return nil
}

const (
	// volumePoolOpPollInterval is how often the file service polls a Volume
	// Pool operation unless withVolumePoolPollOpts sets another interval.
	volumePoolOpPollInterval = 5 * time.Second
	// volumePoolOpTimeout is how long the file service waits for a Volume
	// Pool operation, such as an unfreeze, to end unless withVolumePoolPollOpts
	// sets another timeout.
	volumePoolOpTimeout = 5 * time.Minute
	// volumePoolOpRequestTimeout bounds each individual HTTP request in a
	// Volume Pool unfreeze (POST :unfreeze, each operation poll, and the final
	// GetVolume) so a single hung TCP connection cannot hang the call.
	volumePoolOpRequestTimeout = 30 * time.Second
)

// resolveVolumePoolPollOpts returns how often, and for how long, the manager
// polls Volume Pool operations, and the per-request HTTP timeout:
// volumePoolPoll, with defaults in place of non-positive values.
func (manager *gcfsServiceManager) resolveVolumePoolPollOpts() volumePoolPollOpts {
	opts := manager.volumePoolPoll
	if opts.interval <= 0 {
		opts.interval = volumePoolOpPollInterval
	}
	if opts.timeout <= 0 {
		opts.timeout = volumePoolOpTimeout
	}
	if opts.requestTimeout <= 0 {
		opts.requestTimeout = volumePoolOpRequestTimeout
	}
	return opts
}

// waitForVolumePoolOp waits until the Volume Pool operation op ends. It polls
// the operation directly with wait.PollUntilContextTimeout, bounding each
// individual poll HTTP request with opts.requestTimeout, so that transient
// poll errors (per-poll timeouts and isTransientVolumePoolPollError) are
// retried cleanly until the wait times out, while keeping the canonical
// operation error codes from isVolumePoolOpDone and mapping a poll's HTTP 404
// to Aborted. It returns:
//   - nil once the operation succeeded;
//   - for a failed operation, a gRPC status error with the operation's
//     canonical code, message and error details;
//   - for an operation still running when the wait or ctx's deadline times out,
//     or whose polls still fail then, a gRPC DeadlineExceeded status error that
//     names op.Name and any last transient poll error;
//   - if ctx was canceled when the wait stops, a gRPC Canceled status error,
//     whatever the last poll returned, unless it found the operation succeeded;
//   - for a poll that gets HTTP 404, a gRPC Aborted status error: the
//     operation's outcome is unknown, and the *googleapi.Error would become
//     NotFound, which tells a CO that the volume doesn't exist;
//   - for another poll error that can't clear by itself, the error
//     unchanged, such as the *googleapi.Error of an HTTP 400, 401 or 403
//     answer.
//
// TODO: Unify isVolumePoolOpDone with isOpDone, so that every operation wait
// keeps the operation's canonical code.
func (manager *gcfsServiceManager) waitForVolumePoolOp(ctx context.Context, op *filev1beta1.Operation) error {
	if op == nil {
		return fmt.Errorf("cannot wait for nil operation")
	}
	if done, err := isVolumePoolOpDone(op); done || err != nil {
		return err
	}
	opts := manager.resolveVolumePoolPollOpts()
	var lastPollErr error
	err := wait.PollUntilContextTimeout(ctx, opts.interval, opts.timeout, false, func(pollCtx context.Context) (bool, error) {
		reqCtx, reqCancel := context.WithTimeout(pollCtx, opts.requestTimeout)
		pollOp, pollErr := manager.volumePoolsOperationsService.Get(op.Name).Context(reqCtx).Do()
		reqTimedOut := reqCtx.Err() == context.DeadlineExceeded && pollCtx.Err() == nil
		reqCancel()
		if pollErr == nil && pollOp == nil {
			pollErr = fmt.Errorf("GetOperation %s: nil response body", op.Name)
		}
		if pollErr != nil {
			if pollCtx.Err() == nil && (reqTimedOut || isTransientVolumePoolPollError(pollErr)) {
				lastPollErr = pollErr
				klog.Warningf("Polling operation %s failed, polling it again: %v", op.Name, pollErr)
				return false, nil
			}
			if pollCtx.Err() != nil && isTransientVolumePoolPollError(pollErr) {
				if !errors.Is(pollErr, pollCtx.Err()) {
					lastPollErr = pollErr
				}
				return false, pollCtx.Err()
			}
			return false, pollErr
		}
		lastPollErr = nil
		return isVolumePoolOpDone(pollOp)
	})
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		// Whatever the last poll returned, except success.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if lastPollErr != nil {
				return status.Errorf(codes.DeadlineExceeded, "timed out waiting for operation %s, whose last poll failed: %v", op.Name, lastPollErr)
			}
			return status.Errorf(codes.DeadlineExceeded, "timed out waiting for operation %s", op.Name)
		}
		return status.FromContextError(ctx.Err()).Err()
	case IsHTTPNotFoundErr(err):
		return status.Errorf(codes.Aborted, "operation %s was not found while waiting for it (%v); its outcome is unknown, retry", op.Name, err)
	case errors.Is(err, context.DeadlineExceeded):
		if lastPollErr != nil {
			return status.Errorf(codes.DeadlineExceeded, "timed out after %v waiting for operation %s, whose last poll failed: %v", opts.timeout, op.Name, lastPollErr)
		}
		return status.Errorf(codes.DeadlineExceeded, "timed out after %v waiting for operation %s", opts.timeout, op.Name)
	}
	return err
}

// isTransientVolumePoolPollError reports whether err, the error of a poll of a
// Volume Pool operation, can clear by itself, so that the wait polls the
// operation again, an interval later, until its deadline. Only these errors
// end the wait:
//   - an HTTP 4xx answer other than 408, 429 and 409 ABORTED, such as 400, 401,
//     403 or 404;
//   - a gRPC status error: a failed operation (isVolumePoolOpDone);
//   - an error that wraps context.Canceled, so that a cancel keeps its code;
//   - context.DeadlineExceeded outside a *url.Error: the wait's deadline or
//     ctx's, since gensupport returns the bare context error for a request
//     whose context has ended (per-poll requestTimeout expiry is handled
//     explicitly by waitForVolumePoolOp).
//
// Every other poll error is transient: an HTTP 5xx, 408, 429 or 409 ABORTED
// answer; any error that http.Client.Do returns as a *url.Error, such as a
// connection reset, a dial or DNS timeout, which matches
// context.DeadlineExceeded, or a failure of the client's RoundTripper to fetch
// a token; and an answer whose body fails while gensupport.DecodeResponseBytes
// reads or decodes it, such as an HTTP/2 stream reset or GOAWAY, a connection
// reset, the io.ErrUnexpectedEOF of the HTTP client's read of a body cut short,
// or JSON that can't be decoded.
func isTransientVolumePoolPollError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var googleErr *googleapi.Error
	if errors.As(err, &googleErr) {
		isClientErr := googleErr.Code >= http.StatusBadRequest && googleErr.Code < http.StatusInternalServerError
		return !isClientErr || googleErr.Code == http.StatusRequestTimeout || googleErr.Code == http.StatusTooManyRequests || IsAbortedErr(err)
	}
	if _, ok := status.FromError(err); ok {
		return false
	}
	var urlErr *url.Error
	return !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &urlErr)
}

// isVolumePoolOpDone reports whether the Volume Pool operation op is done. A
// failed operation is done, with a gRPC status error that has the operation's
// canonical code (clamped to codes.Unknown if out of the valid 1..16 range),
// its message, and its error details as JSON, such as the violations of a
// google.rpc.PreconditionFailure.
func isVolumePoolOpDone(op *filev1beta1.Operation) (bool, error) {
	if op == nil {
		return false, nil
	}
	if op.Error == nil {
		return op.Done, nil
	}
	code := codes.Unknown
	if op.Error.Code > 0 && op.Error.Code <= int64(codes.Unauthenticated) {
		code = codes.Code(op.Error.Code)
	}
	msg := fmt.Sprintf("operation %s failed: %s", op.Name, op.Error.Message)
	if len(op.Error.Details) > 0 {
		if details, err := json.Marshal(op.Error.Details); err == nil {
			msg += "; details: " + string(details)
		}
	}
	return true, status.Error(code, msg)
}

// Raw v1beta1 REST helpers for manual PSC endpoints. These fields (serviceAttachmentUri,
// pscEndpointCreationMode, userCreatedPscEndpoints) are not in the generated Go client yet,
// so the calls use raw REST; remove once the generated client supports them.

const PscEndpointCreationModeUserCreated = "USER_CREATED"

type UserCreatedPscEndpoint struct {
	ConnectionID string `json:"connectionId"`
	IPAddress    string `json:"ipAddress"`
}

type PscInstanceInfo struct {
	ServiceAttachmentURI    string
	Network                 string
	PscEndpointCreationMode string
	UserCreatedPscEndpoints []UserCreatedPscEndpoint
}

type rawPscNetworkCfg struct {
	Network                 string                   `json:"network,omitempty"`
	Modes                   []string                 `json:"modes,omitempty"`
	ConnectMode             string                   `json:"connectMode,omitempty"`
	PscEndpointCreationMode string                   `json:"pscEndpointCreationMode,omitempty"`
	UserCreatedPscEndpoints []UserCreatedPscEndpoint `json:"userCreatedPscEndpoints,omitempty"`
}

func (manager *gcfsServiceManager) executeRESTRequest(ctx context.Context, method, endpointURI string, reqBody interface{}) (*http.Response, error) {
	basePath := manager.fileService.BasePath
	if !strings.HasSuffix(basePath, "/") {
		basePath += "/"
	}
	reqURL := fmt.Sprintf("%s%s/%s", basePath, betaBasePath, endpointURI)

	if reqBody != nil {
		jsonBytes, err := json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal request body: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, method, reqURL, bytes.NewBuffer(jsonBytes))
		if err != nil {
			return nil, fmt.Errorf("failed to create http request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		return manager.httpClient.Do(req)
	}

	req, err := http.NewRequestWithContext(ctx, method, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create http request: %w", err)
	}
	return manager.httpClient.Do(req)
}

// escapeResourceName validates and escapes each segment of a resource name for
// use as a URL path, rejecting empty segments, "." / ".." traversal segments,
// and ASCII control characters (0x00-0x1F, 0x7F).
func escapeResourceName(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("invalid resource name %q: must not be empty", name)
	}
	segments := strings.Split(name, "/")
	for i, s := range segments {
		if s == "" || s == "." || s == ".." {
			return "", fmt.Errorf("invalid resource name %q: invalid path segment %q", name, s)
		}
		for j := 0; j < len(s); j++ {
			if s[j] < 0x20 || s[j] == 0x7f {
				return "", fmt.Errorf("invalid resource name %q: segment contains control character", name)
			}
		}
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/"), nil
}

// restResponseError returns the error for an unexpected raw REST HTTP response.
// googleapi.CheckResponse returns nil for every 2xx status, so unexpected 2xx
// statuses get an explicit error. The error body read is bounded by
// maxVolumePoolResponseBytes.
func restResponseError(resp *http.Response, call string) error {
	limited := *resp
	if resp.Body != nil {
		limited.Body = io.NopCloser(io.LimitReader(resp.Body, maxVolumePoolResponseBytes))
	}
	if err := googleapi.CheckResponse(&limited); err != nil {
		return err
	}
	return fmt.Errorf("%s: unexpected HTTP status %d", call, resp.StatusCode)
}

func (manager *gcfsServiceManager) GetPscServiceAttachment(ctx context.Context, obj *ServiceInstance) (*PscInstanceInfo, error) {
	if obj == nil {
		return nil, fmt.Errorf("nil instance")
	}
	uri := instanceURI(obj.Project, obj.Location, obj.Name)
	escapedURI, err := escapeResourceName(uri)
	if err != nil {
		return nil, err
	}
	resp, err := manager.executeRESTRequest(ctx, http.MethodGet, escapedURI, nil)
	if err != nil {
		return nil, wrapPscRESTError(err, fmt.Sprintf("getting PSC service attachment for %s", uri))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, wrapPscRESTError(restResponseError(resp, "GetPscServiceAttachment"), fmt.Sprintf("getting PSC service attachment for %s", uri))
	}

	var raw struct {
		ServiceAttachmentURI string             `json:"serviceAttachmentUri,omitempty"`
		Networks             []rawPscNetworkCfg `json:"networks,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxVolumePoolResponseBytes)).Decode(&raw); err != nil {
		return nil, wrapPscRESTError(err, fmt.Sprintf("decoding Filestore instance %s", uri))
	}
	info := &PscInstanceInfo{ServiceAttachmentURI: raw.ServiceAttachmentURI}
	if len(raw.Networks) > 0 {
		n := raw.Networks[0]
		info.Network = n.Network
		info.PscEndpointCreationMode = n.PscEndpointCreationMode
		info.UserCreatedPscEndpoints = append([]UserCreatedPscEndpoint(nil), n.UserCreatedPscEndpoints...)
	}
	return info, nil
}

func (manager *gcfsServiceManager) RegisterPscEndpoint(ctx context.Context, obj *ServiceInstance, network, connectionID, ipAddress string) error {
	if obj == nil {
		return fmt.Errorf("nil instance")
	}
	uri := instanceURI(obj.Project, obj.Location, obj.Name)
	escapedURI, err := escapeResourceName(uri)
	if err != nil {
		return err
	}
	patchReq := struct {
		Networks   []rawPscNetworkCfg             `json:"networks"`
		FileShares []*filev1beta1.FileShareConfig `json:"fileShares,omitempty"`
	}{
		Networks: []rawPscNetworkCfg{{
			Network:                 network,
			Modes:                   []string{"MODE_IPV4"},
			ConnectMode:             "PRIVATE_SERVICE_CONNECT",
			PscEndpointCreationMode: PscEndpointCreationModeUserCreated,
			UserCreatedPscEndpoints: []UserCreatedPscEndpoint{{ConnectionID: connectionID, IPAddress: ipAddress}},
		}},
	}
	updateMask := "networks"
	if len(obj.NfsExportOptions) > 0 {
		patchReq.FileShares = []*filev1beta1.FileShareConfig{{
			Name: obj.Volume.Name, CapacityGb: util.RoundBytesToGb(obj.Volume.SizeBytes),
			NfsExportOptions: extractNfsShareExportOptions(obj.NfsExportOptions, network),
		}}
		updateMask = "networks,fileShares"
	}

	endpointURI := fmt.Sprintf("%s?updateMask=%s", escapedURI, url.QueryEscape(updateMask))
	klog.V(4).Infof("Registering PSC endpoint for instance %s (network=%q, connectionId=%q, ip=%q, updateMask=%q)", uri, network, connectionID, ipAddress, updateMask)
	resp, err := manager.executeRESTRequest(ctx, http.MethodPatch, endpointURI, patchReq)
	if err != nil {
		return wrapPscRESTError(err, fmt.Sprintf("registering PSC endpoint for %s", uri))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		apiErr := restResponseError(resp, "RegisterPscEndpoint")
		if isUnknownPscFieldError(apiErr) {
			return common.NewTemporaryError(codes.FailedPrecondition, fmt.Errorf("Filestore manual PSC fields were rejected by API (project %s may be missing visibility label): %w", obj.Project, apiErr))
		}
		return wrapPscRESTError(apiErr, fmt.Sprintf("registering PSC endpoint for %s", uri))
	}

	var op filev1beta1.Operation
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxVolumePoolResponseBytes)).Decode(&op); err != nil {
		return wrapPscRESTError(err, fmt.Sprintf("decoding RegisterPscEndpoint operation response for %s", uri))
	}
	if op.Done {
		_, err := isOpDone(&op)
		return wrapPscRESTError(err, fmt.Sprintf("registering PSC endpoint operation for %s", uri))
	}
	if op.Name == "" {
		return wrapPscRESTError(fmt.Errorf("RegisterPscEndpoint returned incomplete operation without name"), fmt.Sprintf("registering PSC endpoint for %s", uri))
	}
	return wrapPscRESTError(manager.waitForOp(ctx, &op), fmt.Sprintf("polling RegisterPscEndpoint operation for %s", uri))
}

func wrapPscRESTError(err error, msg string) error {
	if err == nil {
		return nil
	}
	var te *common.TemporaryError
	if errors.As(err, &te) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", msg, err)
	}
	if IsNotFoundErr(err) || IsHTTPNotFoundErr(err) {
		return fmt.Errorf("%s: %w", msg, err)
	}
	if IsFailedPreconditionErr(err) {
		return common.NewTemporaryError(codes.FailedPrecondition, fmt.Errorf("%s: %w", msg, err))
	}
	if opCode, ok := OperationErrorCode(err); ok {
		return common.NewTemporaryError(opCode, fmt.Errorf("%s: %w", msg, err))
	}
	var apiErr *googleapi.Error
	hasAPIErr := errors.As(err, &apiErr)
	if IsAlreadyExistsErr(err) || (hasAPIErr && apiErr.Code == http.StatusConflict) {
		return common.NewTemporaryError(codes.Aborted, fmt.Errorf("%s: %w", msg, err))
	}
	if hasAPIErr && apiErr.Code >= http.StatusBadRequest && apiErr.Code < http.StatusInternalServerError && apiErr.Code != http.StatusTooManyRequests && apiErr.Code != http.StatusRequestTimeout {
		return fmt.Errorf("%s: %w", msg, err)
	}
	return common.NewTemporaryError(codes.Unavailable, fmt.Errorf("%s: %w", msg, err))
}

func isUnknownPscFieldError(err error) bool {
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) || apiErr.Code != http.StatusBadRequest {
		return false
	}
	msg := apiErr.Body + " " + apiErr.Message
	return strings.Contains(msg, "pscEndpointCreationMode") || strings.Contains(msg, "userCreatedPscEndpoints") || strings.Contains(msg, "Unknown name")
}
