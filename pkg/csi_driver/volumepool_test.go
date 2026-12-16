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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/util"
)

func TestCreateVolume_VolumePool(t *testing.T) {
	ctx := context.Background()
	volumePoolPath := "projects/test-project/locations/us-central1/volumePools/my-pool"
	volumeCapabilities := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}

	tests := []struct {
		name           string
		req            *csi.CreateVolumeRequest
		featureEnabled bool
		// If apiErr is set, the API fails the request with it.
		apiErr error
		// wantCode is the code of the error that CreateVolume must return,
		// and wantErrContains a part of its message.
		wantCode        codes.Code
		wantErrContains string
		// wantCapacityBytes is the capacity that the response must report.
		// Without a requested capacity, the fake gives the volume a quota of
		// 1024 MiB, as the API gives it the volume pool's default quota.
		wantCapacityBytes int64
	}{
		{
			name: "successful allocation with volume-pool",
			req: &csi.CreateVolumeRequest{
				Name: "test-volumepool-volume",
				Parameters: map[string]string{
					paramKeyVolumePool: volumePoolPath,
				},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 1 * util.Gb,
				},
			},
			featureEnabled:    true,
			wantCapacityBytes: 1 * util.Gb,
		},
		{
			name: "successful allocation with user-requested NFSv4.1",
			req: &csi.CreateVolumeRequest{
				Name: "test-volumepool-nfsv41",
				Parameters: map[string]string{
					paramKeyVolumePool: volumePoolPath,
					paramFileProtocol:  v4_1FileProtocol,
				},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 1 * util.Gb,
				},
			},
			featureEnabled:    true,
			wantCapacityBytes: 1 * util.Gb,
		},
		{
			name: "omitted capacity defaulting",
			req: &csi.CreateVolumeRequest{
				Name: "test-volumepool-default-cap",
				Parameters: map[string]string{
					paramKeyVolumePool: volumePoolPath,
				},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange:      nil,
			},
			featureEnabled:    true,
			wantCapacityBytes: 1024 * util.Mb,
		},
		{
			name: "missing request name",
			req: &csi.CreateVolumeRequest{
				Name: "",
				Parameters: map[string]string{
					paramKeyVolumePool: volumePoolPath,
				},
				VolumeCapabilities: volumeCapabilities,
			},
			featureEnabled: true,
			wantCode:       codes.InvalidArgument,
		},
		{
			name: "missing request name with an unsupported capacity range",
			req: &csi.CreateVolumeRequest{
				Name: "",
				Parameters: map[string]string{
					paramKeyVolumePool: volumePoolPath,
				},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 100*util.Gb + 1,
				},
			},
			featureEnabled: true,
			wantCode:       codes.InvalidArgument,
		},
		{
			name: "pools disabled, quota enabled",
			req: &csi.CreateVolumeRequest{
				Name: "test-volumepool-volume",
				Parameters: map[string]string{
					paramKeyVolumePool: volumePoolPath,
				},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 1 * util.Gb,
				},
			},
			featureEnabled:  false,
			wantCode:        codes.FailedPrecondition,
			wantErrContains: "Volume Pools feature is disabled",
		},
		// The pools check runs before the capacity range is checked, so a
		// range that the quota checks would refuse with OutOfRange still gets
		// FailedPrecondition.
		{
			name: "pools disabled, quota enabled, unsupported capacity range",
			req: &csi.CreateVolumeRequest{
				Name: "test-volumepool-volume",
				Parameters: map[string]string{
					paramKeyVolumePool: volumePoolPath,
				},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 100*util.Gb + 1,
				},
			},
			featureEnabled:  false,
			wantCode:        codes.FailedPrecondition,
			wantErrContains: "Volume Pools feature is disabled",
		},
		{
			name: "pool exhausted",
			req: &csi.CreateVolumeRequest{
				Name: "test-volumepool-exhausted",
				Parameters: map[string]string{
					paramKeyVolumePool: "projects/test-project/locations/us-central1/volumePools/exhausted-pool",
				},
				VolumeCapabilities: volumeCapabilities,
			},
			featureEnabled:  true,
			wantCode:        codes.ResourceExhausted,
			wantErrContains: "no available volumes in the pool",
		},
		{
			name: "volume quota updates not enabled",
			req: &csi.CreateVolumeRequest{
				Name: "test-volumepool-volume",
				Parameters: map[string]string{
					paramKeyVolumePool: volumePoolPath,
				},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 5 * util.Gb,
				},
			},
			featureEnabled: true,
			// Filestore returns this as HTTP 400 FAILED_PRECONDITION.
			apiErr:          file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume Quota Update API is not enabled"),
			wantCode:        codes.FailedPrecondition,
			wantErrContains: "Volume Quota Update API is not enabled",
		},
		{
			name: "volume already exists",
			req: &csi.CreateVolumeRequest{
				Name: "test-volumepool-volume",
				Parameters: map[string]string{
					paramKeyVolumePool: volumePoolPath,
				},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 5 * util.Gb,
				},
			},
			featureEnabled:  true,
			apiErr:          &googleapi.Error{Code: http.StatusConflict, Message: "Requested entity already exists"},
			wantCode:        codes.Internal,
			wantErrContains: "Requested entity already exists",
		},
		{
			name: "server deadline exceeded",
			req: &csi.CreateVolumeRequest{
				Name: "test-volumepool-volume",
				Parameters: map[string]string{
					paramKeyVolumePool: volumePoolPath,
				},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange: &csi.CapacityRange{
					RequiredBytes: 5 * util.Gb,
				},
			},
			featureEnabled:  true,
			apiErr:          &googleapi.Error{Code: http.StatusGatewayTimeout, Message: "Deadline exceeded."},
			wantCode:        codes.DeadlineExceeded,
			wantErrContains: "Deadline exceeded.",
		},
		{
			name: "pool contention (HTTP 409 ABORTED) is retryable",
			req: &csi.CreateVolumeRequest{
				Name: "test-volumepool-contended",
				Parameters: map[string]string{
					paramKeyVolumePool: "projects/test-project/locations/us-central1/volumePools/" + file.FakeVolumePoolContended + "-pool",
				},
				VolumeCapabilities: volumeCapabilities,
			},
			featureEnabled: true,
			wantCode:       codes.Aborted,
		},
		{
			name: "with mount options",
			req: &csi.CreateVolumeRequest{
				Name: "test-volumepool-mount-opts",
				Parameters: map[string]string{
					paramKeyVolumePool: volumePoolPath,
					paramMountOptions:  "nconnect=8,rsize=1048576,wsize=1048576",
				},
				VolumeCapabilities: volumeCapabilities,
			},
			featureEnabled:    true,
			wantCapacityBytes: 1024 * util.Mb,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := initTestController(t).(*controllerServer)

			// Per-volume quotas are on for every case here;
			// TestCreateVolume_VolumePoolQuotaDisabled covers them off.
			cs.config.features.FeatureVolumePools = &FeatureVolumePools{
				Enabled:      tc.featureEnabled,
				QuotaEnabled: true,
			}
			if tc.apiErr != nil {
				cs.config.fileService = &volumePoolQuotaService{Service: cs.config.fileService, err: tc.apiErr}
			}

			resp, err := cs.CreateVolume(ctx, tc.req)
			if code := status.Code(err); code != tc.wantCode {
				t.Fatalf("CreateVolume() error = %v (code %v), want code %v", err, code, tc.wantCode)
			}
			if tc.wantCode != codes.OK {
				if msg := status.Convert(err).Message(); !strings.Contains(msg, tc.wantErrContains) {
					t.Errorf("CreateVolume() error = %v, want a message containing %q", err, tc.wantErrContains)
				}
				return
			}

			if resp == nil || resp.Volume == nil {
				t.Fatalf("expected non-nil Volume in response")
			}

			if !isVolumePoolVolumeID(resp.Volume.VolumeId) {
				t.Errorf("expected volumepool:// composite volume ID, got %q", resp.Volume.VolumeId)
			}

			if resp.Volume.VolumeContext[attrIP] == "" {
				t.Errorf("expected ip attribute in VolumeContext")
			}

			if resp.Volume.VolumeContext[attrVolume] == "" {
				t.Errorf("expected volume attribute in VolumeContext")
			}

			expectedProtocol := v3FileProtocol
			if protocolParam, ok := tc.req.GetParameters()[paramFileProtocol]; ok && strings.ToUpper(protocolParam) == v4_1FileProtocol {
				expectedProtocol = v4_1FileProtocol
			}

			if resp.Volume.VolumeContext[attrFileProtocol] != expectedProtocol {
				t.Errorf("expected fileProtocol %q, got %q", expectedProtocol, resp.Volume.VolumeContext[attrFileProtocol])
			}

			if expectedMountOpts, ok := tc.req.GetParameters()[paramMountOptions]; ok {
				if resp.Volume.VolumeContext[attrMountOptions] != expectedMountOpts {
					t.Errorf("expected mountOptions %q, got %q", expectedMountOpts, resp.Volume.VolumeContext[attrMountOptions])
				}
			}

			if resp.Volume.CapacityBytes != tc.wantCapacityBytes {
				t.Errorf("CapacityBytes = %d, want %d", resp.Volume.CapacityBytes, tc.wantCapacityBytes)
			}
		})
	}
}

// volumePoolQuotaService wraps a file.Service, and records the quotas that
// volume pool volumes are created with and any cleanup deletions. With
// overrideQuota set, it returns the volumes that it creates with a quota of
// reportedQuotaMib, as an API that reports another quota, or no quota (0),
// would. With err set, it fails every CreateVolumePoolVolume request with err.
// With deleteErr set, it fails every DeleteVolumePoolVolume request with
// deleteErr.
type volumePoolQuotaService struct {
	file.Service
	overrideQuota    bool
	reportedQuotaMib int64
	err              error
	deleteErr        error
	quotas           []int64
	deleted          []string
	deleteCtxErr     error
}

func (s *volumePoolQuotaService) CreateVolumePoolVolume(ctx context.Context, parentPool, volumeID string, quotaMib int64) (*file.PoolVolume, error) {
	s.quotas = append(s.quotas, quotaMib)
	if s.err != nil {
		return nil, s.err
	}
	vol, err := s.Service.CreateVolumePoolVolume(ctx, parentPool, volumeID, quotaMib)
	if err != nil || !s.overrideQuota {
		return vol, err
	}
	reported := *vol
	reported.QuotaMib = s.reportedQuotaMib
	return &reported, nil
}

func (s *volumePoolQuotaService) DeleteVolumePoolVolume(ctx context.Context, name string) error {
	s.deleted = append(s.deleted, name)
	s.deleteCtxErr = ctx.Err()
	if s.deleteErr != nil {
		return s.deleteErr
	}
	return s.Service.DeleteVolumePoolVolume(ctx, name)
}

// TestCreateVolume_VolumePoolQuota checks that CreateVolume creates a volume
// pool volume with the quota that the capacity range of the request asks for,
// refuses capacity ranges that it doesn't support without calling the API, and
// reports the quota that the API returns as the volume's capacity.
func TestCreateVolume_VolumePoolQuota(t *testing.T) {
	ctx := context.Background()
	const volumePoolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	volumeCapabilities := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}

	tests := []struct {
		name     string
		capRange *csi.CapacityRange
		// If overrideQuota is set, the API reports reportedQuotaMib as the
		// quota of the volume that it creates, instead of the quota that the
		// fake gives the volume.
		overrideQuota    bool
		reportedQuotaMib int64
		// wantQuotaMib is the quota that the volume must be created with, and
		// wantCapacityBytes the capacity that CreateVolume must report.
		wantQuotaMib      int64
		wantCapacityBytes int64
		// wantCode is the code of the error that CreateVolume must return,
		// and wantErrContains a part of its message. The driver must refuse
		// such requests without calling the API.
		wantCode        codes.Code
		wantErrContains string
	}{
		// Without a requested capacity, the fake gives the volume a quota of
		// 1024 MiB, as the API gives it the volume pool's default quota.
		{name: "no capacity range", capRange: nil, wantQuotaMib: 0, wantCapacityBytes: 1024 * util.Mb},
		{name: "empty capacity range", capRange: &csi.CapacityRange{}, wantQuotaMib: 0, wantCapacityBytes: 1024 * util.Mb},
		{name: "minimum size", capRange: &csi.CapacityRange{RequiredBytes: 100 * util.Mb}, wantQuotaMib: 100, wantCapacityBytes: 100 * util.Mb},
		{name: "whole GiB", capRange: &csi.CapacityRange{RequiredBytes: 5 * util.Gb}, wantQuotaMib: 5 * 1024, wantCapacityBytes: 5 * util.Gb},
		{name: "maximum size", capRange: &csi.CapacityRange{RequiredBytes: 100 * util.Gb}, wantQuotaMib: 100 * 1024, wantCapacityBytes: 100 * util.Gb},
		{name: "decimal size is rounded up to a whole MiB", capRange: &csi.CapacityRange{RequiredBytes: 500 * 1000 * 1000}, wantQuotaMib: 477, wantCapacityBytes: 477 * util.Mb},
		{name: "decimal 1G is rounded up to a whole MiB", capRange: &csi.CapacityRange{RequiredBytes: 1000 * 1000 * 1000}, wantQuotaMib: 954, wantCapacityBytes: 954 * util.Mb},
		{name: "a byte more than a whole MiB is rounded up", capRange: &csi.CapacityRange{RequiredBytes: 100*util.Mb + 1}, wantQuotaMib: 101, wantCapacityBytes: 101 * util.Mb},
		{name: "a size just above 99 MiB is rounded up to the minimum size", capRange: &csi.CapacityRange{RequiredBytes: 99*util.Mb + 1}, wantQuotaMib: 100, wantCapacityBytes: 100 * util.Mb},
		// Requests under 100 MiB are raised to the minimum size unless a limit
		// below 100 MiB forbids it.
		{name: "below the minimum size is raised to the minimum size", capRange: &csi.CapacityRange{RequiredBytes: 99 * util.Mb}, wantQuotaMib: 100, wantCapacityBytes: 100 * util.Mb},
		{name: "one byte is raised to the minimum size", capRange: &csi.CapacityRange{RequiredBytes: 1}, wantQuotaMib: 100, wantCapacityBytes: 100 * util.Mb},
		{name: "decimal 100M is raised to the minimum size", capRange: &csi.CapacityRange{RequiredBytes: 100 * 1000 * 1000}, wantQuotaMib: 100, wantCapacityBytes: 100 * util.Mb},
		{name: "below the minimum size with a limit equal to the minimum size", capRange: &csi.CapacityRange{RequiredBytes: 50 * util.Mb, LimitBytes: 100 * util.Mb}, wantQuotaMib: 100, wantCapacityBytes: 100 * util.Mb},
		{name: "below the minimum size with a larger limit", capRange: &csi.CapacityRange{RequiredBytes: 50 * util.Mb, LimitBytes: 1 * util.Gb}, wantQuotaMib: 100, wantCapacityBytes: 100 * util.Mb},
		{name: "required capacity below the limit", capRange: &csi.CapacityRange{RequiredBytes: 5 * util.Gb, LimitBytes: 10 * util.Gb}, wantQuotaMib: 5 * 1024, wantCapacityBytes: 5 * util.Gb},
		{name: "required capacity equal to the limit", capRange: &csi.CapacityRange{RequiredBytes: 5 * util.Gb, LimitBytes: 5 * util.Gb}, wantQuotaMib: 5 * 1024, wantCapacityBytes: 5 * util.Gb},
		{name: "a size just above 99 MiB with a limit of the minimum size", capRange: &csi.CapacityRange{RequiredBytes: 99*util.Mb + 1, LimitBytes: 100 * util.Mb}, wantQuotaMib: 100, wantCapacityBytes: 100 * util.Mb},
		{name: "limit above the maximum size", capRange: &csi.CapacityRange{RequiredBytes: 5 * util.Gb, LimitBytes: util.Tb}, wantQuotaMib: 5 * 1024, wantCapacityBytes: 5 * util.Gb},
		{name: "limit only", capRange: &csi.CapacityRange{LimitBytes: 5 * util.Gb}, wantQuotaMib: 5 * 1024, wantCapacityBytes: 5 * util.Gb},
		{name: "limit only is rounded down to a whole MiB", capRange: &csi.CapacityRange{LimitBytes: 5*util.Gb + 1}, wantQuotaMib: 5 * 1024, wantCapacityBytes: 5 * util.Gb},
		{name: "limit only of the minimum size", capRange: &csi.CapacityRange{LimitBytes: 100 * util.Mb}, wantQuotaMib: 100, wantCapacityBytes: 100 * util.Mb},
		{name: "limit only of the maximum size", capRange: &csi.CapacityRange{LimitBytes: 100 * util.Gb}, wantQuotaMib: 100 * 1024, wantCapacityBytes: 100 * util.Gb},
		{name: "limit only above the maximum size gets the maximum size", capRange: &csi.CapacityRange{LimitBytes: util.Tb}, wantQuotaMib: 100 * 1024, wantCapacityBytes: 100 * util.Gb},
		{name: "limit only of the largest int64 gets the maximum size", capRange: &csi.CapacityRange{LimitBytes: math.MaxInt64}, wantQuotaMib: 100 * 1024, wantCapacityBytes: 100 * util.Gb},
		{name: "the API's quota is reported, not the requested one", capRange: &csi.CapacityRange{RequiredBytes: 1 * util.Gb}, overrideQuota: true, reportedQuotaMib: 2048, wantQuotaMib: 1024, wantCapacityBytes: 2 * util.Gb},
		{name: "API that reports the maximum quota", capRange: &csi.CapacityRange{RequiredBytes: 5 * util.Gb}, overrideQuota: true, reportedQuotaMib: file.MaxVolumePoolVolumeQuotaMib, wantQuotaMib: 5 * 1024, wantCapacityBytes: 100 * util.Gb},
		{name: "API that reports no quota", capRange: &csi.CapacityRange{RequiredBytes: 5 * util.Gb}, overrideQuota: true, wantQuotaMib: 5 * 1024, wantCapacityBytes: 5 * util.Gb},
		{name: "API that reports no quota, without a requested capacity", capRange: nil, overrideQuota: true, wantQuotaMib: 0, wantCapacityBytes: 0},
		{name: "below the minimum size with a limit below the minimum size", capRange: &csi.CapacityRange{RequiredBytes: 50 * util.Mb, LimitBytes: 80 * util.Mb}, wantCode: codes.OutOfRange, wantErrContains: "less than the minimum"},
		{name: "below the minimum size with a limit a byte below the minimum size", capRange: &csi.CapacityRange{RequiredBytes: 50 * util.Mb, LimitBytes: 100*util.Mb - 1}, wantCode: codes.OutOfRange, wantErrContains: "less than the minimum"},
		{name: "a size just above 99 MiB with a limit a byte below the minimum size", capRange: &csi.CapacityRange{RequiredBytes: 99*util.Mb + 1, LimitBytes: 100*util.Mb - 1}, wantCode: codes.OutOfRange, wantErrContains: "less than the minimum"},
		{name: "a byte above the maximum size", capRange: &csi.CapacityRange{RequiredBytes: 100*util.Gb + 1}, wantCode: codes.OutOfRange, wantErrContains: "exceeds the maximum"},
		{name: "largest int64", capRange: &csi.CapacityRange{RequiredBytes: math.MaxInt64}, wantCode: codes.OutOfRange, wantErrContains: "exceeds the maximum"},
		{name: "limit only a byte below the minimum size", capRange: &csi.CapacityRange{LimitBytes: 100*util.Mb - 1}, wantCode: codes.OutOfRange, wantErrContains: "less than the minimum"},
		{name: "no whole MiB between the required capacity and the limit", capRange: &csi.CapacityRange{RequiredBytes: 500 * 1000 * 1000, LimitBytes: 500 * 1000 * 1000}, wantCode: codes.OutOfRange, wantErrContains: "no whole number of MiB"},
		{name: "no whole MiB between the required capacity and a larger limit", capRange: &csi.CapacityRange{RequiredBytes: 100*util.Mb + 1, LimitBytes: 101*util.Mb - 1}, wantCode: codes.OutOfRange, wantErrContains: "no whole number of MiB"},
		{name: "required capacity above the limit", capRange: &csi.CapacityRange{RequiredBytes: 10 * util.Gb, LimitBytes: 5 * util.Gb}, wantCode: codes.InvalidArgument},
		{name: "required capacity a byte above the limit", capRange: &csi.CapacityRange{RequiredBytes: 5*util.Gb + 1, LimitBytes: 5 * util.Gb}, wantCode: codes.InvalidArgument},
		{name: "required capacity above both the limit and the maximum size", capRange: &csi.CapacityRange{RequiredBytes: 200 * util.Gb, LimitBytes: 100 * util.Gb}, wantCode: codes.InvalidArgument},
		{name: "required capacity above the limit, both below the minimum size", capRange: &csi.CapacityRange{RequiredBytes: 50 * util.Mb, LimitBytes: 10 * util.Mb}, wantCode: codes.InvalidArgument},
		{name: "negative required capacity", capRange: &csi.CapacityRange{RequiredBytes: -1}, wantCode: codes.InvalidArgument},
		{name: "negative limit", capRange: &csi.CapacityRange{LimitBytes: -1}, wantCode: codes.InvalidArgument},
		{name: "negative limit with a required capacity", capRange: &csi.CapacityRange{RequiredBytes: 5 * util.Gb, LimitBytes: -1}, wantCode: codes.InvalidArgument},
		{name: "negative limit with a required capacity above the maximum size", capRange: &csi.CapacityRange{RequiredBytes: 200 * util.Gb, LimitBytes: -1}, wantCode: codes.InvalidArgument},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := initTestController(t).(*controllerServer)
			cs.config.features.FeatureVolumePools = &FeatureVolumePools{Enabled: true, QuotaEnabled: true}
			fs := &volumePoolQuotaService{
				Service:          cs.config.fileService,
				overrideQuota:    tc.overrideQuota,
				reportedQuotaMib: tc.reportedQuotaMib,
			}
			cs.config.fileService = fs

			resp, err := cs.CreateVolume(ctx, &csi.CreateVolumeRequest{
				Name:               "test-vol",
				Parameters:         map[string]string{paramKeyVolumePool: volumePoolPath},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange:      tc.capRange,
			})
			if code := status.Code(err); code != tc.wantCode {
				t.Fatalf("CreateVolume() error = %v (code %v), want code %v", err, code, tc.wantCode)
			}
			if tc.wantCode != codes.OK {
				if !strings.Contains(err.Error(), tc.wantErrContains) {
					t.Errorf("CreateVolume() error = %v, want an error containing %q", err, tc.wantErrContains)
				}
				if len(fs.quotas) != 0 {
					t.Errorf("CreateVolumePoolVolume called with quotas %v, want no call", fs.quotas)
				}
				return
			}
			if want := []int64{tc.wantQuotaMib}; !slices.Equal(fs.quotas, want) {
				t.Errorf("CreateVolumePoolVolume called with quotas %v, want %v", fs.quotas, want)
			}
			if len(fs.deleted) != 0 {
				t.Errorf("DeleteVolumePoolVolume called with %v, want no call", fs.deleted)
			}
			if got := resp.GetVolume().GetCapacityBytes(); got != tc.wantCapacityBytes {
				t.Errorf("CapacityBytes = %d, want %d", got, tc.wantCapacityBytes)
			}
		})
	}
}

