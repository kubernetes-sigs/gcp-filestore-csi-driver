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
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"sync"

	"github.com/google/uuid"
	filev1beta1 "google.golang.org/api/file/v1beta1"
	filev1beta1multishare "google.golang.org/api/file/v1beta1"
	"google.golang.org/api/googleapi"
	"google.golang.org/genproto/googleapis/rpc/code"
	"google.golang.org/grpc/codes"
)

const (
	defaultProject    = "test-project"
	defaultZone       = "us-central1-c"
	defaultRegion     = "us-central1"
	defaultTier       = "BASIC_HDD"
	defaultCapacityGb = 1024
	defaultNetwork    = "default"
	// defaultVolumePoolQuotaMib is the quota that the fake gives a volume pool
	// volume created without a quota, like the API's default volume quota.
	defaultVolumePoolQuotaMib = 1024
)

type fakeServiceManager struct {
	createdInstances          map[string]*ServiceInstance
	pscInfos                  map[string]*PscInstanceInfo
	backups                   map[string]*Backup
	createdMultishareInstance map[string]*MultishareInstance
	createdMultishares        map[string]*Share
	multishareops             []*filev1beta1multishare.Operation
	allocatedVolumes          map[string]*PoolVolume // key: volumeURI
	volumePoolMu              sync.Mutex             // guards allocatedVolumes, volumePoolShares and busyVolumePoolVolumes
	// volumePoolShares counts the shares that bindVolumePoolShare bound volumes
	// to, when they were unfrozen or made HOT.
	volumePoolShares int
	// busyVolumePoolVolumes holds the names of the volumes that another
	// operation holds; see FakeSetVolumePoolVolumeBusy.
	busyVolumePoolVolumes map[string]bool

	CreateInstanceErr      error
	RegisterPscEndpointErr error
	HasUpdateOp            bool
	DeleteInstanceLog      []string
}

var _ Service = &fakeServiceManager{}

func NewFakeService() (Service, error) {
	return &fakeServiceManager{
		createdInstances:          map[string]*ServiceInstance{},
		pscInfos:                  map[string]*PscInstanceInfo{},
		backups:                   map[string]*Backup{},
		createdMultishareInstance: make(map[string]*MultishareInstance),
		createdMultishares:        make(map[string]*Share),
		allocatedVolumes:          make(map[string]*PoolVolume),
	}, nil
}

func NewFakeServiceForMultishare(instances []*MultishareInstance, shares []*Share, ops []*filev1beta1multishare.Operation) (Service, error) {
	s := &fakeServiceManager{
		createdInstances:          map[string]*ServiceInstance{},
		backups:                   map[string]*Backup{},
		createdMultishareInstance: make(map[string]*MultishareInstance),
		createdMultishares:        make(map[string]*Share),
		multishareops:             make([]*filev1beta1multishare.Operation, 0),
		allocatedVolumes:          make(map[string]*PoolVolume),
	}

	for _, instance := range instances {
		s.createdMultishareInstance[instance.Name] = instance
	}
	for _, share := range shares {
		s.createdMultishares[share.Name] = share
	}
	s.multishareops = append(s.multishareops, ops...)
	return s, nil
}

func (manager *fakeServiceManager) CreateInstance(ctx context.Context, obj *ServiceInstance) (*ServiceInstance, error) {
	if manager.CreateInstanceErr != nil {
		return nil, manager.CreateInstanceErr
	}
	project := defaultProject
	location := defaultZone
	if obj.ManualPSC {
		if obj.Project != "" {
			project = obj.Project
		}
		if obj.Location != "" {
			location = obj.Location
		}
	}

	var net Network
	if !obj.ManualPSC {
		net = Network{
			Name:                  obj.Network.Name,
			Ip:                    "1.1.1.1",
			ReservedIpRange:       obj.Network.ReservedIpRange,
			ConnectMode:           obj.Network.ConnectMode,
			PscEndpointProject:    obj.Network.PscEndpointProject,
			PscRequestedIPAddress: obj.Network.PscRequestedIPAddress,
		}
	}

	var nfsExportOpts []*NfsExportOptions
	if !obj.ManualPSC {
		nfsExportOpts = obj.NfsExportOptions
	}

	instance := &ServiceInstance{
		Project:  project,
		Location: location,
		Name:     obj.Name,
		Tier:     obj.Tier,
		Volume: Volume{
			Name:      obj.Volume.Name,
			SizeBytes: obj.Volume.SizeBytes,
		},
		Network:          net,
		Labels:           obj.Labels,
		State:            "READY",
		BackupSource:     obj.BackupSource,
		NfsExportOptions: nfsExportOpts,
		Protocol:         obj.Protocol,
		ManualPSC:        obj.ManualPSC,
	}

	manager.createdInstances[obj.Name] = instance
	if obj.ManualPSC {
		if manager.pscInfos == nil {
			manager.pscInfos = make(map[string]*PscInstanceInfo)
		}
		region := defaultRegion
		if parts := strings.Split(location, "-"); len(parts) == 2 || (len(parts) >= 3 && len(parts[len(parts)-1]) > 0 && parts[len(parts)-1][len(parts[len(parts)-1])-1] >= '0' && parts[len(parts)-1][len(parts[len(parts)-1])-1] <= '9') {
			region = location
		} else if idx := strings.LastIndex(location, "-"); idx > 0 {
			region = location[:idx]
		}
		manager.pscInfos[obj.Name] = &PscInstanceInfo{
			ServiceAttachmentURI: fmt.Sprintf("projects/123456789/regions/%s/serviceAttachments/filestore-%s", region, obj.Name),
		}
	}
	return instance, nil
}

