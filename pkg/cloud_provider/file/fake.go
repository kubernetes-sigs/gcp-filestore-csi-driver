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
	volumePoolMu              sync.Mutex             // guards allocatedVolumes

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
	}
	manager.allocatedVolumes[volumeURI] = vol
	copied := *vol
	return &copied, nil
}

func (manager *fakeServiceManager) GetVolumePoolVolume(ctx context.Context, name string) (*PoolVolume, error) {
	manager.volumePoolMu.Lock()
	defer manager.volumePoolMu.Unlock()
	if strings.Contains(name, FakeVolumePoolGetForbidden) {
		return nil, FakeVolumePoolError(403, "PERMISSION_DENIED", "permission denied")
	}
	if vol, ok := manager.allocatedVolumes[name]; ok {
		copied := *vol
		return &copied, nil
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
	copied := *vol
	manager.allocatedVolumes[vol.Name] = &copied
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