// TestCreateVolume_VolumePoolQuotaMismatch checks that CreateVolume fails and
// deletes the created volume when the API returns a quota outside the supported
// range or outside the requested capacity range.
func TestCreateVolume_VolumePoolQuotaMismatch(t *testing.T) {
	const volumePoolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	const expectedVolName = volumePoolPath + "/volumes/test-vol"
	volumeCapabilities := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}

	tests := []struct {
		name               string
		capRange           *csi.CapacityRange
		reportedQuotaMib   int64
		deleteErr          error
		cancelCtx          bool
		wantQuotaMib       int64
		wantErrContains    string
		wantErrNotContains string
	}{
		{
			name:               "reported quota below required capacity",
			capRange:           &csi.CapacityRange{RequiredBytes: 5 * util.Gb},
			reportedQuotaMib:   1,
			wantQuotaMib:       5 * 1024,
			wantErrContains:    "less than required capacity",
			wantErrNotContains: "cleanup failed",
		},
		{
			name:               "reported quota above capacity limit",
			capRange:           &csi.CapacityRange{RequiredBytes: 1 * util.Gb, LimitBytes: 1 * util.Gb},
			reportedQuotaMib:   2048,
			wantQuotaMib:       1024,
			wantErrContains:    "exceeds capacity limit",
			wantErrNotContains: "cleanup failed",
		},
		{
			name:               "reported quota above maximum size",
			capRange:           &csi.CapacityRange{RequiredBytes: 5 * util.Gb},
			reportedQuotaMib:   file.MaxVolumePoolVolumeQuotaMib + 1,
			wantQuotaMib:       5 * 1024,
			wantErrContains:    "invalid quota",
			wantErrNotContains: "cleanup failed",
		},
		{
			name:               "reported negative quota",
			capRange:           &csi.CapacityRange{RequiredBytes: 5 * util.Gb},
			reportedQuotaMib:   -5,
			wantQuotaMib:       5 * 1024,
			wantErrContains:    "invalid quota",
			wantErrNotContains: "cleanup failed",
		},
		{
			name:               "reported negative quota without a requested capacity",
			capRange:           nil,
			reportedQuotaMib:   -5,
			wantQuotaMib:       0,
			wantErrContains:    "invalid quota",
			wantErrNotContains: "cleanup failed",
		},
		{
			name:             "cleanup failure is reported with Internal code",
			capRange:         &csi.CapacityRange{RequiredBytes: 5 * util.Gb},
			reportedQuotaMib: 1,
			deleteErr:        &googleapi.Error{Code: http.StatusBadRequest, Message: "delete failed"},
			wantQuotaMib:     5 * 1024,
			wantErrContains:  "cleanup failed; volume may be orphaned",
		},
		{
			name:               "cleanup still runs when request context is canceled",
			capRange:           &csi.CapacityRange{RequiredBytes: 5 * util.Gb},
			reportedQuotaMib:   1,
			cancelCtx:          true,
			wantQuotaMib:       5 * 1024,
			wantErrContains:    "less than required capacity",
			wantErrNotContains: "cleanup failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := initTestController(t).(*controllerServer)
			cs.config.features.FeatureVolumePools = &FeatureVolumePools{Enabled: true, QuotaEnabled: true}
			fs := &volumePoolQuotaService{
				Service:          cs.config.fileService,
				overrideQuota:    true,
				reportedQuotaMib: tc.reportedQuotaMib,
				deleteErr:        tc.deleteErr,
			}
			cs.config.fileService = fs

			ctx := context.Background()
			if tc.cancelCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			resp, err := cs.CreateVolume(ctx, &csi.CreateVolumeRequest{
				Name:               "test-vol",
				Parameters:         map[string]string{paramKeyVolumePool: volumePoolPath},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange:      tc.capRange,
			})
			if resp != nil {
				t.Errorf("CreateVolume() response = %v, want nil", resp)
			}
			if code := status.Code(err); code != codes.Internal {
				t.Fatalf("CreateVolume() error = %v (code %v), want code %v", err, code, codes.Internal)
			}
			if !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Errorf("CreateVolume() error = %v, want message containing %q", err, tc.wantErrContains)
			}
			if tc.wantErrNotContains != "" && strings.Contains(err.Error(), tc.wantErrNotContains) {
				t.Errorf("CreateVolume() error = %v, want message not containing %q", err, tc.wantErrNotContains)
			}
			if want := []int64{tc.wantQuotaMib}; !slices.Equal(fs.quotas, want) {
				t.Errorf("CreateVolumePoolVolume called with quotas %v, want %v", fs.quotas, want)
			}
			if want := []string{expectedVolName}; !slices.Equal(fs.deleted, want) {
				t.Errorf("DeleteVolumePoolVolume called with %v, want %v", fs.deleted, want)
			}
			if fs.deleteCtxErr != nil {
				t.Errorf("DeleteVolumePoolVolume received canceled/expired ctx: %v", fs.deleteCtxErr)
			}
		})
	}
}

// TestCreateVolume_VolumePoolQuotaDisabled checks that when
// --feature-volume-pool-quota is false, CreateVolume omits quotaMib, skips
// capacity validation and post-create quota checks, and reports RequiredBytes.
func TestCreateVolume_VolumePoolQuotaDisabled(t *testing.T) {
	ctx := context.Background()
	const volumePoolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	volumeCapabilities := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}

	tests := []struct {
		name              string
		capRange          *csi.CapacityRange
		wantCapacityBytes int64
	}{
		{name: "non-default size larger than pool default", capRange: &csi.CapacityRange{RequiredBytes: 5 * util.Gb}, wantCapacityBytes: 5 * util.Gb},
		{name: "below minimum size", capRange: &csi.CapacityRange{RequiredBytes: 50 * util.Mb}, wantCapacityBytes: 50 * util.Mb},
		{name: "above maximum size", capRange: &csi.CapacityRange{RequiredBytes: 200 * util.Gb}, wantCapacityBytes: 200 * util.Gb},
		{name: "no capacity range", capRange: nil, wantCapacityBytes: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := initTestController(t).(*controllerServer)
			cs.config.features.FeatureVolumePools = &FeatureVolumePools{Enabled: true, QuotaEnabled: false}
			fs := &volumePoolQuotaService{Service: cs.config.fileService}
			cs.config.fileService = fs

			resp, err := cs.CreateVolume(ctx, &csi.CreateVolumeRequest{
				Name:               "test-vol",
				Parameters:         map[string]string{paramKeyVolumePool: volumePoolPath},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange:      tc.capRange,
			})
			if err != nil {
				t.Fatalf("CreateVolume() unexpected error = %v", err)
			}
			if want := []int64{0}; !slices.Equal(fs.quotas, want) {
				t.Errorf("CreateVolumePoolVolume called with quotas %v, want %v", fs.quotas, want)
			}
			if len(fs.deleted) != 0 {
				t.Errorf("DeleteVolumePoolVolume called with %v, want no call", fs.deleted)
			}
			if got := resp.GetVolume().GetCapacityBytes(); got != tc.wantCapacityBytes {
				t.Errorf("CapacityBytes = %d, want %d", got, tc.wantCapacityBytes)
			}
		})
	}
}

// TestCreateVolume_VolumePoolDisabled checks that CreateVolume refuses a volume
// pool volume when --feature-volume-pools is off, whether
// --feature-volume-pool-quota is on or off, without calling the API.
func TestCreateVolume_VolumePoolDisabled(t *testing.T) {
	ctx := context.Background()
	const volumePoolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	volumeCapabilities := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}

	tests := []struct {
		name         string
		quotaEnabled bool
	}{
		{name: "pools and quota disabled", quotaEnabled: false},
		{name: "pools disabled, quota enabled", quotaEnabled: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := initTestController(t).(*controllerServer)
			cs.config.features.FeatureVolumePools = &FeatureVolumePools{Enabled: false, QuotaEnabled: tc.quotaEnabled}
			fs := &volumePoolQuotaService{Service: cs.config.fileService}
			cs.config.fileService = fs

			_, err := cs.CreateVolume(ctx, &csi.CreateVolumeRequest{
				Name:               "test-vol",
				Parameters:         map[string]string{paramKeyVolumePool: volumePoolPath},
				VolumeCapabilities: volumeCapabilities,
				CapacityRange:      &csi.CapacityRange{RequiredBytes: 5 * util.Gb},
			})
			if code := status.Code(err); code != codes.FailedPrecondition {
				t.Fatalf("CreateVolume() error = %v (code %v), want code %v", err, code, codes.FailedPrecondition)
			}
			if msg := status.Convert(err).Message(); !strings.Contains(msg, "Volume Pools feature is disabled") {
				t.Errorf("CreateVolume() error = %v, want a message containing %q", err, "Volume Pools feature is disabled")
			}
			if len(fs.quotas) != 0 {
				t.Errorf("CreateVolumePoolVolume called with quotas %v, want no call", fs.quotas)
			}
		})
	}
}