func (manager *fakeServiceManager) DeleteInstance(ctx context.Context, obj *ServiceInstance) error {
	delete(manager.createdInstances, obj.Name)
	delete(manager.pscInfos, obj.Name)
	manager.DeleteInstanceLog = append(manager.DeleteInstanceLog, obj.Name)
	return nil
}

func (manager *fakeServiceManager) GetInstance(ctx context.Context, obj *ServiceInstance) (*ServiceInstance, error) {
	instance, exists := manager.createdInstances[obj.Name]
	if exists {
		return instance, nil
	}
	return nil, &googleapi.Error{
		Errors: []googleapi.ErrorItem{
			{
				Reason: "notFound",
			},
		},
	}
}

func (manager *fakeServiceManager) ListInstances(ctx context.Context, obj *ServiceInstance) ([]*ServiceInstance, error) {
	instances := []*ServiceInstance{
		{
			Project:  defaultProject,
			Location: defaultZone,
			Name:     "test",
			Tier:     defaultTier,
			Network: Network{
				ReservedIpRange: "192.168.92.32/29",
				Name:            defaultNetwork,
			},
			State: "READY",
		},
		{
			Project:  defaultProject,
			Location: defaultZone,
			Name:     "test",
			Tier:     defaultTier,
			Network: Network{
				ReservedIpRange: "192.168.92.40/29",
				Name:            defaultNetwork,
			},
			State: "READY",
		},
	}
	return instances, nil
}

func (manager *fakeServiceManager) ResizeInstance(ctx context.Context, obj *ServiceInstance) (*ServiceInstance, error) {
	instance, ok := manager.createdInstances[obj.Name]
	if !ok {
		return nil, fmt.Errorf("Instance %v not found", obj.Name)
	}

	instance.Volume.SizeBytes = obj.Volume.SizeBytes
	manager.createdInstances[obj.Name] = instance
	return instance, nil
}

func (manager *fakeServiceManager) UpdateInstancePerformance(ctx context.Context, obj *ServiceInstance, perfConfig *PerformanceConfig) error {
	if perfConfig == nil {
		return fmt.Errorf("performance config cannot be nil")
	}
	if perfConfig.FixedIOPS <= 0 && perfConfig.IOPSPerTB <= 0 {
		return fmt.Errorf("performance config must have either FixedIOPS or IOPSPerTB set")
	}
	return nil
}

func (manager *fakeServiceManager) CreateBackup(ctx context.Context, backupInfo *BackupInfo) (*filev1beta1.Backup, error) {
	if backupInfo.SourceInstanceName == "" || backupInfo.SourceShare == "" || backupInfo.SourceVolumeId == "" || backupInfo.BackupURI == "" {
		return nil, fmt.Errorf("BackupInfo fields are not set %+v", backupInfo)
	}

	backupUri := backupInfo.BackupURI

	backupSource := backupInfo.BackupSource()
	if backup, ok := manager.backups[backupUri]; ok {
		if backup.SourceInstance != backupSource && backup.SourceShare != backupInfo.SourceShare {
			// TODO: format the right info
			return nil, fmt.Errorf("Mismatch in source for existing snapshot %v", backup)
		}
		return backup.Backup, nil
	}

	backupToCreate := &filev1beta1.Backup{
		Name:               backupUri,
		SourceFileShare:    backupInfo.SourceShare,
		SourceInstance:     backupSource,
		SourceInstanceTier: backupInfo.Tier,
		CreateTime:         "2020-10-02T15:01:23Z",
		State:              "READY",
		CapacityGb:         defaultCapacityGb,
		Labels:             backupInfo.Labels,
	}
	manager.backups[backupUri] = &Backup{
		Backup:         backupToCreate,
		SourceInstance: backupSource,
		SourceShare:    backupInfo.SourceShare,
	}
	return backupToCreate, nil
}

func (manager *fakeServiceManager) DeleteBackup(ctx context.Context, backupName string) error {
	delete(manager.backups, backupName)
	return nil
}

func (manager *fakeServiceManager) GetBackup(ctx context.Context, backupUri string) (*Backup, error) {
	backupInfo, ok := manager.backups[backupUri]
	if !ok || backupInfo.Backup == nil {
		return nil, notFoundError()
	}

	return backupInfo, nil
}

func (m *fakeServiceManager) HasOperations(ctx context.Context, obj *ServiceInstance, operationType string, done bool) (bool, error) {
	if operationType == "update" && !done && m.HasUpdateOp {
		return true, nil
	}
	return false, nil
}

func (manager *fakeServiceManager) GetPscServiceAttachment(ctx context.Context, obj *ServiceInstance) (*PscInstanceInfo, error) {
	if info, ok := manager.pscInfos[obj.Name]; ok {
		cp := *info
		cp.UserCreatedPscEndpoints = append([]UserCreatedPscEndpoint(nil), info.UserCreatedPscEndpoints...)
		return &cp, nil
	}
	if inst, ok := manager.createdInstances[obj.Name]; ok {
		return &PscInstanceInfo{Network: inst.Network.Name}, nil
	}
	return nil, notFoundError()
}