// TestVolumePoolAPIResponses runs CreateVolume and DeleteVolume with the real
// Filestore client against a server that answers like the API, to check the
// codes that the CO gets for the API's own error bodies.
func TestVolumePoolAPIResponses(t *testing.T) {
	ctx := context.Background()
	const (
		volumePoolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
		volumeName     = volumePoolPath + "/volumes/test-vol"
		volumeID       = "volumepool://test-project/us-central1/my-pool/volumes/test-vol?ip=10.0.0.1"
		timeoutBody    = `{"error": {"code": 504, "message": "Deadline exceeded.", "status": "DEADLINE_EXCEEDED"}}`
		notFoundBody   = `{"error": {"code": 404, "message": "Resource not found.", "status": "NOT_FOUND"}}`
	)
	volumeCapabilities := []*csi.VolumeCapability{
		{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
	}

	tests := []struct {
		name string
		// If deleteVolume is set, the test deletes volumeID; otherwise it
		// creates a 5 GiB volume.
		deleteVolume bool
		// The server answers a create call with createCode and createBody, and
		// a delete call with deleteCode and deleteBody.
		createCode int
		createBody string
		deleteCode int
		deleteBody string
		// wantCode is the code of the error that the call must return, and
		// wantErrContains and wantErrNotContains parts of its message that it
		// must and must not have. wantDeletes is the number of delete calls
		// that the server must get.
		wantCode           codes.Code
		wantErrContains    string
		wantErrNotContains string
		wantDeletes        int32
	}{
		{
			name:            "create times out on the server",
			createCode:      http.StatusGatewayTimeout,
			createBody:      timeoutBody,
			wantCode:        codes.DeadlineExceeded,
			wantErrContains: "Deadline exceeded.",
		},
		{
			name:            "delete times out on the server",
			deleteVolume:    true,
			deleteCode:      http.StatusGatewayTimeout,
			deleteBody:      timeoutBody,
			wantCode:        codes.DeadlineExceeded,
			wantErrContains: "Deadline exceeded.",
			wantDeletes:     1,
		},
		// The created volume has a smaller quota than required, and is
		// already gone when CreateVolume deletes it.
		{
			name:               "cleanup after a quota mismatch finds no volume",
			createCode:         http.StatusOK,
			createBody:         fmt.Sprintf(`{"name": %q, "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_1"}, "quotaMib": "1"}`, volumeName),
			deleteCode:         http.StatusNotFound,
			deleteBody:         notFoundBody,
			wantCode:           codes.Internal,
			wantErrContains:    "less than required capacity",
			wantErrNotContains: "cleanup failed",
			wantDeletes:        1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var deletes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta1/"+volumePoolPath+"/volumes":
					w.WriteHeader(tc.createCode)
					fmt.Fprint(w, tc.createBody)
				case r.Method == http.MethodDelete && r.URL.Path == "/v1beta1/"+volumeName:
					deletes.Add(1)
					w.WriteHeader(tc.deleteCode)
					fmt.Fprint(w, tc.deleteBody)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotImplemented)
				}
			}))
			defer server.Close()

			fileService, err := file.NewGCFSService("test", server.Client(), server.URL+"/", "")
			if err != nil {
				t.Fatalf("NewGCFSService() error = %v", err)
			}
			cs := initTestController(t).(*controllerServer)
			cs.config.features.FeatureVolumePools = &FeatureVolumePools{Enabled: true, QuotaEnabled: true}
			cs.config.fileService = fileService

			if tc.deleteVolume {
				_, err = cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: volumeID})
			} else {
				_, err = cs.CreateVolume(ctx, &csi.CreateVolumeRequest{
					Name:               "test-vol",
					Parameters:         map[string]string{paramKeyVolumePool: volumePoolPath},
					VolumeCapabilities: volumeCapabilities,
					CapacityRange:      &csi.CapacityRange{RequiredBytes: 5 * util.Gb},
				})
			}
			if code := status.Code(err); code != tc.wantCode {
				t.Fatalf("error = %v (code %v), want code %v", err, code, tc.wantCode)
			}
			msg := status.Convert(err).Message()
			if !strings.Contains(msg, tc.wantErrContains) {
				t.Errorf("error = %v, want a message containing %q", err, tc.wantErrContains)
			}
			if tc.wantErrNotContains != "" && strings.Contains(msg, tc.wantErrNotContains) {
				t.Errorf("error = %v, want a message not containing %q", err, tc.wantErrNotContains)
			}
			if got := deletes.Load(); got != tc.wantDeletes {
				t.Errorf("server got %d delete calls, want %d", got, tc.wantDeletes)
			}
		})
	}
}

// volumePoolTestService wraps the fake file service. Tests can replace single
// Volume Pool calls, and the wrapper counts how often each call is made.
type volumePoolTestService struct {
	file.Service
	getVolume    func(ctx context.Context, name string) (*file.PoolVolume, error)
	createVolume func(ctx context.Context, parentPool, volumeID string, quotaMib int64) (*file.PoolVolume, error)
	deleteVolume func(ctx context.Context, name string) error
	mu           sync.Mutex
	calls        map[string]int
	createErr    error // the error of the last CreateVolumePoolVolume call
}

func (s *volumePoolTestService) count(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[call]++
}

func (s *volumePoolTestService) GetVolumePoolVolume(ctx context.Context, name string) (*file.PoolVolume, error) {
	s.count("GetVolumePoolVolume")
	if s.getVolume != nil {
		return s.getVolume(ctx, name)
	}
	return s.Service.GetVolumePoolVolume(ctx, name)
}

func (s *volumePoolTestService) CreateVolumePoolVolume(ctx context.Context, parentPool, volumeID string, quotaMib int64) (*file.PoolVolume, error) {
	s.count("CreateVolumePoolVolume")
	create := s.Service.CreateVolumePoolVolume
	if s.createVolume != nil {
		create = s.createVolume
	}
	vol, err := create(ctx, parentPool, volumeID, quotaMib)
	s.mu.Lock()
	s.createErr = err
	s.mu.Unlock()
	return vol, err
}

func (s *volumePoolTestService) DeleteVolumePoolVolume(ctx context.Context, name string) error {
	s.count("DeleteVolumePoolVolume")
	if s.deleteVolume != nil {
		return s.deleteVolume(ctx, name)
	}
	return s.Service.DeleteVolumePoolVolume(ctx, name)
}

// newVolumePoolTestController returns a controller with the Volume Pools feature
// enabled and a volumePoolTestService, wrapping the fake, as its file service.
func newVolumePoolTestController(t *testing.T) (*controllerServer, *volumePoolTestService) {
	t.Helper()
	cs := initTestController(t).(*controllerServer)
	cs.config.features.FeatureVolumePools = &FeatureVolumePools{Enabled: true}
	fs := &volumePoolTestService{Service: cs.config.fileService, calls: map[string]int{}}
	cs.config.fileService = fs
	return cs, fs
}

// newVolumePoolCreateRequest returns a CreateVolume request for the volume name
// in the Volume Pool pool, with one single-node-writer mount capability.
func newVolumePoolCreateRequest(name, pool string) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name:       name,
		Parameters: map[string]string{paramKeyVolumePool: pool},
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
	}
}

func TestCreateVolume_VolumePoolIdempotent(t *testing.T) {
	ctx := context.Background()
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	const volName = "test-volumepool-idempotent"
	volumePath := poolPath + "/volumes/" + volName
	newReq := func(pool string) *csi.CreateVolumeRequest {
		req := newVolumePoolCreateRequest(volName, pool)
		req.Parameters[paramFileProtocol] = v4_1FileProtocol
		req.Parameters[paramMountOptions] = "nconnect=8"
		req.CapacityRange = &csi.CapacityRange{RequiredBytes: 1 * util.Gb}
		return req
	}
	wantContext := map[string]string{attrIP: "10.1.1.1", attrVolume: "vol_" + volName, attrFileProtocol: v4_1FileProtocol, attrMountOptions: "nconnect=8"}

	const fullPool = "projects/test-project/locations/us-central1/volumePools/" + file.FakeVolumePoolExhausted + "-pool"
	// The create's 429 has its own message, so that the tests can tell it from
	// the GET's errors.
	const fullPoolMsg = "no free share in the pool"
	tooManyRequests := func(context.Context, string, string, int64) (*file.PoolVolume, error) {
		return nil, file.FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", fullPoolMsg)
	}
	// getFailsAfter429 makes the create fail with 429 and the GET with getErr.
	getFailsAfter429 := func(getErr error) func(*testing.T, *controllerServer, *volumePoolTestService) {
		return func(_ *testing.T, _ *controllerServer, fs *volumePoolTestService) {
			fs.createVolume = tooManyRequests
			fs.getVolume = func(context.Context, string) (*file.PoolVolume, error) { return nil, getErr }
		}
	}
	alreadyExists := func(context.Context, string, string, int64) (*file.PoolVolume, error) {
		return nil, file.FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "volume already exists")
	}
	createFirst := func(t *testing.T, cs *controllerServer, _ *volumePoolTestService) {
		if _, err := cs.CreateVolume(ctx, newReq(poolPath)); err != nil {
			t.Fatalf("first CreateVolume: %v", err)
		}
	}

	tests := []struct {
		name string
		// setup runs before the CreateVolume under test.
		setup      func(t *testing.T, cs *controllerServer, fs *volumePoolTestService)
		pool       string
		wantCode   codes.Code
		wantMsg    string // substring of the error message, if set
		wantCreate int    // CreateVolumePoolVolume calls made by the CreateVolume under test
		wantGet    int    // GetVolumePoolVolume calls made by the CreateVolume under test
		// wantCreateHTTP, if set, is the HTTP code of the create's error, to
		// show which path the fake took.
		wantCreateHTTP int
	}{
		{
			name:       "new volume is created without a lookup",
			wantCreate: 1,
		},
		{
			name:           "existing volume is looked up after ALREADY_EXISTS",
			setup:          createFirst,
			wantCreate:     1,
			wantGet:        1,
			wantCreateHTTP: http.StatusConflict,
		},
		{
			// Filestore looks for a free share before it checks the name, so in
			// a full pool a create for an existing name gets HTTP 429
			// RESOURCE_EXHAUSTED instead of ALREADY_EXISTS.
			name: "existing volume in a full pool is looked up after 429",
			setup: func(t *testing.T, cs *controllerServer, fs *volumePoolTestService) {
				createFirst(t, cs, fs)
				fs.createVolume = tooManyRequests
			},
			wantCreate: 1,
			wantGet:    1,
		},
		{
			// The same through the fake, which, like Filestore, fails a create
			// in a full pool with 429 even for an existing name.
			name: "existing volume in a pool the fake reports as full",
			setup: func(t *testing.T, _ *controllerServer, fs *volumePoolTestService) {
				if err := file.FakeAddVolumePoolVolume(fs.Service, &file.PoolVolume{
					Name:      fullPool + "/volumes/" + volName,
					IpAddress: "10.1.1.1",
					MountName: "vol_" + volName,
					State:     file.VolumePoolVolumeStateHot,
				}); err != nil {
					t.Fatalf("failed to add volume: %v", err)
				}
			},
			pool:           fullPool,
			wantCreate:     1,
			wantGet:        1,
			wantCreateHTTP: http.StatusTooManyRequests,
		},
		{
			// The 429 is returned, not the lookup's 404.
			name:           "new volume in a full pool keeps the 429 mapping",
			pool:           fullPool,
			wantCode:       codes.ResourceExhausted,
			wantMsg:        "no available volumes in the pool",
			wantCreate:     1,
			wantGet:        1,
			wantCreateHTTP: http.StatusTooManyRequests,
		},
		{
			name:       "GET 403 after 429 returns the 429",
			setup:      getFailsAfter429(file.FakeVolumePoolError(http.StatusForbidden, "PERMISSION_DENIED", "permission denied")),
			wantCode:   codes.ResourceExhausted,
			wantMsg:    fullPoolMsg,
			wantCreate: 1,
			wantGet:    1,
		},
		{
			name:       "GET 500 after 429 returns the 429",
			setup:      getFailsAfter429(file.FakeVolumePoolError(http.StatusInternalServerError, "INTERNAL", "internal error")),
			wantCode:   codes.ResourceExhausted,
			wantMsg:    fullPoolMsg,
			wantCreate: 1,
			wantGet:    1,
		},
		{
			name:       "GET 503 after 429 returns the 429",
			setup:      getFailsAfter429(file.FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "service unavailable")),
			wantCode:   codes.ResourceExhausted,
			wantMsg:    fullPoolMsg,
			wantCreate: 1,
			wantGet:    1,
		},
		{
			name:       "GET 429 after 429 returns the 429",
			setup:      getFailsAfter429(file.FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "rate limit exceeded")),
			wantCode:   codes.ResourceExhausted,
			wantMsg:    fullPoolMsg,
			wantCreate: 1,
			wantGet:    1,
		},
		{
			name:       "GET timeout after 429 returns the 429",
			setup:      getFailsAfter429(fmt.Errorf("get volume: %w", context.DeadlineExceeded)),
			wantCode:   codes.ResourceExhausted,
			wantMsg:    fullPoolMsg,
			wantCreate: 1,
			wantGet:    1,
		},
		{
			name:       "GET canceled after 429 returns the 429",
			setup:      getFailsAfter429(context.Canceled),
			wantCode:   codes.ResourceExhausted,
			wantMsg:    fullPoolMsg,
			wantCreate: 1,
			wantGet:    1,
		},
		{
			name:       "GET non-HTTP error after 429 returns the 429",
			setup:      getFailsAfter429(errors.New("connection reset by peer")),
			wantCode:   codes.ResourceExhausted,
			wantMsg:    fullPoolMsg,
			wantCreate: 1,
			wantGet:    1,
		},
		{
			// The same through the fake: a full pool, and a GET that fails
			// with 403.
			name:           "GET 403 after 429 from the fake returns the 429",
			pool:           "projects/test-project/locations/us-central1/volumePools/" + file.FakeVolumePoolExhausted + "-" + file.FakeVolumePoolGetForbidden + "-pool",
			wantCode:       codes.ResourceExhausted,
			wantMsg:        "no available volumes in the pool",
			wantCreate:     1,
			wantGet:        1,
			wantCreateHTTP: http.StatusTooManyRequests,
		},
		{
			name: "ALREADY_EXISTS for a volume that is not found is retryable",
			setup: func(_ *testing.T, _ *controllerServer, fs *volumePoolTestService) {
				fs.createVolume = alreadyExists
			},
			wantCode:   codes.Aborted,
			wantMsg:    "reported as existing but is not found",
			wantCreate: 1,
			wantGet:    1,
		},
		{
			name: "lookup error after ALREADY_EXISTS keeps its mapping",
			setup: func(t *testing.T, _ *controllerServer, fs *volumePoolTestService) {
				forbiddenPool := "projects/test-project/locations/us-central1/volumePools/" + file.FakeVolumePoolGetForbidden + "-pool"
				if _, err := fs.Service.CreateVolumePoolVolume(ctx, forbiddenPool, volName, 0); err != nil {
					t.Fatalf("failed to create volume: %v", err)
				}
			},
			pool:       "projects/test-project/locations/us-central1/volumePools/" + file.FakeVolumePoolGetForbidden + "-pool",
			wantCode:   codes.PermissionDenied,
			wantCreate: 1,
			wantGet:    1,
		},
		{
			name: "lookup error 429 after ALREADY_EXISTS keeps its mapping",
			setup: func(_ *testing.T, _ *controllerServer, fs *volumePoolTestService) {
				fs.createVolume = alreadyExists
				fs.getVolume = func(context.Context, string) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "rate limit exceeded")
				}
			},
			wantCode:   codes.ResourceExhausted,
			wantCreate: 1,
			wantGet:    1,
		},
		{
			// Only an HTTP 404 means "missing"; an error that merely mentions
			// NOT_FOUND must not be reported as a volume that went away.
			name: "lookup error mentioning NOT_FOUND is not a missing volume",
			setup: func(_ *testing.T, _ *controllerServer, fs *volumePoolTestService) {
				fs.createVolume = alreadyExists
				fs.getVolume = func(context.Context, string) (*file.PoolVolume, error) {
					return nil, errors.New("transport failure: NOT_FOUND in proxy response")
				}
			},
			wantCode:   codes.NotFound,
			wantCreate: 1,
			wantGet:    1,
		},
		{
			name:       "409 ABORTED is retryable without a lookup",
			pool:       "projects/test-project/locations/us-central1/volumePools/" + file.FakeVolumePoolContended + "-pool",
			wantCode:   codes.Aborted,
			wantCreate: 1,
		},
		{
			name: "other create errors keep their mapping without a lookup",
			setup: func(_ *testing.T, _ *controllerServer, fs *volumePoolTestService) {
				fs.createVolume = func(context.Context, string, string, int64) (*file.PoolVolume, error) {
					return nil, file.FakeVolumePoolError(http.StatusForbidden, "PERMISSION_DENIED", "permission denied")
				}
			},
			wantCode:   codes.PermissionDenied,
			wantCreate: 1,
		},
		{
			name: "another operation on the volume is in progress",
			setup: func(_ *testing.T, cs *controllerServer, _ *volumePoolTestService) {
				cs.config.volumeLocks.TryAcquire(volumePath)
			},
			wantCode: codes.Aborted,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newVolumePoolTestController(t)
			if tc.setup != nil {
				tc.setup(t, cs, fs)
			}
			pool := tc.pool
			if pool == "" {
				pool = poolPath
			}
			fs.calls = map[string]int{}

			resp, err := cs.CreateVolume(ctx, newReq(pool))
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("got error code %v, want %v (error: %v)", got, tc.wantCode, err)
			}
			if tc.wantMsg != "" && !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
				t.Errorf("error message %q does not contain %q", status.Convert(err).Message(), tc.wantMsg)
			}
			if got := fs.calls["CreateVolumePoolVolume"]; got != tc.wantCreate {
				t.Errorf("CreateVolumePoolVolume called %d times, want %d", got, tc.wantCreate)
			}
			if got := fs.calls["GetVolumePoolVolume"]; got != tc.wantGet {
				t.Errorf("GetVolumePoolVolume called %d times, want %d", got, tc.wantGet)
			}
			if tc.wantCreateHTTP != 0 {
				var googleErr *googleapi.Error
				if !errors.As(fs.createErr, &googleErr) || googleErr.Code != tc.wantCreateHTTP {
					t.Errorf("create error = %v, want HTTP %d", fs.createErr, tc.wantCreateHTTP)
				}
			}
			if tc.wantCode != codes.OK {
				return
			}
			if got, want := resp.GetVolume().GetVolumeId(), buildVolumePoolVolumeID(pool, volName, ""); got != want {
				t.Errorf("got volume ID %q, want %q", got, want)
			}
			if got, want := resp.GetVolume().GetCapacityBytes(), int64(1*util.Gb); got != want {
				t.Errorf("got capacity %d, want %d", got, want)
			}
			if diff := cmp.Diff(wantContext, resp.GetVolume().GetVolumeContext()); diff != "" {
				t.Errorf("unexpected volume context (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("repeated CreateVolume returns the same response", func(t *testing.T) {
		cs, _ := newVolumePoolTestController(t)
		first, err := cs.CreateVolume(ctx, newReq(poolPath))
		if err != nil {
			t.Fatalf("first CreateVolume: %v", err)
		}
		second, err := cs.CreateVolume(ctx, newReq(poolPath))
		if err != nil {
			t.Fatalf("repeated CreateVolume: %v", err)
		}
		if !proto.Equal(first.GetVolume(), second.GetVolume()) {
			t.Errorf("repeated CreateVolume returned %v, want %v", second.GetVolume(), first.GetVolume())
		}
	})
}