func (manager *fakeServiceManager) RegisterPscEndpoint(ctx context.Context, obj *ServiceInstance, network, connectionID, ipAddress string) error {
	if manager.RegisterPscEndpointErr != nil {
		return manager.RegisterPscEndpointErr
	}
	if manager.pscInfos == nil {
		manager.pscInfos = make(map[string]*PscInstanceInfo)
	}
	info, ok := manager.pscInfos[obj.Name]
	if !ok {
		info = &PscInstanceInfo{}
		manager.pscInfos[obj.Name] = info
	}
	info.Network = network
	info.PscEndpointCreationMode = PscEndpointCreationModeUserCreated
	info.UserCreatedPscEndpoints = []UserCreatedPscEndpoint{{ConnectionID: connectionID, IPAddress: ipAddress}}

	if inst, ok := manager.createdInstances[obj.Name]; ok {
		inst.Network.Name = network
		inst.Network.ConnectMode = "PRIVATE_SERVICE_CONNECT"
		inst.Network.Ip = ipAddress
		if len(obj.NfsExportOptions) > 0 {
			inst.NfsExportOptions = obj.NfsExportOptions
		}
	}
	return nil
}

// FakeSetPscInfo sets raw PSC instance metadata on the fake service for tests.
func (manager *fakeServiceManager) FakeSetPscInfo(name string, info *PscInstanceInfo) {
	if manager.pscInfos == nil {
		manager.pscInfos = make(map[string]*PscInstanceInfo)
	}
	manager.pscInfos[name] = info
}

// FakeSetInstance directly stores a ServiceInstance in the fake service for resume tests.
func (manager *fakeServiceManager) FakeSetInstance(inst *ServiceInstance) {
	if manager.createdInstances == nil {
		manager.createdInstances = make(map[string]*ServiceInstance)
	}
	manager.createdInstances[inst.Name] = inst
}

// FakeGetInstance returns the stored ServiceInstance if present, or nil.
func (manager *fakeServiceManager) FakeGetInstance(name string) *ServiceInstance {
	return manager.createdInstances[name]
}

// FakeService exposes test helpers implemented by fakeServiceManager.
type FakeService = fakeServiceManager

func notFoundError() *googleapi.Error {
	return &googleapi.Error{
		Errors: []googleapi.ErrorItem{
			{
				Reason: "notFound",
			},
		},
	}
}

type fakeBlockingServiceManager struct {
	*fakeServiceManager
	// 'OperationUnblocker' channel is used to block the execution of the respective function using it. This is done by sending a channel of empty struct over 'OperationUnblocker' channel, and wait until the tester gives a go-ahead to proceed further in the execution of the function.
	OperationUnblocker  chan chan struct{}
	MultishareUnblocker chan chan Signal
}

func NewFakeBlockingService(operationUnblocker chan chan struct{}) (Service, error) {
	return &fakeBlockingServiceManager{
		fakeServiceManager: &fakeServiceManager{
			createdInstances: map[string]*ServiceInstance{},
			backups:          map[string]*Backup{},
		},
		OperationUnblocker: operationUnblocker,
	}, nil
}

func (m *fakeBlockingServiceManager) CreateInstance(ctx context.Context, obj *ServiceInstance) (*ServiceInstance, error) {
	execute := make(chan struct{})
	m.OperationUnblocker <- execute
	<-execute
	return m.fakeServiceManager.CreateInstance(ctx, obj)
}

func (m *fakeBlockingServiceManager) DeleteInstance(ctx context.Context, obj *ServiceInstance) error {
	execute := make(chan struct{})
	m.OperationUnblocker <- execute
	<-execute
	return m.fakeServiceManager.DeleteInstance(ctx, obj)
}

func (m *fakeBlockingServiceManager) HasOperations(ctx context.Context, obj *ServiceInstance, operationType string, done bool) (bool, error) {
	return false, nil
}

// UpdateInstancePerformance is a no-op in fake blocking service for testing.
func (m *fakeBlockingServiceManager) UpdateInstancePerformance(ctx context.Context, obj *ServiceInstance, perfConfig *PerformanceConfig) error {
	execute := make(chan struct{})
	m.OperationUnblocker <- execute
	<-execute
	return m.fakeServiceManager.UpdateInstancePerformance(ctx, obj, perfConfig)
}

// Multishare fake functions defined here
func (manager *fakeServiceManager) GetMultishareInstance(ctx context.Context, obj *MultishareInstance) (*MultishareInstance, error) {
	instance, ok := manager.createdMultishareInstance[obj.Name]
	if !ok {
		return nil, &googleapi.Error{
			Code: int(code.Code_NOT_FOUND),
			Errors: []googleapi.ErrorItem{
				{
					Reason: "notFound",
				},
			},
		}
	}
	return instance, nil
}

func (manager *fakeServiceManager) ListMultishareInstances(ctx context.Context, filter *ListFilter) ([]*MultishareInstance, error) {
	var ilist []*MultishareInstance
	for _, v := range manager.createdMultishareInstance {
		ilist = append(ilist, v)
	}
	return ilist, nil
}

func (manager *fakeServiceManager) StartCreateMultishareInstanceOp(ctx context.Context, obj *MultishareInstance) (*filev1beta1multishare.Operation, error) {
	instance := &MultishareInstance{
		Project:       defaultProject,
		Location:      obj.Location,
		Name:          obj.Name,
		Tier:          obj.Tier,
		CapacityBytes: obj.CapacityBytes,
		Network:       obj.Network,
		KmsKeyName:    obj.KmsKeyName,
		Labels:        obj.Labels,
		State:         "READY",
	}
	manager.createdMultishareInstance[obj.Name] = instance
	meta := &filev1beta1multishare.OperationMetadata{
		Target: fmt.Sprintf(instanceURIFmt, instance.Project, instance.Location, instance.Name),
		Verb:   "create",
	}
	metaBytes, _ := json.Marshal(meta)
	op := &filev1beta1multishare.Operation{
		Name:     "operation-" + uuid.New().String(),
		Metadata: metaBytes,
	}
	return op, nil
}

type Signal struct {
	ReportError             bool
	ReportNotFoundError     bool
	ReportRunning           bool
	ReportOpWithErrorStatus bool
}

func (manager *fakeServiceManager) StartDeleteMultishareInstanceOp(ctx context.Context, obj *MultishareInstance) (*filev1beta1multishare.Operation, error) {
	delete(manager.createdMultishareInstance, obj.Name)
	meta := &filev1beta1multishare.OperationMetadata{
		Target: fmt.Sprintf(instanceURIFmt, obj.Project, obj.Location, obj.Name),
		Verb:   "create",
	}
	metaBytes, _ := json.Marshal(meta)
	op := &filev1beta1multishare.Operation{
		Name:     "operation-" + uuid.New().String(),
		Metadata: metaBytes,
	}
	return op, nil
}

func (manager *fakeServiceManager) StartResizeMultishareInstanceOp(ctx context.Context, obj *MultishareInstance) (*filev1beta1multishare.Operation, error) {
	manager.createdMultishareInstance[obj.Name].CapacityBytes = obj.CapacityBytes
	meta := &filev1beta1multishare.OperationMetadata{
		Target: fmt.Sprintf(instanceURIFmt, obj.Project, obj.Location, obj.Name),
		Verb:   "update",
	}
	metaBytes, _ := json.Marshal(meta)
	op := &filev1beta1multishare.Operation{
		Name:     "operation-" + uuid.New().String(),
		Metadata: metaBytes,
	}
	return op, nil
}

func (manager *fakeServiceManager) StartCreateShareOp(ctx context.Context, obj *Share) (*filev1beta1multishare.Operation, error) {
	if _, ok := manager.createdMultishareInstance[obj.Parent.Name]; !ok {
		return nil, fmt.Errorf("host instance %s not found", obj.Parent.Name)
	}

	parent := &MultishareInstance{
		Project:       obj.Parent.Project,
		Location:      obj.Parent.Location,
		Name:          obj.Parent.Name,
		Tier:          obj.Parent.Tier,
		CapacityBytes: obj.CapacityBytes,
		Network: Network{
			Name:               obj.Parent.Network.Name,
			Ip:                 obj.Parent.Network.Ip,
			ReservedIpRange:    obj.Parent.Network.ReservedIpRange,
			ConnectMode:        obj.Parent.Network.ConnectMode,
			PscEndpointProject: obj.Parent.Network.PscEndpointProject,
		},
		Labels: obj.Parent.Labels,
		State:  "READY",
	}
	share := &Share{
		Name:             obj.Name,
		Parent:           parent,
		CapacityBytes:    obj.CapacityBytes,
		Labels:           obj.Labels,
		MountPointName:   obj.Name,
		BackupId:         obj.BackupId,
		State:            "READY",
		NfsExportOptions: obj.NfsExportOptions,
	}
	manager.createdMultishares[share.Name] = share

	meta := &filev1beta1.OperationMetadata{
		Target: fmt.Sprintf(shareURIFmt, share.Parent.Project, share.Parent.Location, share.Parent.Name, share.Name),
		Verb:   "create",
	}
	metaBytes, _ := json.Marshal(meta)
	op := &filev1beta1multishare.Operation{
		Name:     "operation-" + uuid.New().String(),
		Metadata: metaBytes,
	}

	return op, nil
}

func (manager *fakeServiceManager) StartDeleteShareOp(ctx context.Context, obj *Share) (*filev1beta1multishare.Operation, error) {
	delete(manager.createdMultishares, obj.Name)

	meta := &filev1beta1multishare.OperationMetadata{
		Target: fmt.Sprintf(shareURIFmt, obj.Parent.Project, obj.Parent.Location, obj.Parent.Name, obj.Name),
		Verb:   "DELETE",
	}
	metaBytes, _ := json.Marshal(meta)
	op := &filev1beta1multishare.Operation{
		Name:     "operation-" + uuid.New().String(),
		Metadata: metaBytes,
	}

	return op, nil
}

func (manager *fakeServiceManager) StartResizeShareOp(ctx context.Context, obj *Share) (*filev1beta1multishare.Operation, error) {
	manager.createdMultishares[obj.Name].CapacityBytes = obj.CapacityBytes
	meta := &filev1beta1multishare.OperationMetadata{
		Target: fmt.Sprintf(shareURIFmt, obj.Parent.Project, obj.Parent.Location, obj.Parent.Name, obj.Name),
		Verb:   "update",
	}
	metaBytes, _ := json.Marshal(meta)
	op := &filev1beta1multishare.Operation{
		Name:     "operation-" + uuid.New().String(),
		Metadata: metaBytes,
	}

	return op, nil
}

func (manager *fakeServiceManager) WaitForOpWithOpts(ctx context.Context, op string, opts PollOpts) error {
	return nil
}

func (manager *fakeServiceManager) GetOp(ctx context.Context, opName string) (*filev1beta1multishare.Operation, error) {
	op := &filev1beta1multishare.Operation{
		Name: opName,
		Done: true,
	}
	return op, nil
}

func (manager *fakeServiceManager) IsOpDone(*filev1beta1multishare.Operation) (bool, error) {
	return true, nil
}

func (manager *fakeServiceManager) GetShare(ctx context.Context, obj *Share) (*Share, error) {
	share, ok := manager.createdMultishares[obj.Name]
	if !ok {
		return nil, notFoundError()
	}
	return share, nil
}

func (manager *fakeServiceManager) ListShares(ctx context.Context, filter *ListFilter) ([]*Share, error) {
	var slist []*Share
	for _, v := range manager.createdMultishares {
		slist = append(slist, v)
	}
	return slist, nil
}