// TestCreateVolume_VolumePoolVolumeState checks that CreateVolume returns only a
// volume that can be mounted, whether the volume already existed or was just
// created.
func TestCreateVolume_VolumePoolVolumeState(t *testing.T) {
	ctx := context.Background()
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	states := []struct {
		name          string
		state         string
		mountPoint    bool
		ipOnly        bool // the mount point has an IP but no mount name
		mountNameOnly bool // the mount point has a mount name but no IP
		wantCode      codes.Code
		wantMsg       string // substring of the error message, if set
	}{
		{name: "HOT", state: file.VolumePoolVolumeStateHot, mountPoint: true},
		{name: "unspecified", state: file.VolumePoolVolumeStateUnspecified, mountPoint: true},
		{name: "no state reported", state: "", mountPoint: true},
		{name: "unspecified without a mount point", state: file.VolumePoolVolumeStateUnspecified, wantCode: codes.Aborted},
		{name: "HOT without a mount point", state: file.VolumePoolVolumeStateHot, wantCode: codes.Aborted, wantMsg: "has no mount point yet"},
		{name: "HOT with an IP but no mount name", state: file.VolumePoolVolumeStateHot, ipOnly: true, wantCode: codes.Aborted},
		{name: "HOT with a mount name but no IP", state: file.VolumePoolVolumeStateHot, mountNameOnly: true, wantCode: codes.Aborted},
		{name: "unknown state with a mount point", state: "DELETING", mountPoint: true, wantCode: codes.Aborted, wantMsg: `in state "DELETING", which can't be mounted`},
		{name: "CREATING", state: file.VolumePoolVolumeStateCreating, wantCode: codes.Aborted},
		{name: "WARM", state: file.VolumePoolVolumeStateWarm, wantCode: codes.FailedPrecondition},
		{name: "COLD", state: file.VolumePoolVolumeStateCold, wantCode: codes.FailedPrecondition},
	}
	// createErr is the create's error for an existing volume, which is then
	// looked up; nil: the create returns a new volume.
	for _, mode := range []struct {
		name      string
		createErr error
	}{
		{name: "new"},
		{name: "existing after 409 ALREADY_EXISTS", createErr: file.FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "volume already exists")},
		{name: "existing after 429 RESOURCE_EXHAUSTED", createErr: file.FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "rate limit exceeded")},
	} {
		for _, st := range states {
			t.Run(mode.name+"/"+st.name, func(t *testing.T) {
				cs, fs := newVolumePoolTestController(t)
				vol := func(name string) *file.PoolVolume {
					v := &file.PoolVolume{Name: name, State: st.state}
					if st.mountPoint {
						v.IpAddress, v.MountName = "10.1.1.9", "vol_state"
					}
					if st.ipOnly {
						v.IpAddress = "10.1.1.9"
					}
					if st.mountNameOnly {
						v.MountName = "vol_state"
					}
					return v
				}
				if mode.createErr != nil {
					fs.createVolume = func(context.Context, string, string, int64) (*file.PoolVolume, error) { return nil, mode.createErr }
					fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) { return vol(name), nil }
				} else {
					fs.createVolume = func(_ context.Context, parent, id string, _ int64) (*file.PoolVolume, error) {
						return vol(parent + "/volumes/" + id), nil
					}
				}
				// A volume that this call created WARM is deleted, and the
				// call returns Aborted. No other volume is ever deleted.
				wantCode, wantMsg, wantDeletes := st.wantCode, st.wantMsg, 0
				if mode.createErr == nil && st.state == file.VolumePoolVolumeStateWarm {
					wantCode, wantMsg, wantDeletes = codes.Aborted, "was created WARM", 1
				}
				_, err := cs.CreateVolume(ctx, newVolumePoolCreateRequest("state-vol", poolPath))
				if got := status.Code(err); got != wantCode {
					t.Errorf("got error code %v, want %v (error: %v)", got, wantCode, err)
				}
				if wantMsg != "" && !strings.Contains(status.Convert(err).Message(), wantMsg) {
					t.Errorf("error message %q does not contain %q", status.Convert(err).Message(), wantMsg)
				}
				if got, want := fs.calls["GetVolumePoolVolume"], map[bool]int{true: 1}[mode.createErr != nil]; got != want {
					t.Errorf("GetVolumePoolVolume called %d times, want %d", got, want)
				}
				if got := fs.calls["DeleteVolumePoolVolume"]; got != wantDeletes {
					t.Errorf("DeleteVolumePoolVolume called %d times, want %d", got, wantDeletes)
				}
			})
		}
	}
}

// TestCreateVolume_VolumePoolHTTP runs CreateVolume against the real Filestore
// client and an HTTP server that returns Filestore-style responses.
func TestCreateVolume_VolumePoolHTTP(t *testing.T) {
	ctx := context.Background()
	const (
		poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
		volName  = "pvc-123"
	)
	volumePath := poolPath + "/volumes/" + volName
	hot := map[string]any{
		"name":       volumePath,
		"state":      "HOT",
		"quotaMib":   "1024",
		"mountPoint": map[string]any{"ipAddress": "10.0.0.5", "mountName": "share_abc"},
	}
	errorBody := func(code int, canonicalStatus string) json.RawMessage {
		return json.RawMessage(file.FakeVolumePoolError(code, canonicalStatus, "test error").Body)
	}
	type response struct {
		code int
		body any // encoded as JSON; nil: no body
	}
	notFound := response{http.StatusNotFound, errorBody(http.StatusNotFound, "NOT_FOUND")}
	alreadyExists := response{http.StatusConflict, errorBody(http.StatusConflict, "ALREADY_EXISTS")}
	// The create's 429 has its own message, so that the tests can tell it from
	// the GET's errors.
	const fullPoolMsg = "no free share in the pool"
	exhausted := response{http.StatusTooManyRequests, json.RawMessage(file.FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", fullPoolMsg).Body)}

	tests := []struct {
		name   string
		create response   // response to the create, which comes first
		gets   []response // responses to the GET requests that follow, in order
		// delete is the response to the DELETE of a volume that the create
		// returned WARM; nil: the test expects no DELETE.
		delete  *response
		want    codes.Code
		wantMsg string // substring of the error message, if set
	}{
		{
			name:   "new volume is created without a lookup",
			create: response{http.StatusOK, hot},
		},
		{
			name:   "409 ALREADY_EXISTS then the volume is found",
			create: alreadyExists,
			gets:   []response{{http.StatusOK, hot}},
		},
		{
			// A full pool fails a create for an existing name with 429.
			name:   "429 RESOURCE_EXHAUSTED then the volume is found",
			create: exhausted,
			gets:   []response{{http.StatusOK, hot}},
		},
		{
			name:    "429 RESOURCE_EXHAUSTED for a new volume keeps its mapping",
			create:  exhausted,
			gets:    []response{notFound},
			want:    codes.ResourceExhausted,
			wantMsg: fullPoolMsg,
		},
		{
			// A failed GET after a 429 returns the 429.
			name:    "429 RESOURCE_EXHAUSTED then 403 on get",
			create:  exhausted,
			gets:    []response{{http.StatusForbidden, errorBody(http.StatusForbidden, "PERMISSION_DENIED")}},
			want:    codes.ResourceExhausted,
			wantMsg: fullPoolMsg,
		},
		{
			name:    "429 RESOURCE_EXHAUSTED then 500 on get",
			create:  exhausted,
			gets:    []response{{http.StatusInternalServerError, errorBody(http.StatusInternalServerError, "INTERNAL")}},
			want:    codes.ResourceExhausted,
			wantMsg: fullPoolMsg,
		},
		{
			name:    "429 RESOURCE_EXHAUSTED then 429 on get",
			create:  exhausted,
			gets:    []response{{http.StatusTooManyRequests, errorBody(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED")}},
			want:    codes.ResourceExhausted,
			wantMsg: fullPoolMsg,
		},
		{
			name:   "429 RESOURCE_EXHAUSTED then a WARM volume",
			create: exhausted,
			gets:   []response{{http.StatusOK, map[string]any{"name": volumePath, "state": "WARM"}}},
			want:   codes.FailedPrecondition,
		},
		{
			name:   "429 RESOURCE_EXHAUSTED then a CREATING volume",
			create: exhausted,
			gets:   []response{{http.StatusOK, map[string]any{"name": volumePath, "state": "CREATING"}}},
			want:   codes.Aborted,
		},
		{
			name:   "409 ABORTED is retryable without a lookup",
			create: response{http.StatusConflict, errorBody(http.StatusConflict, "ABORTED")},
			want:   codes.Aborted,
		},
		{
			name:   "409 ALREADY_EXISTS then 404 is retryable",
			create: alreadyExists,
			gets:   []response{notFound},
			want:   codes.Aborted,
		},
		{
			name:   "409 ALREADY_EXISTS then 429 on get",
			create: alreadyExists,
			gets:   []response{exhausted},
			want:   codes.ResourceExhausted,
		},
		{
			name:   "409 ALREADY_EXISTS then 403 on get",
			create: alreadyExists,
			gets:   []response{{http.StatusForbidden, errorBody(http.StatusForbidden, "PERMISSION_DENIED")}},
			want:   codes.PermissionDenied,
		},
		{
			name:   "409 ALREADY_EXISTS then a WARM volume",
			create: alreadyExists,
			gets:   []response{{http.StatusOK, map[string]any{"name": volumePath, "state": "WARM"}}},
			want:   codes.FailedPrecondition,
		},
		{
			name:   "409 ALREADY_EXISTS then a CREATING volume",
			create: alreadyExists,
			gets:   []response{{http.StatusOK, map[string]any{"name": volumePath, "state": "CREATING"}}},
			want:   codes.Aborted,
		},
		{
			// An unexpected 2xx must not look like "not found".
			name:   "409 ALREADY_EXISTS then an unexpected 204 on get",
			create: alreadyExists,
			gets:   []response{{http.StatusNoContent, nil}},
			want:   codes.Internal,
		},
		{
			name:   "new volume created WARM is deleted",
			create: response{http.StatusOK, map[string]any{"name": volumePath, "state": "WARM"}},
			delete: &response{http.StatusOK, map[string]any{}},
			want:   codes.Aborted,
		},
		{
			name:   "new volume created WARM that is already gone",
			create: response{http.StatusOK, map[string]any{"name": volumePath, "state": "WARM"}},
			delete: &notFound,
			want:   codes.Aborted,
		},
		{
			name:   "new volume created WARM whose delete fails",
			create: response{http.StatusOK, map[string]any{"name": volumePath, "state": "WARM"}},
			delete: &response{http.StatusBadRequest, errorBody(http.StatusBadRequest, "FAILED_PRECONDITION")},
			want:   codes.FailedPrecondition,
		},
		{
			name:   "409 without status keeps the default mapping without a lookup",
			create: response{http.StatusConflict, map[string]any{"error": map[string]any{"code": http.StatusConflict, "message": "conflict"}}},
			want:   codes.Internal,
		},
		{
			name:   "400 FAILED_PRECONDITION on create without a lookup",
			create: response{http.StatusBadRequest, errorBody(http.StatusBadRequest, "FAILED_PRECONDITION")},
			want:   codes.FailedPrecondition,
		},
		{
			name:   "400 INVALID_ARGUMENT on create keeps its mapping",
			create: response{http.StatusBadRequest, errorBody(http.StatusBadRequest, "INVALID_ARGUMENT")},
			want:   codes.InvalidArgument,
		},
		{
			name:   "409 FAILED_PRECONDITION on create keeps the default mapping",
			create: response{http.StatusConflict, errorBody(http.StatusConflict, "FAILED_PRECONDITION")},
			want:   codes.Internal,
		},
		{
			name:   "403 on create keeps its mapping without a lookup",
			create: response{http.StatusForbidden, errorBody(http.StatusForbidden, "PERMISSION_DENIED")},
			want:   codes.PermissionDenied,
		},
		{
			// An unexpected 2xx must not look like success.
			name:   "create returns an unexpected 202",
			create: response{http.StatusAccepted, hot},
			want:   codes.Internal,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gets, creates, deletes int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				resp := response{http.StatusBadRequest, errorBody(http.StatusBadRequest, "INVALID_ARGUMENT")}
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta1/"+poolPath+"/volumes" && r.URL.Query().Get("volumeId") == volName && creates == 0:
					creates++
					resp = tc.create
				// A GET is expected only after the create.
				case r.Method == http.MethodGet && r.URL.Path == "/v1beta1/"+volumePath && creates == 1 && gets < len(tc.gets):
					resp = tc.gets[gets]
					gets++
				// A DELETE is expected only for a volume the create returned
				// WARM, never after 409 or 429.
				case r.Method == http.MethodDelete && r.URL.Path == "/v1beta1/"+volumePath && creates == 1 && tc.delete != nil && deletes == 0:
					resp = *tc.delete
					deletes++
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(resp.code)
				if resp.body == nil {
					return
				}
				if err := json.NewEncoder(w).Encode(resp.body); err != nil {
					t.Errorf("failed to write response: %v", err)
				}
			}))
			defer server.Close()

			fileService, err := file.NewGCFSService("test", server.Client(), server.URL+"/", "")
			if err != nil {
				t.Fatalf("failed to create Filestore service: %v", err)
			}
			cs := initTestController(t).(*controllerServer)
			cs.config.features.FeatureVolumePools = &FeatureVolumePools{Enabled: true}
			cs.config.fileService = fileService

			resp, err := cs.CreateVolume(ctx, newVolumePoolCreateRequest(volName, poolPath))
			if got := status.Code(err); got != tc.want {
				t.Fatalf("got error code %v, want %v (error: %v)", got, tc.want, err)
			}
			if tc.wantMsg != "" && !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
				t.Errorf("error message %q does not contain %q", status.Convert(err).Message(), tc.wantMsg)
			}
			if gets != len(tc.gets) {
				t.Errorf("got %d GET requests, want %d", gets, len(tc.gets))
			}
			if creates != 1 {
				t.Errorf("got %d create requests, want 1", creates)
			}
			if wantDeletes := map[bool]int{true: 1}[tc.delete != nil]; deletes != wantDeletes {
				t.Errorf("got %d DELETE requests, want %d", deletes, wantDeletes)
			}
			if tc.want != codes.OK {
				return
			}
			if got, want := resp.GetVolume().GetVolumeId(), buildVolumePoolVolumeID(poolPath, volName, ""); got != want {
				t.Errorf("got volume ID %q, want %q", got, want)
			}
			wantContext := map[string]string{attrIP: "10.0.0.5", attrVolume: "share_abc", attrFileProtocol: v3FileProtocol}
			if diff := cmp.Diff(wantContext, resp.GetVolume().GetVolumeContext()); diff != "" {
				t.Errorf("unexpected volume context (-want +got):\n%s", diff)
			}
		})
	}
}

// TestCreateVolume_VolumePoolWarmCleanup checks the delete of a volume that
// CreateVolume created WARM: its result, its context, and that it runs once,
// under the volume's lock.
func TestCreateVolume_VolumePoolWarmCleanup(t *testing.T) {
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	const volName = "warm-vol"
	volumePath := poolPath + "/volumes/" + volName
	createdWarm := func(_ context.Context, parent, id string, _ int64) (*file.PoolVolume, error) {
		return &file.PoolVolume{Name: parent + "/volumes/" + id, State: file.VolumePoolVolumeStateWarm}, nil
	}

	for _, tc := range []struct {
		name string
		// responseName, if set, is the volume name in the create's response.
		responseName string
		deleteErr    error
		wantCode     codes.Code
		wantMsg      string
	}{
		{name: "deleted", wantCode: codes.Aborted, wantMsg: "was deleted; retry"},
		// The requested volume is deleted, whatever name the response has.
		{name: "deletes the requested volume, not the response's name", responseName: poolPath + "/volumes/other-vol", wantCode: codes.Aborted, wantMsg: "was deleted; retry"},
		{name: "already gone (404)", deleteErr: file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found"), wantCode: codes.Aborted, wantMsg: "was deleted; retry"},
		{name: "delete fails with 500", deleteErr: file.FakeVolumePoolError(http.StatusInternalServerError, "INTERNAL", "backend error"), wantCode: codes.FailedPrecondition, wantMsg: "backend error"},
		{name: "delete fails with 400 FAILED_PRECONDITION", deleteErr: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "another operation is in progress"), wantCode: codes.FailedPrecondition, wantMsg: "another operation is in progress"},
		{name: "delete times out", deleteErr: fmt.Errorf("delete volume: %w", context.DeadlineExceeded), wantCode: codes.FailedPrecondition, wantMsg: "deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newVolumePoolTestController(t)
			fs.createVolume = createdWarm
			if tc.responseName != "" {
				fs.createVolume = func(context.Context, string, string, int64) (*file.PoolVolume, error) {
					return &file.PoolVolume{Name: tc.responseName, State: file.VolumePoolVolumeStateWarm}, nil
				}
			}
			var deleted []string
			fs.deleteVolume = func(_ context.Context, name string) error {
				deleted = append(deleted, name)
				return tc.deleteErr
			}
			_, err := cs.CreateVolume(context.Background(), newVolumePoolCreateRequest(volName, poolPath))
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("got error code %v, want %v (error: %v)", got, tc.wantCode, err)
			}
			if !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
				t.Errorf("error message %q does not contain %q", status.Convert(err).Message(), tc.wantMsg)
			}
			if len(deleted) != 1 || deleted[0] != volumePath {
				t.Errorf("deleted %q, want exactly [%q]", deleted, volumePath)
			}
			if got := fs.calls["GetVolumePoolVolume"]; got != 0 {
				t.Errorf("GetVolumePoolVolume called %d times, want 0", got)
			}
		})
	}

	t.Run("delete gets a live context with a deadline after the request is canceled", func(t *testing.T) {
		cs, fs := newVolumePoolTestController(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// The CO gives up right after the create.
		fs.createVolume = func(c context.Context, parent, id string, quotaMib int64) (*file.PoolVolume, error) {
			cancel()
			return createdWarm(c, parent, id, quotaMib)
		}
		var ctxErr error
		var deadline time.Time
		var hasDeadline bool
		fs.deleteVolume = func(c context.Context, _ string) error {
			ctxErr = c.Err()
			deadline, hasDeadline = c.Deadline()
			return nil
		}
		start := time.Now()
		if _, err := cs.CreateVolume(ctx, newVolumePoolCreateRequest(volName, poolPath)); status.Code(err) != codes.Aborted {
			t.Fatalf("CreateVolume error = %v, want Aborted", err)
		}
		end := time.Now()
		if ctxErr != nil {
			t.Errorf("delete context error = %v, want a live context", ctxErr)
		}
		if !hasDeadline {
			t.Fatal("delete context has no deadline")
		}
		// The delete started after CreateVolume was called and before it
		// returned, so its 15 s deadline is at most 15 s after the return and
		// more than 14 s after the call.
		if d := deadline.Sub(end); d <= 0 || d > 15*time.Second {
			t.Errorf("delete context deadline is %v after CreateVolume returned, want more than 0 and at most 15s", d)
		}
		if d := deadline.Sub(start); d <= 14*time.Second {
			t.Errorf("delete context deadline is %v after CreateVolume was called, want more than 14s", d)
		}
	})

	t.Run("lock is held during the delete and released after it", func(t *testing.T) {
		cs, fs := newVolumePoolTestController(t)
		fs.createVolume = createdWarm
		entered := make(chan struct{})
		release := make(chan struct{})
		var deletes atomic.Int32
		fs.deleteVolume = func(context.Context, string) error {
			if deletes.Add(1) == 1 {
				close(entered)
				<-release
			}
			return nil
		}
		held := make(chan error, 1)
		go func() {
			_, err := cs.CreateVolume(context.Background(), newVolumePoolCreateRequest(volName, poolPath))
			held <- err
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("CreateVolume did not reach the delete")
		}
		if _, err := cs.CreateVolume(context.Background(), newVolumePoolCreateRequest(volName, poolPath)); status.Code(err) != codes.Aborted || strings.Contains(status.Convert(err).Message(), "WARM") {
			t.Errorf("concurrent CreateVolume of the same volume: error = %v, want Aborted by the lock", err)
		}
		del := &csi.DeleteVolumeRequest{VolumeId: buildVolumePoolVolumeID(poolPath, volName, "10.1.1.1")}
		if _, err := cs.DeleteVolume(context.Background(), del); status.Code(err) != codes.Aborted {
			t.Errorf("concurrent DeleteVolume of the same volume: error = %v, want Aborted", err)
		}
		close(release)
		if err := <-held; status.Code(err) != codes.Aborted {
			t.Errorf("CreateVolume of a volume created WARM: error = %v, want Aborted", err)
		}
		if got := deletes.Load(); got != 1 {
			t.Errorf("got %d deletes, want 1", got)
		}
		// The retry gets a new volume.
		fs.createVolume = nil
		if _, err := cs.CreateVolume(context.Background(), newVolumePoolCreateRequest(volName, poolPath)); err != nil {
			t.Errorf("retried CreateVolume: %v (lock not released?)", err)
		}
	})
}

// TestVolumePoolLockReleased checks that CreateVolume and DeleteVolume release
// the per-volume lock, so that the next operation on the volume can run.
func TestVolumePoolLockReleased(t *testing.T) {
	ctx := context.Background()
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	cs, fs := newVolumePoolTestController(t)
	req := newVolumePoolCreateRequest("lock-vol", poolPath)
	resp, err := cs.CreateVolume(ctx, req)
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	if _, err := cs.CreateVolume(ctx, req); err != nil {
		t.Fatalf("second CreateVolume: %v (lock not released?)", err)
	}
	del := &csi.DeleteVolumeRequest{VolumeId: resp.GetVolume().GetVolumeId()}
	for i := 0; i < 2; i++ {
		if _, err := cs.DeleteVolume(ctx, del); err != nil {
			t.Fatalf("DeleteVolume #%d: %v (lock not released?)", i+1, err)
		}
	}
	if _, err := cs.CreateVolume(ctx, req); err != nil {
		t.Fatalf("CreateVolume after DeleteVolume: %v (lock not released?)", err)
	}
	if got := fs.calls["DeleteVolumePoolVolume"]; got != 2 {
		t.Errorf("DeleteVolumePoolVolume called %d times, want 2", got)
	}
}

func TestDeleteVolume_VolumePoolLocked(t *testing.T) {
	cs, fs := newVolumePoolTestController(t)
	cs.config.volumeLocks.TryAcquire("projects/test-project/locations/us-central1/volumePools/my-pool/volumes/test-vol")
	_, err := cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{
		VolumeId: buildVolumePoolVolumeID("projects/test-project/locations/us-central1/volumePools/my-pool", "test-vol", "10.1.1.1"),
	})
	if got := status.Code(err); got != codes.Aborted {
		t.Errorf("got error code %v, want %v (error: %v)", got, codes.Aborted, err)
	}
	if got := fs.calls["DeleteVolumePoolVolume"]; got != 0 {
		t.Errorf("DeleteVolumePoolVolume called %d times, want 0", got)
	}
}

func TestDeleteVolume_VolumePool(t *testing.T) {
	ctx := context.Background()
	validVolumePoolID := "volumepool://test-project/us-central1/my-pool/volumes/test-vol?ip=10.1.1.1"

	tests := []struct {
		name           string
		volumeID       string
		preAllocate    bool
		featureEnabled bool
		expectErr      bool
		expectCode     codes.Code // checked when expectErr is set and this is not codes.OK
	}{
		{
			name:           "successful deletion of volume pool volume",
			volumeID:       validVolumePoolID,
			preAllocate:    true,
			featureEnabled: true,
		},
		{
			name:           "idempotent deletion of non-existing volume",
			volumeID:       validVolumePoolID,
			preAllocate:    false,
			featureEnabled: true,
		},
		{
			name:           "feature disabled",
			volumeID:       validVolumePoolID,
			preAllocate:    true,
			featureEnabled: false,
			expectErr:      true,
		},
		{
			name:           "invalid composite volume id",
			volumeID:       "volumepool://invalid-id-format",
			featureEnabled: true,
			expectErr:      true,
		},
		{
			name:           "empty volume id",
			volumeID:       "",
			featureEnabled: true,
			expectErr:      true,
		},
		{
			name:           "contention (HTTP 409 ABORTED) is retryable",
			volumeID:       "volumepool://test-project/us-central1/" + file.FakeVolumePoolContended + "-pool/volumes/test-vol?ip=10.1.1.1",
			featureEnabled: true,
			expectErr:      true,
			expectCode:     codes.Aborted,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := initTestController(t).(*controllerServer)

			cs.config.features.FeatureVolumePools = &FeatureVolumePools{Enabled: tc.featureEnabled}

			if tc.preAllocate {
				_, err := cs.config.fileService.CreateVolumePoolVolume(ctx, "projects/test-project/locations/us-central1/volumePools/my-pool", "test-vol", 0)
				if err != nil {
					t.Fatalf("failed to pre-allocate volume: %v", err)
				}
			}

			req := &csi.DeleteVolumeRequest{
				VolumeId: tc.volumeID,
			}

			resp, err := cs.DeleteVolume(ctx, req)
			if tc.expectErr {
				if err == nil {
					t.Errorf("expected error, got nil response: %v", resp)
				}
				if tc.expectCode != codes.OK {
					if got := status.Code(err); got != tc.expectCode {
						t.Errorf("got error code %v, want %v (error: %v)", got, tc.expectCode, err)
					}
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if resp == nil {
				t.Fatalf("expected non-nil response")
			}
		})
	}
}

func TestVolumePoolID_ParseAndBuild(t *testing.T) {
	parentPool := "projects/my-project/locations/us-central1/volumePools/fifa-pool"
	volID := "pvc-12345-6789"
	ip := "10.10.10.10"

	builtID := buildVolumePoolVolumeID(parentPool, volID, ip)
	expectedID := "volumepool://my-project/us-central1/fifa-pool/volumes/pvc-12345-6789?ip=10.10.10.10"

	if builtID != expectedID {
		t.Errorf("buildVolumePoolVolumeID mismatch: expected %q, got %q", expectedID, builtID)
	}

	parsedParent, parsedVolID, parsedIP, err := parseVolumePoolVolumeID(builtID)
	if err != nil {
		t.Fatalf("unexpected error parsing volume ID: %v", err)
	}

	if parsedParent != parentPool {
		t.Errorf("parent mismatch: expected %q, got %q", parentPool, parsedParent)
	}
	if parsedVolID != volID {
		t.Errorf("volID mismatch: expected %q, got %q", volID, parsedVolID)
	}
	if parsedIP != ip {
		t.Errorf("IP mismatch: expected %q, got %q", ip, parsedIP)
	}
}

func TestCheckVolumePoolVolumeName(t *testing.T) {
	valid := []string{
		"pvc-00000000-0000-4000-8000-000000000001",
		"substrate-00000000-0000-4000-8000-000000000002-fs",
		"a",
		"a" + strings.Repeat("b", 62),
	}
	invalid := []string{"", ".", "..", "a/b", "?x", "#x", "x?y", "x#y", "a%2Fb", "Upper", "a_b", "-a", "a-", "1abc", "a b", "a" + strings.Repeat("b", 63)}
	for _, name := range valid {
		if err := checkVolumePoolVolumeName(name); err != nil {
			t.Errorf("checkVolumePoolVolumeName(%q) = %v, want nil", name, err)
		}
	}
	for _, name := range invalid {
		if got := status.Code(checkVolumePoolVolumeName(name)); got != codes.InvalidArgument {
			t.Errorf("checkVolumePoolVolumeName(%q) code = %v, want InvalidArgument", name, got)
		}
	}

	// CreateVolume rejects an invalid name before any API call.
	cs, fs := newVolumePoolTestController(t)
	for _, name := range []string{"..", "?x", "a/b"} {
		_, err := cs.CreateVolume(context.Background(), newVolumePoolCreateRequest(name, "projects/test-project/locations/us-central1/volumePools/my-pool"))
		if got := status.Code(err); got != codes.InvalidArgument {
			t.Errorf("CreateVolume(name %q) code = %v, want InvalidArgument", name, got)
		}
	}
	if len(fs.calls) != 0 {
		t.Errorf("CreateVolume with invalid names made API calls: %v", fs.calls)
	}
}

func TestCanonicalVolumePoolName(t *testing.T) {
	const canonical = "projects/test-project/locations/us-central1/volumePools/my-pool"
	for _, pool := range []string{
		canonical,
		canonical + "/",
		"/" + canonical,
		" " + canonical + " ",
	} {
		got, err := canonicalVolumePoolName(pool)
		if err != nil || got != canonical {
			t.Errorf("canonicalVolumePoolName(%q) = %q, %v; want %q, nil", pool, got, err, canonical)
		}
	}
	if got, err := canonicalVolumePoolName("projects/123456789/locations/us-central1-c/volumePools/p1"); err != nil || got != "projects/123456789/locations/us-central1-c/volumePools/p1" {
		t.Errorf("canonicalVolumePoolName(project number) = %q, %v", got, err)
	}
	for _, pool := range []string{
		"",
		"my-pool",
		"projects/test-project/locations/us-central1",
		"projects/test-project/locations/us-central1/volumePools/",
		"projects/test-project/locations/us-central1/volumePools/my-pool/volumes/x",
		"projects/test-project/locations/us-central1//volumePools/my-pool",
		"projects/example.com:test-project/locations/us-central1/volumePools/my-pool",
		"projects/Test-Project/locations/us-central1/volumePools/my-pool",
		"projects/test-project/locations/us-central1/volumePools/my-pool?x=y",
	} {
		if _, err := canonicalVolumePoolName(pool); status.Code(err) != codes.InvalidArgument {
			t.Errorf("canonicalVolumePoolName(%q) error = %v, want InvalidArgument", pool, err)
		}
	}
}

// TestVolumePoolLockReleasedAfterFailure checks that a failing CreateVolume or
// DeleteVolume releases the per-volume lock.
func TestVolumePoolLockReleasedAfterFailure(t *testing.T) {
	ctx := context.Background()
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	req := newVolumePoolCreateRequest("fail-vol", poolPath)
	failures := map[string]func(fs *volumePoolTestService){
		"409 ABORTED": func(fs *volumePoolTestService) {
			fs.createVolume = func(context.Context, string, string, int64) (*file.PoolVolume, error) {
				return nil, file.FakeVolumePoolError(http.StatusConflict, "ABORTED", "concurrency contention, please retry")
			}
		},
		"WARM volume": func(fs *volumePoolTestService) {
			fs.createVolume = func(_ context.Context, parent, id string, _ int64) (*file.PoolVolume, error) {
				return &file.PoolVolume{Name: parent + "/volumes/" + id, State: file.VolumePoolVolumeStateWarm}, nil
			}
		},
	}
	for name, fail := range failures {
		t.Run("CreateVolume "+name, func(t *testing.T) {
			cs, fs := newVolumePoolTestController(t)
			fail(fs)
			if _, err := cs.CreateVolume(ctx, req); err == nil {
				t.Fatal("first CreateVolume succeeded, want an error")
			}
			fs.createVolume = nil
			if _, err := cs.CreateVolume(ctx, req); err != nil {
				t.Fatalf("CreateVolume after a failure: %v (lock not released?)", err)
			}
		})
	}
	t.Run("DeleteVolume 409 ABORTED", func(t *testing.T) {
		cs, fs := newVolumePoolTestController(t)
		resp, err := cs.CreateVolume(ctx, req)
		if err != nil {
			t.Fatalf("CreateVolume: %v", err)
		}
		fs.deleteVolume = func(context.Context, string) error {
			return file.FakeVolumePoolError(http.StatusConflict, "ABORTED", "concurrency contention, please retry")
		}
		del := &csi.DeleteVolumeRequest{VolumeId: resp.GetVolume().GetVolumeId()}
		if _, err := cs.DeleteVolume(ctx, del); status.Code(err) != codes.Aborted {
			t.Fatalf("first DeleteVolume error = %v, want Aborted", err)
		}
		fs.deleteVolume = nil
		if _, err := cs.DeleteVolume(ctx, del); err != nil {
			t.Fatalf("DeleteVolume after a failure: %v (lock not released?)", err)
		}
	})
}

// TestVolumePoolLockExclusion checks that CreateVolume and DeleteVolume on the
// same volume exclude each other, even when the volume-pool parameter isn't in
// canonical form, and that another volume isn't blocked.
func TestVolumePoolLockExclusion(t *testing.T) {
	ctx := context.Background()
	const canonicalPool = "projects/test-project/locations/us-central1/volumePools/my-pool"
	newReq := func(name string) *csi.CreateVolumeRequest {
		return newVolumePoolCreateRequest(name, canonicalPool+"/")
	}
	cs, fs := newVolumePoolTestController(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	// Block only the first create of held-vol, so that a missing lock makes the
	// concurrent create below succeed (and fail the test) instead of hanging.
	var heldCreates atomic.Int32
	fs.createVolume = func(ctx context.Context, parent, id string, quotaMib int64) (*file.PoolVolume, error) {
		if id == "held-vol" && heldCreates.Add(1) == 1 {
			close(entered)
			<-release
		}
		return fs.Service.CreateVolumePoolVolume(ctx, parent, id, quotaMib)
	}

	held := make(chan error, 1)
	go func() {
		_, err := cs.CreateVolume(ctx, newReq("held-vol"))
		held <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("CreateVolume did not reach the create call")
	}

	if _, err := cs.CreateVolume(ctx, newReq("held-vol")); status.Code(err) != codes.Aborted {
		t.Errorf("concurrent CreateVolume of the same volume: error = %v, want Aborted", err)
	}
	del := &csi.DeleteVolumeRequest{VolumeId: buildVolumePoolVolumeID(canonicalPool, "held-vol", "10.1.1.1")}
	if _, err := cs.DeleteVolume(ctx, del); status.Code(err) != codes.Aborted {
		t.Errorf("concurrent DeleteVolume of the same volume: error = %v, want Aborted", err)
	}
	if _, err := cs.CreateVolume(ctx, newReq("other-vol")); err != nil {
		t.Errorf("CreateVolume of another volume: %v, want success", err)
	}

	close(release)
	if err := <-held; err != nil {
		t.Errorf("held CreateVolume: %v", err)
	}
	if _, err := cs.DeleteVolume(ctx, del); err != nil {
		t.Errorf("DeleteVolume after CreateVolume finished: %v", err)
	}
}

// TestDeleteVolume_VolumePoolHTTP runs DeleteVolume against the real Filestore
// client and an HTTP server that returns Filestore-style responses.
func TestDeleteVolume_VolumePoolHTTP(t *testing.T) {
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	errorBody := func(code int, canonicalStatus string) string {
		return file.FakeVolumePoolError(code, canonicalStatus, "test error").Body
	}
	tests := []struct {
		name string
		code int
		body string
		want codes.Code
	}{
		{name: "200", code: http.StatusOK, body: "{}"},
		{name: "204", code: http.StatusNoContent},
		// The client returns the 404, without an error reason, and the handler
		// treats it as already deleted.
		{name: "404 is success", code: http.StatusNotFound, body: errorBody(http.StatusNotFound, "NOT_FOUND")},
		{name: "409 ABORTED is retryable", code: http.StatusConflict, body: errorBody(http.StatusConflict, "ABORTED"), want: codes.Aborted},
		{name: "other 409 keeps the default mapping", code: http.StatusConflict, body: errorBody(http.StatusConflict, "FAILED_PRECONDITION"), want: codes.Internal},
		{name: "400 FAILED_PRECONDITION", code: http.StatusBadRequest, body: errorBody(http.StatusBadRequest, "FAILED_PRECONDITION"), want: codes.FailedPrecondition},
		{name: "400 INVALID_ARGUMENT keeps its mapping", code: http.StatusBadRequest, body: errorBody(http.StatusBadRequest, "INVALID_ARGUMENT"), want: codes.InvalidArgument},
		{name: "unexpected 202", code: http.StatusAccepted, body: "{}", want: codes.Internal},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var deletes int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete || r.URL.Path != "/v1beta1/"+poolPath+"/volumes/pvc-1" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				deletes++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			fileService, err := file.NewGCFSService("test", server.Client(), server.URL+"/", "")
			if err != nil {
				t.Fatalf("failed to create Filestore service: %v", err)
			}
			cs := initTestController(t).(*controllerServer)
			cs.config.features.FeatureVolumePools = &FeatureVolumePools{Enabled: true}
			cs.config.fileService = fileService
			_, err = cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: buildVolumePoolVolumeID(poolPath, "pvc-1", "10.0.0.5")})
			if got := status.Code(err); got != tc.want {
				t.Errorf("got error code %v, want %v (error: %v)", got, tc.want, err)
			}
			if deletes != 1 {
				t.Errorf("got %d DELETE requests, want 1", deletes)
			}
		})
	}
}