func (manager *fakeServiceManager) AddMultishareOps(ops []*filev1beta1multishare.Operation) {
	manager.multishareops = append(manager.multishareops, ops...)
}

func (manager *fakeServiceManager) ListOps(ctx context.Context, resource *ListFilter) ([]*filev1beta1multishare.Operation, error) {
	return manager.multishareops, nil
}

func NewFakeBlockingServiceForMultishare(unblocker chan chan Signal) (Service, error) {
	return &fakeBlockingServiceManager{
		fakeServiceManager: &fakeServiceManager{
			createdMultishareInstance: make(map[string]*MultishareInstance),
			createdMultishares:        make(map[string]*Share),
		},
		MultishareUnblocker: unblocker,
	}, nil
}

func (manager *fakeBlockingServiceManager) GetMultishareInstance(ctx context.Context, instance *MultishareInstance) (*MultishareInstance, error) {
	execute := make(chan Signal)
	manager.MultishareUnblocker <- execute
	val := <-execute
	if val.ReportError {
		return nil, fmt.Errorf("mock error")
	}
	if val.ReportNotFoundError {
		return nil, notFoundError()
	}
	return manager.fakeServiceManager.GetMultishareInstance(ctx, instance)
}

func (manager *fakeBlockingServiceManager) GetOp(ctx context.Context, opName string) (*filev1beta1multishare.Operation, error) {
	execute := make(chan Signal)
	manager.MultishareUnblocker <- execute
	val := <-execute
	if val.ReportError {
		return nil, fmt.Errorf("mock error")
	}

	op := &filev1beta1multishare.Operation{
		Name: opName,
		Done: true,
	}
	if val.ReportOpWithErrorStatus {
		op.Error = &filev1beta1multishare.Status{Code: int64(codes.Internal)}
		return op, nil
	}

	if val.ReportRunning {
		op.Done = false
	}
	return op, nil
}

func (manager *fakeBlockingServiceManager) IsOpDone(*filev1beta1multishare.Operation) (bool, error) {
	execute := make(chan Signal)
	manager.MultishareUnblocker <- execute
	val := <-execute
	if val.ReportError {
		return !val.ReportRunning, fmt.Errorf("mock error")
	}

	return !val.ReportRunning, nil
}

// CreateVolumePoolVolume creates a volume with a quota of quotaMib MiB, or of
// defaultVolumePoolQuotaMib if quotaMib is 0, and refuses the quotas that the
// API refuses.
func (manager *fakeServiceManager) CreateVolumePoolVolume(ctx context.Context, parentPool string, volumeID string, quotaMib int64) (*PoolVolume, error) {
	if quotaMib != 0 && (quotaMib < MinVolumePoolVolumeQuotaMib || quotaMib > MaxVolumePoolVolumeQuotaMib) {
		return nil, FakeVolumePoolError(400, "INVALID_ARGUMENT", fmt.Sprintf("quota_mib must be between %d and %d", MinVolumePoolVolumeQuotaMib, MaxVolumePoolVolumeQuotaMib))
	}
	manager.volumePoolMu.Lock()
	defer manager.volumePoolMu.Unlock()
	if manager.allocatedVolumes == nil {
		manager.allocatedVolumes = make(map[string]*PoolVolume)
	}

	volumeURI := fmt.Sprintf("%s/volumes/%s", parentPool, volumeID)
	// Like Filestore, look for a free share before checking the name: a full
	// pool fails with HTTP 429 even for an existing volume ID.
	if strings.Contains(parentPool, FakeVolumePoolExhausted) {
		return nil, FakeVolumePoolError(429, "RESOURCE_EXHAUSTED", "no available volumes in the pool")
	}

	// Like Filestore, fail with HTTP 409 ALREADY_EXISTS for an existing volume ID.
	if _, exists := manager.allocatedVolumes[volumeURI]; exists {
		return nil, FakeVolumePoolError(409, "ALREADY_EXISTS", fmt.Sprintf("volume %q already exists in volume pool %q", volumeID, parentPool))
	}

	if strings.Contains(parentPool, FakeVolumePoolContended) {
		return nil, FakeVolumePoolError(409, "ABORTED", `Resource is in an invalid state for update: "concurrency contention: bind volume, please retry"`)
	}

	if quotaMib == 0 {
		quotaMib = defaultVolumePoolQuotaMib
	}
	vol := &PoolVolume{
		Name:      volumeURI,
		IpAddress: "10.1.1.1",
		MountName: fmt.Sprintf("vol_%s", volumeID),
		State:     VolumePoolVolumeStateHot,
		QuotaMib:  quotaMib,
		IpAcls:    defaultVolumePoolIpAcls(),
	}
	manager.allocatedVolumes[volumeURI] = vol
	return copyPoolVolume(vol), nil
}

func (manager *fakeServiceManager) GetVolumePoolVolume(ctx context.Context, name string) (*PoolVolume, error) {
	manager.volumePoolMu.Lock()
	defer manager.volumePoolMu.Unlock()
	if strings.Contains(name, FakeVolumePoolGetForbidden) {
		return nil, FakeVolumePoolError(403, "PERMISSION_DENIED", "permission denied")
	}
	if vol, ok := manager.allocatedVolumes[name]; ok {
		return copyPoolVolume(vol), nil
	}
	// Like Filestore, an AIP-193 error body without an error reason.
	return nil, FakeVolumePoolError(404, "NOT_FOUND", fmt.Sprintf("volume %q not found", name))
}

func (manager *fakeServiceManager) DeleteVolumePoolVolume(ctx context.Context, name string) error {
	manager.volumePoolMu.Lock()
	defer manager.volumePoolMu.Unlock()
	if strings.Contains(name, FakeVolumePoolContended) {
		return FakeVolumePoolError(409, "ABORTED", "Resource is in an invalid state for update")
	}
	// A missing volume returns HTTP 404, like the client does for a 404
	// response, so that tests run the caller's not-found handling.
	if _, ok := manager.allocatedVolumes[name]; !ok {
		return FakeVolumePoolError(404, "NOT_FOUND", fmt.Sprintf("volume %q not found", name))
	}
	if manager.busyVolumePoolVolumes[name] {
		return FakeVolumePoolError(400, "FAILED_PRECONDITION", fmt.Sprintf("volume %q cannot be deleted: another operation is in progress on it", name))
	}
	delete(manager.allocatedVolumes, name)
	return nil
}

const (
	// FakeVolumePoolContended makes the fake CreateVolumePoolVolume fail with
	// HTTP 409 ABORTED, as Filestore does when concurrent calls contend for
	// the same volume, when the pool name contains it (only the pool name is
	// checked), and DeleteVolumePoolVolume when the volume's resource name
	// contains it. GetVolumePoolVolume is not affected.
	FakeVolumePoolContended = "contended"
	// FakeVolumePoolExhausted makes the fake CreateVolumePoolVolume on a pool
	// whose name contains it fail with HTTP 429 RESOURCE_EXHAUSTED, even for
	// an existing volume ID, as Filestore does for a full pool.
	FakeVolumePoolExhausted = "exhausted"
	// FakeVolumePoolGetForbidden makes the fake GetVolumePoolVolume on a volume
	// whose name contains it fail with HTTP 403.
	FakeVolumePoolGetForbidden = "get-forbidden"
)

// FakeAddVolumePoolVolume adds vol to the fake file service svc, as if it had
// been created, without the checks of the fake CreateVolumePoolVolume. It lets
// tests put an existing volume into a pool that the fake reports as full.
func FakeAddVolumePoolVolume(svc Service, vol *PoolVolume) error {
	manager, ok := svc.(*fakeServiceManager)
	if !ok {
		return fmt.Errorf("%T is not the fake file service", svc)
	}
	if vol == nil {
		return fmt.Errorf("no volume to add")
	}
	manager.volumePoolMu.Lock()
	defer manager.volumePoolMu.Unlock()
	if manager.allocatedVolumes == nil {
		manager.allocatedVolumes = make(map[string]*PoolVolume)
	}
	manager.allocatedVolumes[vol.Name] = copyPoolVolume(vol)
	return nil
}

// FakeVolumePoolError returns the error that the Filestore client returns for
// an HTTP error response with the given code, canonical status and message: a
// googleapi error shaped like googleapi.CheckResponse's result for a Filestore
// JSON error body (https://google.aip.dev/193), which carries no error reason.
// The fake file service and the tests use it for Volume Pool API errors.
func FakeVolumePoolError(httpCode int, canonicalStatus, message string) *googleapi.Error {
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"code":    httpCode,
			"message": message,
			"status":  canonicalStatus,
		},
	})
	return &googleapi.Error{
		Code:    httpCode,
		Message: message,
		Body:    string(body),
	}
}

// defaultVolumePoolIpAcls returns the IP ACLs that the API gives a new volume
// when neither the request nor the volume pool's share sets any: read-write
// access for all private IPv4 ranges.
func defaultVolumePoolIpAcls() []VolumePoolNfsExportOptions {
	return []VolumePoolNfsExportOptions{{
		IpRanges:        []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"},
		AccessMode:      VolumePoolAccessModeReadWrite,
		SquashMode:      VolumePoolSquashModeNoRoot,
		SecurityFlavors: []string{VolumePoolSecurityFlavorAuthSys},
	}}
}

// copyPoolVolume returns a deep copy of vol, so that a caller can't change the
// fake's stored volume through the slices of the copy it gets.
func copyPoolVolume(vol *PoolVolume) *PoolVolume {
	c := *vol
	c.IpAcls = copyVolumePoolAcls(vol.IpAcls)
	return &c
}

// copyVolumePoolAcls returns a deep copy of acls.
func copyVolumePoolAcls(acls []VolumePoolNfsExportOptions) []VolumePoolNfsExportOptions {
	if acls == nil {
		return nil
	}
	c := make([]VolumePoolNfsExportOptions, len(acls))
	for i, acl := range acls {
		c[i] = acl
		c[i].IpRanges = append([]string(nil), acl.IpRanges...)
		c[i].SecurityFlavors = append([]string(nil), acl.SecurityFlavors...)
	}
	return c
}

// UpdateVolumePoolVolumeIpAcls replaces a volume's IP ACLs like the API does,
// and fails with the same HTTP errors:
//   - a missing volume gives HTTP 404 NOT_FOUND;
//   - only HOT volumes, and volumes with no reported state, can be updated:
//     any other state, or a volume that another operation holds (see
//     FakeSetVolumePoolVolumeBusy), gives HTTP 400 FAILED_PRECONDITION;
//   - invalid IP ACLs (>10 entries, empty ranges, non-IPv4, >64 or duplicate
//     ranges, or anon IDs without ROOT_SQUASH) give HTTP 400 INVALID_ARGUMENT.
func (manager *fakeServiceManager) UpdateVolumePoolVolumeIpAcls(ctx context.Context, name string, acls []VolumePoolNfsExportOptions) (*PoolVolume, error) {
	manager.volumePoolMu.Lock()
	defer manager.volumePoolMu.Unlock()
	vol, ok := manager.allocatedVolumes[name]
	if !ok {
		return nil, FakeVolumePoolError(404, "NOT_FOUND", fmt.Sprintf("volume %q not found", name))
	}
	switch vol.State {
	case "", VolumePoolVolumeStateUnspecified, VolumePoolVolumeStateHot:
	default:
		return nil, FakeVolumePoolError(400, "FAILED_PRECONDITION", fmt.Sprintf("fake: volume %q is %s; only HOT volumes can have their IP ACLs updated", name, vol.State))
	}
	if manager.busyVolumePoolVolumes[name] {
		return nil, FakeVolumePoolError(400, "FAILED_PRECONDITION", fmt.Sprintf("volume %q has an active conflicting operation", name))
	}
	if err := checkFakeVolumePoolIpAcls(acls); err != nil {
		return nil, err
	}

	vol.IpAcls = copyVolumePoolAcls(acls)
	return copyPoolVolume(vol), nil
}