// TestDeleteVolume_VolumePoolInvalidID checks that DeleteVolume rejects a
// volume ID whose name or pool part isn't valid, before any API call.
func TestDeleteVolume_VolumePoolInvalidID(t *testing.T) {
	for _, volumeID := range []string{
		"volumepool://test-project/us-central1/my-pool/volumes/Pvc-A?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/..?ip=10.1.1.1",
		"volumepool://My-Project/us-central1/my-pool/volumes/pvc-a?ip=10.1.1.1",
		"volumepool://test-project/us-central1/My_Pool/volumes/pvc-a?ip=10.1.1.1",
		// An escaped slash, extra path segments, a missing host or location.
		"volumepool://test-project/us-central1/my-pool/volumes/a%2Fb?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a/extra?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a/?ip=10.1.1.1",
		"volumepool:///us-central1/my-pool/volumes/pvc-a?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a?ip=10.1.1.1#frag",
		"volumepool://test-project//my-pool/volumes/pvc-a?ip=10.1.1.1",
		// An escaped character that would alias another name.
		"volumepool://test-project/us-central1/my-pool/volumes/pvc%2Da?ip=10.1.1.1",
		// Escapes that Go keeps escaped, and an empty fragment.
		"volumepool://test-project/us-central1/my-pool/volumes/a%3Fb?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc%20a?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a#",
	} {
		cs, fs := newVolumePoolTestController(t)
		_, err := cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: volumeID})
		if got := status.Code(err); got != codes.InvalidArgument {
			t.Errorf("DeleteVolume(%q) code = %v, want InvalidArgument (error: %v)", volumeID, got, err)
		}
		if len(fs.calls) != 0 {
			t.Errorf("DeleteVolume(%q) made API calls: %v", volumeID, fs.calls)
		}
	}
}

// TestDeleteVolume_VolumePoolIDWithoutIP checks that a volume ID without the ip
// query parameter still deletes the volume.
func TestDeleteVolume_VolumePoolIDWithoutIP(t *testing.T) {
	for _, volumeID := range []string{
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a?ip=",
	} {
		cs, fs := newVolumePoolTestController(t)
		if _, err := cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: volumeID}); err != nil {
			t.Errorf("DeleteVolume(%q) = %v, want success", volumeID, err)
		}
		if got := fs.calls["DeleteVolumePoolVolume"]; got != 1 {
			t.Errorf("DeleteVolume(%q) made %d delete calls, want 1", volumeID, got)
		}
	}
}

// TestParseVolumePoolVolumeIDStrict checks the parser itself, not only the
// checks that DeleteVolume applies to its result.
func TestParseVolumePoolVolumeIDStrict(t *testing.T) {
	for _, id := range []string{
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a",
	} {
		parent, volID, _, err := parseVolumePoolVolumeID(id)
		if err != nil || parent != "projects/test-project/locations/us-central1/volumePools/my-pool" || volID != "pvc-a" {
			t.Errorf("parseVolumePoolVolumeID(%q) = %q, %q, %v", id, parent, volID, err)
		}
	}
	for _, id := range []string{
		"volumepool:///us-central1/my-pool/volumes/pvc-a?ip=10.1.1.1",
		"volumepool://test-project//my-pool/volumes/pvc-a?ip=10.1.1.1",
		"volumepool://test-project/us-central1//volumes/pvc-a?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/disks/pvc-a?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/a%2Fb?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc%2Da?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a/extra?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a?ip=10.1.1.1#frag",
		"volumepool://user@test-project/us-central1/my-pool/volumes/pvc-a?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/a%3Fb?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc%20a?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/a%25b?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a#",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-a?ip=10.1.1.1#",
		"modeInstance/test-project/us-central1/my-pool/volumes/pvc-a",
	} {
		if parent, volID, _, err := parseVolumePoolVolumeID(id); err == nil {
			t.Errorf("parseVolumePoolVolumeID(%q) = %q, %q, nil; want an error", id, parent, volID)
		}
	}
}

// TestCreateVolume_VolumePoolInvalidPool checks that CreateVolume rejects an
// invalid volume-pool parameter before any API call.
func TestCreateVolume_VolumePoolInvalidPool(t *testing.T) {
	for _, pool := range []string{
		"projects/test-project/locations/us-central1",
		"projects/example.com:test-project/locations/us-central1/volumePools/my-pool",
		"projects/test-project/locations/us-central1/volumePools/my-pool?x=y",
	} {
		cs, fs := newVolumePoolTestController(t)
		_, err := cs.CreateVolume(context.Background(), newVolumePoolCreateRequest("pvc-a", pool))
		if got := status.Code(err); got != codes.InvalidArgument {
			t.Errorf("CreateVolume(volume-pool %q) code = %v, want InvalidArgument (error: %v)", pool, got, err)
		}
		if len(fs.calls) != 0 {
			t.Errorf("CreateVolume(volume-pool %q) made API calls: %v", pool, fs.calls)
		}
	}
}

// TestCreateVolume_VolumePoolQuotaFoundVolume checks how CreateVolume reports
// the capacity of a volume that it found after HTTP 409 ALREADY_EXISTS or 429,
// and that it compares the volume's quota with the request only with
// --feature-volume-pool-quota, never deleting a volume that it found.
func TestCreateVolume_VolumePoolQuotaFoundVolume(t *testing.T) {
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	const volName = "found-vol"
	createErrs := map[string]error{
		"409": file.FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "volume already exists"),
		"429": file.FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "no available volumes in the pool"),
	}
	tests := []struct {
		name         string
		quotaEnabled bool
		capRange     *csi.CapacityRange
		foundQuota   int64 // quota of the existing volume, in MiB
		wantCode     codes.Code
		wantMsg      string
		wantCapacity int64
	}{
		{name: "quota that fits", quotaEnabled: true, capRange: &csi.CapacityRange{RequiredBytes: 1 * util.Gb}, foundQuota: 1024, wantCapacity: 1 * util.Gb},
		{name: "larger quota within the limit", quotaEnabled: true, capRange: &csi.CapacityRange{RequiredBytes: 1 * util.Gb, LimitBytes: 4 * util.Gb}, foundQuota: 2048, wantCapacity: 2 * util.Gb},
		{name: "no capacity range reports the volume's quota", quotaEnabled: true, foundQuota: 2048, wantCapacity: 2 * util.Gb},
		{name: "quota below the required capacity", quotaEnabled: true, capRange: &csi.CapacityRange{RequiredBytes: 2 * util.Gb}, foundQuota: 1024, wantCode: codes.AlreadyExists, wantMsg: "less than required capacity"},
		{name: "quota above the limit", quotaEnabled: true, capRange: &csi.CapacityRange{RequiredBytes: 1 * util.Gb, LimitBytes: 1 * util.Gb}, foundQuota: 2048, wantCode: codes.AlreadyExists, wantMsg: "exceeds capacity limit"},
		// Like for a created volume, a missing quota (0) isn't an error.
		{name: "no quota reported", quotaEnabled: true, capRange: &csi.CapacityRange{RequiredBytes: 1 * util.Gb}, foundQuota: 0, wantCapacity: 1 * util.Gb},
		{name: "quota that no volume can have", quotaEnabled: true, capRange: &csi.CapacityRange{RequiredBytes: 1 * util.Gb}, foundQuota: -5, wantCode: codes.Internal, wantMsg: "invalid quota"},
		// Without the flag, the quota isn't compared, and the required
		// capacity is reported, as for a created volume.
		{name: "flag off, quota below the required capacity", capRange: &csi.CapacityRange{RequiredBytes: 2 * util.Gb}, foundQuota: 1024, wantCapacity: 2 * util.Gb},
		{name: "flag off, no capacity range", foundQuota: 2048, wantCapacity: 0},
	}
	for createName, createErr := range createErrs {
		for _, tc := range tests {
			t.Run("after "+createName+"/"+tc.name, func(t *testing.T) {
				cs, fs := newVolumePoolTestController(t)
				cs.config.features.FeatureVolumePools.QuotaEnabled = tc.quotaEnabled
				var gotQuota int64 = -1
				fs.createVolume = func(_ context.Context, _, _ string, quotaMib int64) (*file.PoolVolume, error) {
					gotQuota = quotaMib
					return nil, createErr
				}
				fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) {
					return &file.PoolVolume{Name: name, IpAddress: "10.1.1.1", MountName: "vol_found", State: file.VolumePoolVolumeStateHot, QuotaMib: tc.foundQuota}, nil
				}
				req := newVolumePoolCreateRequest(volName, poolPath)
				req.CapacityRange = tc.capRange
				resp, err := cs.CreateVolume(context.Background(), req)
				if got := status.Code(err); got != tc.wantCode {
					t.Fatalf("got error code %v, want %v (error: %v)", got, tc.wantCode, err)
				}
				if !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
					t.Errorf("error message %q does not contain %q", status.Convert(err).Message(), tc.wantMsg)
				}
				if got := fs.calls["DeleteVolumePoolVolume"]; got != 0 {
					t.Errorf("DeleteVolumePoolVolume called %d times, want 0: a found volume is never deleted", got)
				}
				if got := fs.calls["GetVolumePoolVolume"]; got != 1 {
					t.Errorf("GetVolumePoolVolume called %d times, want 1", got)
				}
				if wantQuota, _ := volumePoolVolumeQuotaMib(tc.capRange); !tc.quotaEnabled && gotQuota != 0 || tc.quotaEnabled && gotQuota != wantQuota {
					t.Errorf("create sent quota %d MiB, want %d (flag on: %t)", gotQuota, wantQuota, tc.quotaEnabled)
				}
				if tc.wantCode != codes.OK {
					return
				}
				if got := resp.GetVolume().GetCapacityBytes(); got != tc.wantCapacity {
					t.Errorf("CapacityBytes = %d, want %d", got, tc.wantCapacity)
				}
			})
		}
	}
}

// TestCreateVolume_VolumePoolQuotaCreatedCleanup checks that a volume that
// CreateVolume created with a quota outside the requested range is deleted
// once, through the not-found handling of DeleteVolume, and that a volume
// created WARM takes the WARM cleanup instead, so that no volume is deleted
// twice.
func TestCreateVolume_VolumePoolQuotaCreatedCleanup(t *testing.T) {
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	const volName = "bad-quota-vol"
	volumePath := poolPath + "/volumes/" + volName
	for _, tc := range []struct {
		name      string
		state     string
		deleteErr error
		wantCode  codes.Code
		wantMsg   string
		notMsg    string
	}{
		{name: "HOT, deleted", state: file.VolumePoolVolumeStateHot, wantCode: codes.Internal, wantMsg: "less than required capacity", notMsg: "cleanup failed"},
		{name: "HOT, already gone (404)", state: file.VolumePoolVolumeStateHot, deleteErr: file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found"), wantCode: codes.Internal, wantMsg: "less than required capacity", notMsg: "cleanup failed"},
		{name: "HOT, delete fails", state: file.VolumePoolVolumeStateHot, deleteErr: file.FakeVolumePoolError(http.StatusInternalServerError, "INTERNAL", "backend error"), wantCode: codes.Internal, wantMsg: "cleanup failed; volume may be orphaned"},
		{name: "WARM takes the WARM cleanup", state: file.VolumePoolVolumeStateWarm, wantCode: codes.Aborted, wantMsg: "was created WARM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newVolumePoolTestController(t)
			cs.config.features.FeatureVolumePools.QuotaEnabled = true
			fs.createVolume = func(_ context.Context, parent, id string, _ int64) (*file.PoolVolume, error) {
				return &file.PoolVolume{Name: parent + "/volumes/" + id, IpAddress: "10.1.1.1", MountName: "vol_bad", State: tc.state, QuotaMib: 1}, nil
			}
			var deleted []string
			fs.deleteVolume = func(_ context.Context, name string) error {
				deleted = append(deleted, name)
				return tc.deleteErr
			}
			req := newVolumePoolCreateRequest(volName, poolPath)
			req.CapacityRange = &csi.CapacityRange{RequiredBytes: 5 * util.Gb}
			_, err := cs.CreateVolume(context.Background(), req)
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("got error code %v, want %v (error: %v)", got, tc.wantCode, err)
			}
			msg := status.Convert(err).Message()
			if !strings.Contains(msg, tc.wantMsg) {
				t.Errorf("error message %q does not contain %q", msg, tc.wantMsg)
			}
			if tc.notMsg != "" && strings.Contains(msg, tc.notMsg) {
				t.Errorf("error message %q contains %q", msg, tc.notMsg)
			}
			if !slices.Equal(deleted, []string{volumePath}) {
				t.Errorf("deleted %q, want exactly [%q]", deleted, volumePath)
			}
		})
	}
}