// checkFakeVolumePoolIpAcls checks IP ACLs like the API does and returns
// HTTP 400 INVALID_ARGUMENT for invalid ones: at most 10 entries, every entry
// has IP ranges, which are IPv4, at most 64 in all and no two equal, and anon
// IDs come only with ROOT_SQUASH.
//
// Like the API, it compares IP ranges as networks, an address being a /32 one:
// x and x/32 are equal, and so are 10.0.0.1/8 and 10.0.0.0/8, while ranges that
// only overlap, such as 10.0.0.0/8 and 10.0.0.0/16, are allowed.
func checkFakeVolumePoolIpAcls(acls []VolumePoolNfsExportOptions) error {
	if len(acls) > MaxVolumePoolIpAclEntries {
		return FakeVolumePoolError(400, "INVALID_ARGUMENT", fmt.Sprintf("fake: %d IP ACL entries, at most %d are allowed", len(acls), MaxVolumePoolIpAclEntries))
	}
	var networks []string
	for _, acl := range acls {
		if len(acl.IpRanges) == 0 {
			return FakeVolumePoolError(400, "INVALID_ARGUMENT", "fake: IP ranges must be set in NFS export options")
		}
		for _, r := range acl.IpRanges {
			network, ok := ipv4Network(r)
			if !ok {
				return FakeVolumePoolError(400, "INVALID_ARGUMENT", fmt.Sprintf("fake: %q is not an IPv4 address or range", r))
			}
			networks = append(networks, network)
		}
		if (acl.AnonUid != 0 || acl.AnonGid != 0) && acl.SquashMode != VolumePoolSquashModeRoot {
			return FakeVolumePoolError(400, "INVALID_ARGUMENT", "fake: anon IDs require ROOT_SQUASH")
		}
	}
	if len(networks) > MaxVolumePoolIpAclRanges {
		return FakeVolumePoolError(400, "INVALID_ARGUMENT", fmt.Sprintf("fake: %d IP ranges, at most %d are allowed", len(networks), MaxVolumePoolIpAclRanges))
	}
	seen := map[string]bool{}
	for _, network := range networks {
		if seen[network] {
			return FakeVolumePoolError(400, "INVALID_ARGUMENT", fmt.Sprintf("fake: IP range %s was used multiple times, only one use is allowed", network))
		}
		seen[network] = true
	}
	return nil
}

// UpdateVolumePoolVolumeState sets a volume's state and IP ACLs like the API
// does, and fails with the same HTTP errors:
//   - a missing volume gives HTTP 404 NOT_FOUND;
//   - only HOT and WARM volumes, and volumes with no reported state, can
//     change state: a COLD volume must be unfrozen, and any other state, or a
//     volume that another operation holds (see FakeSetVolumePoolVolumeBusy),
//     gives HTTP 400 FAILED_PRECONDITION;
//   - HOT needs valid IP ACLs (or HTTP 400 INVALID_ARGUMENT), and makes the
//     volume's share export to exactly them. A volume without a mount point,
//     such as a WARM one, gets a mount point in the fake (the fake binds a new
//     share, whereas the live API may keep the volume's existing share on
//     WARM -> HOT; COLD -> HOT unfreeze moves to a new share).
//   - WARM needs empty IP ACLs, or the update gives HTTP 400 INVALID_ARGUMENT,
//     and clears the volume's mount point and IP ACLs so the volume can be
//     automatically frozen after the pool's auto_freeze_delay. COLD is also
//     supported by the fake (with empty IP ACLs) so tests can simulate
//     automatic freezing after auto_freeze_delay;
//     use FakeSetVolumePoolVolumeBusy to model the minutes that the API still
//     holds a frozen volume.
//   - any other state gives HTTP 400 INVALID_ARGUMENT.
func (manager *fakeServiceManager) UpdateVolumePoolVolumeState(ctx context.Context, name, state string, acls []VolumePoolNfsExportOptions) (*PoolVolume, error) {
	manager.volumePoolMu.Lock()
	defer manager.volumePoolMu.Unlock()
	vol, ok := manager.allocatedVolumes[name]
	if !ok {
		return nil, FakeVolumePoolError(404, "NOT_FOUND", fmt.Sprintf("volume %q not found", name))
	}
	switch vol.State {
	case "", VolumePoolVolumeStateUnspecified, VolumePoolVolumeStateHot, VolumePoolVolumeStateWarm:
	case VolumePoolVolumeStateCold:
		return nil, FakeVolumePoolError(400, "FAILED_PRECONDITION", fmt.Sprintf("fake: volume %q is COLD; use UnfreezeVolume to transition it out of COLD state", name))
	default:
		return nil, FakeVolumePoolError(400, "FAILED_PRECONDITION", fmt.Sprintf("fake: cannot update volume %q in %s state", name, vol.State))
	}
	if manager.busyVolumePoolVolumes[name] {
		if state == VolumePoolVolumeStateCold {
			return nil, FakeVolumePoolError(400, "FAILED_PRECONDITION", fmt.Sprintf("volume %q cannot be frozen: another operation is in progress on it", name))
		}
		return nil, FakeVolumePoolError(400, "FAILED_PRECONDITION", fmt.Sprintf("volume %q cannot be updated: another operation is in progress on it", name))
	}
	switch state {
	case VolumePoolVolumeStateHot:
		if err := checkFakeVolumePoolIpAcls(acls); err != nil {
			return nil, err
		}
		if vol.IpAddress == "" || vol.MountName == "" {
			manager.bindVolumePoolShare(vol)
		}
		vol.IpAcls = copyVolumePoolAcls(acls)
	case VolumePoolVolumeStateWarm, VolumePoolVolumeStateCold:
		if len(acls) > 0 {
			return nil, FakeVolumePoolError(400, "INVALID_ARGUMENT", fmt.Sprintf("fake: ip_acls must be empty to move a volume to %s state", state))
		}
		vol.IpAddress, vol.MountName, vol.IpAcls = "", "", nil
	default:
		return nil, FakeVolumePoolError(400, "INVALID_ARGUMENT", fmt.Sprintf("fake: unsupported target volume state %q", state))
	}
	vol.State = state
	return copyPoolVolume(vol), nil
}