// TestCreateVolume_VolumePoolMountableCheckedBeforeQuota checks that
// CreateVolume checks whether the volume can be mounted before comparing its
// quota against the request, so an unmountable volume (such as CREATING,
// missing or partial mount point, unknown state, WARM, or COLD) whose quota
// doesn't match the requested capacity fails with its mountability error rather
// than a capacity error.
func TestCreateVolume_VolumePoolMountableCheckedBeforeQuota(t *testing.T) {
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	const volName = "state-quota-vol"
	volumePath := poolPath + "/volumes/" + volName
	modes := []struct {
		name      string
		createErr error
	}{
		{name: "new"},
		{name: "existing after 409 ALREADY_EXISTS", createErr: file.FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "volume already exists")},
		{name: "existing after 429 RESOURCE_EXHAUSTED", createErr: file.FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "no available volumes in the pool")},
	}
	tests := []struct {
		name              string
		quotaDisabled     bool
		capRange          *csi.CapacityRange // defaults to RequiredBytes: 5 GiB when nil
		state             string
		mountPoint        bool
		ipOnly            bool
		mountNameOnly     bool
		quotaMib          int64
		wantCode          codes.Code
		wantMsg           string
		wantNewCode       codes.Code // overrides wantCode for newly created volumes when set
		wantNewMsg        string     // overrides wantMsg for newly created volumes when set
		wantNewDelete     bool
		wantCapacityBytes int64
	}{
		{
			name:     "CREATING with mismatched quota",
			state:    file.VolumePoolVolumeStateCreating,
			quotaMib: 1024,
			wantCode: codes.Aborted,
			wantMsg:  "still being created",
		},
		{
			name:     "CREATING with quota exceeding limit",
			capRange: &csi.CapacityRange{RequiredBytes: 1 * util.Gb, LimitBytes: 1 * util.Gb},
			state:    file.VolumePoolVolumeStateCreating,
			quotaMib: 2048,
			wantCode: codes.Aborted,
			wantMsg:  "still being created",
		},
		{
			name:     "CREATING with negative quota",
			state:    file.VolumePoolVolumeStateCreating,
			quotaMib: -5,
			wantCode: codes.Aborted,
			wantMsg:  "still being created",
		},
		{
			name:     "CREATING with quota above maximum",
			state:    file.VolumePoolVolumeStateCreating,
			quotaMib: file.MaxVolumePoolVolumeQuotaMib + 1,
			wantCode: codes.Aborted,
			wantMsg:  "still being created",
		},
		{
			name:     "CREATING with zero quota",
			state:    file.VolumePoolVolumeStateCreating,
			quotaMib: 0,
			wantCode: codes.Aborted,
			wantMsg:  "still being created",
		},
		{
			name:     "unspecified without mount point and mismatched quota",
			state:    file.VolumePoolVolumeStateUnspecified,
			quotaMib: 1024,
			wantCode: codes.Aborted,
			wantMsg:  "has no mount point yet",
		},
		{
			name:     "empty state without mount point and mismatched quota",
			state:    "",
			quotaMib: 1024,
			wantCode: codes.Aborted,
			wantMsg:  "has no mount point yet",
		},
		{
			name:     "HOT without mount point and mismatched quota",
			state:    file.VolumePoolVolumeStateHot,
			quotaMib: 1024,
			wantCode: codes.Aborted,
			wantMsg:  "has no mount point yet",
		},
		{
			name:     "HOT with IP only and mismatched quota",
			state:    file.VolumePoolVolumeStateHot,
			ipOnly:   true,
			quotaMib: 1024,
			wantCode: codes.Aborted,
			wantMsg:  "has no mount point yet",
		},
		{
			name:          "HOT with mount name only and mismatched quota",
			state:         file.VolumePoolVolumeStateHot,
			mountNameOnly: true,
			quotaMib:      1024,
			wantCode:      codes.Aborted,
			wantMsg:       "has no mount point yet",
		},
		{
			name:       "unknown state with mount point and mismatched quota",
			state:      "DELETING",
			mountPoint: true,
			quotaMib:   1024,
			wantCode:   codes.Aborted,
			wantMsg:    `in state "DELETING", which can't be mounted`,
		},
		{
			name:          "WARM with mismatched quota",
			state:         file.VolumePoolVolumeStateWarm,
			quotaMib:      1024,
			wantCode:      codes.FailedPrecondition,
			wantMsg:       "is WARM",
			wantNewCode:   codes.Aborted,
			wantNewMsg:    "was created WARM",
			wantNewDelete: true,
		},
		{
			name:          "WARM with invalid quota",
			state:         file.VolumePoolVolumeStateWarm,
			quotaMib:      -5,
			wantCode:      codes.FailedPrecondition,
			wantMsg:       "is WARM",
			wantNewCode:   codes.Aborted,
			wantNewMsg:    "was created WARM",
			wantNewDelete: true,
		},
		{
			name:     "COLD with mismatched quota",
			state:    file.VolumePoolVolumeStateCold,
			quotaMib: 1024,
			wantCode: codes.FailedPrecondition,
			wantMsg:  "is COLD",
		},
		{
			name:     "COLD with quota above maximum",
			state:    file.VolumePoolVolumeStateCold,
			quotaMib: file.MaxVolumePoolVolumeQuotaMib + 1,
			wantCode: codes.FailedPrecondition,
			wantMsg:  "is COLD",
		},
		{
			name:          "CREATING with mismatched quota, flag off",
			quotaDisabled: true,
			state:         file.VolumePoolVolumeStateCreating,
			quotaMib:      1024,
			wantCode:      codes.Aborted,
			wantMsg:       "still being created",
		},
		{
			name:          "WARM with mismatched quota, flag off",
			quotaDisabled: true,
			state:         file.VolumePoolVolumeStateWarm,
			quotaMib:      1024,
			wantCode:      codes.FailedPrecondition,
			wantMsg:       "is WARM",
			wantNewCode:   codes.Aborted,
			wantNewMsg:    "was created WARM",
			wantNewDelete: true,
		},
		{
			name:          "HOT with mount point and mismatched quota",
			state:         file.VolumePoolVolumeStateHot,
			mountPoint:    true,
			quotaMib:      1024,
			wantCode:      codes.AlreadyExists,
			wantMsg:       "less than required capacity",
			wantNewCode:   codes.Internal,
			wantNewMsg:    "less than required capacity",
			wantNewDelete: true,
		},
		{
			name:              "HOT with mount point and matching quota",
			state:             file.VolumePoolVolumeStateHot,
			mountPoint:        true,
			quotaMib:          5 * 1024,
			wantCode:          codes.OK,
			wantCapacityBytes: 5 * util.Gb,
		},
		{
			name:              "unspecified with mount point and matching quota",
			state:             file.VolumePoolVolumeStateUnspecified,
			mountPoint:        true,
			quotaMib:          5 * 1024,
			wantCode:          codes.OK,
			wantCapacityBytes: 5 * util.Gb,
		},
		{
			name:              "empty state with mount point and matching quota",
			state:             "",
			mountPoint:        true,
			quotaMib:          5 * 1024,
			wantCode:          codes.OK,
			wantCapacityBytes: 5 * util.Gb,
		},
	}

	for _, mode := range modes {
		for _, tc := range tests {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				cs, fs := newVolumePoolTestController(t)
				cs.config.features.FeatureVolumePools.QuotaEnabled = !tc.quotaDisabled
				vol := func(name string) *file.PoolVolume {
					v := &file.PoolVolume{Name: name, State: tc.state, QuotaMib: tc.quotaMib}
					if tc.mountPoint {
						v.IpAddress, v.MountName = "10.1.1.9", "vol_state_quota"
					}
					if tc.ipOnly {
						v.IpAddress = "10.1.1.9"
					}
					if tc.mountNameOnly {
						v.MountName = "vol_state_quota"
					}
					return v
				}
				if mode.createErr != nil {
					fs.createVolume = func(context.Context, string, string, int64) (*file.PoolVolume, error) { return nil, mode.createErr }
					fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) { return vol(name), nil }
				} else {
					fs.createVolume = func(_ context.Context, parent, id string, _ int64) (*file.PoolVolume, error) {
						return vol(parent + "/volumes/" + id), nil
					}
				}
				var deleted []string
				fs.deleteVolume = func(_ context.Context, name string) error {
					deleted = append(deleted, name)
					return nil
				}

				req := newVolumePoolCreateRequest(volName, poolPath)
				if tc.capRange != nil {
					req.CapacityRange = tc.capRange
				} else {
					req.CapacityRange = &csi.CapacityRange{RequiredBytes: 5 * util.Gb}
				}
				resp, err := cs.CreateVolume(context.Background(), req)

				wantCode, wantMsg, wantDelete := tc.wantCode, tc.wantMsg, false
				if mode.createErr == nil {
					if tc.wantNewCode != codes.OK {
						wantCode = tc.wantNewCode
					}
					if tc.wantNewMsg != "" {
						wantMsg = tc.wantNewMsg
					}
					wantDelete = tc.wantNewDelete
				}
				if got := status.Code(err); got != wantCode {
					t.Fatalf("got error code %v, want %v (error: %v)", got, wantCode, err)
				}
				if wantMsg != "" && !strings.Contains(status.Convert(err).Message(), wantMsg) {
					t.Errorf("error message %q does not contain %q", status.Convert(err).Message(), wantMsg)
				}
				if got := fs.calls["CreateVolumePoolVolume"]; got != 1 {
					t.Errorf("CreateVolumePoolVolume called %d times, want 1", got)
				}
				wantGets := 0
				if mode.createErr != nil {
					wantGets = 1
				}
				if got := fs.calls["GetVolumePoolVolume"]; got != wantGets {
					t.Errorf("GetVolumePoolVolume called %d times, want %d", got, wantGets)
				}
				var wantDeleted []string
				if wantDelete {
					wantDeleted = []string{volumePath}
				}
				if !slices.Equal(deleted, wantDeleted) {
					t.Errorf("deleted %q, want %q", deleted, wantDeleted)
				}
				if wantCode != codes.OK {
					if resp != nil {
						t.Errorf("CreateVolume() response = %v, want nil on error", resp)
					}
					return
				}
				if got := resp.GetVolume().GetCapacityBytes(); got != tc.wantCapacityBytes {
					t.Errorf("CapacityBytes = %d, want %d", got, tc.wantCapacityBytes)
				}
			})
		}
	}
}

// TestCreateVolume_VolumePoolMountableCheckedBeforeQuotaHTTP runs CreateVolume
// with --feature-volume-pool-quota=true against the real Filestore client and
// an HTTP server returning Filestore-style JSON responses to verify mountability
// runs before quota checks end-to-end.
func TestCreateVolume_VolumePoolMountableCheckedBeforeQuotaHTTP(t *testing.T) {
	const (
		poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
		volName  = "pvc-order-http"
	)
	volumePath := poolPath + "/volumes/" + volName
	errorBody := func(code int, canonicalStatus string) string {
		return file.FakeVolumePoolError(code, canonicalStatus, "test error").Body
	}

	tests := []struct {
		name        string
		createCode  int
		createBody  string
		getBody     string // non-empty when CreateVolume should perform a GET
		wantCode    codes.Code
		wantMsg     string
		wantDeletes int
	}{
		{
			name:       "409 ALREADY_EXISTS then CREATING with mismatched quota",
			createCode: http.StatusConflict,
			createBody: errorBody(http.StatusConflict, "ALREADY_EXISTS"),
			getBody:    fmt.Sprintf(`{"name": %q, "state": "CREATING", "quotaMib": "1024"}`, volumePath),
			wantCode:   codes.Aborted,
			wantMsg:    "still being created",
		},
		{
			name:       "429 RESOURCE_EXHAUSTED then WARM with mismatched quota",
			createCode: http.StatusTooManyRequests,
			createBody: errorBody(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED"),
			getBody:    fmt.Sprintf(`{"name": %q, "state": "WARM", "quotaMib": "1024"}`, volumePath),
			wantCode:   codes.FailedPrecondition,
			wantMsg:    "is WARM",
		},
		{
			name:       "409 ALREADY_EXISTS then COLD with mismatched quota",
			createCode: http.StatusConflict,
			createBody: errorBody(http.StatusConflict, "ALREADY_EXISTS"),
			getBody:    fmt.Sprintf(`{"name": %q, "state": "COLD", "quotaMib": "1024"}`, volumePath),
			wantCode:   codes.FailedPrecondition,
			wantMsg:    "is COLD",
		},
		{
			name:       "new CREATING with mismatched quota is not deleted",
			createCode: http.StatusOK,
			createBody: fmt.Sprintf(`{"name": %q, "state": "CREATING", "quotaMib": "1024"}`, volumePath),
			wantCode:   codes.Aborted,
			wantMsg:    "still being created",
		},
		{
			name:        "new WARM with mismatched quota takes WARM cleanup",
			createCode:  http.StatusOK,
			createBody:  fmt.Sprintf(`{"name": %q, "state": "WARM", "quotaMib": "1024"}`, volumePath),
			wantCode:    codes.Aborted,
			wantMsg:     "was created WARM",
			wantDeletes: 1,
		},
		{
			name:       "409 ALREADY_EXISTS then HOT mountable with mismatched quota",
			createCode: http.StatusConflict,
			createBody: errorBody(http.StatusConflict, "ALREADY_EXISTS"),
			getBody:    fmt.Sprintf(`{"name": %q, "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.5", "mountName": "vol_1"}, "quotaMib": "1024"}`, volumePath),
			wantCode:   codes.AlreadyExists,
			wantMsg:    "less than required capacity",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var creates, gets, deletes int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta1/"+poolPath+"/volumes" && r.URL.Query().Get("volumeId") == volName:
					creates++
					w.WriteHeader(tc.createCode)
					fmt.Fprint(w, tc.createBody)
				case r.Method == http.MethodGet && r.URL.Path == "/v1beta1/"+volumePath && tc.getBody != "":
					gets++
					w.WriteHeader(http.StatusOK)
					fmt.Fprint(w, tc.getBody)
				case r.Method == http.MethodDelete && r.URL.Path == "/v1beta1/"+volumePath:
					deletes++
					w.WriteHeader(http.StatusOK)
					fmt.Fprint(w, "{}")
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotImplemented)
				}
			}))
			defer server.Close()

			fileService, err := file.NewGCFSService("test", server.Client(), server.URL+"/", "")
			if err != nil {
				t.Fatalf("NewGCFSService() error = %v", err)
			}
			cs := initTestController(t).(*controllerServer)
			cs.config.features.FeatureVolumePools = &FeatureVolumePools{Enabled: true, QuotaEnabled: true}
			cs.config.fileService = fileService

			req := newVolumePoolCreateRequest(volName, poolPath)
			req.CapacityRange = &csi.CapacityRange{RequiredBytes: 5 * util.Gb}
			resp, err := cs.CreateVolume(context.Background(), req)
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("got error code %v, want %v (error: %v)", got, tc.wantCode, err)
			}
			if resp != nil {
				t.Errorf("CreateVolume() response = %v, want nil on error", resp)
			}
			if !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
				t.Errorf("error message %q does not contain %q", status.Convert(err).Message(), tc.wantMsg)
			}
			if creates != 1 {
				t.Errorf("got %d POST requests, want 1", creates)
			}
			wantGets := 0
			if tc.getBody != "" {
				wantGets = 1
			}
			if gets != wantGets {
				t.Errorf("got %d GET requests, want %d", gets, wantGets)
			}
			if deletes != tc.wantDeletes {
				t.Errorf("got %d DELETE requests, want %d", deletes, tc.wantDeletes)
			}
		})
	}
}

// TestVolumePoolStatusError checks the codes that Volume Pool API errors get.
func TestVolumePoolStatusError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want codes.Code
	}{
		{name: "409 ABORTED", err: file.FakeVolumePoolError(http.StatusConflict, "ABORTED", "contention"), want: codes.Aborted},
		{name: "400 FAILED_PRECONDITION", err: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "busy"), want: codes.FailedPrecondition},
		{name: "504 DEADLINE_EXCEEDED", err: file.FakeVolumePoolError(http.StatusGatewayTimeout, "DEADLINE_EXCEEDED", "Deadline exceeded."), want: codes.DeadlineExceeded},
		{name: "504 without a body", err: &googleapi.Error{Code: http.StatusGatewayTimeout}, want: codes.DeadlineExceeded},
		{name: "400 INVALID_ARGUMENT", err: file.FakeVolumePoolError(http.StatusBadRequest, "INVALID_ARGUMENT", "bad"), want: codes.InvalidArgument},
		{name: "409 ALREADY_EXISTS", err: file.FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "exists"), want: codes.Internal},
		{name: "429", err: file.FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "full"), want: codes.ResourceExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := status.Code(volumePoolStatusError(tc.err)); got != tc.want {
				t.Errorf("volumePoolStatusError(%v) code = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestCreateVolume_VolumePoolNilVolume checks that CreateVolume fails with
// Internal, instead of panicking, if a create succeeds without a volume.
func TestCreateVolume_VolumePoolNilVolume(t *testing.T) {
	for _, quotaEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("quota=%t", quotaEnabled), func(t *testing.T) {
			cs, fs := newVolumePoolTestController(t)
			cs.config.features.FeatureVolumePools.QuotaEnabled = quotaEnabled
			fs.createVolume = func(context.Context, string, string, int64) (*file.PoolVolume, error) { return nil, nil }
			req := newVolumePoolCreateRequest("nil-vol", "projects/test-project/locations/us-central1/volumePools/my-pool")
			req.CapacityRange = &csi.CapacityRange{RequiredBytes: 1 * util.Gb}
			if _, err := cs.CreateVolume(context.Background(), req); status.Code(err) != codes.Internal {
				t.Errorf("CreateVolume error = %v, want Internal", err)
			}
			if got := fs.calls["DeleteVolumePoolVolume"]; got != 0 {
				t.Errorf("DeleteVolumePoolVolume called %d times, want 0", got)
			}
		})
	}
}

// TestCreateVolume_VolumePoolWarm checks CreateVolume with
// --feature-volume-pool-warm, for a volume that the create returns and for
// an existing one that it finds after HTTP 409 or 429: a WARM or COLD volume is
// returned without a mount point, with an empty ip in its volume ID and no ip
// or volume in its volume context, and is never deleted; a HOT volume is
// returned as without the flag; and a volume that is being created, that is in
// an unknown state, or that has no mount point gives Aborted. Without the
// flag, TestCreateVolume_VolumePoolVolumeState and
// TestCreateVolume_VolumePoolWarmCleanup apply.
func TestCreateVolume_VolumePoolWarm(t *testing.T) {
	ctx := context.Background()
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	const volName = "state-vol"
	states := []struct {
		name       string
		state      string
		mountPoint bool
		wantCode   codes.Code
	}{
		{name: "WARM", state: file.VolumePoolVolumeStateWarm},
		{name: "COLD", state: file.VolumePoolVolumeStateCold},
		{name: "HOT", state: file.VolumePoolVolumeStateHot, mountPoint: true},
		{name: "unspecified", state: file.VolumePoolVolumeStateUnspecified, mountPoint: true},
		{name: "HOT without a mount point", state: file.VolumePoolVolumeStateHot, wantCode: codes.Aborted},
		{name: "unspecified without a mount point", state: file.VolumePoolVolumeStateUnspecified, wantCode: codes.Aborted},
		{name: "no state reported, without a mount point", state: "", wantCode: codes.Aborted},
		{name: "CREATING", state: file.VolumePoolVolumeStateCreating, wantCode: codes.Aborted},
		{name: "unknown state with a mount point", state: "DELETING", mountPoint: true, wantCode: codes.Aborted},
	}
	// createErr is the create's error for an existing volume, which is then
	// looked up; nil: the create returns a new volume.
	modes := []struct {
		name      string
		createErr error
	}{
		{name: "new"},
		{name: "existing after 409 ALREADY_EXISTS", createErr: file.FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "volume already exists")},
		{name: "existing after 429 RESOURCE_EXHAUSTED", createErr: file.FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "no available volumes in the pool")},
	}
	for _, quotaEnabled := range []bool{false, true} {
		for _, mode := range modes {
			for _, st := range states {
				t.Run(fmt.Sprintf("quota=%t/%s/%s", quotaEnabled, mode.name, st.name), func(t *testing.T) {
					cs, fs := newVolumePoolTestController(t)
					cs.config.features.FeatureVolumePools.WarmEnabled = true
					cs.config.features.FeatureVolumePools.QuotaEnabled = quotaEnabled
					vol := func(name string) *file.PoolVolume {
						v := &file.PoolVolume{Name: name, State: st.state, QuotaMib: 3072}
						if st.mountPoint {
							v.IpAddress, v.MountName = "10.1.1.9", "vol_state"
						}
						return v
					}
					if mode.createErr != nil {
						fs.createVolume = func(context.Context, string, string, int64) (*file.PoolVolume, error) { return nil, mode.createErr }
						fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) { return vol(name), nil }
					} else {
						fs.createVolume = func(_ context.Context, parent, id string, _ int64) (*file.PoolVolume, error) {
							return vol(parent + "/volumes/" + id), nil
						}
					}
					req := newVolumePoolCreateRequest(volName, poolPath)
					req.CapacityRange = &csi.CapacityRange{RequiredBytes: 2 * util.Gb}
					req.Parameters[paramMountOptions] = "nconnect=8"

					resp, err := cs.CreateVolume(ctx, req)
					if got := status.Code(err); got != st.wantCode {
						t.Fatalf("got error code %v, want %v (error: %v)", got, st.wantCode, err)
					}
					if got := fs.calls["DeleteVolumePoolVolume"]; got != 0 {
						t.Errorf("DeleteVolumePoolVolume called %d times, want 0", got)
					}
					if st.wantCode != codes.OK {
						return
					}
					wantContext := map[string]string{attrFileProtocol: v3FileProtocol, attrMountOptions: "nconnect=8"}
					if st.mountPoint {
						wantContext[attrIP], wantContext[attrVolume] = "10.1.1.9", "vol_state"
					}
					if got, want := resp.GetVolume().GetVolumeId(), buildVolumePoolVolumeID(poolPath, volName, ""); got != want {
						t.Errorf("VolumeId = %q, want %q", got, want)
					}
					if diff := cmp.Diff(wantContext, resp.GetVolume().GetVolumeContext()); diff != "" {
						t.Errorf("VolumeContext mismatch (-want +got):\n%s", diff)
					}
					// Without the quota flag, the required capacity; with it,
					// the volume's quota.
					wantCapacity := int64(2 * util.Gb)
					if quotaEnabled {
						wantCapacity = 3 * util.Gb
					}
					if got := resp.GetVolume().GetCapacityBytes(); got != wantCapacity {
						t.Errorf("CapacityBytes = %d, want %d", got, wantCapacity)
					}
				})
			}
		}
	}
}

// TestCreateVolume_VolumePoolWarmQuotaMismatch checks that, with
// --feature-volume-pool-warm and --feature-volume-pool-quota, a WARM volume
// that the create returns with a quota outside the requested capacity range is
// deleted once, on a context detached from the request, and CreateVolume fails
// with Internal, as for a HOT one, while an existing COLD volume whose quota
// doesn't match gives AlreadyExists and is never deleted.
func TestCreateVolume_VolumePoolWarmQuotaMismatch(t *testing.T) {
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	const volName = "quota-vol"
	volumePath := poolPath + "/volumes/" + volName
	newController := func(t *testing.T) (*controllerServer, *volumePoolTestService) {
		cs, fs := newVolumePoolTestController(t)
		cs.config.features.FeatureVolumePools.WarmEnabled = true
		cs.config.features.FeatureVolumePools.QuotaEnabled = true
		return cs, fs
	}
	newReq := func() *csi.CreateVolumeRequest {
		req := newVolumePoolCreateRequest(volName, poolPath)
		req.CapacityRange = &csi.CapacityRange{RequiredBytes: 5 * util.Gb}
		return req
	}

	t.Run("created WARM", func(t *testing.T) {
		cs, fs := newController(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fs.createVolume = func(_ context.Context, parent, id string, _ int64) (*file.PoolVolume, error) {
			// The CO gives up right after the create.
			cancel()
			return &file.PoolVolume{Name: parent + "/volumes/" + id, State: file.VolumePoolVolumeStateWarm, QuotaMib: 1024}, nil
		}
		var deleted []string
		var deleteCtxErr error
		fs.deleteVolume = func(c context.Context, name string) error {
			deleted = append(deleted, name)
			deleteCtxErr = c.Err()
			return nil
		}
		_, err := cs.CreateVolume(ctx, newReq())
		if got := status.Code(err); got != codes.Internal || !strings.Contains(err.Error(), "less than required capacity") {
			t.Fatalf("CreateVolume() error = %v (code %v), want Internal for the quota", err, got)
		}
		if !slices.Equal(deleted, []string{volumePath}) {
			t.Errorf("deleted %q, want exactly [%q]", deleted, volumePath)
		}
		if deleteCtxErr != nil {
			t.Errorf("delete context error = %v, want a live context", deleteCtxErr)
		}
	})

	t.Run("existing COLD", func(t *testing.T) {
		cs, fs := newController(t)
		fs.createVolume = func(context.Context, string, string, int64) (*file.PoolVolume, error) {
			return nil, file.FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "volume already exists")
		}
		fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) {
			return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateCold, QuotaMib: 1024}, nil
		}
		_, err := cs.CreateVolume(context.Background(), newReq())
		if got := status.Code(err); got != codes.AlreadyExists {
			t.Fatalf("CreateVolume() error = %v (code %v), want AlreadyExists", err, got)
		}
		if got := fs.calls["DeleteVolumePoolVolume"]; got != 0 {
			t.Errorf("DeleteVolumePoolVolume called %d times, want 0", got)
		}
	})
}

// TestCreateVolume_VolumePoolIDWithinSubstrateLimits checks that the volume ID
// and volume context that CreateVolume returns, with and without a mount
// point, pass the checks that Substrate makes before it records a volume: the
// ID is non-empty and at most 256 bytes long, without control characters,
// such as tabs and line breaks, or leading or trailing whitespace, and every
// volume context key is non-empty. It uses the longest project ID, volume pool
// name and volume name, and the longest IPv4 address.
func TestCreateVolume_VolumePoolIDWithinSubstrateLimits(t *testing.T) {
	project := "p" + strings.Repeat("0", 29)
	const location = "northamerica-northeast1-a"
	pool := "v" + strings.Repeat("0", 62)
	volName := "v" + strings.Repeat("1", 62)
	poolPath := fmt.Sprintf("projects/%s/locations/%s/volumePools/%s", project, location, pool)
	for _, tc := range []struct {
		name        string
		state       string
		ip          string
		warmEnabled bool
	}{
		{name: "WARM volume, without a mount point", state: file.VolumePoolVolumeStateWarm, warmEnabled: true},
		{name: "COLD volume, without a mount point", state: file.VolumePoolVolumeStateCold, warmEnabled: true},
		{name: "HOT volume with warm flag on", state: file.VolumePoolVolumeStateHot, ip: "255.255.255.255", warmEnabled: true},
		{name: "HOT volume with warm flag off", state: file.VolumePoolVolumeStateHot, ip: "255.255.255.255", warmEnabled: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newVolumePoolTestController(t)
			cs.config.features.FeatureVolumePools.WarmEnabled = tc.warmEnabled
			fs.createVolume = func(_ context.Context, parent, id string, _ int64) (*file.PoolVolume, error) {
				vol := &file.PoolVolume{Name: parent + "/volumes/" + id, State: tc.state}
				if tc.ip != "" {
					vol.IpAddress, vol.MountName = tc.ip, "share_"+strings.Repeat("9", 57)
				}
				return vol, nil
			}
			resp, err := cs.CreateVolume(context.Background(), newVolumePoolCreateRequest(volName, poolPath))
			if err != nil {
				t.Fatalf("CreateVolume() error = %v", err)
			}
			id := resp.GetVolume().GetVolumeId()
			if id == "" || len(id) > 256 || strings.TrimSpace(id) != id || strings.ContainsFunc(id, unicode.IsControl) {
				t.Errorf("volume ID %q (%d bytes) fails Substrate's checks", id, len(id))
			}
			if wantID := buildVolumePoolVolumeID(poolPath, volName, ""); id != wantID {
				t.Errorf("volume ID = %q, want deterministic empty-ip ID %q", id, wantID)
			}
			for key := range resp.GetVolume().GetVolumeContext() {
				if key == "" {
					t.Errorf("volume context %v has an empty key", resp.GetVolume().GetVolumeContext())
				}
			}
			parent, gotVolume, gotIP, err := parseVolumePoolVolumeID(id)
			if err != nil || parent != poolPath || gotVolume != volName || gotIP != "" {
				t.Errorf("parseVolumePoolVolumeID(%q) = %q, %q, %q, %v; want %q, %q, \"\", nil", id, parent, gotVolume, gotIP, err, poolPath, volName)
			}
		})
	}
	// Legacy volume IDs carrying the longest IPv4 address also remain within
	// Substrate's 256-byte limit and parse cleanly for existing PVs.
	legacyID := buildVolumePoolVolumeID(poolPath, volName, "255.255.255.255")
	if len(legacyID) > 256 {
		t.Errorf("legacy volume ID %q (%d bytes) exceeds 256 bytes", legacyID, len(legacyID))
	}
	if parent, gotVolume, gotIP, err := parseVolumePoolVolumeID(legacyID); err != nil || parent != poolPath || gotVolume != volName || gotIP != "255.255.255.255" {
		t.Errorf("parseVolumePoolVolumeID(%q) = %q, %q, %q, %v; want %q, %q, %q, nil", legacyID, parent, gotVolume, gotIP, err, poolPath, volName, "255.255.255.255")
	}
}

// TestVolumePoolVolumeID_EmptyIP checks that a volume ID with an empty ip, as
// CreateVolume returns for Volume Pool volumes, round-trips through the parser
// and names the volume.
func TestVolumePoolVolumeID_EmptyIP(t *testing.T) {
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	id := buildVolumePoolVolumeID(poolPath, "pvc-1", "")
	if want := "volumepool://test-project/us-central1/my-pool/volumes/pvc-1?ip="; id != want {
		t.Fatalf("buildVolumePoolVolumeID() = %q, want %q", id, want)
	}
	parent, volID, ip, err := parseVolumePoolVolumeID(id)
	if err != nil || parent != poolPath || volID != "pvc-1" || ip != "" {
		t.Errorf("parseVolumePoolVolumeID(%q) = %q, %q, %q, %v; want %q, %q, \"\", nil", id, parent, volID, ip, err, poolPath, "pvc-1")
	}
	if name, err := volumePoolVolumeNameFromID(id); err != nil || name != poolPath+"/volumes/pvc-1" {
		t.Errorf("volumePoolVolumeNameFromID(%q) = %q, %v; want %q, nil", id, name, err, poolPath+"/volumes/pvc-1")
	}
}

// TestDeleteVolume_VolumePoolBusy checks that DeleteVolume returns Aborted, the
// CSI spec's answer for an operation pending for the volume, when the API
// refuses to delete a volume that another operation holds, such as the backup
// that follows a freeze, with or without --feature-volume-pool-warm, and that
// other answers keep their codes.
func TestDeleteVolume_VolumePoolBusy(t *testing.T) {
	const poolPath = "projects/test-project/locations/us-central1/volumePools/my-pool"
	volumeID := buildVolumePoolVolumeID(poolPath, "test-vol", "10.1.1.1")
	failedPrecondition := func(msg string) error {
		return file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", msg)
	}
	for _, tc := range []struct {
		name      string
		warm      bool
		deleteErr error
		want      codes.Code
	}{
		{name: "another operation is in progress", deleteErr: failedPrecondition(`volume "test-vol" cannot be deleted: another operation is in progress on it`), want: codes.Aborted},
		{name: "another operation is in progress, with warm flag on", warm: true, deleteErr: failedPrecondition(`volume "test-vol" cannot be deleted: another operation is in progress on it`), want: codes.Aborted},
		{name: "ongoing operation", deleteErr: failedPrecondition("Volume has an ongoing operation"), want: codes.Aborted},
		{name: "another FAILED_PRECONDITION", deleteErr: failedPrecondition(`volume "test-vol" cannot be deleted in its current state`), want: codes.FailedPrecondition},
		{name: "busy wording with INVALID_ARGUMENT", deleteErr: file.FakeVolumePoolError(http.StatusBadRequest, "INVALID_ARGUMENT", "another operation is in progress"), want: codes.InvalidArgument},
		{name: "already deleted", deleteErr: file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found"), want: codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newVolumePoolTestController(t)
			cs.config.features.FeatureVolumePools.WarmEnabled = tc.warm
			fs.deleteVolume = func(context.Context, string) error { return tc.deleteErr }
			_, err := cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: volumeID})
			if got := status.Code(err); got != tc.want {
				t.Errorf("DeleteVolume() error = %v (code %v), want code %v", err, got, tc.want)
			}
			if got := fs.calls["DeleteVolumePoolVolume"]; got != 1 {
				t.Errorf("DeleteVolumePoolVolume called %d times, want 1", got)
			}
		})
	}
}

// TestDeleteVolume_SubstrateFallbackID checks DeleteVolume with the ID that
// Substrate makes up for a volume that it created but couldn't record,
// substrate-<actor UID>-<volume name>, which isn't a volume pool volume ID: it
// returns OK without a Volume Pool API call, as for any ID that names no
// volume, so that deleting the actor doesn't fail forever. A volume pool
// volume created for such an ID leaks, and must be deleted out of band.
func TestDeleteVolume_SubstrateFallbackID(t *testing.T) {
	cs, fs := newVolumePoolTestController(t)
	cs.config.features.FeatureVolumePools.WarmEnabled = true
	if _, err := cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "substrate-00000000-0000-4000-8000-000000000002-fs"}); err != nil {
		t.Errorf("DeleteVolume() error = %v, want nil", err)
	}
	if len(fs.calls) != 0 {
		t.Errorf("DeleteVolume() made Volume Pool API calls: %v", fs.calls)
	}
}

// TestVolumePoolBusyStatusError checks the codes that volumePoolBusyStatusError
// gives Volume Pool API errors: Aborted for a volume that another operation
// holds, and volumePoolStatusError's code otherwise.
func TestVolumePoolBusyStatusError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want codes.Code
	}{
		{name: "busy", err: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "another operation is in progress"), want: codes.Aborted},
		{name: "busy, wrapped", err: fmt.Errorf("delete volume: %w", file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume has an ongoing operation")), want: codes.Aborted},
		{name: "other FAILED_PRECONDITION", err: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume Pools are not enabled in location us-central1"), want: codes.FailedPrecondition},
		{name: "busy wording with INVALID_ARGUMENT", err: file.FakeVolumePoolError(http.StatusBadRequest, "INVALID_ARGUMENT", "another operation is in progress"), want: codes.InvalidArgument},
		{name: "409 ABORTED", err: file.FakeVolumePoolError(http.StatusConflict, "ABORTED", "contention"), want: codes.Aborted},
		{name: "404", err: file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found"), want: codes.NotFound},
		{name: "504", err: file.FakeVolumePoolError(http.StatusGatewayTimeout, "DEADLINE_EXCEEDED", "Deadline exceeded."), want: codes.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := status.Code(volumePoolBusyStatusError(tc.err)); got != tc.want {
				t.Errorf("volumePoolBusyStatusError(%v) code = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