// UnfreezeVolumePoolVolume unfreezes a COLD volume like the API does: the volume
// is bound to a share that no volume had before, with a new IP address and
// mount name, and becomes HOT with exactly the IP ACLs acls. Like the real
// client, it refuses empty acls first with a gRPC InvalidArgument status error.
// It fails with the API's HTTP errors: a missing volume gives HTTP 404
// NOT_FOUND, a volume that another operation holds (see
// FakeSetVolumePoolVolumeBusy) or that isn't COLD gives HTTP 400
// FAILED_PRECONDITION, and invalid IP ACLs give HTTP 400 INVALID_ARGUMENT. The
// fake's unfreeze ends at once, so it never fails as an operation.
func (manager *fakeServiceManager) UnfreezeVolumePoolVolume(ctx context.Context, name string, acls []VolumePoolNfsExportOptions) (*PoolVolume, error) {
	if err := checkVolumePoolUnfreezeIpAcls(name, acls); err != nil {
		return nil, err
	}
	manager.volumePoolMu.Lock()
	defer manager.volumePoolMu.Unlock()
	vol, ok := manager.allocatedVolumes[name]
	if !ok {
		return nil, FakeVolumePoolError(404, "NOT_FOUND", fmt.Sprintf("volume %q not found", name))
	}
	if manager.busyVolumePoolVolumes[name] {
		return nil, FakeVolumePoolError(400, "FAILED_PRECONDITION", fmt.Sprintf("volume %q has an ongoing operation", name))
	}
	if vol.State != VolumePoolVolumeStateCold {
		return nil, FakeVolumePoolError(400, "FAILED_PRECONDITION", fmt.Sprintf("fake: volume %q is not in COLD state (current state: %s)", name, vol.State))
	}
	if err := checkFakeVolumePoolIpAcls(acls); err != nil {
		return nil, err
	}

	manager.bindVolumePoolShare(vol)
	vol.State = VolumePoolVolumeStateHot
	vol.IpAcls = copyVolumePoolAcls(acls)
	return copyPoolVolume(vol), nil
}

// bindVolumePoolShare gives vol the mount point of a share that no volume has
// had before: a mount name that no earlier bind gave, and an IP address that
// no earlier bind gave either, for the first 64,515 binds. The first 253 binds
// get 10.1.2.2 to 10.1.2.254. The caller holds volumePoolMu.
func (manager *fakeServiceManager) bindVolumePoolShare(vol *PoolVolume) {
	manager.volumePoolShares++
	n := manager.volumePoolShares
	vol.IpAddress = fmt.Sprintf("10.1.%d.%d", 2+n/254, 1+n%254)
	vol.MountName = fmt.Sprintf("share_%d", n)
}

// FakeSetVolumePoolVolumeBusy marks the volume name in the fake file service svc
// as held by another operation, such as the backup that the API still runs
// after it reported a frozen volume COLD, or clears the mark. While the volume
// is marked, the fake refuses to update, freeze, unfreeze or delete it, with
// the API's HTTP 400 FAILED_PRECONDITION answers for a busy volume.
func FakeSetVolumePoolVolumeBusy(svc Service, name string, busy bool) error {
	manager, ok := svc.(*fakeServiceManager)
	if !ok {
		return fmt.Errorf("%T is not the fake file service", svc)
	}
	manager.volumePoolMu.Lock()
	defer manager.volumePoolMu.Unlock()
	if manager.busyVolumePoolVolumes == nil {
		manager.busyVolumePoolVolumes = make(map[string]bool)
	}
	if busy {
		manager.busyVolumePoolVolumes[name] = true
	} else {
		delete(manager.busyVolumePoolVolumes, name)
	}
	return nil
}

// ipv4Network returns the pure IPv4 address or range r as the network that the
// API compares IP ranges as: an address is a /32 network, and a range is
// reduced to its network address. ok is false if r isn't a pure IPv4 address or
// range (rejecting IPv6 and IPv4-mapped IPv6 forms).
func ipv4Network(r string) (network string, ok bool) {
	if addr, err := netip.ParseAddr(r); err == nil {
		if !addr.Is4() {
			return "", false
		}
		return addr.String() + "/32", true
	}
	p, err := netip.ParsePrefix(r)
	if err != nil || !p.Addr().Is4() {
		return "", false
	}
	return p.Masked().String(), true
}
